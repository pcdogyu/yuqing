package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var aStockRobustDefenses = []string{"guarded", "relative", "broad"}

// Only shadow reservations live here. The authoritative published selections
// and their cross-period cooldown remain in the content service.
type aStockRobustReservation struct {
	Code     string
	Previous float64
}
type aStockRobustSession struct {
	Date, Period, Defense string
	Shadows               map[string][]aStockRobustReservation
}
type aStockRobustLedger []aStockRobustSession

func aStockRobustLedgerPath() (string, error) {
	if p := os.Getenv("YUQING_ASTOCK_ROLLING_FILE"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "yuqing", "astock-rolling-v1.json"), nil
}

func readAStockRobustLedger() (aStockRobustLedger, error) {
	path, err := aStockRobustLedgerPath()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l aStockRobustLedger
	if err = json.Unmarshal(raw, &l); err != nil {
		return nil, err
	}
	return l, nil
}

func (l aStockRobustLedger) save(next aStockRobustSession) error {
	path, err := aStockRobustLedgerPath()
	if err != nil {
		return err
	}
	// Replace one session on a retry. Never rewrite later reservations during a replay.
	kept := make(aStockRobustLedger, 0, len(l)+1)
	for _, old := range l {
		if old.Date != next.Date || old.Period != next.Period {
			kept = append(kept, old)
		}
	}
	data, err := json.Marshal(append(kept, next))
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "rolling-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func aStockRobustPrior(r aStockRobustSession, date, period string) bool {
	return r.Date < date || (r.Date == date && r.Period == "morning" && period == "afternoon")
}

// Include cash days, exclude yesterday (its T+1 close isn't known yet), and
// freeze the selected configuration across both sessions of a ten-day fold.
func (l aStockRobustLedger) window(m aStockRobustMarket, period string) (string, []string) {
	days := map[string]string{}
	for _, r := range l {
		if r.Date == m.Date && (r.Period == period || aStockRobustPrior(r, m.Date, period)) {
			return r.Defense, nil
		}
		if r.Date < m.Date {
			days[r.Date] = r.Defense
		}
	}
	dates := make([]string, 0, len(days))
	for d := range days {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	if len(dates) < 31 {
		return "guarded", nil
	}
	if (len(dates)-31)%10 != 0 {
		return days[dates[len(dates)-1]], nil
	}
	end := sort.SearchStrings(dates, m.PrevDate)
	if end < 30 {
		return "guarded", nil
	}
	return "", dates[end-30 : end]
}

func (l aStockRobustLedger) reserve(m aStockRobustMarket, period, defense, cutoff string, rows []aStockRobustRow, latest map[string]string) aStockRobustSession {
	session := aStockRobustSession{Date: m.Date, Period: period, Defense: defense, Shadows: map[string][]aStockRobustReservation{}}
	start := m.Date
	for _, r := range l {
		if r.Date < start {
			start = r.Date
		}
	}
	for _, model := range aStockRobustDefenses {
		hot := map[string]bool{}
		for _, r := range l {
			if r.Date < cutoff || !aStockRobustPrior(r, m.Date, period) {
				continue
			}
			for _, pick := range r.Shadows[model] {
				hot[pick.Code] = true
			}
		}
		clone := append([]aStockRobustRow(nil), rows...)
		for i := range clone {
			code := clone[i].Code
			d := latest[code]
			clone[i].Cooldown = hot[code] || (d >= cutoff && d < start)
		}
		for _, pick := range aStockRobustSelect(period, model, m.Signal, clone).Selected {
			session.Shadows[model] = append(session.Shadows[model], aStockRobustReservation{Code: pick.Code})
		}
	}
	return session
}

func aStockRobustFill(price, prev, exit, cost float64, code string) (float64, bool) {
	limit := 9.8
	if strings.HasPrefix(code, "300") || strings.HasPrefix(code, "301") || strings.HasPrefix(code, "688") {
		limit = 19.8
	}
	if price <= 0 || prev <= 0 || exit <= 0 || 100*(price/prev-1) >= limit {
		return 0, false
	}
	return aStockRobustRoundScore(100*(exit/price-1) - cost), true
}

type aStockRobustBarReader func(context.Context, string, int) (map[string]aStockRobustBar, error)

func (l aStockRobustLedger) choose(ctx context.Context, m aStockRobustMarket, period string, load aStockRobustBarReader) (string, error) {
	defense, days := l.window(m, period)
	if len(days) == 0 {
		return defense, nil
	}
	exits := map[string]string{}
	for i, d := range m.Dates {
		if i+1 < len(m.Dates) && m.Dates[i+1] < m.Date {
			exits[d] = m.Dates[i+1]
		}
	}
	for _, day := range days {
		if exits[day] == "" {
			return "guarded", fmt.Errorf("训练日历不全 %s", day)
		}
	}
	var results []aStockRobustOutcome
	cache := map[string]map[string]aStockRobustBar{}
	for _, r := range l {
		if r.Date < days[0] || r.Date > days[len(days)-1] {
			continue
		}
		entry, late := " 09:45", " 10:00"
		if r.Period == "afternoon" {
			entry, late = " 13:30", " 13:45"
		}
		for _, profile := range aStockRobustDefenses {
			for _, pick := range r.Shadows[profile] {
				bars, ok := cache[pick.Code]
				if !ok {
					var err error
					bars, err = load(ctx, pick.Code, 1600)
					if err != nil {
						return "guarded", err
					}
					cache[pick.Code] = bars
				}
				exit := bars[exits[r.Date]+" 15:00"].Close
				if exit <= 0 || bars[r.Date+" 15:00"].Close <= 0 || bars[r.Date+entry].Open <= 0 {
					return "guarded", fmt.Errorf("训练报价不全 %s", r.Date)
				}
				net, ok := aStockRobustFill(bars[r.Date+entry].Open, pick.Previous, exit, .2, pick.Code)
				if !ok {
					continue
				}
				stressed, _ := aStockRobustFill(bars[r.Date+late].Open, pick.Previous, exit, .4, pick.Code)
				results = append(results, aStockRobustOutcome{Date: r.Date, Defense: profile, Net: net, Stressed: stressed})
			}
		}
	}
	return aStockRobustChoose(results), nil
}
