package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/pcdogyu/yuqing/go/internal/astocknews"
	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
	"github.com/pcdogyu/yuqing/go/internal/provider"
	sqlitestore "github.com/pcdogyu/yuqing/go/internal/store/sqlite"
)

func TestNewWorkerSetsTokenHeader(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:  3 * time.Second,
		ServiceToken: "secret-token",
	})

	if got := worker.client.Header.Get("X-Service-Token"); got != "secret-token" {
		t.Fatalf("expected service token header, got %q", got)
	}
	if got := worker.crawlClient.Header.Get("X-Service-Token"); got != "secret-token" {
		t.Fatalf("expected crawl service token header, got %q", got)
	}
	if got := worker.holdingClient.Header.Get("X-Service-Token"); got != "secret-token" {
		t.Fatalf("expected holding service token header, got %q", got)
	}
}

func TestRunCrawlUsesDedicatedTimeout(t *testing.T) {
	var sawToken atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/tasks/crawl" || r.URL.Query().Get("source_type") != provider.SourceTypeHeadline {
			t.Fatalf("unexpected crawl request: path=%s query=%s", r.URL.Path, r.URL.RawQuery)
		}
		if r.Header.Get("X-Service-Token") == "secret-token" {
			sawToken.Store(true)
		}
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	worker := NewWorker(config.Config{
		CrawlerURL:            server.URL,
		HTTPTimeout:           10 * time.Millisecond,
		SchedulerCrawlTimeout: 250 * time.Millisecond,
		ServiceToken:          "secret-token",
		ExternalRetryWait:     time.Millisecond,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})

	if err := worker.runCrawl(context.Background(), provider.SourceTypeHeadline); err != nil {
		t.Fatalf("expected crawl request to use dedicated timeout, got %v", err)
	}
	if !sawToken.Load() {
		t.Fatal("expected crawl request to include service token")
	}
}

func TestGenerateAStockRecommendationSnapshotUsesDedicatedTimeout(t *testing.T) {
	var sawToken atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("date") != "2026-06-16" || r.URL.Query().Get("period") != "morning" || r.URL.Query().Get("phase") != "final" {
			t.Fatalf("unexpected generate query: %s", r.URL.RawQuery)
		}
		if r.Header.Get("X-Service-Token") == "secret-token" {
			sawToken.Store(true)
		}
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           10 * time.Millisecond,
		SchedulerCrawlTimeout: 250 * time.Millisecond,
		ServiceToken:          "secret-token",
		ExternalRetryWait:     time.Millisecond,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})

	if err := worker.generateAStockRecommendationSnapshot(context.Background(), "2026-06-16", "morning", "final"); err != nil {
		t.Fatalf("expected A股 recommendation generation to use dedicated timeout, got %v", err)
	}
	if !sawToken.Load() {
		t.Fatal("expected generate request to include service token")
	}
}

func TestRunAStockExactSnapshotBackfillGeneratesMissingFundFlowVariant(t *testing.T) {
	akshare := newAStockTradingDayStatusTestServer(t, map[string]string{
		"2026-06-16": "2026-06-15",
	})
	defer akshare.Close()

	var mu sync.Mutex
	contentQueries := make([]string, 0)
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/a-stock/recommendations" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		query := r.URL.Query()
		if query.Get("date") != "2026-06-16" || query.Get("period") != "morning" {
			t.Fatalf("unexpected snapshot query: %s", r.URL.RawQuery)
		}
		if query.Get("limit_up_filter_enabled") != "0" || query.Get("today_market_filter_enabled") != "0" {
			t.Fatalf("expected exact morning filter query, got %s", r.URL.RawQuery)
		}
		fundFlowEnabled := query.Get("fund_flow_filter_enabled")
		if fundFlowEnabled != "0" && fundFlowEnabled != "1" {
			t.Fatalf("expected exact fund flow filter query, got %s", r.URL.RawQuery)
		}
		mu.Lock()
		contentQueries = append(contentQueries, r.URL.RawQuery)
		mu.Unlock()
		writeSchedulerTestEnvelope(w, http.StatusOK, "ok", model.AStockRecommendationSnapshot{Found: fundFlowEnabled == "1"})
	}))
	defer content.Close()

	generated := make([]string, 0)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		mu.Lock()
		generated = append(generated, r.URL.RawQuery)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})

	now := time.Date(2026, 6, 16, 9, 29, 0, 0, aStockLocation())
	if err := worker.runAStockExactSnapshotBackfillAt(context.Background(), now, 12); err != nil {
		t.Fatalf("runAStockExactSnapshotBackfillAt error: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(contentQueries) != 2 {
		t.Fatalf("expected two exact snapshot checks, got %d: %v", len(contentQueries), contentQueries)
	}
	if len(generated) != 1 {
		t.Fatalf("expected one missing snapshot generation, got %d: %v", len(generated), generated)
	}
	got := generated[0]
	for _, want := range []string{"date=2026-06-16", "period=morning", "phase=preopen", "ignore_fund_flow=1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected generated query to contain %s, got %s", want, got)
		}
	}
}

func TestRunAStockExactSnapshotBackfillSkipsExistingSnapshots(t *testing.T) {
	akshare := newAStockTradingDayStatusTestServer(t, map[string]string{
		"2026-06-16": "2026-06-15",
	})
	defer akshare.Close()

	contentCalls := 0
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/a-stock/recommendations" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		contentCalls++
		writeSchedulerTestEnvelope(w, http.StatusOK, "ok", model.AStockRecommendationSnapshot{Found: true})
	}))
	defer content.Close()

	gatewayCalls := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayCalls++
		t.Fatalf("gateway should not be called for existing snapshots: %s", r.URL.String())
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})

	now := time.Date(2026, 6, 16, 9, 29, 0, 0, aStockLocation())
	if err := worker.runAStockExactSnapshotBackfillAt(context.Background(), now, 12); err != nil {
		t.Fatalf("runAStockExactSnapshotBackfillAt error: %v", err)
	}
	if contentCalls != 2 || gatewayCalls != 0 {
		t.Fatalf("expected two snapshot checks and no generation, got content=%d gateway=%d", contentCalls, gatewayCalls)
	}
}

func TestRunAStockExactSnapshotBackfillStopsAtPerRunLimit(t *testing.T) {
	akshare := newAStockTradingDayStatusTestServer(t, map[string]string{
		"2026-06-16": "2026-06-15",
		"2026-06-15": "2026-06-12",
		"2026-06-12": "2026-06-11",
		"2026-06-11": "2026-06-10",
		"2026-06-10": "2026-06-09",
		"2026-06-09": "2026-06-08",
	})
	defer akshare.Close()

	contentCalls := 0
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/a-stock/recommendations" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		contentCalls++
		writeSchedulerTestEnvelope(w, http.StatusOK, "ok", model.AStockRecommendationSnapshot{Found: false})
	}))
	defer content.Close()

	generated := make([]string, 0)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		generated = append(generated, r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})

	now := time.Date(2026, 6, 16, 15, 35, 0, 0, aStockLocation())
	if err := worker.runAStockExactSnapshotBackfillAt(context.Background(), now, 3); err != nil {
		t.Fatalf("runAStockExactSnapshotBackfillAt error: %v", err)
	}
	if contentCalls != 3 || len(generated) != 3 {
		t.Fatalf("expected generation to stop at limit, got content=%d generated=%d queries=%v", contentCalls, len(generated), generated)
	}
	if !strings.Contains(generated[0], "period=morning") || strings.Contains(generated[0], "ignore_fund_flow=1") {
		t.Fatalf("expected first generated snapshot to be morning with fund flow enabled, got %s", generated[0])
	}
	if !strings.Contains(generated[1], "period=morning") || !strings.Contains(generated[1], "ignore_fund_flow=1") {
		t.Fatalf("expected second generated snapshot to be morning with fund flow disabled, got %s", generated[1])
	}
	if !strings.Contains(generated[2], "period=afternoon") || strings.Contains(generated[2], "ignore_fund_flow=1") {
		t.Fatalf("expected third generated snapshot to be afternoon with fund flow enabled, got %s", generated[2])
	}
}

func TestRunAStockExactSnapshotBackfillSkipsWhenRecommendationTaskRunning(t *testing.T) {
	worker := NewWorker(config.Config{})
	worker.aStockMu.Lock()
	defer worker.aStockMu.Unlock()

	now := time.Date(2026, 6, 16, 9, 29, 0, 0, aStockLocation())
	err := worker.runAStockExactSnapshotBackfillAt(context.Background(), now, 12)
	var skipped jobSkippedError
	if !errors.As(err, &skipped) {
		t.Fatalf("expected skipped error while a-stock task lock is held, got %v", err)
	}
	if !strings.Contains(skipped.Error(), "another a-stock recommendation task is running") {
		t.Fatalf("unexpected skipped message: %s", skipped.Error())
	}
}

func TestRunAStockMorningFinalRetriesWhenRecommendationTaskRunning(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	previousSources := aStockRecommendationSources
	aStockRecommendationSources = []string{provider.SourceTypeFlash}
	t.Cleanup(func() { aStockRecommendationSources = previousSources })
	previousRetryAttempts := aStockRecommendationLockRetryAttempts
	previousRetryDelay := aStockRecommendationLockRetryDelay
	aStockRecommendationLockRetryAttempts = 10
	aStockRecommendationLockRetryDelay = 5 * time.Millisecond
	t.Cleanup(func() {
		aStockRecommendationLockRetryAttempts = previousRetryAttempts
		aStockRecommendationLockRetryDelay = previousRetryDelay
	})

	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()
	var crawlerCalls int
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crawlerCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/a-stock/recommendation-selections" {
			_, _ = w.Write([]byte(`{"data":{"found":true,"strategy_date":"2026-06-16","period":"morning","items":[{"code":"600000"}]}}`))
			return
		}
		if r.URL.Path != "/api/v1/articles" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()
	var generated int
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("refresh_mode") != "preserve_locked" || r.URL.Query().Get("skip_shadow") != "1" {
			t.Fatalf("expected final generation to preserve locked recommendations, got %s", r.URL.RawQuery)
		}
		generated++
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})
	worker.aStockMu.Lock()
	unlocked := make(chan struct{})
	go func() {
		time.Sleep(15 * time.Millisecond)
		worker.aStockMu.Unlock()
		close(unlocked)
	}()
	if err := worker.runAStockMorningRecommendationFinalForDate(context.Background(), "2026-06-16"); err != nil {
		t.Fatalf("expected morning final to retry and succeed, got %v", err)
	}
	<-unlocked
	if crawlerCalls != 1 || generated != 1 {
		t.Fatalf("expected final job to continue after lock retry, crawls=%d generated=%d", crawlerCalls, generated)
	}
}

func newAStockTradingDayStatusTestServer(t *testing.T, previousByDate map[string]string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		date := r.URL.Query().Get("date")
		previous, ok := previousByDate[date]
		if !ok {
			t.Fatalf("unexpected trading-day date: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":                 date,
			"is_trading_day":       true,
			"previous_trading_day": previous,
			"latest_trading_day":   date,
			"next_trading_day":     "",
			"source":               "test",
			"reason":               "trading_day",
			"message":              "open",
		})
	}))
}

func writeSchedulerTestEnvelope(w http.ResponseWriter, code int, message string, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code":    code,
		"message": message,
		"data":    data,
	})
}

func TestRunCrawlIncludesCrawlerErrorMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/tasks/crawl" || r.URL.Query().Get("source_type") != "foresight_newsflash" {
			t.Fatalf("unexpected crawl request: path=%s query=%s", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"code":502,"message":"foresight_newsflash fetch failed: 567 ","data":null}`))
	}))
	defer server.Close()

	worker := NewWorker(config.Config{
		CrawlerURL:            server.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
		ExternalRetryWait:     time.Millisecond,
	})

	err := worker.runCrawl(context.Background(), "foresight_newsflash")
	if err == nil || !strings.Contains(err.Error(), "foresight_newsflash fetch failed: 567") {
		t.Fatalf("expected crawler response message in error, got %v", err)
	}
}

func TestRunCrawlWithOptionsPassesWindowQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/admin/tasks/crawl" || r.URL.Query().Get("source_type") != provider.SourceTypeFlash {
			t.Fatalf("unexpected crawl request: path=%s query=%s", r.URL.Path, r.URL.RawQuery)
		}
		if r.URL.Query().Get("start") != "2026-06-16 08:00:00" ||
			r.URL.Query().Get("end") != "2026-06-16 09:26:59" ||
			r.URL.Query().Get("time_field") != "publish_time" {
			t.Fatalf("unexpected crawl options query: %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	worker := NewWorker(config.Config{
		CrawlerURL:            server.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ExternalRetryWait:     time.Millisecond,
	})

	err := worker.runCrawlWithOptions(context.Background(), provider.SourceTypeFlash, model.CrawlOptions{
		Start:     "2026-06-16 08:00:00",
		End:       "2026-06-16 09:26:59",
		TimeField: "publish_time",
	})
	if err != nil {
		t.Fatalf("runCrawlWithOptions error: %v", err)
	}
}

func TestRunHotspotSwitchingSnapshotRefreshRotatesDays(t *testing.T) {
	gotDays := make([]string, 0, 4)
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/hotspots/switching/snapshot" {
			t.Fatalf("unexpected hotspot refresh request: %s %s", r.Method, r.URL.String())
		}
		gotDays = append(gotDays, r.URL.Query().Get("days"))
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		ContentURL:         content.URL,
		HTTPTimeout:        time.Second,
		ExternalRetryWait:  time.Millisecond,
		ExternalRetryCount: 0,
	})

	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	for _, now := range []time.Time{
		time.Date(2026, 8, 4, 9, 0, 0, 0, shanghai),
		time.Date(2026, 8, 4, 9, 1, 0, 0, shanghai),
		time.Date(2026, 8, 4, 9, 2, 0, 0, shanghai),
		time.Date(2026, 8, 4, 9, 3, 0, 0, shanghai),
	} {
		if err := worker.runHotspotSwitchingSnapshotRefreshAt(context.Background(), now); err != nil {
			t.Fatalf("runHotspotSwitchingSnapshotRefreshAt error: %v", err)
		}
	}

	if got := strings.Join(gotDays, ","); got != "7,14,30,7" {
		t.Fatalf("expected rotating hotspot days, got %s", got)
	}
}

func TestLoopRunsImmediatelyAndStopsOnCancel(t *testing.T) {
	worker := NewWorker(config.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var count atomic.Int32
	done := make(chan struct{})
	go func() {
		worker.loop(ctx, "test-task", 10*time.Millisecond, func() error {
			if count.Add(1) >= 2 {
				cancel()
			}
			return nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("scheduler loop did not stop after context cancellation")
	}

	if count.Load() < 1 {
		t.Fatalf("expected loop to run at least once, got %d", count.Load())
	}
}

func TestWaitForHealthyReturnsWhenServiceIsReady(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	worker := NewWorker(config.Config{HTTPTimeout: time.Second})
	if err := worker.waitForHealthy(context.Background(), "test-service", server.URL, time.Second); err != nil {
		t.Fatalf("expected readiness success, got %v", err)
	}
}

func TestWaitForHealthyTimesOutForUnavailableService(t *testing.T) {
	worker := NewWorker(config.Config{HTTPTimeout: 50 * time.Millisecond})
	err := worker.waitForHealthy(context.Background(), "missing-service", "http://127.0.0.1:1/healthz", 150*time.Millisecond)
	if err == nil {
		t.Fatal("expected readiness timeout error")
	}
}

func TestSchedulerJobsAPIListsAndRunsJob(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "scheduler-api.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz", "/api/v1/search/hot-keywords":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": []model.SearchWordStat{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		DatabasePath:          dbPath,
		ContentURL:            content.URL,
		HTTPTimeout:           time.Second,
		ServiceToken:          "secret-token",
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	defer func() { _ = worker.Close() }()

	router := worker.Router()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/scheduler/jobs", nil)
	listRR := httptest.NewRecorder()
	router.ServeHTTP(listRR, listReq)
	if listRR.Code != http.StatusOK || !strings.Contains(listRR.Body.String(), "hot-data-refresh") {
		t.Fatalf("expected scheduler jobs list, got status=%d body=%s", listRR.Code, listRR.Body.String())
	}
	var listEnvelope struct {
		Data []Job `json:"data"`
	}
	if err := json.Unmarshal(listRR.Body.Bytes(), &listEnvelope); err != nil {
		t.Fatalf("unmarshal jobs list: %v", err)
	}
	if len(listEnvelope.Data) != 49 {
		t.Fatalf("expected 49 scheduler jobs, got %d", len(listEnvelope.Data))
	}
	var heartbeatJob, hotJob, eastmoneyJob, eastmoneyFullJob, jin10FullJob, wallStreetCNJob, clsJob, sinaJob, cryptoXJob, cryptoTelegramJob, foresightJob, coindeskJob, panewsJob, theBlockJob, aStockMorningNewsCrawlJob, aStockMorningWarmupJob, aStockMorningPreviewJob, aStockMorningJob, aStockAfternoonPreviewJob, aStockMiddayNewsCrawlJob, aStockAfternoonJob, aStockAfternoonOpenRefreshJob, aStockDailyBacktestRefreshJob, aStockEveningJob, aStockExactSnapshotBackfillJob, hotspotSwitchingSnapshotJob, aStockAuctionJob, aStockSectorFundFlowJob, aStockSectorFundFlowIntradayJob, aStockMarginTradingJob, aStockHoldingsJob, stockResearchJob, stockResearchNLPJob, investorRelationsJob Job
	aStockSectorFundFlowJobCount := 0
	aStockSectorFundFlowIntradayJobCount := 0
	aStockMarginTradingJobCount := 0
	for _, job := range listEnvelope.Data {
		switch job.Name {
		case "crawl-link-heartbeat":
			heartbeatJob = job
		case "hot-data-refresh":
			hotJob = job
		case "eastmoney-kuaixun-crawl":
			eastmoneyJob = job
		case "eastmoney-full-crawl":
			eastmoneyFullJob = job
		case "jin10-full-crawl":
			jin10FullJob = job
		case "wallstreetcn-a-stock-crawl":
			wallStreetCNJob = job
		case "cls-telegraph-crawl":
			clsJob = job
		case "sina-finance-7x24-crawl":
			sinaJob = job
		case "crypto-x-crawl":
			cryptoXJob = job
		case "crypto-telegram-crawl":
			cryptoTelegramJob = job
		case "foresight-newsflash-crawl":
			foresightJob = job
		case "coindesk-zh-latest-crawl":
			coindeskJob = job
		case "panews-newsflash-crawl":
			panewsJob = job
		case "theblock-latest-crawl":
			theBlockJob = job
		case "a-stock-morning-news-crawl":
			aStockMorningNewsCrawlJob = job
		case "a-stock-morning-recommendation-warmup":
			aStockMorningWarmupJob = job
		case "a-stock-morning-recommendation":
			aStockMorningJob = job
		case "a-stock-morning-recommendation-preview":
			aStockMorningPreviewJob = job
		case "a-stock-afternoon-recommendation-preview":
			aStockAfternoonPreviewJob = job
		case "a-stock-midday-news-crawl":
			aStockMiddayNewsCrawlJob = job
		case "a-stock-afternoon-recommendation":
			aStockAfternoonJob = job
		case "a-stock-afternoon-open-refresh":
			aStockAfternoonOpenRefreshJob = job
		case "a-stock-daily-backtest-refresh":
			aStockDailyBacktestRefreshJob = job
		case "a-stock-evening-recommendation":
			aStockEveningJob = job
		case "a-stock-exact-snapshot-backfill":
			aStockExactSnapshotBackfillJob = job
		case "hotspot-switching-snapshot-refresh":
			hotspotSwitchingSnapshotJob = job
		case "a-stock-auction-crawl":
			aStockAuctionJob = job
		case "a-stock-sector-fund-flow-crawl":
			aStockSectorFundFlowJobCount++
			aStockSectorFundFlowJob = job
		case "a-stock-sector-fund-flow-intraday-crawl":
			aStockSectorFundFlowIntradayJobCount++
			aStockSectorFundFlowIntradayJob = job
		case "a-stock-margin-trading-crawl":
			aStockMarginTradingJobCount++
			aStockMarginTradingJob = job
		case "a-stock-holdings-crawl":
			aStockHoldingsJob = job
		case "stock-research-crawl":
			stockResearchJob = job
		case "stock-research-nlp-parse":
			stockResearchNLPJob = job
		case "investor-relations-crawl":
			investorRelationsJob = job
		}
	}
	if hotJob.JavaQuartzName != "HotDataSchedule" || hotJob.Cron == "" || hotJob.NextRunAt == nil {
		t.Fatalf("expected hot job runtime metadata, got %+v", hotJob)
	}
	if heartbeatJob.JavaQuartzName != "CrawlLinkHeartbeat" || heartbeatJob.Cron != "0 0/5 * * * ?" || heartbeatJob.IntervalSec != 300 || heartbeatJob.NextRunAt == nil {
		t.Fatalf("expected crawl link heartbeat metadata, got %+v", heartbeatJob)
	}
	if eastmoneyJob.JavaQuartzName != "EastMoneyKuaixunCrawler" || eastmoneyJob.Cron != "0 0/5 * * * ?" || eastmoneyJob.IntervalSec != 300 || eastmoneyJob.Enabled {
		t.Fatalf("expected eastmoney realtime crawl listed but disabled without URL, got %+v", eastmoneyJob)
	}
	if eastmoneyFullJob.JavaQuartzName != "EastMoneyFullCrawler" || eastmoneyFullJob.Cron != "0 1/5 * * * ?" || eastmoneyFullJob.IntervalSec != 300 || eastmoneyFullJob.Enabled {
		t.Fatalf("expected eastmoney full crawl listed but disabled without URL, got %+v", eastmoneyFullJob)
	}
	if jin10FullJob.JavaQuartzName != "Jin10FullCrawler" || jin10FullJob.Cron != "0 0/5 * * * ?" || jin10FullJob.IntervalSec != 300 || jin10FullJob.Enabled {
		t.Fatalf("expected jin10 full crawl listed but disabled by default, got %+v", jin10FullJob)
	}
	if wallStreetCNJob.JavaQuartzName != "WallStreetCNAStockCrawler" || wallStreetCNJob.Cron != "0 0/5 * * * ?" || wallStreetCNJob.IntervalSec != 300 || wallStreetCNJob.Enabled {
		t.Fatalf("expected wallstreetcn A股 crawl listed but disabled without URL, got %+v", wallStreetCNJob)
	}
	if clsJob.JavaQuartzName != "CLSTelegraphCrawler" || clsJob.Cron != "0 0/5 * * * ?" || clsJob.IntervalSec != 300 || clsJob.Enabled {
		t.Fatalf("expected cls telegraph crawl listed but disabled without URL, got %+v", clsJob)
	}
	if sinaJob.JavaQuartzName != "SinaFinance7x24Crawler" || sinaJob.Cron != "0 0/5 * * * ?" || sinaJob.IntervalSec != 300 || sinaJob.Enabled {
		t.Fatalf("expected sina finance 7x24 crawl listed but disabled without URL, got %+v", sinaJob)
	}
	if cryptoXJob.Name == "" || cryptoTelegramJob.Name == "" {
		t.Fatalf("expected crypto scheduler jobs, got %+v", listEnvelope.Data)
	}
	if foresightJob.Name == "" || coindeskJob.Name == "" {
		t.Fatalf("expected crypto news scheduler jobs, got %+v", listEnvelope.Data)
	}
	if panewsJob.Name == "" {
		t.Fatalf("expected panews scheduler job, got %+v", listEnvelope.Data)
	}
	if theBlockJob.Name == "" {
		t.Fatalf("expected theblock scheduler job, got %+v", listEnvelope.Data)
	}
	if aStockMorningNewsCrawlJob.Cron != "0 5 9 * * ?" || aStockMorningNewsCrawlJob.NextRunAt == nil {
		t.Fatalf("expected A股 morning news crawl cron metadata, got %+v", aStockMorningNewsCrawlJob)
	}
	if aStockMorningWarmupJob.JavaQuartzName != "AStockMorningRecommendationWarmup" || aStockMorningWarmupJob.Cron != "0 20 9 * * ?" || aStockMorningWarmupJob.NextRunAt == nil {
		t.Fatalf("expected A股 morning recommendation warmup cron metadata, got %+v", aStockMorningWarmupJob)
	}
	if aStockMorningJob.Cron != "0 32 9 * * ?" || aStockMorningJob.NextRunAt == nil {
		t.Fatalf("expected A股 morning recommendation cron metadata, got %+v", aStockMorningJob)
	}
	if aStockMorningPreviewJob.Cron != "0 27 9 * * ?" || aStockMorningPreviewJob.NextRunAt == nil {
		t.Fatalf("expected A股 morning recommendation preview cron metadata, got %+v", aStockMorningPreviewJob)
	}
	if aStockAfternoonPreviewJob.Cron != "0 57 12 * * ?" || aStockAfternoonPreviewJob.NextRunAt == nil {
		t.Fatalf("expected A股 afternoon recommendation preview cron metadata, got %+v", aStockAfternoonPreviewJob)
	}
	if aStockMiddayNewsCrawlJob.Cron != "0 30 12 * * ?;0 2 13 * * ?" || aStockMiddayNewsCrawlJob.NextRunAt == nil {
		t.Fatalf("expected A股 midday news crawl cron metadata, got %+v", aStockMiddayNewsCrawlJob)
	}
	if aStockAfternoonJob.Cron != "15 15 13 * * ?" || aStockAfternoonJob.NextRunAt == nil {
		t.Fatalf("expected A股 afternoon recommendation cron metadata, got %+v", aStockAfternoonJob)
	}
	if aStockAfternoonOpenRefreshJob.Cron != "0 35 13 * * ?" || aStockAfternoonOpenRefreshJob.NextRunAt == nil {
		t.Fatalf("expected A股 afternoon open refresh cron metadata, got %+v", aStockAfternoonOpenRefreshJob)
	}
	if aStockDailyBacktestRefreshJob.Cron != "0 5 15 * * ?" || aStockDailyBacktestRefreshJob.NextRunAt == nil {
		t.Fatalf("expected A股 daily backtest refresh cron metadata, got %+v", aStockDailyBacktestRefreshJob)
	}
	if aStockEveningJob.JavaQuartzName != "AStockEveningRecommendation" || aStockEveningJob.Cron != "0 30 18 * * ?" || aStockEveningJob.NextRunAt == nil {
		t.Fatalf("expected A股 evening recommendation cron metadata, got %+v", aStockEveningJob)
	}
	if aStockExactSnapshotBackfillJob.Cron != "0 29 2 * * ?; 0 59 12 * * ?; 0 35 15 * * ?" || aStockExactSnapshotBackfillJob.NextRunAt == nil {
		t.Fatalf("expected A股 exact snapshot backfill cron metadata, got %+v", aStockExactSnapshotBackfillJob)
	}
	if hotspotSwitchingSnapshotJob.Cron != "0 * * * * ?" || hotspotSwitchingSnapshotJob.IntervalSec != 60 || !hotspotSwitchingSnapshotJob.Enabled {
		t.Fatalf("expected hotspot switching snapshot refresh enabled with minute cron metadata, got %+v", hotspotSwitchingSnapshotJob)
	}
	if aStockAuctionJob.Cron != "0 20 9 * * ?; 0 25 9 * * ?; 59 29 9 * * ?" || aStockAuctionJob.Enabled {
		t.Fatalf("expected A股 auction crawl disabled by default with triple cron, got %+v", aStockAuctionJob)
	}
	if aStockSectorFundFlowJobCount != 1 {
		t.Fatalf("expected one A股 sector fund flow job, got %d", aStockSectorFundFlowJobCount)
	}
	if aStockSectorFundFlowJob.Cron != "0 31 9 * * ?; 0 1 10-15 * * ?" || aStockSectorFundFlowJob.IntervalSec != 3600 || aStockSectorFundFlowJob.Enabled {
		t.Fatalf("expected A股 sector fund flow crawl disabled by default with reduced cron metadata, got %+v", aStockSectorFundFlowJob)
	}
	if aStockSectorFundFlowIntradayJobCount != 1 {
		t.Fatalf("expected one A股 sector fund flow intraday job, got %d", aStockSectorFundFlowIntradayJobCount)
	}
	if aStockSectorFundFlowIntradayJob.Cron != "0 30-59 9 * * ?; 0 * 10 * * ?; 0 0-30 11 * * ?; 0 * 13-14 * * ?; 0 0 15 * * ?" || aStockSectorFundFlowIntradayJob.IntervalSec != 60 || aStockSectorFundFlowIntradayJob.Enabled {
		t.Fatalf("expected A股 sector fund flow intraday crawl disabled by default with minute cron metadata, got %+v", aStockSectorFundFlowIntradayJob)
	}
	if aStockMarginTradingJobCount != 1 {
		t.Fatalf("expected one A股 margin trading job, got %d", aStockMarginTradingJobCount)
	}
	if aStockMarginTradingJob.Cron != "0 10 17 * * ?; 0 10 18 * * ?" || aStockMarginTradingJob.IntervalSec != 86400 || aStockMarginTradingJob.Enabled {
		t.Fatalf("expected A股 margin trading crawl disabled by default with close-after cron metadata, got %+v", aStockMarginTradingJob)
	}
	if aStockHoldingsJob.Cron != "0 35 2 * * ?" || aStockHoldingsJob.Enabled {
		t.Fatalf("expected A股 holdings crawl disabled by default with 02:35 cron, got %+v", aStockHoldingsJob)
	}
	if stockResearchJob.Cron != "0 30 16 * * ?" || stockResearchJob.Enabled {
		t.Fatalf("expected stock research crawl disabled by default in test config, got %+v", stockResearchJob)
	}
	if stockResearchNLPJob.JavaQuartzName != "StockResearchNLPParse" || stockResearchNLPJob.Cron != "0 50 16 * * ?" || stockResearchNLPJob.Enabled {
		t.Fatalf("expected stock research nlp parse disabled without NLP URL, got %+v", stockResearchNLPJob)
	}
	if investorRelationsJob.Cron != "0 45 16 * * ?" || investorRelationsJob.Enabled {
		t.Fatalf("expected investor relations crawl disabled by default in test config, got %+v", investorRelationsJob)
	}
	if cryptoXJob.Enabled || cryptoTelegramJob.Enabled || foresightJob.Enabled || coindeskJob.Enabled || panewsJob.Enabled || theBlockJob.Enabled {
		t.Fatalf("expected crypto jobs disabled without endpoint urls, got x=%+v telegram=%+v foresight=%+v coindesk=%+v panews=%+v theblock=%+v", cryptoXJob, cryptoTelegramJob, foresightJob, coindeskJob, panewsJob, theBlockJob)
	}

	runReq := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/jobs/hot-data-refresh/run", nil)
	runReq.Header.Set("X-Service-Token", "secret-token")
	runRR := httptest.NewRecorder()
	router.ServeHTTP(runRR, runReq)
	if runRR.Code != http.StatusOK {
		t.Fatalf("expected manual job run 200, got %d body=%s", runRR.Code, runRR.Body.String())
	}

	runs, err := store.ListTaskRuns(ctx, 5)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	if len(runs) == 0 || runs[0].TaskName != "hot-data-refresh" || runs[0].Status != "success" {
		t.Fatalf("expected successful hot-data task run, got %+v", runs)
	}

	listAfterReq := httptest.NewRequest(http.MethodGet, "/api/v1/scheduler/jobs", nil)
	listAfterRR := httptest.NewRecorder()
	router.ServeHTTP(listAfterRR, listAfterReq)
	var listAfterEnvelope struct {
		Data []Job `json:"data"`
	}
	if err := json.Unmarshal(listAfterRR.Body.Bytes(), &listAfterEnvelope); err != nil {
		t.Fatalf("unmarshal jobs list after run: %v", err)
	}
	for _, job := range listAfterEnvelope.Data {
		if job.Name == "hot-data-refresh" && (job.LastStatus != "success" || job.LastStartedAt == nil || job.LastFinishedAt == nil) {
			t.Fatalf("expected last run metadata after manual trigger, got %+v", job)
		}
	}
}

func TestRunAStockRecommendationCrawlsSourcesAndQueriesWindow(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	var sources []string
	var generatedPeriods []string
	var generatedPhases []string
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" || r.URL.Query().Get("date") != "2026-06-16" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()

	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/tasks/crawl" {
			t.Fatalf("unexpected crawler request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("X-Service-Token") != "secret-token" {
			t.Fatalf("expected service token header, got %q", r.Header.Get("X-Service-Token"))
		}
		if r.URL.Query().Get("start") != "2026-06-16 09:30:00" ||
			r.URL.Query().Get("end") != "2026-06-16 13:00:59" ||
			r.URL.Query().Get("time_field") != "publish_time" {
			t.Fatalf("unexpected A股 afternoon crawl window query: %s", r.URL.RawQuery)
		}
		sources = append(sources, r.URL.Query().Get("source_type"))
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/articles" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		if r.URL.Query().Get("start") != "2026-06-16T01:30:00Z" || r.URL.Query().Get("end") != "2026-06-16T05:00:59Z" {
			t.Fatalf("unexpected A股 afternoon window query: %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("X-Service-Token") != "secret-token" {
			t.Fatalf("expected gateway service token header, got %q", r.Header.Get("X-Service-Token"))
		}
		generatedPeriods = append(generatedPeriods, r.URL.Query().Get("period"))
		generatedPhases = append(generatedPhases, r.URL.Query().Get("phase"))
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	if err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-16", "afternoon", "final"); err != nil {
		t.Fatalf("runAStockRecommendationForDate error: %v", err)
	}
	sort.Strings(sources)
	if strings.Join(sources, ",") != "cls_telegraph,eastmoney_full,eastmoney_kuaixun,jin10_kuaixun,jin10_资讯,sina_finance_7x24,wallstreetcn_a_stock" {
		t.Fatalf("expected all A股 sources to be crawled, got %v", sources)
	}
	if len(generatedPeriods) != 1 || generatedPeriods[0] != "afternoon" || len(generatedPhases) != 1 || generatedPhases[0] != "final" {
		t.Fatalf("expected afternoon final recommendation snapshot generation, got periods=%v phases=%v", generatedPeriods, generatedPhases)
	}
}

func TestRunAStockRecommendationGeneratesMorningSnapshot(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	var generatedPeriods []string
	var generatedPhases []string
	var generatedRefreshModes []string
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()

	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("start") != "2026-06-16 08:00:00" ||
			r.URL.Query().Get("end") != "2026-06-16 09:26:59" ||
			r.URL.Query().Get("time_field") != "publish_time" {
			t.Fatalf("unexpected A股 morning crawl window query: %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/articles" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		if r.URL.Query().Get("start") != "2026-06-16T00:00:00Z" || r.URL.Query().Get("end") != "2026-06-16T01:26:59Z" {
			t.Fatalf("unexpected A股 morning window query: %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		generatedPeriods = append(generatedPeriods, r.URL.Query().Get("period"))
		generatedPhases = append(generatedPhases, r.URL.Query().Get("phase"))
		generatedRefreshModes = append(generatedRefreshModes, r.URL.Query().Get("refresh_mode"))
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})

	if err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-16", "morning", "final"); err != nil {
		t.Fatalf("runAStockRecommendationForDate morning error: %v", err)
	}
	if len(generatedPeriods) != 1 || generatedPeriods[0] != "morning" || len(generatedPhases) != 1 || generatedPhases[0] != "final" {
		t.Fatalf("expected morning final recommendation snapshot generation, got periods=%v phases=%v", generatedPeriods, generatedPhases)
	}
	if len(generatedRefreshModes) != 1 || generatedRefreshModes[0] != "preserve_locked" {
		t.Fatalf("expected morning final to preserve locked recommendations, got refresh_modes=%v", generatedRefreshModes)
	}
}

func TestRunAStockMorningRecommendationWarmupSkipsCrawlAndShadow(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	previousSources := aStockRecommendationSources
	aStockRecommendationSources = []string{provider.SourceTypeFlash}
	t.Cleanup(func() { aStockRecommendationSources = previousSources })
	dbPath := filepath.Join(t.TempDir(), "scheduler-warmup.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("morning warmup should not repeat full window crawl: %s", r.URL.String())
	}))
	defer crawler.Close()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/articles" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		if r.URL.Query().Get("start") != "2026-06-16T00:00:00Z" || r.URL.Query().Get("end") != "2026-06-16T01:26:59Z" {
			t.Fatalf("unexpected A股 warmup window query: %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("period") != "morning" || r.URL.Query().Get("phase") != "preopen" || r.URL.Query().Get("skip_shadow") != "1" {
			t.Fatalf("unexpected warmup generate query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{
			"strategy_date":        "2026-06-16",
			"period":               "morning",
			"phase":                "preopen",
			"recommendation_count": 1,
			"generated_count":      1,
			"backtest_status":      "pending",
		}})
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		DatabasePath:          dbPath,
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	defer func() { _ = worker.Close() }()

	if err := worker.runAStockMorningRecommendationWarmupForDate(context.Background(), "2026-06-16"); err != nil {
		t.Fatalf("expected morning warmup to succeed, got %v", err)
	}
	runs, err := store.ListTaskRuns(context.Background(), 5)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	byName := map[string]model.TaskRun{}
	for _, run := range runs {
		byName[run.TaskName] = run
	}
	generateRun, ok := byName["a-stock-recommendation-generate:morning:preopen"]
	if !ok || generateRun.Status != "success" || !strings.Contains(generateRun.Message, "news_sources=skipped") {
		t.Fatalf("expected warmup generate task run, got %+v", byName)
	}
	if _, ok := byName["a-stock-popup-ready:morning"]; ok {
		t.Fatalf("warmup should not record popup ready, got %+v", byName)
	}
}

func TestRunAStockEveningRecommendationGeneratesWithoutNewsWarmup(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	var generatedPeriod string
	var generatedPhase string
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" {
			t.Fatalf("unexpected akshare request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("evening recommendation should not crawl news: %s", r.URL.String())
	}))
	defer crawler.Close()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("evening recommendation should not warm up articles: %s", r.URL.String())
	}))
	defer content.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		generatedPeriod = r.URL.Query().Get("period")
		generatedPhase = r.URL.Query().Get("phase")
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})
	if err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-16", "evening", "final"); err != nil {
		t.Fatalf("runAStockRecommendationForDate evening error: %v", err)
	}
	if generatedPeriod != "evening" || generatedPhase != "final" {
		t.Fatalf("expected evening final generation, got period=%q phase=%q", generatedPeriod, generatedPhase)
	}
}

func TestRunAStockWindowNewsCrawlForDateCrawlsMorningSourcesOnly(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" || r.URL.Query().Get("date") != "2026-06-16" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()

	var sources []string
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/tasks/crawl" {
			t.Fatalf("unexpected crawler request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("X-Service-Token") != "secret-token" {
			t.Fatalf("expected service token header, got %q", r.Header.Get("X-Service-Token"))
		}
		if r.URL.Query().Get("start") != "2026-06-16 08:00:00" ||
			r.URL.Query().Get("end") != "2026-06-16 09:26:59" ||
			r.URL.Query().Get("time_field") != "publish_time" {
			t.Fatalf("unexpected A股 morning news crawl window query: %s", r.URL.RawQuery)
		}
		sources = append(sources, r.URL.Query().Get("source_type"))
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	if err := worker.runAStockWindowNewsCrawlForDate(context.Background(), "2026-06-16", "morning", "preopen"); err != nil {
		t.Fatalf("runAStockWindowNewsCrawlForDate error: %v", err)
	}
	sort.Strings(sources)
	if strings.Join(sources, ",") != "cls_telegraph,eastmoney_full,eastmoney_kuaixun,jin10_kuaixun,jin10_资讯,sina_finance_7x24,wallstreetcn_a_stock" {
		t.Fatalf("expected all enabled A股 news sources to be crawled, got %v", sources)
	}
}

func TestRunAStockWindowNewsCrawlForDateCrawlsMiddaySources(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" || r.URL.Query().Get("date") != "2026-06-16" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()

	var sources []string
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/tasks/crawl" {
			t.Fatalf("unexpected crawler request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("start") != "2026-06-16 09:30:00" ||
			r.URL.Query().Get("end") != "2026-06-16 13:00:59" ||
			r.URL.Query().Get("time_field") != "publish_time" {
			t.Fatalf("unexpected A股 midday news crawl window query: %s", r.URL.RawQuery)
		}
		sources = append(sources, r.URL.Query().Get("source_type"))
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		Jin10FullEnabled:      true,
	})

	if err := worker.runAStockWindowNewsCrawlForDate(context.Background(), "2026-06-16", "afternoon", "final"); err != nil {
		t.Fatalf("runAStockWindowNewsCrawlForDate midday error: %v", err)
	}
	sort.Strings(sources)
	if strings.Join(sources, ",") != "cls_telegraph,eastmoney_full,eastmoney_kuaixun,jin10_full,jin10_kuaixun,jin10_资讯,sina_finance_7x24,wallstreetcn_a_stock" {
		t.Fatalf("expected midday crawl to cover all A股 news sources including 金十全站, got %v", sources)
	}
}

func TestAStockRecommendationWindowUsesPhase(t *testing.T) {
	cases := []struct {
		name      string
		period    string
		phase     string
		wantStart string
		wantEnd   string
		wantLabel string
	}{
		{name: "morning preopen", period: "morning", phase: "preopen", wantStart: "08:00:00", wantEnd: "09:26:59", wantLabel: "08:00-09:26:59"},
		{name: "morning final", period: "morning", phase: "final", wantStart: "08:00:00", wantEnd: "09:26:59", wantLabel: "08:00-09:26:59"},
		{name: "afternoon preopen", period: "afternoon", phase: "preopen", wantStart: "09:30:00", wantEnd: "12:56:59", wantLabel: "09:30-12:56:59"},
		{name: "afternoon final", period: "afternoon", phase: "final", wantStart: "09:30:00", wantEnd: "13:00:59", wantLabel: "09:30-13:00:59"},
		{name: "evening final", period: "evening", phase: "final", wantStart: "15:00:00", wantEnd: "18:30:59", wantLabel: "15:00-18:30:59"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start, end, label, err := aStockRecommendationWindow("2026-06-16", tc.period, tc.phase)
			if err != nil {
				t.Fatalf("aStockRecommendationWindow error: %v", err)
			}
			if start.Format("15:04:05") != tc.wantStart || end.Format("15:04:05") != tc.wantEnd || label != tc.wantLabel {
				t.Fatalf("unexpected window start=%s end=%s label=%s", start.Format("15:04:05"), end.Format("15:04:05"), label)
			}
		})
	}
}

func TestRunAStockRecommendationContinuesWhenOneSourceFails(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":           "2026-06-16",
			"is_trading_day": true,
			"source":         "test",
			"reason":         "trading_day",
			"message":        "open",
		})
	}))
	defer akshare.Close()

	var sources []string
	var generatedPeriods []string
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceType := r.URL.Query().Get("source_type")
		sources = append(sources, sourceType)
		if sourceType == provider.SourceTypeHeadline {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"code":502,"message":"headline timeout","data":null}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	var contentQueried bool
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentQueried = true
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		generatedPeriods = append(generatedPeriods, r.URL.Query().Get("period"))
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})

	if err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-16", "afternoon", "final"); err != nil {
		t.Fatalf("runAStockRecommendationForDate should continue after one source failure, got %v", err)
	}
	if !contentQueried {
		t.Fatal("expected recommendation window to be queried after partial crawl failure")
	}
	if !slices.Contains(sources, "eastmoney_kuaixun") || !slices.Contains(sources, "eastmoney_full") || !slices.Contains(sources, "sina_finance_7x24") {
		t.Fatalf("expected later A股 sources to run after headline failure, got %v", sources)
	}
	if len(generatedPeriods) != 1 || generatedPeriods[0] != "afternoon" {
		t.Fatalf("expected afternoon recommendation snapshot generation after partial crawl failure, got %v", generatedPeriods)
	}
}

func TestRunAStockAfternoonOpenRefreshForDateRefreshesExistingAfternoonSelection(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" || r.URL.Query().Get("date") != "2026-06-24" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":                 "2026-06-24",
			"is_trading_day":       true,
			"previous_trading_day": "2026-06-23",
			"source":               "test",
			"reason":               "trading_day",
			"message":              "open",
		})
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendation-selections":
			if r.URL.Query().Get("date") != "2026-06-24" || r.URL.Query().Get("period") != "afternoon" {
				t.Fatalf("unexpected selection request: %s", r.URL.String())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSelectionListResult{
					Found:        true,
					StrategyDate: "2026-06-24",
					Period:       "afternoon",
					Items: []model.AStockRecommendationSelection{
						{Rank: 1, Code: "300024", Name: "机器人"},
					},
				},
			})
		case "/api/v1/a-stock/recommendations":
			t.Fatalf("snapshot probe should not run when selection exists: %s", r.URL.String())
		default:
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
	}))
	defer content.Close()

	var gatewayCalls []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("date") != "2026-06-24" || r.URL.Query().Get("period") != "afternoon" || r.URL.Query().Get("phase") != "final" {
			t.Fatalf("unexpected gateway query: %s", r.URL.RawQuery)
		}
		if r.URL.Query().Get("refresh_mode") != "preserve_locked" || r.URL.Query().Get("skip_shadow") != "1" {
			t.Errorf("refresh must preserve locked picks and skip shadow: %v", r.URL.Query())
		}
		gatewayCalls = append(gatewayCalls, r.URL.Query().Get("date")+"/"+r.URL.Query().Get("period"))
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	if err := worker.runAStockAfternoonOpenRefreshForDate(context.Background(), "2026-06-24"); err != nil {
		t.Fatalf("runAStockAfternoonOpenRefreshForDate error: %v", err)
	}
	if len(gatewayCalls) != 1 || gatewayCalls[0] != "2026-06-24/afternoon" {
		t.Fatalf("expected one afternoon refresh, got %v", gatewayCalls)
	}
}

func TestRunAStockAfternoonOpenRefreshForDateSkipsWhenNoExistingRecommendation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "scheduler-astock-afternoon-open-skip.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":                 "2026-06-24",
			"is_trading_day":       true,
			"previous_trading_day": "2026-06-23",
			"source":               "test",
			"reason":               "trading_day",
			"message":              "open",
		})
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendation-selections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSelectionListResult{
					Found:        false,
					StrategyDate: r.URL.Query().Get("date"),
					Period:       r.URL.Query().Get("period"),
				},
			})
		case "/api/v1/a-stock/recommendations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSnapshot{
					Found:        false,
					StrategyDate: r.URL.Query().Get("date"),
					Period:       r.URL.Query().Get("period"),
				},
			})
		default:
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
	}))
	defer content.Close()

	var gatewayCalls int
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		DatabasePath:          dbPath,
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	defer func() { _ = worker.Close() }()

	job := jobDefinition{
		Name:    "a-stock-afternoon-open-refresh",
		Enabled: true,
		Run: func(ctx context.Context) error {
			return worker.runAStockAfternoonOpenRefreshForDate(ctx, "2026-06-24")
		},
	}
	if err := worker.runJob(ctx, job); err != nil {
		t.Fatalf("expected skipped afternoon open refresh not to return error, got %v", err)
	}
	if gatewayCalls != 0 {
		t.Fatalf("expected no gateway refresh when recommendation is missing, got %d", gatewayCalls)
	}
	runs, err := store.ListTaskRuns(ctx, 1)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	if len(runs) != 1 || runs[0].Status != "skipped" || !strings.Contains(runs[0].Message, "no existing recommendation") {
		t.Fatalf("expected skipped task run for missing recommendation, got %+v", runs)
	}
}

func TestRunAStockDailyBacktestRefreshForDateRefreshesCurrentAndPreviousTradingDays(t *testing.T) {
	tradingDays := map[string]aStockTradingDayStatus{
		"2026-06-22": {Date: "2026-06-22", IsTradingDay: true, PreviousTradingDay: "2026-06-19", Message: "open"},
		"2026-06-19": {Date: "2026-06-19", IsTradingDay: true, PreviousTradingDay: "2026-06-18", Message: "open"},
		"2026-06-18": {Date: "2026-06-18", IsTradingDay: true, PreviousTradingDay: "2026-06-17", Message: "open"},
		"2026-06-17": {Date: "2026-06-17", IsTradingDay: true, PreviousTradingDay: "2026-06-16", Message: "open"},
		"2026-06-16": {Date: "2026-06-16", IsTradingDay: true, PreviousTradingDay: "2026-06-15", Message: "open"},
	}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, ok := tradingDays[r.URL.Query().Get("date")]
		if !ok {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendation-selections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSelectionListResult{
					Found:        true,
					StrategyDate: r.URL.Query().Get("date"),
					Period:       r.URL.Query().Get("period"),
					Items: []model.AStockRecommendationSelection{
						{Rank: 1, Code: "603936", Name: "博敏电子"},
					},
				},
			})
		case "/api/v1/a-stock/recommendations":
			t.Fatalf("snapshot probe should not run when selection exists: %s", r.URL.String())
		default:
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
	}))
	defer content.Close()

	gatewayCalls := make([]string, 0)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("refresh_mode"); got != "preserve_locked" {
			t.Fatalf("expected preserve_locked refresh mode for backtest refresh, got %q in %s", got, r.URL.String())
		}
		gatewayCalls = append(gatewayCalls, r.URL.Query().Get("date")+"/"+r.URL.Query().Get("period"))
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	if err := worker.runAStockDailyBacktestRefreshForDate(context.Background(), "2026-06-22", 5); err != nil {
		t.Fatalf("runAStockDailyBacktestRefreshForDate error: %v", err)
	}
	expected := []string{
		"2026-06-22/morning", "2026-06-22/afternoon", "2026-06-22/evening",
		"2026-06-19/morning", "2026-06-19/afternoon", "2026-06-19/evening",
		"2026-06-18/morning", "2026-06-18/afternoon", "2026-06-18/evening",
		"2026-06-17/morning", "2026-06-17/afternoon", "2026-06-17/evening",
		"2026-06-16/morning", "2026-06-16/afternoon", "2026-06-16/evening",
		"2026-06-15/morning", "2026-06-15/afternoon", "2026-06-15/evening",
	}
	slices.Sort(gatewayCalls)
	slices.Sort(expected)
	if !slices.Equal(gatewayCalls, expected) {
		t.Fatalf("expected refreshed target set %v, got %v", expected, gatewayCalls)
	}
}

func TestRunAStockDailyBacktestRefreshForDateSkipsMissingTargetsButContinues(t *testing.T) {
	tradingDays := map[string]aStockTradingDayStatus{
		"2026-06-22": {Date: "2026-06-22", IsTradingDay: true, PreviousTradingDay: "2026-06-19", Message: "open"},
		"2026-06-19": {Date: "2026-06-19", IsTradingDay: true, PreviousTradingDay: "2026-06-18", Message: "open"},
	}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, ok := tradingDays[r.URL.Query().Get("date")]
		if !ok {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	defer akshare.Close()

	existing := map[string]bool{
		"2026-06-22/morning":   true,
		"2026-06-19/afternoon": true,
	}
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("date") + "/" + r.URL.Query().Get("period")
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendation-selections":
			found := existing[target]
			items := []model.AStockRecommendationSelection{}
			if found {
				items = append(items, model.AStockRecommendationSelection{Rank: 1, Code: "603936", Name: "博敏电子"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSelectionListResult{
					Found:        found,
					StrategyDate: r.URL.Query().Get("date"),
					Period:       r.URL.Query().Get("period"),
					Items:        items,
				},
			})
		case "/api/v1/a-stock/recommendations":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSnapshot{
					Found:        false,
					StrategyDate: r.URL.Query().Get("date"),
					Period:       r.URL.Query().Get("period"),
				},
			})
		default:
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
	}))
	defer content.Close()

	gatewayCalls := make([]string, 0)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayCalls = append(gatewayCalls, r.URL.Query().Get("date")+"/"+r.URL.Query().Get("period"))
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	if err := worker.runAStockDailyBacktestRefreshForDate(context.Background(), "2026-06-22", 1); err != nil {
		t.Fatalf("runAStockDailyBacktestRefreshForDate error: %v", err)
	}
	expected := []string{"2026-06-19/afternoon", "2026-06-22/morning"}
	slices.Sort(gatewayCalls)
	slices.Sort(expected)
	if !slices.Equal(gatewayCalls, expected) {
		t.Fatalf("expected only existing targets to refresh, got %v", gatewayCalls)
	}
}

func TestRunAStockDailyBacktestRefreshForDateContinuesAfterGatewayFailure(t *testing.T) {
	tradingDays := map[string]aStockTradingDayStatus{
		"2026-06-22": {Date: "2026-06-22", IsTradingDay: true, PreviousTradingDay: "2026-06-19", Message: "open"},
		"2026-06-19": {Date: "2026-06-19", IsTradingDay: true, PreviousTradingDay: "2026-06-18", Message: "open"},
	}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, ok := tradingDays[r.URL.Query().Get("date")]
		if !ok {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendation-selections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":    http.StatusOK,
				"message": "ok",
				"data": model.AStockRecommendationSelectionListResult{
					Found:        true,
					StrategyDate: r.URL.Query().Get("date"),
					Period:       r.URL.Query().Get("period"),
					Items: []model.AStockRecommendationSelection{
						{Rank: 1, Code: "603936", Name: "博敏电子"},
					},
				},
			})
		case "/api/v1/a-stock/recommendations":
			t.Fatalf("snapshot probe should not run when selection exists: %s", r.URL.String())
		default:
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
	}))
	defer content.Close()

	gatewayCalls := make([]string, 0)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("date") + "/" + r.URL.Query().Get("period")
		gatewayCalls = append(gatewayCalls, target)
		if target == "2026-06-19/afternoon" {
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	err := worker.runAStockDailyBacktestRefreshForDate(context.Background(), "2026-06-22", 1)
	if err == nil || !strings.Contains(err.Error(), "2026-06-19/afternoon") {
		t.Fatalf("expected aggregated failure mentioning 2026-06-19/afternoon, got %v", err)
	}
	expected := []string{"2026-06-22/morning", "2026-06-22/afternoon", "2026-06-22/evening", "2026-06-19/morning", "2026-06-19/afternoon", "2026-06-19/evening"}
	slices.Sort(gatewayCalls)
	slices.Sort(expected)
	if !slices.Equal(gatewayCalls, expected) {
		t.Fatalf("expected refresh to continue after one target failure, got %v", gatewayCalls)
	}
}

func TestRunAStockBacktestRefreshJobsSkipNonTradingDay(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":               "2026-06-19",
			"is_trading_day":     false,
			"latest_trading_day": "2026-06-18",
			"next_trading_day":   "2026-06-22",
			"source":             "test",
			"reason":             "market_closed",
			"message":            "closed",
		})
	}))
	defer akshare.Close()

	contentCalls := 0
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentCalls++
		t.Fatalf("content should not be called on non-trading day: %s", r.URL.String())
	}))
	defer content.Close()

	gatewayCalls := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayCalls++
		t.Fatalf("gateway should not be called on non-trading day: %s", r.URL.String())
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	cases := []struct {
		name string
		run  func() error
	}{
		{
			name: "afternoon open refresh",
			run: func() error {
				return worker.runAStockAfternoonOpenRefreshForDate(context.Background(), "2026-06-19")
			},
		},
		{
			name: "daily backtest refresh",
			run: func() error {
				return worker.runAStockDailyBacktestRefreshForDate(context.Background(), "2026-06-19", 5)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			var skipped jobSkippedError
			if !errors.As(err, &skipped) {
				t.Fatalf("expected skipped error, got %v", err)
			}
			if !strings.Contains(skipped.Error(), "2026-06-19") {
				t.Fatalf("expected skipped message to mention date, got %q", skipped.Error())
			}
		})
	}
	if contentCalls != 0 || gatewayCalls != 0 {
		t.Fatalf("expected no content/gateway calls on non-trading day, got content=%d gateway=%d", contentCalls, gatewayCalls)
	}
}

func TestRunAStockRecommendationSkipsNonTradingDay(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scheduler-skip.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" || r.URL.Query().Get("date") != "2026-06-19" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":               "2026-06-19",
			"is_trading_day":     false,
			"latest_trading_day": "2026-06-18",
			"next_trading_day":   "2026-06-22",
			"source":             "test",
			"reason":             "market_closed",
			"message":            "A-share market is closed; stock recommendations are disabled.",
		})
	}))
	defer akshare.Close()

	var crawlerCalls int
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crawlerCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("content should not be called on non-trading day: %s", r.URL.String())
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		DatabasePath:          dbPath,
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	defer func() { _ = worker.Close() }()

	job := jobDefinition{
		Name:    "a-stock-morning-recommendation",
		Enabled: true,
		Run: func(ctx context.Context) error {
			return worker.runAStockRecommendationForDate(ctx, "2026-06-19", "morning", "final")
		},
	}
	if err := worker.runJob(context.Background(), job); err != nil {
		t.Fatalf("expected skipped job not to return error, got %v", err)
	}
	if crawlerCalls != 0 {
		t.Fatalf("expected no crawler calls on non-trading day, got %d", crawlerCalls)
	}
	runs, err := store.ListTaskRuns(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	if len(runs) != 1 || runs[0].Status != "skipped" || !strings.Contains(runs[0].Message, "2026-06-19") {
		t.Fatalf("expected skipped task run, got %+v", runs)
	}
}

func TestRunAStockRecommendationFailsClosedWhenTradingCalendarUnavailable(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"message": "calendar unavailable"})
	}))
	defer akshare.Close()

	var crawlerCalls int
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crawlerCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		CrawlerURL:            crawler.URL,
		ContentURL:            "http://127.0.0.1:1",
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-19", "morning", "final")
	if err == nil || !strings.Contains(err.Error(), "trading calendar unavailable") {
		t.Fatalf("expected fail-closed calendar error, got %v", err)
	}
	if crawlerCalls != 0 {
		t.Fatalf("expected no crawler calls when calendar is unavailable, got %d", crawlerCalls)
	}
}

func TestRunAStockRecommendationFallsBackToLocalCalendarWhenAuctionURLMissing(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	var crawlerCalls int
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("start") != "2026-06-16 09:30:00" ||
			r.URL.Query().Get("end") != "2026-06-16 13:00:59" ||
			r.URL.Query().Get("time_field") != "publish_time" {
			t.Fatalf("unexpected A股 fallback crawl window query: %s", r.URL.RawQuery)
		}
		crawlerCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/articles" {
			t.Fatalf("unexpected content request: %s", r.URL.String())
		}
		if r.URL.Query().Get("start") != "2026-06-16T01:30:00Z" || r.URL.Query().Get("end") != "2026-06-16T05:00:59Z" {
			t.Fatalf("unexpected content query: %s", r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	var gatewayCalls int
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("date") != "2026-06-16" || r.URL.Query().Get("period") != "afternoon" || r.URL.Query().Get("phase") != "final" {
			t.Fatalf("unexpected gateway query: %s", r.URL.RawQuery)
		}
		gatewayCalls++
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	status, err := worker.loadAStockTradingDayStatus(context.Background(), "2026-06-16")
	if err != nil {
		t.Fatalf("expected local calendar fallback without error, got %v", err)
	}
	if !status.IsTradingDay || status.Source != "scheduler_local_calendar_fallback" {
		t.Fatalf("unexpected local calendar fallback status: %+v", status)
	}
	if err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-16", "afternoon", "final"); err != nil {
		t.Fatalf("expected recommendation to continue with local calendar fallback, got %v", err)
	}
	if crawlerCalls == 0 || gatewayCalls != 1 {
		t.Fatalf("expected crawler and gateway calls with local fallback, crawler=%d gateway=%d", crawlerCalls, gatewayCalls)
	}
}

func TestRunAStockWindowNewsCrawlRecordsSourceSummary(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	previousSources := aStockRecommendationSources
	aStockRecommendationSources = []string{provider.SourceTypeFlash, provider.SourceTypeHeadline}
	t.Cleanup(func() { aStockRecommendationSources = previousSources })
	dbPath := filepath.Join(t.TempDir(), "scheduler-window-news.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("source_type") {
		case provider.SourceTypeFlash:
			w.WriteHeader(http.StatusOK)
		case provider.SourceTypeHeadline:
			http.Error(w, "temporary failed", http.StatusBadGateway)
		default:
			t.Fatalf("unexpected source: %s", r.URL.RawQuery)
		}
	}))
	defer crawler.Close()

	worker := NewWorker(config.Config{
		DatabasePath:          dbPath,
		CrawlerURL:            crawler.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	defer func() { _ = worker.Close() }()

	if err := worker.runAStockWindowNewsCrawlForDate(context.Background(), "2026-06-16", "morning", "preopen"); err != nil {
		t.Fatalf("expected partial source failure to keep window news crawl successful, got %v", err)
	}
	runs, err := store.ListTaskRuns(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	if len(runs) != 1 || runs[0].TaskName != "a-stock-window-news:morning:preopen" || runs[0].Status != "success" || !strings.Contains(runs[0].Message, "success=1 failed=1") {
		t.Fatalf("expected window news summary task run, got %+v", runs)
	}
}

func TestRunAStockRecommendationRecordsGenerateAndPopupReady(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	previousSources := aStockRecommendationSources
	aStockRecommendationSources = []string{provider.SourceTypeFlash}
	t.Cleanup(func() { aStockRecommendationSources = previousSources })
	dbPath := filepath.Join(t.TempDir(), "scheduler-generate.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("morning preview should not repeat full window crawl: %s", r.URL.String())
	}))
	defer crawler.Close()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("confirmation should not block on a redundant warmup: %s", r.URL.String())
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer content.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/a-stock/recommendations/generate" {
			t.Fatalf("unexpected gateway request: %s %s", r.Method, r.URL.String())
		}
		if r.URL.Query().Get("skip_shadow") != "1" {
			t.Fatalf("expected morning preview to skip shadow snapshot, got query %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{
			"strategy_date":           "2026-06-16",
			"period":                  "morning",
			"phase":                   "preopen",
			"recommendation_count":    2,
			"generated_count":         9,
			"recent_filtered":         1,
			"limit_up_filtered":       0,
			"fund_flow_filtered":      3,
			"fund_flow_missing_count": 4,
			"backtest_status":         "pending",
		}})
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		DatabasePath:          dbPath,
		CrawlerURL:            crawler.URL,
		ContentURL:            content.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	defer func() { _ = worker.Close() }()

	if err := worker.runAStockMorningRecommendationPreviewForDate(context.Background(), "2026-06-16"); err != nil {
		t.Fatalf("expected preopen recommendation to succeed, got %v", err)
	}
	runs, err := store.ListTaskRuns(context.Background(), 5)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	byName := map[string]model.TaskRun{}
	for _, run := range runs {
		byName[run.TaskName] = run
	}
	generateRun, ok := byName["a-stock-recommendation-generate:morning:preopen"]
	if !ok || generateRun.Status != "success" || !strings.Contains(generateRun.Message, "recommendations=2 generated=9") || !strings.Contains(generateRun.Message, "news_sources=skipped") {
		t.Fatalf("expected recommendation generate task run, got %+v", byName)
	}
	popupRun, ok := byName["a-stock-popup-ready:morning"]
	if !ok || popupRun.Status != "success" || !strings.Contains(popupRun.Message, "popup_ready=true recommendations=2") {
		t.Fatalf("expected popup ready task run, got %+v", byName)
	}
}

func TestRunAStockRecommendationLocalCalendarFallbackSkipsHoliday(t *testing.T) {
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("crawler should not be called on local fallback holiday: %s", r.URL.String())
	}))
	defer crawler.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("gateway should not be called on local fallback holiday: %s", r.URL.String())
	}))
	defer gateway.Close()

	worker := NewWorker(config.Config{
		CrawlerURL:            crawler.URL,
		GatewayWebURL:         gateway.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})
	err := worker.runAStockRecommendationForDate(context.Background(), "2026-06-19", "morning", "final")
	var skipped jobSkippedError
	if !errors.As(err, &skipped) || !strings.Contains(skipped.Error(), "2026-06-19") {
		t.Fatalf("expected local fallback holiday skip, got %v", err)
	}
}

func TestSchedulerAStockTradingDayProxy(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" || r.URL.Query().Get("date") != "2026-06-19" {
			t.Fatalf("unexpected trading-day request: %s", r.URL.String())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date":               "2026-06-19",
			"is_trading_day":     false,
			"latest_trading_day": "2026-06-18",
			"next_trading_day":   "2026-06-22",
			"source":             "test",
			"reason":             "market_closed",
			"message":            "closed",
		})
	}))
	defer akshare.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scheduler/a-stock/trading-day?date=2026-06-19", nil)
	rr := httptest.NewRecorder()
	worker.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected trading-day proxy 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	var envelope struct {
		Data aStockTradingDayStatus `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal trading-day proxy: %v", err)
	}
	if envelope.Data.Date != "2026-06-19" || envelope.Data.IsTradingDay {
		t.Fatalf("unexpected trading-day proxy payload: %+v", envelope.Data)
	}
}

func TestRunAStockAuctionCrawlFetchesAkshareAndWritesContent(t *testing.T) {
	var contentPayload struct {
		Date  string                      `json:"date"`
		Items []model.AStockAuctionAmount `json:"items"`
	}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/auction" || r.URL.Query().Get("date") != "2026-06-16" || r.URL.Query().Get("limit") != "0" {
			t.Fatalf("unexpected akshare request: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"date":"2026-06-16","items":[{"code":"002230","name":"科大讯飞","auction_price":41.2,"auction_volume":123400,"auction_amount":5084080,"source":"akshare_pre_min","status":"ok"},{"code":"012322","name":"012322","auction_price":1.1,"auction_volume":120000,"auction_amount":132000,"source":"akshare_pre_min","status":"ok"},{"code":"011631","name":"基金测试","auction_price":1.2,"auction_volume":110000,"auction_amount":132000,"source":"akshare_pre_min","status":"ok"},{"code":"301696","name":"301696","auction_price":118.22,"auction_volume":100000,"auction_amount":11822000,"source":"akshare_pre_min","status":"ok"},{"code":"000001","name":"平安银行","auction_price":12,"auction_volume":0,"auction_amount":0,"source":"akshare_pre_min","status":"no_auction_data"}]}}`))
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/a-stock/auction" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("X-Service-Token") != "secret-token" {
			t.Fatalf("expected service token header, got %q", r.Header.Get("X-Service-Token"))
		}
		if err := json.NewDecoder(r.Body).Decode(&contentPayload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	if err := worker.runAStockAuctionCrawlForDate(context.Background(), "2026-06-16"); err != nil {
		t.Fatalf("runAStockAuctionCrawlForDate error: %v", err)
	}
	if contentPayload.Date != "2026-06-16" || len(contentPayload.Items) != 2 || contentPayload.Items[0].Code != "002230" || contentPayload.Items[1].Status != "no_auction_data" {
		t.Fatalf("unexpected content payload: %+v", contentPayload)
	}
}

func TestAStockAuctionPayloadNamesUseCodeNamesBeforeFiltering(t *testing.T) {
	items := []model.AStockAuctionAmount{
		{Code: "000034", Name: "金十数据整理", AuctionVolume: 10000, AuctionAmount: 282500, Status: "ok"},
		{Code: "601995", Name: "中金", AuctionVolume: 10000, AuctionAmount: 363800, Status: "ok"},
		{Code: "002179", Name: "金十数据整理", AuctionVolume: 10000, AuctionAmount: 600000, Status: "ok"},
	}
	codeNames := []model.AStockCodeName{
		{Code: "000034", Name: "神州数码"},
		{Code: "601995", Name: "中金公司"},
	}

	repairAStockAuctionPayloadItemNames(items, codeNames)
	filtered := filterAStockAuctionPayloadItems(items)

	if len(filtered) != 2 {
		t.Fatalf("expected unresolved placeholder row to be skipped after dictionary repair, got %+v", filtered)
	}
	got := map[string]string{}
	for _, item := range filtered {
		got[item.Code] = item.Name
	}
	if got["000034"] != "神州数码" || got["601995"] != "中金公司" {
		t.Fatalf("expected dictionary names before filtering, got %+v", filtered)
	}
}

func TestRunAStockAuctionLatestUsesAdapterDate(t *testing.T) {
	var contentPayload struct {
		Date  string                      `json:"date"`
		Items []model.AStockAuctionAmount `json:"items"`
	}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/auction" || r.URL.Query().Get("date") != "" || r.URL.Query().Get("limit") != "0" || r.URL.Query().Get("force") != "1" {
			t.Fatalf("unexpected akshare latest request: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date": "2026-06-15",
			"items": []model.AStockAuctionAmount{{
				TradeDate:     "2026-06-15",
				Code:          "002230",
				Name:          "科大讯飞",
				AuctionVolume: 123400,
				AuctionAmount: 5084080,
				Source:        "akshare_spot_em",
				Status:        "ok",
			}},
		})
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/a-stock/auction" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		if err := json.NewDecoder(r.Body).Decode(&contentPayload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	result, err := worker.runAStockAuctionLatest(context.Background())
	if err != nil {
		t.Fatalf("runAStockAuctionLatest error: %v", err)
	}
	if result.Date != "2026-06-15" || contentPayload.Date != "2026-06-15" || len(contentPayload.Items) != 1 {
		t.Fatalf("expected latest adapter date to be written, result=%+v payload=%+v", result, contentPayload)
	}
}

func TestRunAStockSectorFundFlowLatestFetchesAllGroupsAndWritesContent(t *testing.T) {
	requested := map[string]bool{}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: "2026-07-01", IsTradingDay: true, Message: "open"})
		case "/api/a-stock/sector-fund-flow":
			sectorType := r.URL.Query().Get("sector_type")
			indicator := r.URL.Query().Get("indicator")
			source := r.URL.Query().Get("source")
			requested["sector/"+sectorType+"/"+indicator+"/"+source] = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"date":        "2026-07-01",
				"sector_type": sectorType,
				"indicator":   indicator,
				"source":      source,
				"items": []model.AStockSectorFundFlow{{
					TradeDate:     "2026-07-01",
					SectorType:    sectorType,
					Indicator:     indicator,
					Rank:          1,
					Name:          sectorType + indicator + source,
					MainNetInflow: 100000000,
					SourceType:    source,
				}},
			})
		case "/api/a-stock/stock-fund-flow":
			indicator := r.URL.Query().Get("indicator")
			source := r.URL.Query().Get("source")
			requested["stock/"+indicator+"/"+source] = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"date":      "2026-07-01",
				"indicator": indicator,
				"source":    source,
				"items": []model.AStockStockFundFlow{{
					TradeDate:     "2026-07-01",
					Indicator:     indicator,
					Rank:          1,
					Code:          "300502",
					Name:          "新易盛" + source,
					MainNetInflow: 200000000,
					SourceType:    source,
				}},
			})
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.Path)
		}
	}))
	defer akshare.Close()

	var sectorWrites int
	var stockWrites int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Path {
		case "/api/v1/internal/a-stock/sector-fund-flow-sources":
			var payload struct {
				Date       string                       `json:"date"`
				SectorType string                       `json:"sector_type"`
				Indicator  string                       `json:"indicator"`
				SourceType string                       `json:"source_type"`
				Items      []model.AStockSectorFundFlow `json:"items"`
				Replace    bool                         `json:"replace"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode content sector payload: %v", err)
			}
			if payload.Date != "2026-07-01" || !payload.Replace || payload.SourceType == "" || len(payload.Items) != 1 || payload.Items[0].Name == "" {
				t.Fatalf("unexpected content sector payload: %+v", payload)
			}
			sectorWrites++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"inserted": len(payload.Items), "total": len(payload.Items)}})
		case "/api/v1/internal/a-stock/stock-fund-flow-sources":
			var payload struct {
				Date       string                      `json:"date"`
				Indicator  string                      `json:"indicator"`
				SourceType string                      `json:"source_type"`
				Items      []model.AStockStockFundFlow `json:"items"`
				Replace    bool                        `json:"replace"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode content stock payload: %v", err)
			}
			if payload.Date != "2026-07-01" || !payload.Replace || payload.SourceType == "" || len(payload.Items) != 1 || payload.Items[0].Code == "" {
				t.Fatalf("unexpected content stock payload: %+v", payload)
			}
			stockWrites++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"inserted": len(payload.Items), "total": len(payload.Items)}})
		default:
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer content.Close()

	worker := NewWorker(config.Config{AStockAuctionURL: akshare.URL, ContentURL: content.URL, HTTPTimeout: 2 * time.Second})
	result, err := worker.runAStockSectorFundFlowLatest(context.Background(), false)
	if err != nil {
		t.Fatalf("runAStockSectorFundFlowLatest error: %v", err)
	}
	if result.Date != "2026-07-01" || result.Groups != 25 || result.Items != 25 || result.SectorGroups != 18 || result.StockGroups != 7 || sectorWrites != 18 || stockWrites != 7 {
		t.Fatalf("unexpected sector fund flow result=%+v sectorWrites=%d stockWrites=%d", result, sectorWrites, stockWrites)
	}
	for _, sectorType := range []string{"行业资金流", "概念资金流"} {
		for _, indicator := range []string{"今日", "5日", "10日"} {
			for _, source := range []string{"eastmoney", "ths", "sina"} {
				key := "sector/" + sectorType + "/" + indicator + "/" + source
				if !requested[key] {
					t.Fatalf("expected akshare request for %s, got %+v", key, requested)
				}
			}
		}
	}
	for _, key := range []string{"stock/今日/eastmoney", "stock/今日/ths", "stock/今日/sina", "stock/5日/eastmoney", "stock/5日/ths", "stock/10日/eastmoney", "stock/10日/ths"} {
		if !requested[key] {
			t.Fatalf("expected akshare request for %s, got %+v", key, requested)
		}
	}
}

func TestRunAStockMarginTradingForDateAllowsSingleMarketFailure(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: "2026-07-01", IsTradingDay: true, Message: "open"})
		case "/api/a-stock/margin-trading":
			if r.URL.Query().Get("date") != "2026-07-01" || r.URL.Query().Get("market") != "all" {
				t.Fatalf("unexpected margin trading query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"date": "2026-07-01",
				"summaries": []map[string]any{{
					"trade_date":     "2026-07-01",
					"market":         "sse",
					"margin_balance": 1000,
				}},
				"details": []map[string]any{{
					"trade_date":     "2026-07-01",
					"market":         "sse",
					"rank":           1,
					"code":           "510050",
					"name":           "50ETF",
					"margin_balance": 500,
				}},
				"source_errors": []string{"szse: connection reset"},
			})
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.Path)
		}
	}))
	defer akshare.Close()

	var writes int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/a-stock/margin-trading" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.Path)
		}
		var payload struct {
			Date      string                      `json:"date"`
			Market    string                      `json:"market"`
			Summaries []model.AStockMarginSummary `json:"summaries"`
			Details   []model.AStockMarginDetail  `json:"details"`
			Replace   bool                        `json:"replace"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode margin content payload: %v", err)
		}
		if payload.Date != "2026-07-01" || payload.Market != "all" || !payload.Replace || len(payload.Summaries) != 1 || len(payload.Details) != 1 || payload.Details[0].Code != "510050" {
			t.Fatalf("unexpected margin content payload: %+v", payload)
		}
		writes++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"summaries": 1, "details": 1}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{AStockAuctionURL: akshare.URL, ContentURL: content.URL, HTTPTimeout: 2 * time.Second})
	result, err := worker.runAStockMarginTradingForDate(context.Background(), "20260701")
	if err != nil {
		t.Fatalf("runAStockMarginTradingLatest error: %v", err)
	}
	if result.Date != "2026-07-01" || result.Summaries != 1 || result.Details != 1 || len(result.SourceErrors) != 1 || writes != 1 {
		t.Fatalf("unexpected margin trading result=%+v writes=%d", result, writes)
	}
}

func TestRunAStockMarginTradingLatestFailsWhenAllMarketsEmpty(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: "2026-07-01", IsTradingDay: true, Message: "open"})
		case "/api/a-stock/margin-trading":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"date":          "2026-07-01",
				"summaries":     []map[string]any{},
				"details":       []map[string]any{},
				"source_errors": []string{"sse: failed", "szse: failed"},
			})
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.Path)
		}
	}))
	defer akshare.Close()
	worker := NewWorker(config.Config{AStockAuctionURL: akshare.URL, ContentURL: "http://127.0.0.1:1", HTTPTimeout: 2 * time.Second})
	result, err := worker.runAStockMarginTradingLatest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "sse: failed") || result.Date != "2026-07-01" {
		t.Fatalf("expected all-market margin failure, result=%+v err=%v", result, err)
	}
}

func TestRunAStockMarginTradingBackfillCountsSuccessSkipAndFailure(t *testing.T) {
	tradingStatus := map[string]aStockTradingDayStatus{
		"2026-07-01": {Date: "2026-07-01", IsTradingDay: true, Message: "open"},
		"2026-07-02": {Date: "2026-07-02", IsTradingDay: false, Message: "closed by exchange"},
		"2026-07-03": {Date: "2026-07-03", IsTradingDay: true, Message: "open"},
	}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			date := r.URL.Query().Get("date")
			status, ok := tradingStatus[date]
			if !ok {
				t.Fatalf("unexpected trading-day date: %s", date)
			}
			_ = json.NewEncoder(w).Encode(status)
		case "/api/a-stock/margin-trading":
			date := r.URL.Query().Get("date")
			if r.URL.Query().Get("market") != "all" {
				t.Fatalf("unexpected margin market query: %s", r.URL.RawQuery)
			}
			switch date {
			case "2026-07-01":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"date": "2026-07-01",
					"summaries": []map[string]any{{
						"trade_date":     "2026-07-01",
						"market":         "sse",
						"margin_balance": 1000,
					}},
					"details": []map[string]any{{
						"trade_date":     "2026-07-01",
						"market":         "sse",
						"rank":           1,
						"code":           "510050",
						"name":           "50ETF",
						"margin_balance": 500,
					}},
					"source_errors": []string{"szse: timeout"},
				})
			case "2026-07-03":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"date":          "2026-07-03",
					"summaries":     []map[string]any{},
					"details":       []map[string]any{},
					"source_errors": []string{"sse: failed", "szse: failed"},
				})
			default:
				t.Fatalf("unexpected margin date: %s", date)
			}
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.Path)
		}
	}))
	defer akshare.Close()

	var writeCount int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/a-stock/margin-trading" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.Path)
		}
		var payload struct {
			Date      string `json:"date"`
			Market    string `json:"market"`
			Replace   bool   `json:"replace"`
			Summaries []model.AStockMarginSummary
			Details   []model.AStockMarginDetail
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		if payload.Date != "2026-07-01" || payload.Market != "all" || !payload.Replace || len(payload.Summaries) != 1 || len(payload.Details) != 1 {
			t.Fatalf("unexpected content payload: %+v", payload)
		}
		writeCount++
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"summaries": 1, "details": 1}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{AStockAuctionURL: akshare.URL, ContentURL: content.URL, HTTPTimeout: 2 * time.Second})
	result, err := worker.runAStockMarginTradingBackfill(context.Background(), 0, "2026-07-01", "2026-07-03")
	if err != nil {
		t.Fatalf("runAStockMarginTradingBackfill error: %v result=%+v", err, result)
	}
	if result.Requested != 3 || result.Succeeded != 1 || result.Skipped != 1 || result.Failed != 1 || result.Summaries != 1 || result.Details != 1 || writeCount != 1 {
		t.Fatalf("unexpected margin backfill result=%+v writes=%d", result, writeCount)
	}
	joinedErrors := strings.Join(result.Errors, "; ")
	for _, want := range []string{"2026-07-01: szse: timeout", "2026-07-02: a-stock margin trading skipped", "2026-07-03: sse: failed"} {
		if !strings.Contains(joinedErrors, want) {
			t.Fatalf("expected backfill error %q, got %q", want, joinedErrors)
		}
	}
}

func TestAStockMarginTradingBackfillDatesUsesRecentTradingDays(t *testing.T) {
	now := time.Date(2026, 7, 6, 18, 0, 0, 0, aStockLocation())
	dates := aStockMarginTradingBackfillDates(5, "", "2026-07-06", now)
	if got, want := strings.Join(dates, ","), "2026-06-30,2026-07-01,2026-07-02,2026-07-03,2026-07-06"; got != want {
		t.Fatalf("unexpected recent trading dates: got %s want %s", got, want)
	}
}

func TestAStockMarginTradingBackfillEndpointRecordsTaskRun(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: r.URL.Query().Get("date"), IsTradingDay: true, Message: "open"})
		case "/api/a-stock/margin-trading":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"date": "2026-07-01",
				"summaries": []map[string]any{{
					"trade_date":     "2026-07-01",
					"market":         "sse",
					"margin_balance": 1000,
				}},
				"details": []map[string]any{{
					"trade_date":     "2026-07-01",
					"market":         "sse",
					"rank":           1,
					"code":           "510050",
					"name":           "50ETF",
					"margin_balance": 500,
				}},
			})
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.Path)
		}
	}))
	defer akshare.Close()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Replace bool `json:"replace"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		if !payload.Replace {
			t.Fatalf("expected margin backfill write with replace=true")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"summaries": 1, "details": 1}})
	}))
	defer content.Close()

	dbPath := filepath.Join(t.TempDir(), "margin-backfill.db")
	worker := NewWorker(config.Config{DatabasePath: dbPath, AStockAuctionURL: akshare.URL, ContentURL: content.URL, ServiceToken: "secret-token", HTTPTimeout: 2 * time.Second})
	defer func() { _ = worker.Close() }()
	router := worker.Router()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/a-stock/margin-trading/backfill?start=2026-07-01&end=2026-07-01", nil)
	req.Header.Set("X-Service-Token", "secret-token")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"requested":1`) || !strings.Contains(rr.Body.String(), `"succeeded":1`) {
		t.Fatalf("expected margin backfill endpoint 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("open task run store: %v", err)
	}
	defer func() { _ = store.Close() }()
	runs, err := store.ListTaskRuns(context.Background(), 5)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	if len(runs) == 0 || runs[0].TaskName != "a-stock-margin-trading-backfill" || runs[0].Status != "success" {
		t.Fatalf("expected margin backfill task run, got %+v", runs)
	}
}

func TestRunAStockSectorFundFlowIntradayLatestFetchesTodaySectorOnlyAndSnapshots(t *testing.T) {
	requested := map[string]bool{}
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: "2026-07-01", IsTradingDay: true, Message: "open"})
		case "/api/a-stock/sector-fund-flow":
			sectorType := r.URL.Query().Get("sector_type")
			indicator := r.URL.Query().Get("indicator")
			source := r.URL.Query().Get("source")
			requested["sector/"+sectorType+"/"+indicator+"/"+source] = true
			if indicator != "今日" {
				t.Fatalf("intraday should only request 今日, got %s", indicator)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []model.AStockSectorFundFlow{{
					TradeDate:     "2026-07-01",
					SectorType:    sectorType,
					Indicator:     indicator,
					Rank:          1,
					Name:          sectorType + source,
					MainNetInflow: 100000000,
					SourceType:    source,
				}},
			})
		case "/api/a-stock/stock-fund-flow":
			t.Fatalf("intraday should not request stock fund flow")
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.Path)
		}
	}))
	defer akshare.Close()

	var sectorWrites int
	var snapshotWrites int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Path {
		case "/api/v1/internal/a-stock/sector-fund-flow-sources":
			var payload struct {
				Date       string                       `json:"date"`
				SectorType string                       `json:"sector_type"`
				Indicator  string                       `json:"indicator"`
				SourceType string                       `json:"source_type"`
				Items      []model.AStockSectorFundFlow `json:"items"`
				Replace    bool                         `json:"replace"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode content sector payload: %v", err)
			}
			if payload.Indicator != "今日" || len(payload.Items) != 1 || !payload.Replace {
				t.Fatalf("unexpected intraday sector payload: %+v", payload)
			}
			sectorWrites++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"inserted": 1, "total": 1}})
		case "/api/v1/internal/a-stock/sector-fund-flow-intraday/snapshot":
			var payload struct {
				Date        string `json:"date"`
				CaptureTime string `json:"capture_time"`
				SectorType  string `json:"sector_type"`
				Indicator   string `json:"indicator"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode content snapshot payload: %v", err)
			}
			if payload.Date != "2026-07-01" || payload.CaptureTime == "" || payload.Indicator != "今日" || payload.SectorType == "" {
				t.Fatalf("unexpected intraday snapshot payload: %+v", payload)
			}
			snapshotWrites++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "message": "ok", "data": map[string]any{"date": payload.Date, "inserted": 1, "total": 1}})
		default:
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer content.Close()

	worker := NewWorker(config.Config{AStockAuctionURL: akshare.URL, ContentURL: content.URL, HTTPTimeout: 2 * time.Second})
	result, err := worker.runAStockSectorFundFlowIntradayLatest(context.Background(), false)
	if err != nil {
		t.Fatalf("runAStockSectorFundFlowIntradayLatest error: %v", err)
	}
	if result.Date != "2026-07-01" || result.Groups != 6 || result.Items != 6 || result.SectorGroups != 6 || result.StockGroups != 0 || result.SnapshotGroups != 2 || result.SnapshotItems != 2 || sectorWrites != 6 || snapshotWrites != 2 {
		t.Fatalf("unexpected intraday result=%+v sectorWrites=%d snapshotWrites=%d", result, sectorWrites, snapshotWrites)
	}
	for _, sectorType := range []string{"行业资金流", "概念资金流"} {
		for _, source := range []string{"eastmoney", "ths", "sina"} {
			key := "sector/" + sectorType + "/今日/" + source
			if !requested[key] {
				t.Fatalf("expected akshare request for %s, got %+v", key, requested)
			}
		}
	}
}

func TestRunAStockSectorFundFlowCrawlSkipsNonTradingDay(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/trading-day" {
			t.Fatalf("unexpected akshare request on non-trading day: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: "2026-06-19", IsTradingDay: false, Message: "holiday"})
	}))
	defer akshare.Close()
	worker := NewWorker(config.Config{AStockAuctionURL: akshare.URL, HTTPTimeout: 2 * time.Second})
	result, err := worker.runAStockSectorFundFlowLatest(context.Background(), false)
	if err != nil {
		t.Fatalf("runAStockSectorFundFlowLatest non-trading error: %v", err)
	}
	if !result.Skipped || !strings.Contains(result.Message, "holiday") {
		t.Fatalf("expected sector fund flow non-trading skip, got %+v", result)
	}
}

func TestRunAStockAuctionCrawlForcesLatestRefresh(t *testing.T) {
	writes := make([]string, 0, 2)
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: r.URL.Query().Get("date"), IsTradingDay: true, Message: "open"})
			return
		case "/api/a-stock/auction":
			if r.URL.Query().Get("date") != "" || r.URL.Query().Get("limit") != "0" || r.URL.Query().Get("force") != "1" {
				t.Fatalf("unexpected scheduled auction request: %s", r.URL.String())
			}
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date": "2026-06-18",
			"items": []model.AStockAuctionAmount{{
				TradeDate:     "2026-06-18",
				Code:          "002230",
				Name:          "科大讯飞",
				AuctionPrice:  41.2,
				FetchedAt:     time.Date(2026, 6, 18, 9, 25, 12, 0, aStockLocation()),
				AuctionVolume: 123400,
				AuctionAmount: 5084080,
				Source:        "eastmoney_clist",
				Status:        "ok",
			}},
		})
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/a-stock/auction" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		var payload struct {
			CaptureSlot string `json:"capture_slot"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		writes = append(writes, payload.CaptureSlot)
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	if err := worker.runAStockAuctionCrawlAt(context.Background(), time.Date(2026, 6, 18, 9, 20, 0, 0, aStockLocation())); err != nil {
		t.Fatalf("runAStockAuctionCrawlAt 0920 error: %v", err)
	}
	if err := worker.runAStockAuctionCrawlAt(context.Background(), time.Date(2026, 6, 18, 9, 25, 0, 0, aStockLocation())); err != nil {
		t.Fatalf("runAStockAuctionCrawlAt 0925 error: %v", err)
	}
	if err := worker.runAStockAuctionCrawlAt(context.Background(), time.Date(2026, 6, 18, 9, 29, 59, 0, aStockLocation())); err != nil {
		t.Fatalf("runAStockAuctionCrawlAt 0929 error: %v", err)
	}
	if len(writes) != 3 || writes[0] != "0920" || writes[1] != "0925" || writes[2] != "0929" {
		t.Fatalf("expected scheduled latest crawl to write 0920, 0925, 0929, got %v", writes)
	}
}

func TestRunAStockAuctionCrawlSkipsNonTradingDay(t *testing.T) {
	var auctionRequests int
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/a-stock/trading-day":
			_ = json.NewEncoder(w).Encode(aStockTradingDayStatus{Date: r.URL.Query().Get("date"), IsTradingDay: false, Message: "weekend"})
		case "/api/a-stock/auction":
			auctionRequests++
			t.Fatalf("scheduled auction crawl should not request latest auction on non-trading day")
		default:
			t.Fatalf("unexpected akshare request: %s", r.URL.String())
		}
	}))
	defer akshare.Close()

	var contentWrites int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentWrites++
		t.Fatalf("scheduled auction crawl should not write content on non-trading day")
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	err := worker.runAStockAuctionCrawl(context.Background())
	var skipped jobSkippedError
	if err == nil || !errors.As(err, &skipped) || !strings.Contains(err.Error(), "weekend") {
		t.Fatalf("expected non-trading day skip error, got %v", err)
	}
	if auctionRequests != 0 || contentWrites != 0 {
		t.Fatalf("expected no auction request or content write, got auction=%d content=%d", auctionRequests, contentWrites)
	}
}

func TestHandleRunAStockAuctionLatestTriggersAsync(t *testing.T) {
	releaseAdapter := make(chan struct{})
	contentWritten := make(chan struct{}, 1)
	adapterReleased := false
	defer func() {
		if !adapterReleased {
			close(releaseAdapter)
		}
	}()

	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/auction" || r.URL.Query().Get("date") != "" || r.URL.Query().Get("limit") != "0" || r.URL.Query().Get("force") != "1" {
			t.Fatalf("unexpected akshare latest request: %s", r.URL.String())
		}
		<-releaseAdapter
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date": "2026-06-15",
			"items": []model.AStockAuctionAmount{{
				TradeDate:     "2026-06-15",
				Code:          "002230",
				Name:          "科大讯飞",
				AuctionVolume: 123400,
				AuctionAmount: 5084080,
				Source:        "akshare_spot_em",
				Status:        "ok",
			}},
		})
	}))
	defer akshare.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/a-stock/auction" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		select {
		case contentWritten <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL:      akshare.URL,
		ContentURL:            content.URL,
		HTTPTimeout:           500 * time.Millisecond,
		SchedulerCrawlTimeout: time.Second,
		ServiceToken:          "secret-token",
	})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/a-stock/auction/latest", nil)
	req.Header.Set("X-Service-Token", "secret-token")
	rr := httptest.NewRecorder()
	started := time.Now()
	worker.Router().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected async latest trigger 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if elapsed := time.Since(started); elapsed > 200*time.Millisecond {
		t.Fatalf("expected latest trigger to return before crawl finishes, took %s", elapsed)
	}
	if !strings.Contains(rr.Body.String(), `"status":"triggered"`) {
		t.Fatalf("expected triggered response, got %s", rr.Body.String())
	}
	select {
	case <-contentWritten:
		t.Fatal("expected content write to wait for background crawl")
	default:
	}

	close(releaseAdapter)
	adapterReleased = true
	select {
	case <-contentWritten:
	case <-time.After(time.Second):
		t.Fatal("expected background latest crawl to write content")
	}
}

func TestRunAStockAuctionBackfillFetchesDateRange(t *testing.T) {
	var requested []string
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		if r.URL.Query().Get("limit") != "0" {
			t.Fatalf("expected full-market auction limit override, got %s", r.URL.String())
		}
		requested = append(requested, date)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]model.AStockAuctionAmount{{
			TradeDate:     date,
			Code:          "002230",
			Name:          "科大讯飞",
			AuctionPrice:  41.2,
			AuctionVolume: 123400,
			AuctionAmount: 5084080,
			Source:        "akshare_pre_min",
			Status:        "ok",
		}})
	}))
	defer akshare.Close()

	var writeCount int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/a-stock/auction" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		writeCount++
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	result, err := worker.runAStockAuctionBackfill(context.Background(), 0, "2026-06-14", "2026-06-16")
	if err != nil {
		t.Fatalf("runAStockAuctionBackfill error: %v", err)
	}
	if strings.Join(requested, ",") != "2026-06-14,2026-06-15,2026-06-16" || writeCount != 3 || result.Succeeded != 3 {
		t.Fatalf("unexpected backfill result requested=%v writes=%d result=%+v", requested, writeCount, result)
	}
}

func TestRunAStockAuctionBackfillSkipsUnsupportedAndZeroAmountDates(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		if r.URL.Query().Get("limit") != "0" {
			t.Fatalf("expected full-market auction limit override, got %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		if date == "2026-06-14" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"date":    date,
				"message": "AKShare auction adapter only serves the current trading day without a usable local cache for the requested date.",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date": date,
			"items": []model.AStockAuctionAmount{{
				TradeDate: date,
				Code:      "002230",
				Name:      "科大讯飞",
				Source:    "akshare_pre_min",
				Status:    "no_auction_amount",
			}},
		})
	}))
	defer akshare.Close()

	var writeCount int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCount++
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	result, err := worker.runAStockAuctionBackfill(context.Background(), 0, "2026-06-14", "2026-06-15")
	if err == nil || !strings.Contains(err.Error(), "skipped all dates without usable data") {
		t.Fatalf("expected all-skipped backfill error, got err=%v result=%+v", err, result)
	}
	if result.Succeeded != 0 || result.Skipped != 2 || result.Failed != 0 || writeCount != 0 {
		t.Fatalf("expected skipped without writes, got writes=%d result=%+v", writeCount, result)
	}
}

func TestRunAStockAuctionCrawlRejectsZeroAmountPayload(t *testing.T) {
	akshare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "0" {
			t.Fatalf("expected full-market auction limit override, got %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"date": "2026-06-16",
			"items": []model.AStockAuctionAmount{{
				TradeDate: "2026-06-16",
				Code:      "002230",
				Name:      "科大讯飞",
				Source:    "akshare_pre_min",
				Status:    "no_auction_amount",
			}},
		})
	}))
	defer akshare.Close()

	var writeCount int
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCount++
		w.WriteHeader(http.StatusOK)
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockAuctionURL: akshare.URL,
		ContentURL:       content.URL,
		HTTPTimeout:      time.Second,
		ServiceToken:     "secret-token",
	})
	err := worker.runAStockAuctionCrawlForDate(context.Background(), "2026-06-16")
	if err == nil || !strings.Contains(err.Error(), "有效成交额/成交量为 0") {
		t.Fatalf("expected zero amount crawl error, got %v", err)
	}
	if writeCount != 0 {
		t.Fatalf("expected zero amount payload not to be written, got writes=%d", writeCount)
	}
}

func TestRunAStockHoldingsBackfillFetchesExternalAndWritesContent(t *testing.T) {
	var contentPayload struct {
		Items   []model.StockInstitutionHolding    `json:"items"`
		Reports []model.StockHoldingReportDocument `json:"reports"`
	}
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/holdings" || r.URL.Query().Get("period") != "20260331" || r.URL.Query().Get("code") != "002230" || r.URL.Query().Get("tushare_token") != "token" {
			t.Fatalf("unexpected external holdings request: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []model.StockInstitutionHolding{{
				StockCode:    "002230",
				StockName:    "科大讯飞",
				ReportPeriod: "20260331",
				HolderName:   "易方达基金",
				HolderType:   "fund",
				SourceType:   "stock_institute_hold_detail",
			}},
			"reports": []model.StockHoldingReportDocument{{
				SourceType:        "tiantian_fund_regular_report",
				SourceKey:         "report-1",
				ReportPeriod:      "20260331",
				FundCode:          "110001",
				AnnouncementTitle: "易方达蓝筹精选2026年第1季度报告",
			}},
		})
	}))
	defer external.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/a-stock/holdings/batch" {
			t.Fatalf("unexpected content holdings request: %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("X-Service-Token") != "secret-token" {
			t.Fatalf("expected service token header, got %q", r.Header.Get("X-Service-Token"))
		}
		if err := json.NewDecoder(r.Body).Decode(&contentPayload); err != nil {
			t.Fatalf("decode holdings content payload: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockInstitutionHoldingUpsertResult{Inserted: len(contentPayload.Items), Total: len(contentPayload.Items)}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockHoldingURL:      external.URL,
		ContentURL:            content.URL,
		TuShareToken:          "token",
		HTTPTimeout:           time.Second,
		ServiceToken:          "secret-token",
		ExternalRetryCount:    0,
		ExternalRetryWait:     time.Millisecond,
		SchedulerCrawlTimeout: time.Second,
	})
	if err := worker.runAStockHoldingsBackfill(context.Background(), aStockHoldingCrawlOptions{Code: "002230", Period: "20260331"}); err != nil {
		t.Fatalf("runAStockHoldingsBackfill error: %v", err)
	}
	if len(contentPayload.Items) != 1 || contentPayload.Items[0].StockCode != "002230" || contentPayload.Items[0].ReportPeriod != "20260331" {
		t.Fatalf("unexpected holdings content payload: %+v", contentPayload)
	}
	if len(contentPayload.Reports) != 1 || contentPayload.Reports[0].SourceKey != "report-1" || contentPayload.Reports[0].ReportPeriod != "20260331" {
		t.Fatalf("unexpected holdings report content payload: %+v", contentPayload)
	}
}

func TestRunAStockHoldingsBackfillWritesEachPeriod(t *testing.T) {
	var mu sync.Mutex
	requestedPeriods := []string{}
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		period := r.URL.Query().Get("period")
		mu.Lock()
		requestedPeriods = append(requestedPeriods, period)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []model.StockInstitutionHolding{{
				StockCode:  "002230",
				StockName:  "科大讯飞",
				HolderName: "易方达基金",
				HolderType: "fund",
			}},
		})
	}))
	defer external.Close()

	writtenPeriods := []string{}
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Items []model.StockInstitutionHolding `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode holdings content payload: %v", err)
		}
		if len(payload.Items) != 1 {
			t.Fatalf("expected one holding item per period write, got %+v", payload.Items)
		}
		mu.Lock()
		writtenPeriods = append(writtenPeriods, payload.Items[0].ReportPeriod)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockInstitutionHoldingUpsertResult{Inserted: 1, Total: 1}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockHoldingURL:      external.URL,
		ContentURL:            content.URL,
		HTTPTimeout:           time.Second,
		ServiceToken:          "secret-token",
		ExternalRetryCount:    0,
		ExternalRetryWait:     time.Millisecond,
		SchedulerCrawlTimeout: time.Second,
	})
	opts := aStockHoldingCrawlOptions{StartPeriod: "20260331", EndPeriod: "20260630"}
	if err := worker.runAStockHoldingsBackfill(context.Background(), opts); err != nil {
		t.Fatalf("runAStockHoldingsBackfill error: %v", err)
	}
	want := []string{"20260331", "20260630"}
	sort.Strings(requestedPeriods)
	sort.Strings(writtenPeriods)
	if !slices.Equal(requestedPeriods, want) {
		t.Fatalf("expected external requests per period %v, got %v", want, requestedPeriods)
	}
	if !slices.Equal(writtenPeriods, want) {
		t.Fatalf("expected content writes per period %v, got %v", want, writtenPeriods)
	}
}

func TestRunAStockHoldingsBackfillFetchesPeriodsConcurrently(t *testing.T) {
	var active atomic.Int32
	var maxActive atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		for {
			previous := maxActive.Load()
			if current <= previous || maxActive.CompareAndSwap(previous, current) {
				break
			}
		}
		time.Sleep(80 * time.Millisecond)
		active.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []model.StockInstitutionHolding{{
				StockCode:  "002230",
				HolderName: "易方达基金",
				HolderType: "fund",
			}},
		})
	}))
	defer external.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockInstitutionHoldingUpsertResult{Inserted: 1, Total: 1}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockHoldingURL:      external.URL,
		ContentURL:            content.URL,
		HTTPTimeout:           time.Second,
		ServiceToken:          "secret-token",
		ExternalRetryCount:    0,
		ExternalRetryWait:     time.Millisecond,
		SchedulerCrawlTimeout: time.Second,
	})
	opts := aStockHoldingCrawlOptions{StartPeriod: "20260331", EndPeriod: "20260630"}
	if err := worker.runAStockHoldingsBackfill(context.Background(), opts); err != nil {
		t.Fatalf("runAStockHoldingsBackfill error: %v", err)
	}
	if maxActive.Load() < 2 {
		t.Fatalf("expected holdings periods to fetch concurrently, max active=%d", maxActive.Load())
	}
}

func TestRunAStockHoldingsBackfillUsesHoldingTimeout(t *testing.T) {
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []model.StockInstitutionHolding{{
				StockCode:    "002230",
				StockName:    "科大讯飞",
				ReportPeriod: "20260331",
				HolderName:   "易方达基金",
				HolderType:   "fund",
				SourceType:   "stock_institute_hold_detail",
			}},
		})
	}))
	defer external.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockInstitutionHoldingUpsertResult{Inserted: 1, Total: 1}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockHoldingURL:      external.URL,
		ContentURL:            content.URL,
		HTTPTimeout:           10 * time.Millisecond,
		ServiceToken:          "secret-token",
		ExternalRetryCount:    0,
		SchedulerCrawlTimeout: time.Second,
	})
	if err := worker.runAStockHoldingsBackfill(context.Background(), aStockHoldingCrawlOptions{Period: "20260331"}); err != nil {
		t.Fatalf("runAStockHoldingsBackfill should use dedicated holding timeout, got %v", err)
	}
}

func TestAStockHoldingsTimeoutsAllowFullMarketBackfill(t *testing.T) {
	if got := aStockHoldingsHTTPTimeout(time.Second); got < 30*time.Minute {
		t.Fatalf("expected holdings request timeout to be at least 30m, got %s", got)
	}
	if got := aStockHoldingsBackfillTimeout(time.Second, aStockHoldingCrawlOptions{}); got < 2*time.Hour {
		t.Fatalf("expected default holdings backfill timeout to be at least 2h, got %s", got)
	}
	if got := aStockHoldingsBackfillTimeout(time.Second, aStockHoldingCrawlOptions{StartPeriod: "20250930", EndPeriod: "20260630"}); got < 2*time.Hour {
		t.Fatalf("expected year holdings backfill timeout to be at least 2h, got %s", got)
	}
}

func TestAStockHoldingPeriodsIncludeAdjacentQuarterEnds(t *testing.T) {
	got := aStockHoldingPeriods(aStockHoldingCrawlOptions{StartPeriod: "20260331", EndPeriod: "20260630"})
	want := []string{"20260331", "20260630"}
	if !slices.Equal(got, want) {
		t.Fatalf("expected adjacent quarter ends %v, got %v", want, got)
	}
}

func TestSchedulerAStockHoldingsBackfillEndpointReturnsImmediately(t *testing.T) {
	released := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(released)
		})
	}
	defer release()

	contentWritten := make(chan struct{})
	var contentOnce sync.Once
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/a-stock/holdings" || r.URL.Query().Get("period") != "20260331" || r.URL.Query().Get("code") != "002230" {
			t.Errorf("unexpected external holdings request: %s", r.URL.String())
		}
		<-released
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []model.StockInstitutionHolding{{
				StockCode:    "002230",
				StockName:    "科大讯飞",
				ReportPeriod: "20260331",
				HolderName:   "易方达基金",
				HolderType:   "fund",
				SourceType:   "stock_institute_hold_detail",
			}},
		})
	}))
	defer external.Close()

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/a-stock/holdings/batch" {
			t.Errorf("unexpected content holdings request: %s %s", r.Method, r.URL.String())
		}
		contentOnce.Do(func() {
			close(contentWritten)
		})
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockInstitutionHoldingUpsertResult{Inserted: 1, Total: 1}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		AStockHoldingURL:      external.URL,
		ContentURL:            content.URL,
		HTTPTimeout:           10 * time.Millisecond,
		ServiceToken:          "secret-token",
		ExternalRetryCount:    0,
		SchedulerCrawlTimeout: time.Second,
	})
	router := worker.Router()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/a-stock/holdings/backfill?code=002230&period=20260331", nil)
	req.Header.Set("X-Service-Token", "secret-token")
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		router.ServeHTTP(rr, req)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		release()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
		t.Fatal("holdings backfill endpoint should return before external crawl finishes")
	}
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "triggered") {
		t.Fatalf("expected immediate triggered response, got status=%d body=%s", rr.Code, rr.Body.String())
	}

	release()
	select {
	case <-contentWritten:
	case <-time.After(time.Second):
		t.Fatal("expected background holdings backfill to write content after release")
	}
}

func TestParseFinanceReportDocumentExtractsRows(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><body><table><tr><td>1</td><td><a href="/report/1.html">科大讯飞深度研究：AI 应用点评</a></td><td>公司研究</td><td>2026-06-16</td><td>中金公司</td><td>张三</td></tr></table></body></html>`))
	if err != nil {
		t.Fatalf("new document: %v", err)
	}
	items := parseFinanceReportDocument(doc, "https://stock.finance.sina.com.cn/list.html", "sina_finance_report", time.Date(2026, 6, 16, 1, 0, 0, 0, time.UTC))
	if len(items) != 1 {
		t.Fatalf("expected one parsed report, got %+v", items)
	}
	if items[0].Title != "科大讯飞深度研究：AI 应用点评" || items[0].ResearchDate != "2026-06-16" || items[0].Institution != "中金公司" || items[0].Analyst != "张三" {
		t.Fatalf("unexpected parsed item: %+v", items[0])
	}
	if items[0].SourceURL != "https://stock.finance.sina.com.cn/report/1.html" || items[0].SourceKey == "" {
		t.Fatalf("expected resolved source url and key, got %+v", items[0])
	}
}

func TestParseSinaFinanceReportDocumentAndDetail(t *testing.T) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><body><table>
<tr><th>序号</th><th>标题</th><th>报告类型</th><th>发布日期</th><th>机构</th><th>研究员</th></tr>
<tr><td>1</td><td><a href="//stock.finance.sina.com.cn/stock/go.php/vReport_Show/kind/company/rptid/835086605455/index.phtml">深度*公司*瑞联新材(688550)：显示材料持续发力</a></td><td>公司</td><td>2026-06-18</td><td>中银国际证券股份有限公司</td><td>余嫄嫄/范琦岩</td></tr>
</table></body></html>`))
	if err != nil {
		t.Fatalf("new sina list document: %v", err)
	}
	items := parseSinaFinanceReportDocument(doc, "https://stock.finance.sina.com.cn/stock/go.php/vReport_List/kind/company/index.phtml", time.Date(2026, 6, 18, 1, 0, 0, 0, time.UTC))
	if len(items) != 1 {
		t.Fatalf("expected one sina item, got %+v", items)
	}
	if items[0].Code != "688550" || items[0].Name != "瑞联新材" || items[0].Institution != "中银国际证券股份有限公司" || items[0].Analyst != "余嫄嫄/范琦岩" {
		t.Fatalf("unexpected sina list item: %+v", items[0])
	}
	detail, err := goquery.NewDocumentFromReader(strings.NewReader(`<html><body><div class="content">
<h1>深度*公司*瑞联新材(688550)：显示材料持续发力 医药CDMO开拓新增量</h1>
<div class="creab"><span>类别：公司</span><span>机构：<a>中银国际证券股份有限公司</a></span><span>研究员：<a>余嫄嫄/范琦岩</a></span><span>日期：2026-06-18</span></div>
<div class="blk_container"><p>公司在显示材料、医药板块以及电子材料多点布局，给予买入评级。</p></div>
</div></body></html>`))
	if err != nil {
		t.Fatalf("new sina detail document: %v", err)
	}
	enrichSinaFinanceReportDetail(detail, &items[0])
	if !strings.Contains(items[0].Summary, "显示材料") || items[0].ResearchDate != "2026-06-18" || !strings.Contains(items[0].RawPayload, "显示材料") {
		t.Fatalf("unexpected sina detail item: %+v", items[0])
	}
}

func TestParseEastMoneyReportDocumentAndDetail(t *testing.T) {
	body := `<script>var initdata = {"hits":1,"size":50,"data":[{"title":"CMD放量业绩高速增长，稳定分红回报股东","stockName":"泛亚微透","stockCode":"688386","orgName":"山西证券股份有限公司","orgSName":"山西证券","publishDate":"2026-06-18 00:00:00.000","infoCode":"AP202606181823661327","emRatingName":"买入","researcher":"冀泳洁","predictThisYearEps":"1.79","predictThisYearPe":"53.2","predictNextYearEps":"3.08","predictNextYearPe":"30.9","indvInduName":"塑料","indvAimPriceT":"120","indvAimPriceL":"100","author":["11000390531.冀泳洁"]}]};</script>`
	items, err := parseEastMoneyReportDocument(body, "https://data.eastmoney.com/report/stock.jshtml", time.Date(2026, 6, 18, 1, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("parse eastmoney report: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected one eastmoney item, got %+v", items)
	}
	if items[0].Code != "688386" || items[0].SourceType != "eastmoney_report" || items[0].SourceKey != "AP202606181823661327" || items[0].TargetPrice != "100-120" {
		t.Fatalf("unexpected eastmoney list item: %+v", items[0])
	}
	detail := `<script>var zwinfo= {"attach_url":"https://pdf.dfcfw.com/pdf/H3_AP202606181823661327_1.pdf?1781791903000.pdf","info_code":"AP202606181823661327","notice_content":"　　泛亚微透(688386)\n　　事件描述\n　　营收稳健增长。","notice_date":"2026-06-18 14:11:43","notice_title":"CMD放量业绩高速增长，稳定分红回报股东","rating":"买入","researcher":"冀泳洁","short_name":"泛亚微透","source_sample_name":"东方财富"};</script>`
	if err := enrichEastMoneyReportDetail(detail, &items[0]); err != nil {
		t.Fatalf("enrich eastmoney detail: %v", err)
	}
	if items[0].PDFURL == "" || !strings.Contains(items[0].Summary, "营收稳健增长") || items[0].ResearchDate != "2026-06-18" {
		t.Fatalf("unexpected eastmoney detail item: %+v", items[0])
	}
}

func TestDedupeStockResearchPrefersEastMoneyPDFAcrossSources(t *testing.T) {
	items := dedupeStockResearch([]model.StockResearchSurvey{
		{
			Code:         "603100",
			Name:         "川仪股份",
			Kind:         "report",
			Title:        "川仪股份(603100)：工业自动化仪表龙头，国产替代持续推进",
			Institution:  "国投证券股份有限公司",
			ResearchDate: "2026-06-21",
			SourceType:   "sina_finance_report",
			SourceKey:    "sina-603100",
			SourceURL:    "https://stock.finance.sina.com.cn/report/603100.html",
		},
		{
			Code:         "603100",
			Name:         "川仪股份",
			Kind:         "report",
			Title:        "工业自动化仪表龙头，国产替代持续推进",
			Institution:  "国投证券股份有限公司",
			ResearchDate: "2026-06-21",
			SourceType:   "eastmoney_report",
			SourceKey:    "AP202606211823706310",
			SourceURL:    "https://data.eastmoney.com/report/info/AP202606211823706310.html",
			PDFURL:       "https://pdf.dfcfw.com/pdf/H3_AP202606211823706310_1.pdf?1782037122000.pdf",
			PDFStatus:    "pending",
		},
	})
	if len(items) != 1 {
		t.Fatalf("expected one deduped item, got %+v", items)
	}
	if items[0].SourceType != "eastmoney_report" || items[0].SourceKey != "AP202606211823706310" || !strings.Contains(items[0].PDFURL, "AP202606211823706310") {
		t.Fatalf("expected eastmoney report with PDF to win, got %+v", items[0])
	}
}

func TestRunStockResearchBackfillFetchesExternalAndWritesContent(t *testing.T) {
	var captured []model.StockResearchSurvey
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/stock-research" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockResearchListResult{Page: 1, PageSize: 200, Total: 0}})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/stock-research/batch" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		var payload struct {
			Items []model.StockResearchSurvey `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		captured = payload.Items
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockResearchUpsertResult{Inserted: len(payload.Items), Total: len(payload.Items)}})
	}))
	defer content.Close()

	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/stock-research":
			if r.URL.Query().Get("code") != "002230" || r.URL.Query().Get("tushare_token") != "token" {
				t.Fatalf("unexpected external query: %s", r.URL.String())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []model.StockResearchSurvey{{
				Code:         "002230",
				Name:         "科大讯飞",
				Kind:         "report",
				Title:        "科大讯飞深度研究",
				Institution:  "中金公司",
				ResearchDate: "2026-06-16",
				SourceType:   "akshare_stock_research",
				SourceKey:    "ak-1",
				SourceURL:    "http://" + r.Host + "/detail",
			}}})
		case "/detail":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><article><h1>正文标题</h1><p>第一段  保留空格</p><ol><li>列表项</li></ol></article></body></html>`))
		default:
			t.Fatalf("unexpected external request: %s", r.URL.String())
		}
	}))
	defer external.Close()

	worker := NewWorker(config.Config{
		ContentURL:                 content.URL,
		StockResearchURL:           external.URL,
		TuShareToken:               "token",
		StockResearchPublicEnabled: false,
		HTTPTimeout:                time.Second,
		ServiceToken:               "secret-token",
		ExternalRetryCount:         0,
		ExternalRetryWait:          time.Millisecond,
		SchedulerCrawlTimeout:      time.Second,
		SinaFinanceReportURL:       "",
		SohuFinanceReportURL:       "",
	})
	if err := worker.runStockResearchBackfill(context.Background(), stockResearchCrawlOptions{Code: "002230", Start: "2026-06-01", End: "2026-06-17"}); err != nil {
		t.Fatalf("runStockResearchBackfill error: %v", err)
	}
	if len(captured) != 1 || captured[0].Code != "002230" || captured[0].SourceType != "akshare_stock_research" {
		t.Fatalf("unexpected captured stock research payload: %+v", captured)
	}
	if captured[0].SourceFetchStatus != "parsed" || !strings.Contains(captured[0].SourceText, "第一段  保留空格") || !strings.Contains(captured[0].SourceText, "列表项") {
		t.Fatalf("expected source text to be enriched before content upsert, got %+v", captured[0])
	}
}

func TestRunStockResearchBackfillSkipsUnavailablePublicSources(t *testing.T) {
	var captured []model.StockResearchSurvey
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/internal/stock-research/batch" {
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
		var payload struct {
			Items []model.StockResearchSurvey `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode content payload: %v", err)
		}
		captured = payload.Items
		_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockResearchUpsertResult{Total: len(payload.Items)}})
	}))
	defer content.Close()

	sina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><body><table></table></body></html>`))
	}))
	defer sina.Close()

	sohu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer sohu.Close()

	worker := NewWorker(config.Config{
		ContentURL:                 content.URL,
		StockResearchPublicEnabled: true,
		SinaFinanceReportURL:       sina.URL,
		SohuFinanceReportURL:       sohu.URL,
		HTTPTimeout:                time.Second,
		ServiceToken:               "secret-token",
		ExternalRetryCount:         0,
		ExternalRetryWait:          time.Millisecond,
		SchedulerCrawlTimeout:      time.Second,
	})
	if err := worker.runStockResearchBackfill(context.Background(), stockResearchCrawlOptions{Start: "2026-06-01", End: "2026-06-17"}); err != nil {
		t.Fatalf("expected unavailable public sources to be skipped, got %v", err)
	}
	if len(captured) != 0 {
		t.Fatalf("expected empty stock research payload, got %+v", captured)
	}
}

func TestFetchCNInfoInvestorRelationsPaginatesAndBuildsPDFItems(t *testing.T) {
	var pages []string
	cninfo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected cninfo POST, got %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse cninfo form: %v", err)
		}
		if r.Form.Get("searchTypes") != "4" || r.Form.Get("stockCode") != "300250" || r.Form.Get("beginDate") != "2026-06-17 00:00:00" || r.Form.Get("endDate") != "2026-06-18 23:59:59" {
			t.Fatalf("unexpected cninfo form: %s", r.Form.Encode())
		}
		pages = append(pages, r.Form.Get("pageNo"))
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("pageNo") {
		case "1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pageNo": 1, "pageSize": 1, "totalRecord": 2, "totalPage": 2,
				"results": []map[string]any{{
					"indexId": "ir-1", "mainContent": "初灵信息投资者关系管理信息20260617", "attachmentUrl": "finalpage/2026-06-18/1225377390.PDF", "stockCode": "300250", "companyShortName": "初灵信息", "pubDate": "1781768047000", "filetype": "PDF",
				}},
			})
		case "2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"pageNo": 2, "pageSize": 1, "totalRecord": 2, "totalPage": 2,
				"results": []map[string]any{{
					"indexId": "ir-2", "mainContent": "初灵信息投资者关系活动记录表", "attachmentUrl": "http://static.cninfo.com.cn/finalpage/2026-06-17/1225000000.PDF", "stockCode": "300250", "companyShortName": "初灵信息", "pubDate": "1781681647000", "filetype": "PDF",
				}},
			})
		default:
			t.Fatalf("unexpected page: %s", r.Form.Get("pageNo"))
		}
	}))
	defer cninfo.Close()

	worker := NewWorker(config.Config{
		InvestorRelationsURL: cninfo.URL + "/newircs/index/search",
		HTTPTimeout:          time.Second,
		ExternalRetryWait:    time.Millisecond,
		ExternalRetryCount:   0,
	})
	items, err := worker.fetchCNInfoInvestorRelations(context.Background(), stockResearchCrawlOptions{Code: "300250", Start: "2026-06-17", End: "2026-06-18"})
	if err != nil {
		t.Fatalf("fetchCNInfoInvestorRelations error: %v", err)
	}
	if strings.Join(pages, ",") != "1,2" {
		t.Fatalf("expected two cninfo pages, got %+v", pages)
	}
	if len(items) != 2 || items[0].SourceType != investorRelationsSourceType || items[0].Kind != "survey" || !strings.HasPrefix(items[0].PDFURL, cninfoStaticBaseURL) || items[1].PDFURL == "" {
		t.Fatalf("unexpected investor relation items: %+v", items)
	}
}

func TestRunInvestorRelationsBackfillMarksPDFSourcePending(t *testing.T) {
	cninfo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pageNo": 1, "pageSize": 50, "totalRecord": 1, "totalPage": 1,
			"results": []map[string]any{{
				"indexId": "ir-1", "mainContent": "初灵信息投资者关系管理信息20260617", "attachmentUrl": "finalpage/2026-06-18/1225377390.PDF", "stockCode": "300250", "companyShortName": "初灵信息", "pubDate": "1781768047000", "filetype": "PDF",
			}},
		})
	}))
	defer cninfo.Close()

	var captured []model.StockResearchSurvey
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/stock-research/batch":
			var payload struct {
				Items []model.StockResearchSurvey `json:"items"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatalf("decode content payload: %v", err)
			}
			captured = payload.Items
			_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockResearchUpsertResult{Total: len(payload.Items)}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/stock-research":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": model.StockResearchListResult{Page: 1, PageSize: 200, Total: 0}})
		default:
			t.Fatalf("unexpected content request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		ContentURL:            content.URL,
		InvestorRelationsURL:  cninfo.URL + "/newircs/index/search",
		StockResearchPDFDir:   t.TempDir(),
		HTTPTimeout:           time.Second,
		ExternalRetryCount:    0,
		ExternalRetryWait:     time.Millisecond,
		SchedulerCrawlTimeout: time.Second,
	})
	if err := worker.runInvestorRelationsBackfill(context.Background(), stockResearchCrawlOptions{Code: "300250", Start: "2026-06-17", End: "2026-06-18"}); err != nil {
		t.Fatalf("runInvestorRelationsBackfill error: %v", err)
	}
	if len(captured) != 1 || captured[0].SourceFetchStatus != "pending_pdf" || captured[0].SourceText != "" {
		t.Fatalf("expected pdf source to be pending before pdf parse, got %+v", captured)
	}
}

func TestInvestorRelationsBackfillHandlerReturnsBeforeCrawlCompletes(t *testing.T) {
	cninfoRequested := make(chan struct{}, 1)
	unblockCNInfo := make(chan struct{})
	cninfo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cninfoRequested <- struct{}{}
		<-unblockCNInfo
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pageNo": 1, "pageSize": 50, "totalRecord": 0, "totalPage": 0, "results": []map[string]any{},
		})
	}))
	defer cninfo.Close()

	contentCalled := make(chan struct{}, 1)
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentCalled <- struct{}{}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"status": "ok"}})
	}))
	defer content.Close()

	worker := NewWorker(config.Config{
		ContentURL:            content.URL,
		InvestorRelationsURL:  cninfo.URL + "/newircs/index/search",
		ServiceToken:          "secret-token",
		HTTPTimeout:           5 * time.Second,
		ExternalRetryCount:    0,
		ExternalRetryWait:     time.Millisecond,
		SchedulerCrawlTimeout: 5 * time.Second,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/scheduler/investor-relations/backfill?start=2025-06-18&end=2026-06-18", nil)
	req.Header.Set("X-Service-Token", "secret-token")
	rr := httptest.NewRecorder()

	started := time.Now()
	worker.Router().ServeHTTP(rr, req)
	elapsed := time.Since(started)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected async backfill trigger 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("expected handler to return before crawl completes, took %s", elapsed)
	}

	select {
	case <-cninfoRequested:
	case <-time.After(time.Second):
		t.Fatal("expected background investor relations crawl to start")
	}
	close(unblockCNInfo)
	select {
	case <-contentCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected background investor relations crawl to finish")
	}
}

func TestRunCrawlLinkHeartbeatRecordsFailures(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "scheduler-heartbeat.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			w.WriteHeader(http.StatusFound)
		case "/bad":
			http.Error(w, "bad upstream", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	worker := NewWorker(config.Config{
		DatabasePath:      dbPath,
		HTTPTimeout:       time.Second,
		ExternalRetryWait: time.Millisecond,
	})
	defer func() { _ = worker.Close() }()

	err = worker.runCrawlLinkHeartbeatForSites(ctx, []crawlLinkHeartbeatSite{
		{SourceType: "ok_site", Name: "OK site", URL: server.URL + "/ok"},
		{SourceType: "redirect_site", Name: "Redirect site", URL: server.URL + "/redirect"},
		{SourceType: "bad_site", Name: "Bad site", URL: server.URL + "/bad"},
	})
	if err != nil {
		t.Fatalf("runCrawlLinkHeartbeatForSites error: %v", err)
	}

	runs, err := store.ListTaskRuns(ctx, 1)
	if err != nil {
		t.Fatalf("ListTaskRuns error: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected one heartbeat task run, got %+v", runs)
	}
	if runs[0].TaskName != "crawl-link-heartbeat" || runs[0].Status != "failed" {
		t.Fatalf("expected failed heartbeat task run, got %+v", runs[0])
	}
	if !strings.Contains(runs[0].Message, "ok=2 failed=1") || !strings.Contains(runs[0].Message, "bad_site") {
		t.Fatalf("expected heartbeat failure summary, got %q", runs[0].Message)
	}
}

func TestTheBlockHeartbeatUsesRSSForLatestPage(t *testing.T) {
	if got := theBlockHeartbeatURL("https://www.theblock.co/latest-crypto-news"); got != "https://www.theblock.co/rss.xml" {
		t.Fatalf("expected The Block latest page heartbeat to use RSS, got %q", got)
	}
	if got := theBlockHeartbeatURL("https://example.com/custom.xml"); got != "https://example.com/custom.xml" {
		t.Fatalf("expected custom The Block heartbeat URL to pass through, got %q", got)
	}
}

func TestSchedulerCryptoJobsEnabledWhenEndpointsConfigured(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:                time.Second,
		CryptoXURL:                 "https://crypto.example.com/x",
		CryptoTelegramURL:          "https://crypto.example.com/telegram",
		ForesightNewsflashURL:      "https://foresight.example.com/news",
		CoinDeskZHLatestURL:        "https://coindesk.example.com/zh/latest",
		PANewsNewsflashURL:         "https://panews.example.com/rss.xml",
		TheBlockLatestURL:          "https://www.theblock.co/latest-crypto-news",
		CryptoXInterval:            2 * time.Minute,
		CryptoTelegramInterval:     3 * time.Minute,
		ForesightNewsflashInterval: 4 * time.Minute,
		CoinDeskZHLatestInterval:   5 * time.Minute,
		PANewsNewsflashInterval:    6 * time.Minute,
		TheBlockLatestInterval:     7 * time.Minute,
		WechatCleanupInterval:      time.Hour,
		WechatPushInterval:         time.Hour,
		FlashInterval:              time.Hour,
		HeadlineInterval:           time.Hour,
		AnalysisInterval:           time.Hour,
	})

	var cryptoXJob, cryptoTelegramJob, foresightJob, coindeskJob, panewsJob, theBlockJob Job
	for _, job := range worker.Jobs() {
		switch job.Name {
		case "crypto-x-crawl":
			cryptoXJob = job
		case "crypto-telegram-crawl":
			cryptoTelegramJob = job
		case "foresight-newsflash-crawl":
			foresightJob = job
		case "coindesk-zh-latest-crawl":
			coindeskJob = job
		case "panews-newsflash-crawl":
			panewsJob = job
		case "theblock-latest-crawl":
			theBlockJob = job
		}
	}

	if !cryptoXJob.Enabled || cryptoXJob.IntervalSec != 120 || cryptoXJob.NextRunAt == nil {
		t.Fatalf("expected enabled crypto x job with runtime metadata, got %+v", cryptoXJob)
	}
	if !cryptoTelegramJob.Enabled || cryptoTelegramJob.IntervalSec != 180 || cryptoTelegramJob.NextRunAt == nil {
		t.Fatalf("expected enabled crypto telegram job with runtime metadata, got %+v", cryptoTelegramJob)
	}
	if !foresightJob.Enabled || foresightJob.IntervalSec != 240 || foresightJob.NextRunAt == nil {
		t.Fatalf("expected enabled foresight job with runtime metadata, got %+v", foresightJob)
	}
	if !coindeskJob.Enabled || coindeskJob.IntervalSec != 300 || coindeskJob.NextRunAt == nil {
		t.Fatalf("expected enabled coindesk job with runtime metadata, got %+v", coindeskJob)
	}
	if !panewsJob.Enabled || panewsJob.IntervalSec != 360 || panewsJob.NextRunAt == nil {
		t.Fatalf("expected enabled panews job with runtime metadata, got %+v", panewsJob)
	}
	if !theBlockJob.Enabled || theBlockJob.IntervalSec != 420 || theBlockJob.NextRunAt == nil {
		t.Fatalf("expected enabled theblock job with runtime metadata, got %+v", theBlockJob)
	}
}

func TestSchedulerFinanceNewsCrawlJobsEnabledWhenConfigured(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		EastMoneyKuaixunURL:   "https://kuaixun.eastmoney.com/",
		Jin10FullEnabled:      true,
		WallStreetCNAStockURL: "https://wallstreetcn.com/live/a-stock",
		CLSTelegraphURL:       "https://www.cls.cn/telegraph",
		SinaFinance7x24URL:    "https://finance.sina.com.cn/7x24/?tag=10",
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	jobs := map[string]Job{}
	for _, job := range worker.Jobs() {
		jobs[job.Name] = job
	}

	for _, tc := range []struct {
		name string
		cron string
	}{
		{name: "eastmoney-kuaixun-crawl", cron: "0 0/5 * * * ?"},
		{name: "eastmoney-full-crawl", cron: "0 1/5 * * * ?"},
		{name: "jin10-full-crawl", cron: "0 0/5 * * * ?"},
		{name: "wallstreetcn-a-stock-crawl", cron: "0 0/5 * * * ?"},
		{name: "cls-telegraph-crawl", cron: "0 0/5 * * * ?"},
		{name: "sina-finance-7x24-crawl", cron: "0 0/5 * * * ?"},
	} {
		job := jobs[tc.name]
		if !job.Enabled || job.Cron != tc.cron || job.IntervalSec != 300 || job.NextRunAt == nil {
			t.Fatalf("expected enabled 5-minute finance news crawl job %s, got %+v", tc.name, job)
		}
	}
}

func TestRunAStockIncrementalCrawlJobsUseRecentPublishWindow(t *testing.T) {
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", filepath.Join(t.TempDir(), "sources.json"))
	type crawlRequest struct {
		sourceType string
		start      string
		end        string
		timeField  string
	}
	var got []crawlRequest
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/tasks/crawl" {
			t.Fatalf("unexpected crawler request: %s %s", r.Method, r.URL.String())
		}
		got = append(got, crawlRequest{
			sourceType: r.URL.Query().Get("source_type"),
			start:      r.URL.Query().Get("start"),
			end:        r.URL.Query().Get("end"),
			timeField:  r.URL.Query().Get("time_field"),
		})
		w.WriteHeader(http.StatusOK)
	}))
	defer crawler.Close()

	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		CrawlerURL:            crawler.URL,
		EastMoneyKuaixunURL:   "https://kuaixun.eastmoney.com/",
		Jin10FullEnabled:      true,
		WallStreetCNAStockURL: "https://wallstreetcn.com/live/a-stock",
		CLSTelegraphURL:       "https://www.cls.cn/telegraph",
		SinaFinance7x24URL:    "https://finance.sina.com.cn/7x24/?tag=10",
	})

	jobs := []struct {
		name       string
		sourceType string
	}{
		{name: "eastmoney-kuaixun-crawl", sourceType: provider.SourceTypeEastMoneyKuaixun},
		{name: "eastmoney-full-crawl", sourceType: provider.SourceTypeEastMoneyFull},
		{name: "jin10-full-crawl", sourceType: provider.SourceTypeJin10Full},
		{name: "wallstreetcn-a-stock-crawl", sourceType: provider.SourceTypeWallStreetCNAStock},
		{name: "cls-telegraph-crawl", sourceType: provider.SourceTypeCLSTelegraph},
		{name: "sina-finance-7x24-crawl", sourceType: provider.SourceTypeSinaFinance7x24},
	}
	for _, job := range jobs {
		if err := worker.RunJobByName(context.Background(), job.name); err != nil {
			t.Fatalf("RunJobByName %s error: %v", job.name, err)
		}
	}
	if len(got) != len(jobs) {
		t.Fatalf("expected %d crawl requests, got %d: %+v", len(jobs), len(got), got)
	}
	for idx, request := range got {
		if request.sourceType != jobs[idx].sourceType {
			t.Fatalf("request %d expected source type %q, got %q", idx, jobs[idx].sourceType, request.sourceType)
		}
		if request.timeField != "publish_time" {
			t.Fatalf("request %d expected publish_time filter, got %q", idx, request.timeField)
		}
		start, err := time.ParseInLocation("2006-01-02 15:04:05", request.start, aStockLocation())
		if err != nil {
			t.Fatalf("request %d invalid start time %q: %v", idx, request.start, err)
		}
		end, err := time.ParseInLocation("2006-01-02 15:04:05", request.end, aStockLocation())
		if err != nil {
			t.Fatalf("request %d invalid end time %q: %v", idx, request.end, err)
		}
		if end.Sub(start) != 32*time.Minute {
			t.Fatalf("request %d expected 32-minute recent window, got start=%s end=%s", idx, request.start, request.end)
		}
	}
}

func TestRunAStockIncrementalCrawlSkipsDisabledSource(t *testing.T) {
	settingsPath := filepath.Join(t.TempDir(), "sources.json")
	t.Setenv("YUQING_A_STOCK_NEWS_SOURCE_CONFIG", settingsPath)
	if err := astocknews.UpdateSetting(settingsPath, provider.SourceTypeEastMoneyKuaixun, "crawl", false); err != nil {
		t.Fatalf("UpdateSetting crawl error: %v", err)
	}
	crawler := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("disabled source should not call crawler: %s", r.URL.String())
	}))
	defer crawler.Close()

	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		SchedulerCrawlTimeout: time.Second,
		CrawlerURL:            crawler.URL,
	})
	err := worker.runAStockIncrementalNewsCrawl(context.Background(), provider.SourceTypeEastMoneyKuaixun)
	var skipped jobSkippedError
	if !errors.As(err, &skipped) {
		t.Fatalf("expected disabled source to be skipped, got %v", err)
	}
}

func TestSchedulerAStockAuctionJobEnabledWhenEndpointConfigured(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		AStockAuctionURL:      "http://127.0.0.1:8087",
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	var auctionJob Job
	for _, job := range worker.Jobs() {
		if job.Name == "a-stock-auction-crawl" {
			auctionJob = job
			break
		}
	}
	if !auctionJob.Enabled || auctionJob.Cron != "0 20 9 * * ?; 0 25 9 * * ?; 59 29 9 * * ?" || auctionJob.NextRunAt == nil {
		t.Fatalf("expected enabled A股 auction crawl with triple cron, got %+v", auctionJob)
	}
}

func TestSchedulerAStockSectorFundFlowJobEnabledWhenEndpointConfigured(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		AStockAuctionURL:      "http://127.0.0.1:8087",
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	var fundFlowJob, intradayJob, marginJob Job
	fundFlowJobCount := 0
	intradayJobCount := 0
	marginJobCount := 0
	for _, job := range worker.Jobs() {
		switch job.Name {
		case "a-stock-sector-fund-flow-crawl":
			fundFlowJob = job
			fundFlowJobCount++
		case "a-stock-sector-fund-flow-intraday-crawl":
			intradayJob = job
			intradayJobCount++
		case "a-stock-margin-trading-crawl":
			marginJob = job
			marginJobCount++
		}
	}
	if fundFlowJobCount != 1 {
		t.Fatalf("expected one enabled A股 sector fund flow job, got %d", fundFlowJobCount)
	}
	if intradayJobCount != 1 {
		t.Fatalf("expected one enabled A股 sector fund flow intraday job, got %d", intradayJobCount)
	}
	if marginJobCount != 1 {
		t.Fatalf("expected one enabled A股 margin trading job, got %d", marginJobCount)
	}
	if !fundFlowJob.Enabled || fundFlowJob.Cron != "0 31 9 * * ?; 0 1 10-15 * * ?" || fundFlowJob.IntervalSec != 3600 || fundFlowJob.NextRunAt == nil {
		t.Fatalf("expected enabled A股 sector fund flow crawl with reduced cron metadata, got %+v", fundFlowJob)
	}
	if !intradayJob.Enabled || intradayJob.Cron != "0 30-59 9 * * ?; 0 * 10 * * ?; 0 0-30 11 * * ?; 0 * 13-14 * * ?; 0 0 15 * * ?" || intradayJob.IntervalSec != 60 || intradayJob.NextRunAt == nil {
		t.Fatalf("expected enabled A股 sector fund flow intraday crawl with minute cron metadata, got %+v", intradayJob)
	}
	if !marginJob.Enabled || marginJob.Cron != "0 10 17 * * ?; 0 10 18 * * ?" || marginJob.IntervalSec != 86400 || marginJob.NextRunAt == nil {
		t.Fatalf("expected enabled A股 margin trading crawl with close-after cron metadata, got %+v", marginJob)
	}
}

func TestSchedulerAStockHoldingsJobEnabledWhenEndpointConfigured(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		AStockHoldingURL:      "http://127.0.0.1:19092",
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	var holdingsJob Job
	for _, job := range worker.Jobs() {
		if job.Name == "a-stock-holdings-crawl" {
			holdingsJob = job
			break
		}
	}
	if !holdingsJob.Enabled || holdingsJob.Cron != "0 35 2 * * ?" || holdingsJob.NextRunAt == nil {
		t.Fatalf("expected enabled A股 holdings crawl with 02:35 cron, got %+v", holdingsJob)
	}
}

func TestSchedulerStockResearchNLPJobEnabledWhenConfigured(t *testing.T) {
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		ContentURL:            "http://content.example",
		NLPURL:                "http://nlp.example",
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	var nlpJob Job
	for _, job := range worker.Jobs() {
		if job.Name == "stock-research-nlp-parse" {
			nlpJob = job
			break
		}
	}
	if nlpJob.Name == "" {
		t.Fatalf("expected stock research nlp parse job")
	}
	if !nlpJob.Enabled || nlpJob.Cron != "0 50 16 * * ?" || nlpJob.IntervalSec != 86400 || nlpJob.NextRunAt == nil {
		t.Fatalf("expected enabled stock research nlp parse job, got %+v", nlpJob)
	}
}

func TestSchedulerCronNextRunAndEnvOverrides(t *testing.T) {
	next, err := nextCronRun("0 0/10 * * * ?", time.Date(2026, 6, 12, 8, 1, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("nextCronRun error: %v", err)
	}
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	if got := next.In(shanghai).Format("15:04:05"); got != "16:10:00" {
		t.Fatalf("expected next run at 16:10:00 Asia/Shanghai, got %s", got)
	}

	t.Setenv("YUQING_SCHEDULER_HOT_DATA_REFRESH_ENABLED", "false")
	t.Setenv("YUQING_SCHEDULER_ANALYSIS_REFRESH_CRON", "0 30 9 * * ?")
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	jobs := worker.Jobs()
	var hotData, analysis Job
	for _, job := range jobs {
		switch job.Name {
		case "hot-data-refresh":
			hotData = job
		case "analysis-refresh":
			analysis = job
		}
	}
	if hotData.Enabled {
		t.Fatalf("expected hot-data-refresh to be disabled by env, got %+v", hotData)
	}
	if analysis.Cron != "0 30 9 * * ?" || analysis.NextRunAt == nil {
		t.Fatalf("expected analysis cron override and next run, got %+v", analysis)
	}
}

func TestSchedulerCronNextRunUsesSoonestMultiCronSpec(t *testing.T) {
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	spec := "0 31 9 * * ?; 0 1 10-15 * * ?"
	tests := []struct {
		name string
		from time.Time
		want string
	}{
		{
			name: "before first run",
			from: time.Date(2026, 6, 12, 9, 30, 0, 0, shanghai),
			want: "2026-06-12 09:31:00",
		},
		{
			name: "after first run",
			from: time.Date(2026, 6, 12, 9, 31, 0, 0, shanghai),
			want: "2026-06-12 10:01:00",
		},
		{
			name: "after final run",
			from: time.Date(2026, 6, 12, 15, 2, 0, 0, shanghai),
			want: "2026-06-13 09:31:00",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			next, err := nextCronRun(spec, tc.from)
			if err != nil {
				t.Fatalf("nextCronRun error: %v", err)
			}
			if got := next.In(shanghai).Format("2006-01-02 15:04:05"); got != tc.want {
				t.Fatalf("expected next run %s Asia/Shanghai, got %s", tc.want, got)
			}
		})
	}
}

func TestSchedulerCronAcceptsFiveFieldAndIgnoresInvalidOverrides(t *testing.T) {
	if _, err := nextCronRun("*/10 * * * *", time.Date(2026, 6, 12, 8, 1, 0, 0, time.UTC)); err != nil {
		t.Fatalf("expected five-field cron to parse, got %v", err)
	}

	t.Setenv("YUQING_SCHEDULER_FLASH_CRAWL_CRON", "interval from YUQING_FLASH_INTERVAL_SEC, default 15s")
	t.Setenv("YUQING_SCHEDULER_HEADLINE_CRAWL_CRON", "*/5 * * * *")
	worker := NewWorker(config.Config{
		HTTPTimeout:           time.Second,
		FlashInterval:         time.Hour,
		HeadlineInterval:      time.Hour,
		AnalysisInterval:      time.Hour,
		WechatCleanupInterval: time.Hour,
		WechatPushInterval:    time.Hour,
	})
	jobs := worker.Jobs()
	var flash, headline Job
	for _, job := range jobs {
		switch job.Name {
		case "flash-crawl":
			flash = job
		case "headline-crawl":
			headline = job
		}
	}
	if flash.Cron != "0/15 * * * * ?" || flash.NextRunAt == nil || flash.LastStatus == "invalid_cron" {
		t.Fatalf("expected invalid flash cron override to fall back to default, got %+v", flash)
	}
	if headline.Cron != "*/5 * * * *" || headline.NextRunAt == nil {
		t.Fatalf("expected five-field headline cron override to be accepted, got %+v", headline)
	}
}

func TestSchedulerRunJobRejectsUnknownJob(t *testing.T) {
	worker := NewWorker(config.Config{})
	if err := worker.RunJobByName(context.Background(), "missing-job"); err == nil {
		t.Fatal("expected missing job error")
	}
}

func TestPushWechatDailySummaryWritesAuditAndWebhook(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "scheduler.db")
	store, err := sqlitestore.New(dbPath)
	if err != nil {
		t.Fatalf("New store error: %v", err)
	}
	defer func() { _ = store.Close() }()

	user, err := store.CreateUser(ctx, model.User{
		Username:    "wx-user",
		DisplayName: "Wechat User",
		Role:        "user",
		Status:      1,
	}, "secret")
	if err != nil {
		t.Fatalf("CreateUser error: %v", err)
	}
	if _, err := store.UpsertWechatBinding(ctx, model.WechatBinding{UserID: user.ID, OpenID: "openid-1"}); err != nil {
		t.Fatalf("UpsertWechatBinding error: %v", err)
	}

	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":    http.StatusOK,
			"message": "ok",
			"data": []model.SearchWordStat{
				{SearchWord: "AI", WordCount: 3},
				{SearchWord: "新能源", WordCount: 2},
			},
		})
	}))
	defer content.Close()

	var webhookCalls atomic.Int32
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer webhook.Close()

	worker := NewWorker(config.Config{
		DatabasePath:         dbPath,
		ContentURL:           content.URL,
		HTTPTimeout:          time.Second,
		ServiceToken:         "secret-token",
		WechatPushEnabled:    true,
		WechatPushWebhookURL: webhook.URL,
	})
	defer func() { _ = worker.Close() }()

	if err := worker.pushWechatDailySummary(ctx); err != nil {
		t.Fatalf("pushWechatDailySummary error: %v", err)
	}
	if webhookCalls.Load() != 1 {
		t.Fatalf("expected one webhook call, got %d", webhookCalls.Load())
	}

	logs, err := store.ListAuditLogs(ctx, 10, user.ID, "wechat.daily_push")
	if err != nil {
		t.Fatalf("ListAuditLogs error: %v", err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0].DetailJSON, "AI") {
		t.Fatalf("unexpected audit logs: %+v", logs)
	}
}
