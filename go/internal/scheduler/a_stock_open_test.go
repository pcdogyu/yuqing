package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestAStockMorningDeadlineUsesExchangeClock(t *testing.T) {
	for _, tc := range []struct {
		warmup    bool
		now, want string
	}{
		{true, "09:19:59", ""},
		{true, "09:20:00", "09:24:30"},
		{true, "09:24:30", ""},
		{true, "09:27:00", ""},
		{false, "09:26:59", ""},
		{false, "09:27:00", "09:29:30"},
		{false, "09:29:29", "09:29:30"},
		{false, "09:29:30", ""},
		{false, "09:32:00", ""},
	} {
		now, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-06-16 "+tc.now, aStockLocation())
		if err != nil {
			t.Fatal(err)
		}
		until, err := aStockMorningDeadline(now.UTC(), tc.warmup)
		if tc.want == "" {
			var skip jobSkippedError
			if !errors.As(err, &skip) || !until.IsZero() {
				t.Fatalf("unexpected deadline at %s (warmup=%v): %v %v", tc.now, tc.warmup, until, err)
			}
		} else if err != nil || until.Format("15:04:05") != tc.want {
			t.Fatalf("bad deadline at %s: got %v %v, want %s", tc.now, until, err, tc.want)
		}
	}
}

func TestAStockMorningRefreshNeedsTodaysLockedList(t *testing.T) {
	for _, locked := range []string{
		`{"found":false}`,
		`{"found":true,"strategy_date":"2026-06-16","period":"morning","items":[]}`,
		`{"found":true,"strategy_date":"2026-06-15","period":"morning","items":[{}]}`,
		`{"found":true,"strategy_date":"2026-06-16","period":"afternoon","items":[{}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/a-stock/recommendation-selections" {
				t.Errorf("refresh tried to generate or notify without a lock: %s", r.URL)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"data":` + locked + `}`))
		}))
		worker := NewWorker(config.Config{ContentURL: server.URL, GatewayWebURL: server.URL, CrawlerURL: server.URL})
		err := worker.runAStockMorningRecommendationFinalForDate(context.Background(), "2026-06-16")
		server.Close()
		var skipped jobSkippedError
		if !errors.As(err, &skipped) {
			t.Fatalf("expected skipped refresh for %s, got %v", locked, err)
		}
	}
}

func TestAStockMorningConfirmationHonoursCancellation(t *testing.T) {
	worker := NewWorker(config.Config{})
	worker.aStockMu.Lock()
	defer worker.aStockMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	err := worker.runAStockMorningRecommendationPreviewForDate(ctx, "2026-06-16")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock wait outlived signal deadline: %v", err)
	}
	if got := worker.aStockMorningClient.GetClient().Timeout; got != 150*time.Second {
		t.Fatalf("unexpected HTTP confirmation timeout %v", got)
	}
}

func TestAStockMorningConfirmationRejectsFailedPublication(t *testing.T) {
	for _, message := range []string{
		`{"strategy_date":"2026-06-16","period":"morning","phase":"preopen","recommendation_count":1,"load_message":"snapshot unavailable"}`,
		`{"strategy_date":"2026-06-15","period":"morning","phase":"preopen","recommendation_count":1}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if q.Get("skip_shadow") != "1" || q.Get("phase") != "preopen" || q.Get("refresh_mode") != "" || r.Header.Get("X-Service-Token") != "test" {
				t.Errorf("invalid confirmation request: %s", r.URL)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":` + message + `}`))
		}))
		worker := NewWorker(config.Config{GatewayWebURL: server.URL, ServiceToken: "test", DatabasePath: filepath.Join(t.TempDir(), "tasks.db")})
		err := worker.runAStockMorningRecommendationPreviewForDate(context.Background(), "2026-06-16")
		server.Close()
		if err == nil {
			t.Fatal("failed confirmation reported success")
		}
		for _, run := range worker.lastTaskRunsByName(context.Background()) {
			if run.TaskName == "a-stock-popup-ready:morning" || run.Status == "success" {
				t.Fatalf("failed publication was advertised: %+v", run)
			}
		}
		_ = worker.Close()
	}
}

func TestAStockOpeningAuctionRejectsStaleAndUnpricedCapture(t *testing.T) {
	now := time.Date(2026, 6, 16, 9, 25, 0, 0, aStockLocation())
	day := now.Format("2006-01-02")
	good := model.AStockAuctionAmount{TradeDate: day, Code: "600000", Name: "浦发银行", AuctionPrice: 11, AuctionVolume: 100, FetchedAt: now.Add(3 * time.Second)}
	for name, mutate := range map[string]func(*model.AStockAuctionAmount){
		"unpriced":          func(x *model.AStockAuctionAmount) { x.AuctionPrice = 0 },
		"wrong day":         func(x *model.AStockAuctionAmount) { x.TradeDate = "2026-06-15" },
		"missing timestamp": func(x *model.AStockAuctionAmount) { x.FetchedAt = time.Time{} },
		"too early":         func(x *model.AStockAuctionAmount) { x.FetchedAt = now.Add(-time.Second) },
		"too late":          func(x *model.AStockAuctionAmount) { x.FetchedAt = now.Add(2*time.Minute + time.Second) },
		"wrong slot":        func(x *model.AStockAuctionAmount) { x.CaptureSlot = "0929" },
	} {
		t.Run(name, func(t *testing.T) {
			item := good
			mutate(&item)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/a-stock/trading-day":
					_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: day, IsTradingDay: true})
				case "/api/a-stock/auction":
					_ = json.NewEncoder(w).Encode(map[string]any{"date": day, "items": []model.AStockAuctionAmount{item}})
				default:
					t.Errorf("invalid 09:25 payload reached storage: %s", r.URL)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			worker := NewWorker(config.Config{AStockAuctionURL: server.URL, ContentURL: server.URL})
			if err := worker.runAStockAuctionCrawlAt(context.Background(), now); err == nil {
				t.Fatal("expected invalid capture to fail")
			}
		})
	}
}
