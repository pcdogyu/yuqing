package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestClosingRepairSessions(t *testing.T) {
	calls := make(chan string, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/a-stock/recommendations":
			snapshot := model.AStockRecommendationSnapshot{
				Found:               true,
				RecommendationsJSON: `[{"Code":"688728"}]`,
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": snapshot})
		case "/internal/a-stock/backtests/repair-closes":
			calls <- q.Get("date") + "/" + q.Get("period") + "/" + q.Get("fund") + "/" + q.Get("sessions")
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	worker := NewWorker(config.Config{ContentURL: server.URL, GatewayWebURL: server.URL, HTTPTimeout: time.Second})
	now := time.Date(2026, 12, 31, 16, 20, 0, 0, aStockLocation())
	if err := worker.repairAStockCloses(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	close(calls)
	seen := map[string]bool{}
	for call := range calls {
		seen[call] = true
	}
	for _, want := range []string{
		"2026-12-29/afternoon/1/2026-12-29,2026-12-30,2026-12-31",
		"2026-12-29/afternoon/0/2026-12-29,2026-12-30,2026-12-31",
		"2026-12-23/evening/1/2026-12-24,2026-12-25,2026-12-28,2026-12-29,2026-12-30,2026-12-31",
	} {
		if !seen[want] {
			t.Errorf("missing %s", want)
		}
	}
}
