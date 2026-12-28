package portal

import (
	"math"
	"reflect"
	"testing"
)

func robustSelectionRow(code string) aStockRobustRow {
	return aStockRobustRow{
		Code: code, Name: "示例股份", Stage: "ranking", Flow5: 10000, Ret5: -1,
		Move: .45, Impulse: .15, Emotion: 120, Auction: 50000,
		Boards: []string{"同伴"}, Peers: 10, Strength: 1.2, Breadth: 60, Bounce: .8,
	}
}

func TestAStockRobustSelectRoute(t *testing.T) {
	row := robustSelectionRow("600001")
	for _, tc := range []struct {
		period                     string
		market, intra, ma20, prior float64
		votes                      int
		state, branch, reason      string
	}{
		{"evening", .4, .3, -1, 0, 3, "pause", "pause", "invalid_period"},
		{"morning", math.NaN(), .3, -1, 0, 1, "pause", "pause", "invalid_market"},
		{"morning", -2, .3, 0, 0, 0, "pause", "pause", "weak"},
		{"morning", -.7, 0, 0, 0, 0, "pause", "pause", "weak"},
		{"morning", -.7, .10, 0, 0, 0, "pause", "pause", "unconfirmed"},
		{"morning", -.7, .11, 0, 0, 0, "down", "down", "selected"},
		{"morning", .3, .3, -1, 0, 3, "pause", "pause", "wait_pm"},
		{"afternoon", 0, .3, -1, 0, 1, "pause", "pause", "unconfirmed"},
		{"afternoon", .3, .3, -1, 0, 2, "up", "up", "selected"},
		{"afternoon", .3, .3, 0, 0, 2, "pause", "pause", "above_ma20"},
		{"afternoon", .3, .3, 0, -.01, 2, "up", "recovery", "selected"},
		{"afternoon", .3, .3, 0, 0, 3, "up", "trend", "selected"},
	} {
		s := aStockRobustSignal{tc.market, tc.intra, tc.ma20, tc.prior, tc.votes}
		got := aStockRobustSelect(tc.period, "", s, []aStockRobustRow{row})
		if got.State != tc.state || got.Branch != tc.branch || got.Reason != tc.reason {
			t.Errorf("%+v: got %+v", tc, got)
		}
	}
}

func TestAStockRobustSelectOrderAndReservation(t *testing.T) {
	s := aStockRobustSignal{Market: -.4, Intraday: .2}
	rows := []aStockRobustRow{
		robustSelectionRow("600006"), robustSelectionRow("600005"), robustSelectionRow("600004"),
		robustSelectionRow("600003"), robustSelectionRow("600002"), robustSelectionRow("600001"),
	}
	rows[0].Emotion, rows[0].Cooldown, rows[0].Stage = 121, true, "recent_recommendation"
	rows[1].Evidence, rows[1].Veto = 2, "review"
	rows[2].Ret5 = -3
	rows[3].Auction = 60000
	before := append([]aStockRobustRow(nil), rows...)
	got := aStockRobustSelect("morning", "guarded", s, rows)
	if !reflect.DeepEqual(rows, before) {
		t.Fatal("selection changed the input rows")
	}
	if got.Passed != 6 || got.Withheld != 1 || len(got.Selected) != 2 ||
		got.Selected[0].Code != "600004" || got.Selected[1].Code != "600003" ||
		got.Rejected["600006"] != "cooldown" || got.Rejected["600005"] != "review" ||
		got.Rejected["600001"] != "ranking" {
		t.Fatalf("ranking, cooldown or withheld slot mismatch: %+v", got)
	}
	got = aStockRobustSelect("afternoon", "guarded", s, rows[4:])
	if len(got.Selected) != 2 || got.Selected[0].Code != "600001" {
		t.Fatalf("tie must prefer lower code: %+v", got)
	}
}

func TestAStockRobustSelectRotationBeforeCooldownAndVeto(t *testing.T) {
	s := aStockRobustSignal{Market: -.4, Intraday: .2}
	strong, lag := robustSelectionRow("600001"), robustSelectionRow("600002")
	lag.Strength, lag.Breadth, lag.Move = -.4, 20, 3
	strong.Cooldown = true
	got := aStockRobustSelect("morning", "broad", s, []aStockRobustRow{strong, lag})
	if got.Branch != "down" || got.Reason != "cooldown" || got.Passed != 1 {
		t.Fatalf("cooldown enabled rotation: %+v", got)
	}
	strong.Cooldown, strong.Veto = false, "material"
	got = aStockRobustSelect("morning", "broad", s, []aStockRobustRow{strong, lag})
	if got.Branch != "down" || got.Reason != "withheld" || got.Withheld != 1 {
		t.Fatalf("veto enabled rotation: %+v", got)
	}
	strong.Stage = "market_risk"
	other := lag
	other.Code = "600003"
	got = aStockRobustSelect("morning", "broad", s, []aStockRobustRow{strong, lag, other})
	if got.Branch != "rotation" || got.Passed != 2 || len(got.Selected) != 1 ||
		got.Selected[0].Code != lag.Code || got.Selected[0].Weight != .025 {
		t.Fatalf("rotation has one half-size slot: %+v", got)
	}
	lag.Veto = "unknown_topic"
	got = aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{lag, other})
	if got.Reason != "withheld" || got.Withheld != 1 || len(got.Selected) != 0 || got.Rejected[other.Code] != "ranking" {
		t.Fatalf("rotation veto promoted next stock: %+v", got)
	}
	for _, mutate := range []func(*aStockRobustRow){
		func(r *aStockRobustRow) { r.Strength = -2 },
		func(r *aStockRobustRow) { r.Bounce = s.Intraday },
		func(r *aStockRobustRow) { r.Move = s.Market },
		func(r *aStockRobustRow) { r.Move = 3.01 },
		func(r *aStockRobustRow) { r.Impulse = 0 },
	} {
		row := other
		mutate(&row)
		if res := aStockRobustSelect("afternoon", "relative", s, []aStockRobustRow{row}); res.Passed != 0 {
			t.Errorf("invalid rotation: %+v", row)
		}
	}
}

func TestAStockRobustSelectNarrowDefense(t *testing.T) {
	s := aStockRobustSignal{Market: -.4, Intraday: .2}
	row := robustSelectionRow("600001")
	row.Breadth, row.Bounce, row.Move = 50, .2, row.Strength+1
	for _, tc := range []struct{ defense, reject string }{
		{"guarded", ""}, {"relative", "lagging_recovery"}, {"broad", "thin_board"},
	} {
		got := aStockRobustSelect("afternoon", tc.defense, s, []aStockRobustRow{row})
		if tc.reject == "" {
			if len(got.Selected) != 1 || got.Selected[0].Weight != .025 {
				t.Errorf("guarded: %+v", got)
			}
		} else if got.Withheld != 1 || got.Rejected[row.Code] != tc.reject {
			t.Errorf("%s: %+v", tc.defense, got)
		}
	}
	second, third := row, row
	second.Code, second.Boards = "600002", []string{"其他", "同伴"}
	third.Code, third.Boards = "600003", []string{"其他"}
	got := aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{row, second, third})
	if got.Rejected[second.Code] != "duplicate_board" || len(got.Selected) != 2 || got.Selected[1].Code != third.Code {
		t.Fatalf("only selections consume a board: %+v", got)
	}
	row.Move += .001
	row.Veto = "review"
	got = aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{row, second})
	if got.Rejected[row.Code] != "review" || len(got.Selected) != 1 || got.Selected[0].Code != second.Code {
		t.Fatalf("issuer veto must take precedence: %+v", got)
	}
	row.Veto = ""
	if res := aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{row}); res.Rejected[row.Code] != "chase" {
		t.Errorf("chasing on narrow board: %+v", res)
	}
}

func TestAStockRobustSelectTrendAndSizing(t *testing.T) {
	s := aStockRobustSignal{Market: 2, Intraday: .6, UpVotes: 3}
	a, b := robustSelectionRow("600001"), robustSelectionRow("600002")
	a.Strength, b.Strength = 3, 3
	a.Impulse = 0
	got := aStockRobustSelect("afternoon", "relative", s, []aStockRobustRow{a, b})
	if got.Branch != "trend" || got.Passed != 1 || len(got.Selected) != 1 || got.Selected[0].Code != b.Code || got.Selected[0].Weight != .0125 {
		t.Fatalf("trend requires positive session move; two risk limits stack: %+v", got)
	}
	s.Prior5 = -1
	a.Impulse = -1
	got = aStockRobustSelect("afternoon", "relative", s, []aStockRobustRow{a, b})
	if got.Branch != "recovery" || got.Passed != 2 || len(got.Selected) != 1 || got.Selected[0].Code != a.Code || got.Selected[0].Weight != .0125 {
		t.Fatalf("recovery should permit intraday pullback, one slot: %+v", got)
	}
	s.MA20 = -1
	a.Move = 3.01
	got = aStockRobustSelect("afternoon", "relative", s, []aStockRobustRow{a, b})
	if got.Branch != "up" || len(got.Selected) != 2 || got.Selected[0].Weight != .0125 || got.Selected[1].Weight != .025 {
		t.Fatalf("uptrend sizing: %+v", got)
	}
	s.Market = 1.99
	got = aStockRobustSelect("afternoon", "relative", s, []aStockRobustRow{b})
	if len(got.Selected) != 1 || got.Selected[0].Weight != .05 {
		t.Fatalf("ordinary size: %+v", got)
	}
}

func TestAStockRobustSelectInvalidRows(t *testing.T) {
	s := aStockRobustSignal{Market: -.4, Intraday: .2}
	row := robustSelectionRow("600001")
	row.Ret5 = -10
	if got := aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{row}); len(got.Selected) != 1 {
		t.Fatalf("inclusive pullback limit: %+v", got)
	}
	for _, mutate := range []func(*aStockRobustRow){
		func(r *aStockRobustRow) { r.Name = "*st示例" },
		func(r *aStockRobustRow) { r.Stage = "ex_dividend" },
		func(r *aStockRobustRow) { r.Peers = 9 },
		func(r *aStockRobustRow) { r.Strength = math.NaN() },
		func(r *aStockRobustRow) { r.Ret5 = 0 },
		func(r *aStockRobustRow) { r.Ret5 = -10.01 },
		func(r *aStockRobustRow) { r.Flow5 = 0 },
		func(r *aStockRobustRow) { r.Flow5 = 1e8 },
		func(r *aStockRobustRow) { r.Move = -8 },
		func(r *aStockRobustRow) { r.Move = 8 },
		func(r *aStockRobustRow) { r.Move = math.Inf(1) },
	} {
		bad := row
		mutate(&bad)
		got := aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{bad})
		if got.Passed != 0 || len(got.Selected) > 0 || got.Rejected[bad.Code] == "" {
			t.Errorf("invalid candidate passed: %+v", bad)
		}
	}
	veto := row
	veto.Veto = "material"
	if got := aStockRobustSelect("morning", "guarded", s, []aStockRobustRow{row, veto}); got.Rejected[row.Code] != "duplicate_code" || len(got.Selected) > 0 {
		t.Fatalf("duplicate bypassed veto: %+v", got)
	}
}
