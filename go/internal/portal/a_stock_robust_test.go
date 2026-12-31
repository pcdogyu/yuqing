package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestRobustPublicationWindows(t *testing.T) {
	if aStockRobustActive("2026-12-28", "morning") || aStockRobustActive(aStockRobustStart, "evening") || !aStockRobustActive(aStockRobustStart, "afternoon") {
		t.Fatal("cutover")
	}
	for _, c := range []struct {
		period, clock string
		want          bool
	}{
		{"morning", "09:20:00", false}, {"morning", "09:26:59", false}, {"morning", "09:27:00", true},
		{"morning", "09:29:59", true}, {"morning", "09:30:00", false}, {"morning", "09:32:00", false},
		{"afternoon", "12:57:00", false}, {"afternoon", "13:14:59", false}, {"afternoon", "13:15:15", true}, {"afternoon", "13:30:00", false},
	} {
		now, _ := time.ParseInLocation("2006-01-02 15:04:05", aStockRobustStart+" "+c.clock, aStockLocation())
		if aStockRobustWindow(aStockRobustStart, c.period, now.UTC()) != c.want || aStockRobustWindow("2026-12-30", c.period, now) {
			t.Fatal(c)
		}
		if c.period == "afternoon" {
			win, active := aStockPreopenPopupWindowForNow(now)
			if active != c.want || active && win.Period != c.period {
				t.Fatal(c, win)
			}
		}
	}
}

func TestRobustAuditAndReason(t *testing.T) {
	cutoff, _ := time.ParseInLocation("2006-01-02 15:04", aStockRobustStart+" 13:15", aStockLocation())
	ctx := newAStockBaseContext(aStockRobustStart, "afternoon", 1, false, false, false, false, "final")
	parts, _ := json.Marshal([]aStockRecommendationScoreComponent{
		{Label: "个股证据", Detail: "有效证据 3 条 / 总证据 5 条", Score: 1, Factor: "emotion"},
		{Label: "热度", Score: 308, Factor: "emotion"},
		{Label: "其他", Score: 40, Factor: "sector"},
	})
	run := model.AStockRecommendationCandidateAuditRun{StrategyDate: ctx.Date, Period: ctx.Period, Phase: "preopen", CreatedAt: cutoff, ValidCandidateCount: 1,
		Items: []model.AStockRecommendationCandidateAuditItem{{Code: "600001", Name: "测试股份", Status: "not_selected", MatchedHotspot: "电子", ExitStage: "ranking", ScoreBreakdown: string(parts)}}}
	if aStockRobustAudit(&ctx, run, cutoff) == nil {
		t.Fatal("accepted late audit")
	}
	run.CreatedAt = cutoff.Add(-time.Minute)
	if err := aStockRobustAudit(&ctx, run, cutoff); err != nil {
		t.Fatal(err)
	}
	rows, codes := aStockRobustCandidates(&ctx)
	if len(codes) != 1 {
		t.Fatalf("missing: %+v", rows)
	}
	r := rows[codes[0]].row
	if r.Emotion != 300 || r.Evidence != 3 {
		t.Fatal(r)
	}
	r.Flow5, r.Ret5, r.Breadth = 2e7, -3, 51
	result := aStockRobustResult{Branch: "trend", Selected: []aStockRobustPick{{r, .0125}}}
	aStockRobustPublish(&ctx, aStockRobustMarket{}, result, "guarded")
	rec := ctx.Recommendations[0]
	if rec.StrategyKey != model.AStockRobustV2Strategy || !strings.Contains(rec.Reason, "1.25%") || rec.Hotspot != "电子" || rec.EntryTime != "13:15" {
		t.Fatal(rec)
	}
	saved := aStockRecommendationsToSelectionItems(ctx.Recommendations, ctx.Date, ctx.Period)
	again := aStockRecommendationSelectionsToRecommendations(saved, ctx.Period)
	if len(again) != 1 || again[0].Reason != rec.Reason || again[0].EntryTime != "13:15" {
		t.Fatal(saved)
	}
	var b strings.Builder
	writeAStockRecommendationReasonCell(&b, rec)
	if !strings.Contains(b.String(), "1.25%") {
		t.Fatal(b.String())
	}
}

func TestRobustLedgerSettlementAndRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	t.Setenv("YUQING_ASTOCK_ROLLING_FILE", path)
	var l aStockRobustLedger
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, aStockLocation())
	var dates []string
	for i := 0; i < 32; i++ {
		dates = append(dates, start.AddDate(0, 0, i).Format("2006-01-02"))
	}
	m := aStockRobustMarket{Date: dates[31], PrevDate: dates[30], Dates: dates}
	for i := 0; i < 31; i++ {
		l = append(l, aStockRobustSession{Date: dates[i], Period: "morning", Defense: "guarded", Shadows: map[string][]aStockRobustReservation{
			"relative": {{Code: fmt.Sprintf("%06d", i+1), Previous: 10}},
		}})
	}
	if p, d := l[:30].window(m, "morning"); p != "guarded" || len(d) != 0 {
		t.Fatal(p, d)
	}
	_, d := l.window(m, "morning")
	if len(d) != 30 || d[29] != dates[29] {
		t.Fatal(d)
	}
	n := 0
	reader := func(_ context.Context, code string, _ int) (map[string]aStockRobustBar, error) {
		if code == "000031" {
			t.Fatal("T+1 not settled")
		}
		i := n
		n++
		return map[string]aStockRobustBar{dates[i] + " 09:45": {Open: 10}, dates[i] + " 10:00": {Open: 10}, dates[i] + " 15:00": {Close: 10}, dates[i+1] + " 15:00": {Close: 10.2}}, nil
	}
	defense, err := l.choose(context.Background(), m, "morning", reader)
	if defense != "relative" || err != nil || n != 30 {
		t.Fatal(defense, err, n)
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("read-only scoring wrote the ledger")
	}
	current := aStockRobustSession{Date: m.Date, Period: "morning", Defense: defense}
	if err := l.save(current); err != nil {
		t.Fatal(err)
	}
	l, err = readAStockRobustLedger()
	if err != nil || len(l) != 32 {
		t.Fatal(len(l), err)
	}
	if p, d := l.window(m, "afternoon"); p != "relative" || d != nil {
		t.Fatal(p, d)
	}
	if err := l.save(current); err != nil {
		t.Fatal(err)
	}
	again, err := readAStockRobustLedger()
	if err != nil || !reflect.DeepEqual(l, again) {
		t.Fatal(err)
	}
	if _, ok := aStockRobustFill(11, 10, 12, .2, "600001"); ok {
		t.Fatal("limit-up fill")
	}
}

func TestRobustNoLatePublish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	t.Setenv("YUQING_ASTOCK_ROLLING_FILE", path)
	s := new(Server)
	ctx := newAStockBaseContext("2020-03-12", "morning", 1, false, false, false, false, "final")
	result := s.runAStockRobust(ctx, newAStockRequestCache(), true, true, true)
	if len(result.Recommendations) > 0 || !strings.Contains(result.BacktestStatus, aStockRobustLabel) {
		t.Fatal(result.BacktestStatus)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("late job must not consume a slot")
	}
}

// Exercise the full data joins with point-in-time quotes already in the cache.
// No test may depend on the network or on the operator's real rolling file.
func TestRobustProductionInputs(t *testing.T) {
	for _, period := range []string{"morning", "afternoon"} {
		t.Run(period, func(t *testing.T) {
			signal, _ := aStockRobustClock(period)
			now, _ := time.ParseInLocation("2006-01-02 15:04", aStockRobustStart+" "+signal, aStockLocation())
			setAStockNowForTest(t, now)
			t.Setenv("YUQING_ASTOCK_ROLLING_FILE", filepath.Join(t.TempDir(), "state.json"))
			prev := now.AddDate(0, 0, -1)
			captured := now.Add(-time.Minute)
			date := prev.Format("2006-01-02")
			parts, _ := json.Marshal([]aStockRecommendationScoreComponent{{Factor: "emotion", Label: "个股证据", Score: 50, Detail: "有效证据 3 条 / 总证据 3 条"}})
			code := "600000"
			seenAuction := false
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method != "GET" {
					t.Errorf("simulation wrote %s", r.URL.Path)
				}
				switch r.URL.Path {
				case "/api/v1/a-stock/recommendation-candidate-audits":
					run := model.AStockRecommendationCandidateAuditRun{StrategyDate: aStockRobustStart, Period: period, Phase: "preopen", CreatedAt: captured, ValidCandidateCount: 1,
						Items: []model.AStockRecommendationCandidateAuditItem{{Code: code, Name: "浦发银行", ExitStage: "ranking", ScoreBreakdown: string(parts)}}}
					writeEnvelope(w, 200, "ok", map[string]any{"found": true, "run": run})
				case "/api/v1/a-stock/auction":
					seenAuction = true
					if period != "morning" || q.Get("capture_slot") != "0925" {
						t.Error("wrong auction source")
					}
					quote := model.AStockAuctionAmount{TradeDate: aStockRobustStart, CaptureSlot: "0925", Code: code, AuctionAmount: 1e7, AuctionPrice: 100.5, FetchedAt: captured, CreatedAt: captured, UpdatedAt: captured}
					writeEnvelope(w, 200, "ok", model.AStockAuctionListResult{Date: aStockRobustStart, CaptureSlot: "0925", Total: 1, Items: []model.AStockAuctionAmount{quote}})
				case "/api/v1/a-stock/stock-fund-flows":
					if q.Get("date") != date {
						t.Error("lookahead in flows")
					}
					writeEnvelope(w, 200, "ok", model.AStockStockFundFlowListResult{Date: date, Indicator: "5日", Total: 1, Items: []model.AStockStockFundFlow{{Code: code, TradeDate: date, Indicator: "5日", MainNetInflow: 1e7, FetchedAt: prev}}})
				case "/api/v1/a-stock/sector-constituents":
					resp := model.AStockSectorConstituentListResult{SectorType: q.Get("sector_type"), SectorName: q.Get("sector_name")}
					if resp.SectorName == "银行" {
						for i := 0; i <= 10; i++ {
							resp.Items = append(resp.Items, model.AStockSectorConstituent{Code: fmt.Sprintf("600%03d", i), CreatedAt: prev, UpdatedAt: prev, FetchedAt: prev})
						}
					}
					resp.Total = len(resp.Items)
					writeEnvelope(w, 200, "ok", resp)
				case "/api/v1/a-stock/recommendation-latest-dates":
					writeEnvelope(w, 200, "ok", model.AStockRecommendationLatestDateListResult{StrategyDate: aStockRobustStart, Period: period})
				case "/api/a-stock/dividend-events":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(aStockDividendEventResult{Date: aStockRobustStart})
				case "/api/v1/articles":
					item := model.Item{ID: 1, Title: "行业动态", PublishTime: captured.Format(time.RFC3339), CapturedAt: captured, CreatedAt: captured, UpdatedAt: captured}
					writeEnvelope(w, 200, "ok", model.ItemListResult{Page: 1, Total: 1, Items: []model.Item{item}})
				default:
					writeEnvelope(w, 200, "ok", map[string]any{})
				}
			}))
			defer upstream.Close()
			s := NewServer(config.Config{ContentURL: upstream.URL, AStockAuctionURL: upstream.URL, HTTPTimeout: time.Second * 5})
			m := aStockRobustMarket{Date: aStockRobustStart, SignalTime: signal, PrevDate: date, Signal: aStockRobustSignal{Market: -.4, Intraday: .2}}
			for i := 20; i >= 0; i-- {
				m.Dates = append(m.Dates, now.AddDate(0, 0, -i).Format("2006-01-02"))
			}
			key, _ := s.robustQuotes.window(m.Date, signal)
			s.robustQuotes.market = m
			for i := 0; i <= 10; i++ {
				s.robustQuotes.savePrice(key, fmt.Sprintf("600%03d", i), aStockRobustPrices{open: 99, sessionOpen: 99, now: 100, prev: 99, prior5: 105, preopen: period == "morning"})
			}
			ctx := newAStockBaseContext(m.Date, period, 1, false, false, false, false, "final")
			_, day, err := s.selectAStockRobust(&ctx, newAStockRequestCache())
			if err != nil || len(ctx.Recommendations) != 1 || len(day.Shadows["guarded"]) != 1 || day.Shadows["guarded"][0].Previous <= 0 || seenAuction != (period == "morning") {
				t.Fatalf("err=%v status=%s day=%+v", err, ctx.BacktestStatus, day)
			}
		})
	}
}
