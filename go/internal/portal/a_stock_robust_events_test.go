package portal

import (
	"errors"
	"testing"
)

func TestAStockRobustEventFilterConfirmedAndIsolated(t *testing.T) {
	codes := []string{"000001", "600002", "600003", "600004"}
	items := []aStockDividendEvent{
		{Code: "600002", ExDate: "2026-12-25"},
		{Code: "600003", DividendDate: "2026-12-31"},
		{Code: "600003", ExDate: "2026-12-30"},
	}
	for _, period := range []string{"morning", "afternoon"} {
		excluded, isolated, err := aStockRobustEventFilter(period, codes, aStockDividendEventResult{Items: items}, nil)
		if err != nil || len(excluded) != 2 || !excluded["600002"] || !excluded["600003"] || len(isolated) != 0 {
			t.Fatalf("legacy %s mask: %v %v %v", period, excluded, isolated, err)
		}
	}
	const warning = "stock_dividend_cninfo 000001: TimeoutError"
	for _, result := range []aStockDividendEventResult{
		{Items: items, Warning: warning},
		{Items: items, Count: 3, CheckedCodes: codes[1:], FailedCodes: codes[:1]},
		{Items: items, Count: 3, CheckedCodes: codes[1:], FailedCodes: codes[:1], Warning: warning},
	} {
		excluded, isolated, err := aStockRobustEventFilter("afternoon", codes, result, nil)
		if err != nil || len(excluded) != 2 || len(isolated) != 1 || !isolated["000001"] || excluded["000001"] {
			t.Fatalf("wrong failure classification %v %v %v", excluded, isolated, err)
		}
		if _, _, err := aStockRobustEventFilter("morning", codes, result, nil); err == nil {
			t.Fatal("morning failed open on an unverified stock")
		}
	}
}

func TestAStockRobustEventFilterRejectsAmbiguousFailures(t *testing.T) {
	codes := []string{"000001", "600002"}
	const warning = "stock_dividend_cninfo 000001: ReadTimeout"
	for name, result := range map[string]aStockDividendEventResult{
		"batch failure":         {Warning: "upstream error 000001"},
		"empty detail":          {Warning: "stock_dividend_cninfo 000001:   "},
		"out of pool":           {Warning: "stock_dividend_cninfo 600003: error"},
		"multiple":              {Warning: warning + "; stock_dividend_cninfo 600002: error"},
		"repeated":              {Warning: warning + "; " + warning},
		"merged":                {Warning: warning + " " + warning},
		"unrelated":             {Warning: warning + "；source unavailable"},
		"multiline":             {Warning: warning + "\nproxy failed"},
		"unclassified":          {CheckedCodes: codes[:1]},
		"unknown":               {CheckedCodes: codes, FailedCodes: []string{"600003"}},
		"duplicate":             {CheckedCodes: append(codes, codes[0])},
		"overlap":               {CheckedCodes: codes, FailedCodes: codes[:1]},
		"too many":              {FailedCodes: codes},
		"contradiction":         {CheckedCodes: codes[:1], FailedCodes: codes[1:], Warning: warning},
		"extra warning":         {CheckedCodes: codes, Warning: warning},
		"missing event":         {Count: 1, CheckedCodes: codes},
		"wrong event":           {Items: []aStockDividendEvent{{Code: "600003"}}},
		"partial event":         {Items: []aStockDividendEvent{{Code: "000001"}}, Warning: warning},
		"all others excluded":   {Items: []aStockDividendEvent{{Code: "600002"}}, Warning: warning},
		"structured and global": {CheckedCodes: codes[1:], FailedCodes: codes[:1], Warning: "global failure"},
	} {
		t.Run(name, func(t *testing.T) {
			blocked, isolated, err := aStockRobustEventFilter("afternoon", codes, result, nil)
			if err == nil || blocked != nil || isolated != nil {
				t.Fatalf("partial response accepted: %v %v %v", blocked, isolated, err)
			}
		})
	}
	if _, _, err := aStockRobustEventFilter("afternoon", codes[:1], aStockDividendEventResult{Warning: warning}, nil); err == nil {
		t.Fatal("isolated the only requested stock")
	}
	if _, _, err := aStockRobustEventFilter("afternoon", codes, aStockDividendEventResult{CheckedCodes: codes}, errors.New("timeout")); err == nil {
		t.Fatal("accepted structured response despite transport error")
	}
}

func TestAStockRobustEventFilterWithholdsRankedSlot(t *testing.T) {
	codes := []string{"600001", "600002", "600003"}
	result := aStockDividendEventResult{CheckedCodes: codes[1:], FailedCodes: codes[:1]}
	_, isolated, err := aStockRobustEventFilter("afternoon", codes, result, nil)
	if err != nil {
		t.Fatal(err)
	}
	var rows []aStockRobustRow
	for _, code := range codes {
		row := robustSelectionRow(code)
		if isolated[code] {
			row.Veto = "dividend_unverified"
		}
		rows = append(rows, row)
	}
	picks := aStockRobustSelect("afternoon", "guarded", aStockRobustSignal{Market: -.4, Intraday: .2}, rows)
	if picks.Withheld != 1 || len(picks.Selected) != 1 || picks.Selected[0].Code != "600002" ||
		picks.Rejected["600001"] != "dividend_unverified" || picks.Rejected["600003"] != "ranking" {
		t.Fatalf("unexpected replacement: %+v", picks)
	}
}
