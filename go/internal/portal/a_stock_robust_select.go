package portal

import (
	"math"
	"sort"
	"strings"
)

// Returns are in percentage points. UpVotes counts indices individually above
// both the previous close and today's open, not merely two positive medians.
type aStockRobustSignal struct {
	Market, Intraday, MA20, Prior5 float64
	UpVotes                        int
}

// One preopen candidate at the signal cutoff. Flow5 is expressed in yuan.
// Cooldown is supplied by the caller's own 90-session ledger. Veto is the
// final news check (empty or "pass" on approval), applied only after ranking.
type aStockRobustRow struct {
	Code, Name, Stage          string
	Flow5, Ret5, Move, Impulse float64
	Emotion, Evidence          int
	Auction                    float64
	Boards                     []string
	Peers                      int
	Strength, Breadth, Bounce  float64
	Cooldown                   bool
	Veto                       string
}

type aStockRobustPick struct {
	aStockRobustRow
	Weight float64 // fraction of initial capital
}

type aStockRobustResult struct {
	State, Branch, Reason string
	Selected              []aStockRobustPick
	Rejected              map[string]string
	Passed, Withheld      int // before cooldown, and reserved but cancelled, respectively
}

func aStockRobustFinite(values ...float64) bool {
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// Match the sized model in scripts/astock_robustness.py. The experimental
// early uptrend is deliberately absent. Rotation depends on the candidate pool.
func aStockRobustRoute(period, defense string, s aStockRobustSignal) (state, branch, reason string) {
	switch {
	case period != "morning" && period != "afternoon":
		return "pause", "pause", "invalid_period"
	case defense != "guarded" && defense != "relative" && defense != "broad":
		return "pause", "pause", "invalid_defense"
	case s.UpVotes < 0 || s.UpVotes > 3 || !aStockRobustFinite(s.Market, s.Intraday, s.MA20, s.Prior5):
		return "pause", "pause", "invalid_market"
	case s.Market <= -2 || s.Intraday <= 0:
		return "pause", "pause", "weak"
	case s.UpVotes >= 2:
		switch {
		case period == "morning":
			return "pause", "pause", "wait_pm"
		case s.MA20 < 0:
			return "up", "up", ""
		case s.Prior5 < 0:
			return "up", "recovery", ""
		case s.UpVotes == 3:
			return "up", "trend", ""
		default:
			return "pause", "pause", "above_ma20"
		}
	case s.Market < 0 && s.Intraday > .10:
		return "down", "down", ""
	default:
		return "pause", "pause", "unconfirmed"
	}
}

func aStockRobustBaseRejection(r aStockRobustRow) string {
	switch r.Stage {
	case "ranking", "selected", "recent_recommendation", "negative_no_evidence":
		// A historical recommendation is checked against the current ledger.
	case "":
		return "missing_stage"
	default:
		return r.Stage
	}
	if len(r.Code) != 6 || strings.Trim(r.Code, "0123456789") != "" || strings.TrimSpace(r.Name) == "" {
		return "invalid_stock"
	}
	switch {
	case strings.Contains(strings.ToUpper(r.Name), "ST"):
		return "st"
	case !(r.Flow5 > 0 && r.Flow5 < 100_000_000):
		return "flow5"
	case !(r.Ret5 >= -10 && r.Ret5 < 0):
		return "ret5"
	case !(r.Move > -8 && r.Move < 8):
		return "move"
	case !aStockRobustFinite(r.Auction) || r.Auction < 0:
		return "auction"
	case r.Peers < 10 || len(r.Boards) == 0 || !aStockRobustFinite(r.Strength, r.Breadth, r.Bounce) ||
		r.Breadth < 0 || r.Breadth > 100:
		return "missing_board"
	}
	for _, board := range r.Boards {
		if strings.TrimSpace(board) == "" {
			return "missing_board"
		}
	}
	return ""
}

func aStockRobustBranchRejection(branch string, s aStockRobustSignal, r aStockRobustRow) string {
	switch branch {
	case "rotation":
		if r.Strength <= -2 || r.Strength > s.Market || r.Bounce <= s.Intraday {
			return "rotation_board"
		}
		if r.Move <= s.Market || r.Move > 3 || !aStockRobustFinite(r.Impulse) || r.Impulse <= 0 {
			return "rotation_move"
		}
	case "down":
		if r.Strength <= s.Market {
			return "weak_board"
		}
	case "up", "recovery", "trend":
		if r.Breadth <= 50 {
			return "thin_board"
		}
		if branch == "up" {
			return ""
		}
		if r.Strength <= s.Market || r.Bounce <= 0 || r.Move <= 0 || r.Move > r.Strength {
			return "recovery_filter"
		}
		if branch == "trend" && (r.Bounce <= s.Intraday || !aStockRobustFinite(r.Impulse) || r.Impulse <= 0) {
			return "trend_filter"
		}
	}
	return ""
}

func aStockRobustFinalRejection(branch, defense string, s aStockRobustSignal, r aStockRobustRow, used map[string]bool) string {
	if r.Veto != "" && r.Veto != "pass" {
		return r.Veto
	}
	if branch != "down" || r.Breadth > 50 {
		return ""
	}
	switch {
	case defense == "broad":
		return "thin_board"
	case r.Bounce <= 0:
		return "no_recovery"
	case defense == "relative" && r.Bounce <= s.Intraday:
		return "lagging_recovery"
	case r.Move > r.Strength+1:
		return "chase"
	}
	for _, board := range r.Boards {
		if used[board] {
			return "duplicate_board"
		}
	}
	return ""
}

func aStockRobustWeight(s aStockRobustSignal, branch string, r aStockRobustRow) float64 {
	weight := .05
	if s.Market >= 2 {
		weight /= 2
	}
	// The overlay is applied once even when more than one condition holds.
	if branch != "down" && branch != "up" || branch == "down" && r.Breadth <= 50 ||
		branch == "up" && r.Move > r.Strength {
		weight /= 2
	}
	return weight
}

// aStockRobustSelect never consults future quotes or mutates a cooldown ledger.
// The caller records only Selected, never Withheld, for the next window.
func aStockRobustSelect(period, defense string, signal aStockRobustSignal, rows []aStockRobustRow) aStockRobustResult {
	if defense == "" {
		defense = "guarded"
	}
	out := aStockRobustResult{Rejected: make(map[string]string, len(rows))}
	out.State, out.Branch, out.Reason = aStockRobustRoute(period, defense, signal)
	if out.State == "pause" {
		for _, r := range rows {
			out.Rejected[r.Code] = out.Reason
		}
		return out
	}

	// Duplicate rows with different news decisions must never let a veto be bypassed.
	counts := make(map[string]int, len(rows))
	for _, r := range rows {
		counts[r.Code]++
	}
	pool := make([]aStockRobustRow, 0, len(rows))
	hasStronger := false
	for _, r := range rows {
		if counts[r.Code] > 1 {
			out.Rejected[r.Code] = "duplicate_code"
			continue
		}
		if why := aStockRobustBaseRejection(r); why != "" {
			out.Rejected[r.Code] = why
			continue
		}
		hasStronger = hasStronger || r.Strength > signal.Market
		pool = append(pool, r)
	}
	// A cooldown or veto on an otherwise eligible stock cannot start rotation.
	if out.State == "down" && !hasStronger {
		out.Branch = "rotation"
	}
	ranked := pool[:0]
	for _, r := range pool {
		if why := aStockRobustBranchRejection(out.Branch, signal, r); why != "" {
			out.Rejected[r.Code] = why
			continue
		}
		ranked = append(ranked, r)
	}
	out.Passed = len(ranked)
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		switch {
		case a.Emotion != b.Emotion:
			return a.Emotion > b.Emotion
		case a.Evidence != b.Evidence:
			return a.Evidence > b.Evidence
		case a.Ret5 != b.Ret5:
			return a.Ret5 < b.Ret5
		case a.Auction != b.Auction:
			return a.Auction > b.Auction
		default:
			return a.Code < b.Code
		}
	})
	capacity := 3
	if period == "afternoon" {
		capacity = 2
	}
	if out.Branch != out.State {
		capacity = 1
	}
	used := make(map[string]bool)
	for _, r := range ranked {
		if len(out.Selected)+out.Withheld >= capacity {
			out.Rejected[r.Code] = "ranking"
			continue
		}
		if r.Cooldown {
			out.Rejected[r.Code] = "cooldown"
			continue
		}
		if why := aStockRobustFinalRejection(out.Branch, defense, signal, r, used); why != "" {
			out.Withheld++
			out.Rejected[r.Code] = why
			continue
		}
		for _, board := range r.Boards {
			used[board] = true
		}
		out.Selected = append(out.Selected, aStockRobustPick{r, aStockRobustWeight(signal, out.Branch, r)})
	}
	switch {
	case len(out.Selected) > 0:
		out.Reason = "selected"
	case out.Withheld > 0:
		out.Reason = "withheld"
	case out.Passed > 0:
		out.Reason = "cooldown"
	default:
		out.Reason = "no_match"
	}
	return out
}
