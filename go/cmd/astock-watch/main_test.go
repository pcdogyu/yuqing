package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestConfirmedCountsIgnoreWrongDayAndLaterSlot(t *testing.T) {
	p := filepath.Join(t.TempDir(), "service.out.log")
	log := "opening 2026-12-31 confirm=True elapsed=3s {'valid': 5117, 'universe': 5565, 'missing': 0, 'inactive': 348}\n" +
		"opening 2026-12-31 confirm=False elapsed=4s {'valid': 5160, 'universe': 5565, 'missing': 0, 'inactive': 348}\n"
	if err := os.WriteFile(p, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	got := confirmedCounts("2026-12-31", []string{p})
	if got["valid"] != 5117 || got["inactive"] != 348 || confirmedCounts("2026-12-30", []string{p}) != nil {
		t.Fatal(got)
	}
}

func TestAfternoonDeadlines(t *testing.T) {
	w := newWatch("2026-12-31", "afternoon", "")
	for _, tc := range []struct {
		key, start, finish, status string
		fail                       bool
	}{
		{"preopen", "12:57:00", "13:10:29", "success", false},
		{"preopen", "12:57:00", "13:14:31", "success", true},
		{"trigger", "13:15:15", "13:17:15", "failed", true},
		{"trigger", "13:15:17", "13:15:45", "success", true},
		{"refresh", "13:35:00", "13:35:25", "success", false},
		{"refresh", "13:35:00", "13:37:00", "failed", true},
	} {
		if _, bad := w.timing(tc.key, w.at(tc.start), w.at(tc.finish), tc.status); bad != tc.fail {
			t.Fatal(tc)
		}
	}
	w.deadlines(w.at("13:14:49"))
	if w.Errors != 0 {
		t.Fatal(w.Seen)
	}
	w.deadlines(w.at("13:18:05"))
	w.deadlines(w.at("13:18:06"))
	if w.Errors != 2 || !w.has("overdue-preopen") || !w.has("overdue-trigger") {
		t.Fatal(w.Seen)
	}
	w.Locked = []string{"600000"}
	w.deadlines(w.at("13:38:00"))
	if !w.has("overdue-refresh") || !w.has("refresh-snapshot") {
		t.Fatal(w.Seen)
	}
}

func TestTimeoutStillCountsAsObserved(t *testing.T) {
	w := newWatch("2026-12-31", "afternoon", "")
	end := w.signal.Add(120 * time.Second)
	stub(t, func(r *http.Request) any {
		return []model.TaskRun{{ID: 7, TaskName: "a-stock-afternoon-recommendation", StartedAt: w.signal, FinishedAt: &end, Status: "failed", Message: "context deadline exceeded"}}
	})
	w.tasks(end)
	w.tasks(end)
	w.deadlines(w.at("13:18:05"))
	if !strings.Contains(w.Seen["trigger"], "超时") || w.has("overdue-trigger") || w.Errors != 2 {
		t.Fatal(w.Seen)
	}
}

func TestOpeningAttemptsAndRecoveryWindow(t *testing.T) {
	w := newWatch("2027-01-04", "morning", "")
	w.python = "python.exe"
	w.openingLog("opening reference day=2026-12-31 prior=2026-12-30 count=5017 attempt=1 elapsed=0.3s\n")
	if w.has("reference-performance") {
		t.Fatal("wrong day")
	}
	log := "opening reference day=2027-01-04 attempt=1 error=TimeoutError retry_in=0.50s\r\n" +
		"opening reference day=2027-01-04 prior=2026-12-31 count=5017 attempt=2 elapsed=8.744s\r\n"
	w.openingLog(log)
	w.openingLog(log)
	if w.Errors != 1 || !strings.Contains(w.Seen["reference-performance"], "8.744") || !strings.Contains(w.Seen["reference-retry"], "TimeoutError") {
		t.Fatal(w.Seen)
	}
	if w.canRepairReference(w.at("09:21:59")) || !w.canRepairReference(w.at("09:22:00")) || w.canRepairReference(w.at("09:23:40")) || w.canRepairReference(w.at("09:25:00")) {
		t.Fatal("recovery window")
	}
	w.note("repair-reference", "started", true)
	if w.canRepairReference(w.at("09:22:01")) {
		t.Fatal("duplicate repair")
	}
}

func TestCaptureMismatchEvenWhenCountsAgree(t *testing.T) {
	w := newWatch("2027-01-04", "morning", "")
	names := make([]map[string]string, 5000)
	codes := map[string]bool{}
	for i := range names {
		code := fmt.Sprint(600000 + i)
		names[i] = map[string]string{"code": code}
		if i != 4999 {
			codes[code] = true
		}
	}
	body := map[string]any{"date": w.day, "fetched_at": w.at("09:25:05"), "code_names": names, "items": names[:4999], "collection": map[string]int{"universe": 5000, "valid": 4999, "inactive": 1, "missing": 0}}
	raw, _ := json.Marshal(body)
	if ok, msg := w.matchCapture(raw, codes, 4999); !ok {
		t.Fatal(msg)
	}
	delete(codes, "600000")
	codes["604999"] = true
	if ok, _ := w.matchCapture(raw, codes, 4999); ok {
		t.Fatal("replaced symbol")
	}
}

func TestMissingNewsDoesNotPassAsPause(t *testing.T) {
	w := newWatch("2027-01-04", "afternoon", "")
	w.review("回调分层 v2 · 暂停 · 新闻复核分页不完整，第 1 页", nil)
	if w.Errors != 1 || !strings.Contains(w.Seen["review"], "新闻复核") {
		t.Fatal(w.Seen)
	}
}

func TestBootScope(t *testing.T) {
	w := newWatch("2026-12-29", "boot", "")
	start, end := w.at("00:00:00"), w.at("13:45:00")
	if w.bootWindow(start.Add(-time.Second)) || !w.bootWindow(start) ||
		!w.bootWindow(end.Add(-time.Second)) || w.bootWindow(end) || w.bootWindow(start.Add(24*time.Hour)) {
		t.Fatal("wrong cold start date or cutoff")
	}
	targets := bootTargets()
	if len(targets) != 10 || len(services) != 4 || targets["auth-service"] != 8081 || services["auth-service"] != 0 {
		t.Fatal("incorrect recovery scope")
	}
	for name, port := range services {
		if targets[name] != port {
			t.Fatalf("wrong boot port for %s", name)
		}
	}
}

func TestAuctionCutoff(t *testing.T) {
	w := newWatch("2026-12-29", "morning", "")
	start := w.signal.Add(-time.Minute)
	row := model.AStockAuctionAmount{TradeDate: w.day, CaptureSlot: "0925", AuctionPrice: 5, AuctionAmount: 1e6, Code: "600000", CreatedAt: start, UpdatedAt: start, FetchedAt: start}
	p := model.AStockAuctionListResult{Date: w.day, CaptureSlot: "0925", Total: 1, Items: []model.AStockAuctionAmount{row}}
	ref := map[string]bool{row.Code: true}
	if msg, bad := w.checkAuction(p, ref); bad {
		t.Fatal(msg)
	}
	for _, name := range []string{"wrong-slot", "late", "stale", "duplicate", "no-volume", "incomplete"} {
		q := p
		q.Items = []model.AStockAuctionAmount{row}
		switch name {
		case "wrong-slot":
			q.Items[0].CaptureSlot = "0929"
		case "late":
			q.Items[0].UpdatedAt = w.signal.Add(time.Second)
		case "stale":
			q.Items[0].FetchedAt = w.signal.Add(-3 * time.Minute)
		case "duplicate":
			q.Items = append(q.Items, row)
			q.Total++
		case "no-volume":
			q.Items[0].AuctionAmount = 0
		case "incomplete":
			q.Total++
		}
		if _, bad := w.checkAuction(q, ref); !bad {
			t.Fatal(name)
		}
	}
}
func TestTopicConsensus(t *testing.T) {
	var a model.AStockRecommendationCandidateAuditRun
	for i := 0; i <= 3; i++ {
		r := model.AStockRecommendationCandidateAuditItem{Code: fmt.Sprint(600000 + i), MatchedHotspot: "银行", ScoreBreakdown: `[{"Label":"负面新闻","Score":-20,"Detail":"两条"},{"Label":"新闻热度","Score":5},{"Label":"热点关键词","Score":8}]`}
		if i == 0 {
			r.MatchedHotspot = ""
			r.Sources = []string{"热点板块成分股"}
		}
		a.Items = append(a.Items, r)
	}
	if !votes(a, "600000", "银行") {
		t.Fatal("unanimous")
	}
	a.Items[1].MatchedHotspot = "其他"
	if votes(a, "600000", "银行") {
		t.Fatal("conflict")
	}
	a.Items[1].MatchedHotspot = "银行"
	a.Items[1].ScoreBreakdown = strings.Replace(a.Items[1].ScoreBreakdown, "两条", "三条", 1)
	if votes(a, "600000", "银行") {
		t.Fatal("detail mismatch")
	}
}

type fakeTransport func(*http.Request) any

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	result := f(r)
	if r.URL.Path != "/healthz" {
		result = map[string]any{"data": result}
	}
	raw, _ := json.Marshal(result)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
}
func TestAdapterHealthWithoutDataEnvelope(t *testing.T) {
	h := map[string]string{"status": "ok", "opening_reference": "single-query-v1"}
	stub(t, func(*http.Request) any { return h })
	if err := checkAdapter(); err != nil {
		t.Fatal(err)
	}
	h["status"] = "degraded"
	if checkAdapter() == nil {
		t.Fatal("unhealthy adapter accepted")
	}
}
func stub(t *testing.T, f fakeTransport) {
	old := client.Transport
	client.Transport = f
	t.Cleanup(func() { client.Transport = old })
}
func TestDeadlineAndReplacedList(t *testing.T) {
	w := newWatch("2026-12-29", "morning", "")
	d := w.deadline
	current := "600000"
	stub(t, func(r *http.Request) any {
		if r.Method != "GET" {
			t.Fatal("must not trigger selection")
		}
		if strings.HasSuffix(r.URL.Path, "selections") {
			return model.AStockRecommendationSelectionListResult{Found: true, StrategyDate: w.day, Period: w.period, UpdatedAt: d, Items: []model.AStockRecommendationSelection{{Code: current}}}
		}
		return model.AStockRecommendationSnapshot{StrategyDate: w.day, Period: w.period, Found: true, CreatedAt: d, UpdatedAt: d, BacktestStatus: "回调分层 v2 09:27", RecommendationsJSON: fmt.Sprintf(`[{"Code":"%s","Reason":"信号 09:27"}]`, current)}
	})
	w.publication(d)
	if w.Errors != 2 {
		t.Fatal(w.Seen, w.Errors)
	}
	current = "600001"
	w.publication(w.refresh)
	if !w.has("changed") {
		t.Fatal("replaced roster")
	}
}
func TestPauseIsNotFailure(t *testing.T) {
	w := newWatch("2026-12-29", "afternoon", "")
	stub(t, func(r *http.Request) any {
		if strings.HasSuffix(r.URL.Path, "selections") {
			return model.AStockRecommendationSelectionListResult{}
		}
		return model.AStockRecommendationSnapshot{Found: true, StrategyDate: w.day, Period: w.period, CreatedAt: w.signal, BacktestStatus: "回调分层 v2 · 13:15 暂停 · 行情过弱", RecommendationsJSON: "[]"}
	})
	w.publication(w.signal)
	if w.Errors != 0 || !w.has("review") {
		t.Fatal(w.Seen)
	}
}
func TestIsolation(t *testing.T) {
	w := newWatch("2026-12-29", "afternoon", "")
	stub(t, func(r *http.Request) any {
		return map[string]any{"found": true, "run": model.AStockRecommendationCandidateAuditRun{StrategyDate: w.day, Period: w.period, Phase: r.URL.Query().Get("phase"), ValidCandidateCount: 1, SelectedCount: 1, Items: []model.AStockRecommendationCandidateAuditItem{{Code: "600002", ExitStage: "event_isolated"}}}}
	})
	w.review("留空 1 · 午盘题材复核通过 0 · 单股异常隔离 1", []pick{{Code: "600002"}})
	if w.Errors != 1 {
		t.Fatal("isolated stock got through")
	}
}
func TestJobEvidence(t *testing.T) {
	w := newWatch("2026-12-29", "morning", "")
	end := w.signal.Add(5 * time.Second)
	stub(t, func(r *http.Request) any {
		return []model.TaskRun{{ID: 5, TaskName: "a-stock-morning-recommendation-preview", StartedAt: w.signal, FinishedAt: &end, Status: "success"}}
	})
	w.tasks(end)
	w.tasks(end)
	if !w.has("trigger") || w.Errors != 0 {
		t.Fatal(w.Seen)
	}
	w.due()
	if !w.has("missing-popup") || !w.has("missing-snapshot") {
		t.Fatal("missing evidence undetected")
	}
}
