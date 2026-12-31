package portal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Only update the backtest columns of a persisted selection. In particular,
// never rerun selection or replace its news, ranking or entry price.
func (s *Server) handleAStockCloseRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	date, period := q.Get("date"), q.Get("period")
	fund := q.Get("fund") == "1"
	sessions := strings.Split(q.Get("sessions"), ",")
	if !validAStockCloseRange(date, period, sessions, aStockNow()) || (q.Get("fund") != "0" && !fund) {
		http.Error(w, "invalid closing sessions", http.StatusBadRequest)
		return
	}
	s.aStockRobustMu.Lock()
	defer s.aStockRobustMu.Unlock()
	snapshot, ok := s.loadAStockRecommendationSnapshotExactWithCache(date, period, false, period == "afternoon", false, fund, nil)
	if !ok || snapshot.StrategyDate != date || snapshot.Period != period || snapshot.FundFlowFilterEnabled != fund ||
		snapshot.IgnoreRecent || snapshot.TodayMarketFilterEnabled || snapshot.LimitUpFilterEnabled != (period == "afternoon") {
		http.Error(w, "snapshot unavailable", http.StatusBadGateway)
		return
	}
	var recs []aStockRecommendation
	var rows []aStockBacktestRow
	if json.Unmarshal([]byte(snapshot.RecommendationsJSON), &recs) != nil ||
		json.Unmarshal([]byte(normalizeAStockSnapshotJSONArray(snapshot.BacktestsJSON)), &rows) != nil {
		http.Error(w, "invalid snapshot", http.StatusBadGateway)
		return
	}
	if len(recs) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	codes := make([]string, 0, len(recs))
	for _, rec := range recs {
		codes = append(codes, normalizeAStockCode(rec.Code))
	}
	// Daily bars only. A live quote without a session date cannot establish
	// a historical close, especially during the following morning's retry.
	var bars []aStockMarketBar
	if endpoint := aStockMarketEndpoint(); endpoint != "" {
		resp, err := s.client.R().SetContext(r.Context()).SetQueryParam("date", sessions[0]).
			SetQueryParam("codes", strings.Join(codes, ",")).Get(endpoint)
		if err == nil && resp.IsSuccess() {
			bars, _ = decodeAStockMarketBars(resp.Body())
		}
	}
	if missing := aStockMissingCloseCodes(codes, sessions, bars); len(missing) > 0 {
		fallback, _ := s.loadEastmoneyAStockBars(sessions[0], missing)
		bars = mergeAStockMarketBars(bars, fallback)
	}
	if missing := aStockMissingCloseCodes(codes, sessions, bars); len(missing) > 0 {
		// A partial response from the primary source is also a failure for
		// these codes. Do not discard the valid bars it did return.
		if fallback, err := s.loadYahooAStockBars(sessions[0], missing); err == nil {
			bars = mergeAStockMarketBars(bars, fallback)
		}
	}
	if len(bars) == 0 {
		http.Error(w, "missing daily bars", http.StatusBadGateway)
		return
	}
	previous := aStockBacktestRowsByCode(rows)
	var needEntry []aStockRecommendation
	for _, rec := range recs {
		if lockedAStockEntry(period, previous[normalizeAStockCode(rec.Code)]) <= 0 {
			needEntry = append(needEntry, rec)
		}
	}
	if len(needEntry) > 0 {
		s.enrichAStockSessionPrices(sessions[0], codes, bars)
		s.enrichAStockRecommendationEntryPrices(sessions[0], period, needEntry, bars)
	}
	grouped := groupAStockMarketBars(bars)
	repaired := make([]aStockBacktestRow, 0, len(recs))
	missing := 0
	for _, rec := range recs {
		code := normalizeAStockCode(rec.Code)
		row, gaps := repairAStockClosingRow(period, rec, previous[code], sessions, grouped[code])
		repaired = append(repaired, row)
		missing += gaps
	}
	raw, err := json.Marshal(repaired)
	if err != nil {
		http.Error(w, "invalid closing data", http.StatusInternalServerError)
		return
	}
	before, _ := json.Marshal(rows)
	if string(raw) != string(before) {
		snapshot.BacktestsJSON = string(raw)
		snapshot.BacktestStatus = formatAStockLockedBacktestStatus(period, repaired)
		resp, err := s.client.R().SetContext(r.Context()).SetBody(snapshot).
			Post(strings.TrimRight(s.cfg.ContentURL, "/") + "/api/v1/internal/a-stock/recommendations")
		if err != nil || !resp.IsSuccess() {
			http.Error(w, "saving closes failed", http.StatusBadGateway)
			return
		}
		s.clearAStockPageCaches(date, sessions[0])
	}
	if missing > 0 {
		http.Error(w, fmt.Sprintf("%d unavailable closing observations", missing), http.StatusUnprocessableEntity)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validAStockCloseRange(date, period string, sessions []string, now time.Time) bool {
	if len(sessions) == 0 || len(sessions) > 6 || normalizeAStockPeriod(period).Key != period {
		return false
	}
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return false
	}
	if period == "evening" {
		if sessions[0] <= date {
			return false
		}
	} else if sessions[0] != date {
		return false
	}
	now = now.In(aStockLocation())
	for i, day := range sessions {
		start, err := time.ParseInLocation("2006-01-02", day, aStockLocation())
		if err != nil || start.Add(15*time.Hour).After(now) || (i > 0 && day <= sessions[i-1]) {
			return false
		}
	}
	return true
}

func aStockMissingCloseCodes(codes, sessions []string, bars []aStockMarketBar) []string {
	grouped := groupAStockMarketBars(bars)
	var missing []string
	for _, code := range codes {
		for _, date := range sessions {
			bar, found := sameDayAStockBar(grouped[code], date)
			if !found || bar.Close <= 0 {
				missing = append(missing, code)
				break
			}
		}
	}
	return missing
}

func lockedAStockEntry(period string, row aStockBacktestRow) float64 {
	if period == "afternoon" {
		return parseAStockPriceText(row.AfternoonOpen)
	}
	return parseAStockPriceText(row.EntryOpen)
}

func repairAStockClosingRow(period string, rec aStockRecommendation, row aStockBacktestRow, sessions []string, bars []aStockMarketBar) (aStockBacktestRow, int) {
	if row.Stock == "" {
		row = aStockBacktestPlaceholderRow(rec)
	}
	entry := lockedAStockEntry(period, row)
	if entry <= 0 {
		if bar, ok := sameDayAStockBar(bars, sessions[0]); ok {
			entry = aStockEntryPriceForRecommendation(bar, period, rec)
		}
		if entry <= 0 {
			return row, len(sessions)
		}
		if period == "afternoon" {
			row.AfternoonOpen = formatAStockPrice(entry)
		} else {
			row.EntryOpen = formatAStockPrice(entry)
		}
	}
	row.Days = ensureAStockBacktestCells(append([]aStockBacktestCell(nil), row.Days...), 5)
	missing := 0
	for i, date := range sessions {
		bar, found := sameDayAStockBar(bars, date)
		if !found || bar.Close <= 0 {
			missing++
			continue
		}
		ret := (bar.Close/entry - 1) * 100
		if i == 0 {
			row.T0Close = formatAStockPrice(bar.Close)
			row.T0Return, row.T0ReturnClass = formatAStockPct(ret), aStockPctClass(ret)
		} else {
			row.Days[i-1] = aStockBacktestCell{
				Close:          formatAStockPrice(bar.Close),
				Return:         formatAStockPct(ret),
				ReturnClass:    aStockPctClass(ret),
				MarketPct:      formatAStockPct(bar.Pct),
				MarketPctClass: aStockPctClass(bar.Pct),
			}
		}
		if i == len(sessions)-1 && date == aStockTodayDate() {
			setAStockBacktestCurrentMarket(&row, bar.Close, ret, bar.Pct)
		}
	}
	row.BestReturn, row.BestReturnClass = aStockBestBacktestReturn(row)
	row.Status = formatAStockBacktestStatusFromFilledDays(row.Days)
	return row, missing
}
