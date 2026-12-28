package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestRobustMorningFullAuctionAndCutoff(t *testing.T) {
	date := aStockRobustStart
	signal, _ := time.ParseInLocation("2006-01-02 15:04", date+" 09:27", aStockLocation())
	now := signal.Add(-time.Minute)
	valid := model.Item{ID: 11, SourceType: "jin10_kuaixun", Title: "银行", PublishTime: date + " 09:26:00", CapturedAt: now, CreatedAt: now, UpdatedAt: now}
	late := valid
	late.ID, late.UpdatedAt = 12, signal
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		if len(arrived) == 2 {
			once.Do(func() { close(release) })
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/articles":
			if q.Get("end") != date+" 09:26:59" || q.Get("time_field") != "publish_time" {
				t.Error("wrong article cutoff")
			}
			writeEnvelope(w, 200, "ok", model.ItemListResult{Total: 2, Items: []model.Item{valid, late}})
		case "/api/v1/a-stock/auction":
			if q.Get("date") != date || q.Get("capture_slot") != "0925" || q.Get("items_only") != "1" || q.Get("page_size") != "6000" {
				t.Error("wrong auction parameters")
			}
			var quotes []model.AStockAuctionAmount
			for i := 0; i < 5563; i++ {
				quotes = append(quotes, model.AStockAuctionAmount{TradeDate: date, CaptureSlot: "0925", Code: fmt.Sprintf("%06d", i+1), AuctionPrice: 17.2, AuctionVolume: 500, CreatedAt: now, UpdatedAt: now, FetchedAt: now})
			}
			quotes[0].UpdatedAt = signal.Add(time.Second)
			quotes[1].CaptureSlot = "0929"
			quotes[2].FetchedAt = signal.Add(-3 * time.Minute)
			quotes[3].CreatedAt = time.Time{}
			writeEnvelope(w, 200, "ok", model.AStockAuctionListResult{Date: date, CaptureSlot: "0925", Total: len(quotes), Items: quotes})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer backend.Close()
	s := NewServer(config.Config{ContentURL: backend.URL, HTTPTimeout: 10 * time.Second})
	c := newAStockRequestCache()
	work, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	c.request = work
	ctx := newAStockBaseContext(date, "morning", 1, false, false, false, false, "preopen")
	start := time.Now()
	if err := s.loadAStockMorningInputs(&ctx, c); err != nil {
		t.Fatal(err)
	}
	if len(ctx.robustAuction) != 5559 || len(ctx.Articles) != 1 || ctx.Articles[0].ID != 11 {
		t.Fatalf("auction=%d articles=%+v", len(ctx.robustAuction), ctx.Articles)
	}
	t.Logf("mock HTTP 5563 auction rows + articles in %v", time.Since(start))
}

func TestRobustMorningWarmupIsolation(t *testing.T) {
	var pool aStockMorningCache
	date := aStockRobustStart
	a := newAStockRequestCache()
	a.sectorConstituents = map[string]aStockSectorConstituentCodesCacheEntry{"ok": {found: true, codes: map[string]struct{}{"600001": {}}}, "bad": {found: true}}
	a.stockFundFlowTrends["completed"] = aStockStockFundFlowTrendCacheEntry{result: model.AStockStockFundFlowTrendResult{Items: []model.AStockStockFundFlow{{TradeDate: "2026-12-28"}}}}
	a.stockFundFlowTrends["future"] = aStockStockFundFlowTrendCacheEntry{result: model.AStockStockFundFlowTrendResult{Items: []model.AStockStockFundFlow{{TradeDate: date}}}}
	a.stockFundFlowTrends["failed"] = aStockStockFundFlowTrendCacheEntry{err: context.Canceled}
	a.articles["stale"] = aStockArticlesCacheEntry{}
	a.dividendEvents["old"] = aStockDividendEventCacheEntry{}
	pool.remember(date, a)
	delete(a.stockFundFlowTrends, "completed")
	b := newAStockRequestCache()
	pool.restore(date, b)
	if len(b.stockFundFlowTrends) != 1 || len(b.stockFundFlowTrends["completed"].result.Items) != 1 || len(b.sectorConstituents) != 1 || len(b.articles)+len(b.dividendEvents) != 0 {
		t.Fatal("invalid warmup reuse")
	}
	c := newAStockRequestCache()
	pool.restore("2026-12-30", c)
	if len(c.sectorConstituents)+len(c.stockFundFlowTrends) != 0 {
		t.Fatal("previous day cache reused")
	}
}

func TestRobustMorningFreezeBeforePublication(t *testing.T) {
	for _, test := range []struct {
		stamp     string
		failAudit bool
		want      []string
	}{
		{"09:27:00", false, []string{"candidate-audits", "selections", "snapshot"}},
		{"09:27:00", true, []string{"candidate-audits"}},
		{"09:29:16", false, nil},
		{"09:30:00", false, nil},
	} {
		t.Run(fmt.Sprintf("%s-%t", test.stamp, test.failAudit), func(t *testing.T) {
			date := aStockRobustStart
			now, _ := time.ParseInLocation("2006-01-02 15:04:05", date+" "+test.stamp, aStockLocation())
			setAStockNowForTest(t, now)
			t.Setenv("YUQING_ASTOCK_ROLLING_FILE", filepath.Join(t.TempDir(), "ledger.json"))
			var mu sync.Mutex
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					mu.Lock()
					defer mu.Unlock()
					path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal/a-stock/recommendation")
					switch path {
					case "-candidate-audits":
						var run model.AStockRecommendationCandidateAuditRun
						if json.NewDecoder(r.Body).Decode(&run) != nil || run.Phase != "preopen" || run.ValidCandidateCount != 1 || run.SelectedCount != 0 || len(run.Items) != 1 || run.Items[0].ExitStage != "ranking" {
							t.Errorf("incorrect raw audit %+v", run)
						}
						writes = append(writes, "candidate-audits")
						if test.failAudit {
							http.Error(w, "failed", 503)
							return
						}
					case "-selections":
						writes = append(writes, "selections")
					case "s":
						writes = append(writes, "snapshot")
					default:
						t.Errorf("unexpected post %s", r.URL.Path)
					}
				}
				writeEnvelope(w, 200, "ok", map[string]any{})
			}))
			defer server.Close()
			s := NewServer(config.Config{ContentURL: server.URL, HTTPTimeout: 3 * time.Second})
			s.robustQuotes.window(date, "09:27")
			s.robustQuotes.market = aStockRobustMarket{Date: date, PrevDate: "2026-12-28", SignalTime: "09:27", Signal: aStockRobustSignal{Intraday: -1}}
			ctx := newAStockBaseContext(date, "morning", 1, false, false, false, false, "preopen")
			ctx.robustAuction = map[string]model.AStockAuctionAmount{"600000": {AuctionPrice: 10}}
			ctx.CandidateAuditRawCount = 1
			ctx.CandidateAuditCandidates = []aStockMarketCandidate{{Code: "600000", Name: "浦发银行"}}
			ctx.CandidateAuditScored = []aStockRecommendation{{Code: "600000", Name: "浦发银行", ScoreBreakdown: []aStockRecommendationScoreComponent{{Label: "新闻热度", Score: 1}}}}
			c := newAStockRequestCache()
			c.morningSignal = true
			result := s.runAStockRobust(ctx, c, true, true, false)
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(writes, test.want) || len(result.Recommendations) != 0 {
				t.Fatalf("writes %v want %v, %s", writes, test.want, result.LoadMessage)
			}
		})
	}
}
