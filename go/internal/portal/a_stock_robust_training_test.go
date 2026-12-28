package portal

import (
	"math"
	"slices"
	"testing"
)

func robustTrainingBook(defense string, pairs ...[2]float64) []aStockRobustOutcome {
	dates := []string{"2025-03-03", "2025-03-04", "2025-03-05", "2025-03-06"}
	var book []aStockRobustOutcome
	for i, p := range pairs {
		r := aStockRobustOutcome{Date: dates[i], Defense: defense, Net: p[0], Stressed: p[1]}
		book = append(book, r, r)
	}
	return book
}

func TestAStockRobustChooseThresholds(t *testing.T) {
	one := [2]float64{1, 1}
	two := [2]float64{2, 2}
	base := robustTrainingBook("guarded", one, one, one, one)
	better := robustTrainingBook("relative", two, two, two, two)
	threeDays := slices.Clone(better)
	threeDays[6].Date, threeDays[7].Date = threeDays[0].Date, threeDays[1].Date
	invalid := slices.Clone(better)
	invalid[0].Net = math.NaN()
	for _, tc := range []struct {
		name              string
		anchor, candidate []aStockRobustOutcome
		want              string
	}{
		{"empty", nil, nil, "guarded"},
		{"seven trades", base, better[:7], "guarded"},
		{"unfilled regular", base, invalid, "guarded"},
		{"three days", base, threeDays, "guarded"},
		{"two changed days", base, robustTrainingBook("relative", one, one, two, two), "guarded"},
		{"exact minimum", base, robustTrainingBook("relative", one, two, two, two), "relative"},
		{"idle anchor", nil, better, "relative"},
		{"ignore unknown defenses", base, robustTrainingBook("other", two, two, two, two), "guarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := aStockRobustChoose(slices.Concat(tc.anchor, tc.candidate)); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestAStockRobustChooseIndependentGates(t *testing.T) {
	one, two := [2]float64{1, 1}, [2]float64{2, 2}
	loss := [2]float64{-2, -2}
	missing := [2]float64{3, math.NaN()}
	base := robustTrainingBook("guarded", one, one, one, one)
	losing := robustTrainingBook("guarded", loss, loss, loss, loss)
	for _, tc := range []struct {
		name              string
		anchor, candidate []aStockRobustOutcome
	}{
		{"no absolute edge", losing, robustTrainingBook("broad", two, loss, loss, one)},
		{"positive cap and uncapped downside", losing, robustTrainingBook("broad", [2]float64{20, 20}, [2]float64{20, 20}, one, [2]float64{-5, -5})},
		{"remove best improvement", base, robustTrainingBook("broad", [2]float64{3, 3}, two, [2]float64{0, 0}, one)},
		{"remove best stress day", base, robustTrainingBook("broad", [2]float64{3, 9}, [2]float64{3, 1}, [2]float64{3, 1}, [2]float64{3, 0})},
		{"missing delayed contributes zero", base, robustTrainingBook("broad", missing, missing, missing, missing)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := aStockRobustChoose(slices.Concat(tc.anchor, tc.candidate)); got != "guarded" {
				t.Fatalf("accepted %s", got)
			}
		})
	}
}

func TestAStockRobustChooseTieBreaksAndDateAlignment(t *testing.T) {
	one, two := [2]float64{1, 1}, [2]float64{2, 2}
	base := robustTrainingBook("guarded", one, one, one, one)
	relative := robustTrainingBook("relative", two, two, two, two)
	broad := robustTrainingBook("broad", two, two, two, two)
	check := func(want string) {
		t.Helper()
		rows := slices.Concat(broad, relative, base)
		slices.Reverse(rows)
		if got := aStockRobustChoose(rows); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	check("relative")
	for i := range broad {
		broad[i].Net, broad[i].Stressed = 1, 3
	}
	check("broad") // Same paired gains, better uncapped stress result.
	for i := range relative {
		relative[i].Net = 3
	}
	check("relative") // Robust gain takes precedence over raw stress.
	for i := range base {
		// An anchor-only day must penalize both alternatives.
		base[i].Date = "2025-03-07"
		base[i].Net, base[i].Stressed = 3, 3
	}
	check("guarded")
}
