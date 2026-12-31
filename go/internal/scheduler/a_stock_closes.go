package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Dates are newest first. An evening pick enters on the next session.
// The two oldest entry dates allow for late bars even after T+5.
func (w *Worker) repairAStockCloses(ctx context.Context, now time.Time) error {
	unlock, err := w.tryLockAStockRecommendationGeneration("a-stock backtest close repair")
	if err != nil {
		return err
	}
	defer unlock()
	now = now.In(aStockLocation())
	date := now.Format("2006-01-02")
	if now.Hour() < 15 {
		date = now.AddDate(0, 0, -1).Format("2006-01-02")
	}
	day, err := w.loadAStockTradingDayStatus(ctx, date)
	if err != nil {
		return err
	}
	if !day.IsTradingDay {
		return jobSkippedError{message: "no closing session on " + date}
	}
	dates, err := w.aStockBacktestRefreshDates(ctx, day, 8)
	if err != nil {
		return err
	}
	if len(dates) < 2 {
		return fmt.Errorf("incomplete closing calendar for %s", date)
	}
	base := strings.TrimRight(strings.TrimSpace(w.cfg.GatewayWebURL), "/")
	var failures []string
	for i := 0; i < len(dates)-1; i++ {
		// Send only completed trading days, ordered T+0 through T+5.
		var sessions []string
		for j := i; j >= 0 && len(sessions) < 6; j-- {
			sessions = append(sessions, dates[j])
		}
		for _, period := range []string{"morning", "afternoon", "evening"} {
			if err := ctx.Err(); err != nil {
				return err
			}
			strategyDate := dates[i]
			if period == "evening" {
				strategyDate = dates[i+1]
			}
			for _, fund := range []bool{true, false} {
				snapshot, err := w.loadAStockRecommendationSnapshotWithExactFilters(ctx, strategyDate, period, true, false, period == "afternoon", false, fund)
				if err == nil {
					if !snapshot.Found || !aStockSnapshotHasRecommendations(snapshot) {
						continue
					}
					resp, postErr := w.crawlClient.R().SetContext(ctx).
						SetQueryParam("date", strategyDate).
						SetQueryParam("period", period).
						SetQueryParam("fund", boolQuery(fund)).
						SetQueryParam("sessions", strings.Join(sessions, ",")).
						Post(base + "/internal/a-stock/backtests/repair-closes")
					err = postErr
					if err == nil && !resp.IsSuccess() {
						err = fmt.Errorf("close repair: %s %s", resp.Status(), strings.TrimSpace(resp.String()))
					}
				}
				if err != nil {
					failures = append(failures, fmt.Sprintf("%s/%s fund=%t: %v", strategyDate, period, fund, err))
				}
			}
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("incomplete A-stock closes: %s", strings.Join(failures, "; "))
	}
	return nil
}
