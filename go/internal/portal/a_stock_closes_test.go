package portal

import (
	"reflect"
	"testing"
	"time"
)

func TestClosingRepairLockedAfternoon(t *testing.T) {
	now := time.Date(2026, 12, 31, 16, 20, 0, 0, aStockLocation())
	setAStockNowForTest(t, now)
	sessions := []string{"2026-12-29", "2026-12-30", "2026-12-31"}
	rec := aStockRecommendation{Code: "688728", Name: "格科微"}
	old := aStockBacktestRow{Stock: "688728 格科微", AfternoonOpen: "13.90"}
	// Synthetic closes. No historical minute price is available.
	bars := []aStockMarketBar{
		{Code: rec.Code, Date: sessions[0], Open: 14, Close: 13.88},
		{Code: rec.Code, Date: sessions[2], Close: 14.04},
	}
	row, gaps := repairAStockClosingRow("afternoon", rec, old, sessions, bars)
	if gaps != 1 || row.T0Return != "-0.14%" || row.Days[0].Close != "--" || row.Days[1].Return != "+1.01%" || row.Days[2].Close != "--" {
		t.Fatalf("misplaced closing data: %+v", row)
	}
	bars = append(bars, aStockMarketBar{Code: rec.Code, Date: sessions[1], Close: 13.87})
	full, gaps := repairAStockClosingRow("afternoon", rec, row, sessions, bars)
	if gaps != 0 || full.Days[0].Return != "-0.22%" || full.Status != "已回测T+2" || full.BestReturn != "+1.01%" {
		t.Fatalf("late daily bar: %+v", full)
	}
	again, _ := repairAStockClosingRow("afternoon", rec, full, sessions, bars[:2])
	if !reflect.DeepEqual(again, full) {
		t.Fatalf("partial retry lost a close: %+v", again)
	}
}

func TestClosingRepairClockAndEvening(t *testing.T) {
	now := time.Date(2026, 12, 31, 14, 59, 0, 0, aStockLocation())
	sessions := []string{"2026-12-30", "2026-12-31"}
	if validAStockCloseRange("2026-12-29", "evening", sessions, now) ||
		!validAStockCloseRange("2026-12-29", "evening", sessions, now.Add(time.Minute)) ||
		validAStockCloseRange("2026-12-29", "morning", sessions, now.Add(time.Hour)) {
		t.Fatal("unexpected close cutoff or entry day")
	}
}

func TestClosingRepairDoesNotCompressSuspensions(t *testing.T) {
	rec := aStockRecommendation{Code: "688728", Name: "格科微"}
	bars := []aStockMarketBar{
		{Code: rec.Code, Date: "2026-12-29", Open: 10, Close: 10},
		{Code: rec.Code, Date: "2026-12-31", Close: 11},
	}
	row := buildAStockBacktestRows("2026-12-29", "morning", []aStockRecommendation{rec}, groupAStockMarketBars(bars))[0]
	if row.Days[0].Close != "--" || row.Days[1].Close != "11.00" {
		t.Fatalf("wrong date offset: %+v", row)
	}
}
