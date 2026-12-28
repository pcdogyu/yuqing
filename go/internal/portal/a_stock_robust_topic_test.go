package portal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func aStockPMTopicTestContext() *aStockContext {
	ctx := &aStockContext{Period: "afternoon", robustAuditHotspots: map[string][]string{}}
	for i, code := range []string{"600001", "600002", "600003", "600004", "600005"} {
		candidate := aStockMarketCandidate{Code: code, Name: "甲公司"}
		rec := aStockRecommendation{Code: code, Name: candidate.Name, ScoreBreakdown: []aStockRecommendationScoreComponent{
			{Label: "新闻热度", Detail: "证据新闻 41 条", Score: 492},
			{Label: "热点关键词", Detail: "命中关键词 5 个", Score: 20},
			{Label: "负面新闻", Detail: "负面新闻 2 条，情绪扣分 30", Score: -30},
			{Label: "个股证据", Detail: "有效证据 0 条 / 总证据 0 条"},
		}}
		ctx.robustAuditHotspots[code] = nil
		switch i {
		case 0:
			rec.Hotspot = "金融"
			ctx.robustAuditHotspots[code] = []string{"金融", "消费电子"}
		case 1, 2:
			ctx.robustAuditHotspots[code] = []string{"金融"}
		default:
			candidate.Sources = []string{aStockCandidateSourceSector}
		}
		ctx.CandidateAuditCandidates = append(ctx.CandidateAuditCandidates, candidate)
		ctx.CandidateAuditScored = append(ctx.CandidateAuditScored, rec)
	}
	return ctx
}

func TestAStockRobustPMTopics(t *testing.T) {
	ctx := aStockPMTopicTestContext()
	parts := ctx.CandidateAuditScored[0].ScoreBreakdown
	parts[0], parts[1] = parts[1], parts[0]
	parts[0].UnitValue = 999
	parts[3].Score = 50
	want := map[string]string{"600004": "金融", "600005": "金融"}
	if got := aStockRobustPMTopics(ctx); !reflect.DeepEqual(got, want) {
		t.Fatalf("matching audit signatures: got %v, want %v", got, want)
	}
	if ctx.CandidateAuditScored[3].Hotspot != "" || len(ctx.robustAuditHotspots["600004"]) != 0 {
		t.Fatal("modified the original audit")
	}
	ctx.robustAuditHotspots["600005"] = []string{"金融", "科技"}
	if got := aStockRobustPMTopics(ctx); len(got) != 1 || got["600004"] != "金融" {
		t.Fatalf("ambiguous original was inferred: %v", got)
	}
	ctx.CandidateAuditCandidates[3].Sources = []string{aStockCandidateSourceFund}
	if got := aStockRobustPMTopics(ctx); len(got) != 0 {
		t.Fatalf("non-sector candidate was inferred: %v", got)
	}
}

func TestAStockRobustPMTopicsRefuseAmbiguity(t *testing.T) {
	for name, mutate := range map[string]func(*aStockContext){
		"morning":              func(c *aStockContext) { c.Period = "morning" },
		"missing audit list":   func(c *aStockContext) { delete(c.robustAuditHotspots, "600001") },
		"two votes":            func(c *aStockContext) { c.robustAuditHotspots["600003"] = nil },
		"one conflicting vote": func(c *aStockContext) { c.CandidateAuditScored[4].Hotspot = "科技" },
		"duplicate code":       func(c *aStockContext) { c.CandidateAuditScored[2].Code = "600002" },
		"different score":      func(c *aStockContext) { c.CandidateAuditScored[0].ScoreBreakdown[2].Score-- },
		"different detail":     func(c *aStockContext) { c.CandidateAuditScored[0].ScoreBreakdown[1].Detail += " " },
		"missing component": func(c *aStockContext) {
			c.CandidateAuditScored[0].ScoreBreakdown = c.CandidateAuditScored[0].ScoreBreakdown[1:]
		},
		"duplicate component": func(c *aStockContext) {
			p := c.CandidateAuditScored[0].ScoreBreakdown
			c.CandidateAuditScored[0].ScoreBreakdown = append(p, p[1])
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := aStockPMTopicTestContext()
			mutate(ctx)
			if got := aStockRobustPMTopics(ctx); len(got) != 0 {
				t.Fatalf("invalid topic inference: %v", got)
			}
		})
	}
}

func TestAStockRobustPMTopicNewsVeto(t *testing.T) {
	ctx := aStockPMTopicTestContext()
	rec, stock := ctx.CandidateAuditScored[3], ctx.CandidateAuditCandidates[3]
	screen := aStockRobustNews{articles: []aStockRiskArticle{{id: 1, title: "银行板块走弱"}}}
	topics := screen.visibleHotspots([]aStockHotspot{{Name: "金融", MatchedItems: []model.Item{{ID: 1}}}})
	if screen.veto(rec, stock, topics) == "" {
		t.Fatal("unknown original was not blocked")
	}
	rec.Hotspot = aStockRobustPMTopics(ctx)[stock.Code]
	if reason := screen.veto(rec, stock, topics); reason != "" {
		t.Fatal(reason)
	}
	original := rec.ScoreBreakdown[2].Detail
	for _, malformed := range []string{"负面新闻 0 条", "负面新闻 01 条", "负面新闻 +1 条", "负面新闻"} {
		rec.ScoreBreakdown[2].Detail = malformed
		if screen.veto(rec, stock, topics) == "" {
			t.Fatalf("accepted malformed negative count: %s", malformed)
		}
	}
	rec.ScoreBreakdown[2].Detail = original
	if screen.veto(rec, stock, nil) == "" {
		t.Fatal("allowed missing visible topic")
	}
	direct := []aStockHotspot{{Name: "金融", MatchedItems: []model.Item{{TagFlags: "SH600004"}}}}
	if screen.veto(rec, stock, direct) == "" {
		t.Fatal("allowed direct issuer tag")
	}
	for title, want := range map[string]string{"甲公司跌停": "风险待核实", "甲公司被立案调查": "实质性利空"} {
		risky := aStockRobustNews{articles: []aStockRiskArticle{{id: 2, title: title}}}
		if reason := risky.veto(rec, stock, topics); !strings.Contains(reason, want) {
			t.Fatalf("%s: %s", title, reason)
		}
	}
	news := stock
	news.Sources = []string{aStockCandidateSourceSector, aStockCandidateSourceNews}
	if screen.veto(rec, news, topics) == "" {
		t.Fatal("allowed direct news candidate")
	}
	rec.ScoreBreakdown[3].Detail = "有效证据 0 条 / 总证据 1 条"
	if screen.veto(rec, stock, topics) == "" {
		t.Fatal("allowed weak issuer evidence")
	}
	rec.ScoreBreakdown[3].Detail = ""
	if screen.veto(rec, stock, topics) == "" {
		t.Fatal("treated missing evidence as zero")
	}
}

// Exercise audit loading, flow and quote joins, topic resolution, isolated
// corporate-action failure, reservation and publication in one PM window.
func TestAStockRobustPMTopicPublishIsolated(t *testing.T) {
	const period = "afternoon"
	signal, entry := aStockRobustClock(period)
	now, err := time.ParseInLocation("2006-01-02 15:04", aStockRobustStart+" "+signal, aStockLocation())
	if err != nil {
		t.Fatal(err)
	}
	setAStockNowForTest(t, now)
	t.Setenv("YUQING_ASTOCK_ROLLING_FILE", filepath.Join(t.TempDir(), "state.json"))
	prev := now.AddDate(0, 0, -1)
	prevDate := prev.Format("2006-01-02")
	observed := now.Add(-time.Hour)
	report := model.Item{ID: 71, Title: "银行板块承压", PublishTime: observed.Format(time.RFC3339), CapturedAt: observed, CreatedAt: observed, UpdatedAt: observed}
	run := model.AStockRecommendationCandidateAuditRun{StrategyDate: aStockRobustStart, Period: period, Phase: "preopen", CreatedAt: now.Add(-time.Minute)}
	fixture := aStockPMTopicTestContext()
	// Identical scores and prices: auction amount ranks 01, 04, 02, 03.
	// 01 is isolated; 04 is the only unlabeled sector constituent.
	auction := []float64{4e7, 2e7, 1e7, 3e7}
	flows := model.AStockStockFundFlowListResult{Date: prevDate, Indicator: "5日"}
	for i, rec := range fixture.CandidateAuditScored[:4] {
		breakdown, err := json.Marshal(rec.ScoreBreakdown)
		if err != nil {
			t.Fatal(err)
		}
		run.Items = append(run.Items, model.AStockRecommendationCandidateAuditItem{
			Code: rec.Code, Name: fmt.Sprintf("测试股份%d", i+1), ExitStage: "negative_no_evidence",
			Sources: fixture.CandidateAuditCandidates[i].Sources, Hotspots: fixture.robustAuditHotspots[rec.Code],
			MatchedHotspot: rec.Hotspot, AuctionAmount: auction[i], ScoreBreakdown: string(breakdown),
		})
		flows.Items = append(flows.Items, model.AStockStockFundFlow{Code: rec.Code, TradeDate: prevDate, Indicator: "5日", MainNetInflow: 1e7, FetchedAt: prev})
	}
	run.ValidCandidateCount = len(run.Items)
	flows.Total = len(flows.Items)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" {
			t.Errorf("unexpected write: %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendation-candidate-audits":
			writeEnvelope(w, 200, "ok", map[string]any{"found": true, "run": run})
		case "/api/v1/a-stock/stock-fund-flows":
			if q.Get("date") != prevDate {
				t.Error("unexpected flow date")
			}
			writeEnvelope(w, 200, "ok", flows)
		case "/api/v1/a-stock/sector-constituents":
			board := model.AStockSectorConstituentListResult{SectorType: q.Get("sector_type"), SectorName: q.Get("sector_name")}
			if board.SectorName == "银行" {
				for i := 0; i <= 10; i++ {
					board.Items = append(board.Items, model.AStockSectorConstituent{Code: fmt.Sprintf("600%03d", i), CreatedAt: prev, UpdatedAt: prev, FetchedAt: prev})
				}
			}
			board.Total = len(board.Items)
			writeEnvelope(w, 200, "ok", board)
		case "/api/v1/a-stock/recommendation-latest-dates":
			writeEnvelope(w, 200, "ok", model.AStockRecommendationLatestDateListResult{StrategyDate: aStockRobustStart, Period: period})
		case "/api/a-stock/dividend-events":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(aStockDividendEventResult{
				Date: aStockRobustStart, CheckedCodes: []string{"600002", "600003", "600004"}, FailedCodes: []string{"600001"},
				Warning: "stock_dividend_cninfo 600001: timeout",
			})
		case "/api/v1/articles":
			writeEnvelope(w, 200, "ok", model.ItemListResult{Page: 1, Total: 1, Items: []model.Item{report}})
		default:
			writeEnvelope(w, 200, "ok", map[string]any{})
		}
	}))
	defer upstream.Close()
	srv := NewServer(config.Config{ContentURL: upstream.URL, AStockAuctionURL: upstream.URL, HTTPTimeout: 5 * time.Second})
	m := aStockRobustMarket{Date: aStockRobustStart, SignalTime: signal, PrevDate: prevDate, Signal: aStockRobustSignal{Market: -.4, Intraday: .2}}
	for i := 20; i >= 0; i-- {
		m.Dates = append(m.Dates, now.AddDate(0, 0, -i).Format("2006-01-02"))
	}
	key, _ := srv.robustQuotes.window(m.Date, signal)
	srv.robustQuotes.market = m
	for i := 0; i <= 10; i++ {
		srv.robustQuotes.savePrice(key, fmt.Sprintf("600%03d", i), aStockRobustPrices{open: 99, sessionOpen: 99, now: 100, prev: 99, prior5: 105})
	}
	ctx := newAStockBaseContext(m.Date, period, 1, false, false, false, false, "final")
	ctx.Hotspots = []aStockHotspot{{Name: "金融", MatchedItems: []model.Item{report}}}
	_, day, err := srv.selectAStockRobust(&ctx, newAStockRequestCache())
	if err != nil {
		t.Fatal(err)
	}
	if ctx.GeneratedRecommendationCount != 1 || len(ctx.Recommendations) != 1 {
		t.Fatalf("expected one PM slot left vacant: %s %+v", ctx.BacktestStatus, ctx.CandidateAuditExits)
	}
	winner := ctx.Recommendations[0]
	if winner.Code != "600004" || winner.Hotspot != "金融" || winner.EntryTime != entry || !strings.Contains(winner.Reason, "同批题材复核通过") {
		t.Fatalf("wrong published recovery: %+v", winner)
	}
	if ctx.CandidateAuditExits["600001"].Stage != "event_isolated" || ctx.CandidateAuditExits["600002"].Reason != "ranking" ||
		!strings.Contains(ctx.BacktestStatus, "留空 1") || ctx.CandidateAuditScored[3].Hotspot != "" {
		t.Fatalf("reservation or original audit changed: %s %+v", ctx.BacktestStatus, ctx.CandidateAuditExits)
	}
	if picks := day.Shadows["guarded"]; len(picks) != 1 || picks[0].Code != winner.Code {
		t.Fatalf("unexpected shadow reservations: %+v", day.Shadows)
	}
}
