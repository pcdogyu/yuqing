package portal

import (
	"errors"
	"regexp"
	"strings"

	"github.com/pcdogyu/yuqing/go/internal/astockcode"
)

// Older auction services joined per-symbol warnings with "; ". Match just
// one complete warning. Never infer the affected stock from an exception URL.
var aStockRobustDividendWarning = regexp.MustCompile(`^stock_dividend_cninfo ([0-9]{6}):[ \t]*([^;；\r\n]+)$`)

// Confirmed events are removed before ranking. An isolated failure is a
// reservation veto, so the caller must retain this candidate through ranking.
func aStockRobustEventFilter(period string, codes []string, events aStockDividendEventResult, err error) (excluded map[string]bool, isolated map[string]bool, problem error) {
	if err != nil {
		return nil, nil, errors.New("除权事件查询失败")
	}
	incomplete := errors.New("除权事件未完整核实")
	if len(codes) == 0 || (period != "morning" && period != "afternoon") {
		return nil, nil, incomplete
	}
	requested := make(map[string]bool, len(codes))
	for _, code := range codes {
		if len(code) != 6 || !astockcode.IsShanghaiShenzhen(code) || requested[code] {
			return nil, nil, incomplete
		}
		requested[code] = true
	}
	structured := events.CheckedCodes != nil || events.FailedCodes != nil
	if (structured || events.Count != 0) && events.Count != len(events.Items) {
		return nil, nil, incomplete
	}
	if len(events.FailedCodes) > 1 {
		return nil, nil, incomplete
	}
	var failed string
	if structured {
		// Each requested code must occur exactly once in the two sets.
		seen := make(map[string]bool, len(codes))
		for _, group := range [][]string{events.CheckedCodes, events.FailedCodes} {
			for _, code := range group {
				if !requested[code] || seen[code] {
					return nil, nil, incomplete
				}
				seen[code] = true
			}
		}
		if len(seen) != len(requested) {
			return nil, nil, incomplete
		}
		if len(events.FailedCodes) == 1 {
			failed = events.FailedCodes[0]
		}
	}
	if events.Warning != "" {
		match := aStockRobustDividendWarning.FindStringSubmatch(events.Warning)
		if len(match) != 3 || !requested[match[1]] || strings.TrimSpace(match[2]) == "" ||
			strings.Contains(match[2], "stock_dividend_cninfo") || (structured && failed != match[1]) {
			return nil, nil, incomplete
		}
		failed = match[1]
	}
	excluded, isolated = map[string]bool{}, map[string]bool{}
	for _, event := range events.Items {
		// The service already filtered ex-dates and payout dates to the
		// configured window. Several events can pertain to a single stock.
		if !requested[event.Code] || event.Code == failed {
			return nil, nil, incomplete
		}
		excluded[event.Code] = true
	}
	if failed != "" {
		if period != "afternoon" || len(requested)-len(excluded) <= 1 {
			return nil, nil, incomplete
		}
		isolated[failed] = true
	}
	return excluded, isolated, nil
}
