package portal

import (
	"math"
	"sort"
	"strconv"
)

// Each row is a settled shadow trade in percentage points, dated by entry.
// Before calling, isolate the most recent 30 fully settled trading days (including
// cash days), skip unavailable regular fills and use zero for a missing late fill.
type aStockRobustOutcome struct {
	Date, Defense string
	Net, Stressed float64
}

type aStockRobustDay struct {
	score, stress float64
}

// Match Python's round(value, 10), including scores at decimal half-way cases.
func aStockRobustRoundScore(value float64) float64 {
	score, _ := strconv.ParseFloat(strconv.FormatFloat(value, 'f', 10, 64), 64)
	return score
}

// aStockRobustChoose compares each continuous shadow ledger to guarded on the
// same dates. A date missing from every ledger contributes zero to every test.
func aStockRobustChoose(rows []aStockRobustOutcome) string {
	books := map[string]map[string]aStockRobustDay{
		"guarded": {}, "relative": {}, "broad": {},
	}
	fills := make(map[string]int)
	seen := make(map[string]bool)
	var dates []string
	for _, r := range rows {
		book := books[r.Defense]
		if book == nil || r.Date == "" || !aStockRobustFinite(r.Net) {
			continue
		}
		late := r.Stressed
		if !aStockRobustFinite(late) {
			late = 0
		}
		day := book[r.Date]
		day.score += (min(r.Net, 3) + min(late, 3)) / 2
		day.stress += late
		book[r.Date] = day
		fills[r.Defense]++
		if !seen[r.Date] {
			seen[r.Date] = true
			dates = append(dates, r.Date)
		}
	}
	sort.Strings(dates)
	winner := "guarded"
	var bestGain, bestStress float64
	for _, name := range []string{"relative", "broad"} {
		book := books[name]
		if fills[name] < 8 || len(book) < 4 {
			continue
		}
		var absolute, gain, stress float64
		var peak, peakGain, peakStress float64
		changed := 0
		for _, date := range dates {
			d, anchor := book[date], books["guarded"][date]
			diff := d.score - anchor.score
			adverse := d.stress - anchor.stress
			if math.Abs(diff) > 1e-9 {
				changed++
			}
			absolute += d.score
			gain += diff
			stress += adverse
			// Each series drops its own strongest positive day.
			peak = max(peak, d.score)
			peakGain = max(peakGain, diff)
			peakStress = max(peakStress, adverse)
		}
		gain = aStockRobustRoundScore(gain - peakGain)
		stress = aStockRobustRoundScore(stress - peakStress)
		if changed < 3 || aStockRobustRoundScore(absolute-peak) <= 0 || gain <= 0 || stress <= 0 {
			continue
		}
		// A full tie retains the earlier alternative, as in DEFENSES.
		if gain > bestGain || (gain == bestGain && stress > bestStress) {
			winner, bestGain, bestStress = name, gain, stress
		}
	}
	return winner
}
