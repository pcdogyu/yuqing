package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestAStockRobustQuoteClosedBarsOnly(t *testing.T) {
	now := time.Date(2026, 12, 11, 13, 15, 2, 0, aStockLocation())
	rows := []byte(`/*jsonp*/=([{"day":"2026-12-11 13:30:00","open":"11","close":999,"volume":8},
        {"day":"2026-12-11 13:15:00","open":"10","close":"11","volume":"120"},
        {"day":"2026-12-11 09:45:00","open":9,"close":10,"volume":0},
        {"day":"2026-12-10 15:00:00","open":9.5,"close":10,"volume":7}]);`)
	bars, err := decodeAStockRobustBars(rows, now)
	if err != nil || len(bars) != 2 || bars["2026-12-11 13:15"].Open != 10 || bars["2026-12-10 15:00"].Close != 10 {
		t.Fatalf("bars=%+v err=%v", bars, err)
	}
	for _, text := range []string{"<html>error</html>", `[{"day":"2026-12-11 13:15:00","open":10,"close":11,"volume":5},{"day":"2026-12-11 13:15:00","open":10,"close":10,"volume":5}]`} {
		if _, err := decodeAStockRobustBars([]byte(text), now); err == nil {
			t.Fatalf("invalid response accepted: %s", text)
		}
	}
}

func aStockRobustTestDates() []string {
	dates := []string{"2026-12-11"}
	for len(dates) < 21 {
		dates = append(dates, localAStockAdjacentTradingDay(dates[len(dates)-1], -1))
	}
	slices.Reverse(dates)
	return dates
}

func TestAStockRobustQuoteIndexParity(t *testing.T) {
	// Prior 20 closes, open, 09:45 close and 13:15 close from the frozen
	// December 11 replay. Expected medians come from astock_timing.index_signal.
	samples := [][]float64{
		{4016.29, 3979.804, 3976.463, 3983.767, 3984.84, 3954.565, 3958.294, 3963.823, 3898.236, 3900.548, 4063.064, 4114.317, 4082.268, 4076.092, 4059.932, 4005.791, 3994.11, 4013.843, 3995.848, 4016.948, 3976.231, 3954.094, 3981.835},
		{6465.485, 6297.183, 6283.011, 6282.216, 6251.958, 6006.08, 6128.992, 6112.435, 5890.413, 5863.336, 6313.63, 6572.734, 6496.36, 6572.839, 6594.307, 6415.038, 6354.942, 6523.391, 6494.158, 6561.452, 6428.729, 6435.807, 6459.966},
		{6357.258, 6164.623, 6092.395, 6052.824, 5938.901, 5648.627, 5812.32, 5799.014, 5541.55, 5531.838, 5982.906, 6265.009, 6195.445, 6281.685, 6315.791, 6070.002, 5980.246, 6175.059, 6115.922, 6188.096, 6059.609, 6068.191, 6071.14},
	}
	dates := aStockRobustTestDates()
	data := make([]map[string]aStockRobustBar, 3)
	for i, xs := range samples {
		bars := map[string]aStockRobustBar{"2026-12-11 09:45": {Open: xs[20], Close: xs[21]}, "2026-12-11 13:15": {Open: 1, Close: xs[22]}, "2026-12-11 15:00": {Close: 1}, "2026-12-14 15:00": {Close: 1}}
		for j, d := range dates[:20] {
			bars[d+" 15:00"] = aStockRobustBar{Close: xs[j]}
		}
		data[i] = bars
	}
	for _, tc := range []struct {
		stamp string
		down  int
		want  []float64
	}{
		{"09:45", 2, []float64{-1.9148962760072052, 0.11009952356055841, -0.6170133142478607, 0.70891417026826, -1.058736944362615}},
		{"13:15", 3, []float64{-1.5467003340114305, 0.1902928060209863, -0.5687154891239721, 0.7578563653785064, -1.058736944362615}},
	} {
		m, err := aStockRobustIndexSignal("2026-12-11", tc.stamp, data)
		if err != nil || !slices.Equal(m.Dates, dates) || m.PrevDate != "2026-12-10" || m.Signal.UpVotes != 0 || m.DownVotes != tc.down {
			t.Fatalf("signal=%+v err=%v", m, err)
		}
		for i, v := range []float64{m.Signal.Market, m.Signal.Intraday, m.MA5, m.Signal.MA20, m.Signal.Prior5} {
			if math.Abs(v-tc.want[i]) > 1e-10 {
				t.Errorf("%s feature %d: %v want %v", tc.stamp, i, v, tc.want[i])
			}
		}
	}
	delete(data[0], dates[6]+" 15:00")
	if _, err := aStockRobustIndexSignal("2026-12-11", "09:45", data); err == nil {
		t.Fatal("accepted missing index close")
	}
}

func TestAStockRobustQuoteStockCutoff(t *testing.T) {
	d := aStockRobustTestDates()
	m := aStockRobustMarket{Date: d[20], Dates: d, PrevDate: d[19], SignalTime: "13:30"}
	bars := map[string]aStockRobustBar{
		d[14] + " 15:00": {Close: 110}, d[15] + " 15:00": {Close: 950}, d[19] + " 15:00": {Close: 103},
		d[20] + " 09:45": {Open: 70}, d[20] + " 13:15": {Open: 102, Close: 104},
		d[20] + " 13:30": {Open: 104, Close: 105}, d[20] + " 15:00": {Close: 1},
	}
	q, ok := aStockRobustStockFeatures(aStockRobustPricesAt(m, bars))
	if !ok || q.Price != 105 || q.PreviousClose != 103 || q.Ret5 != -6.36364 || q.Move != 1.94175 || q.Impulse != 2.94118 {
		t.Fatalf("wrong signal time, price or rounding %+v", q)
	}
	delete(bars, d[14]+" 15:00")
	if _, ok := aStockRobustStockFeatures(aStockRobustPricesAt(m, bars)); ok {
		t.Fatal("silent five-day fallback")
	}
}

func TestAStockRobustQuoteBeforeOpen(t *testing.T) {
	// A Monday auction has no Monday 15-minute bars. Signal calculations
	// should agree with Friday's close even during a later historical replay.
	const date = "2026-12-14"
	d := aStockRobustTestDates()
	data := make([]map[string]aStockRobustBar, 3)
	for i := range data {
		bars := map[string]aStockRobustBar{}
		for _, day := range d {
			bars[day+" 15:00"] = aStockRobustBar{Close: 100}
		}
		bars[d[14]+" 15:00"] = aStockRobustBar{Close: 110}
		bars[d[20]+" 09:45"] = aStockRobustBar{Open: 98}
		bars[d[20]+" 15:00"] = aStockRobustBar{Close: 99}
		data[i] = bars
	}
	m, err := aStockRobustIndexSignal(date, "09:27", data)
	if err != nil || m.Date != date || m.SignalTime != "09:27" || m.PrevDate != d[20] ||
		!slices.Equal(m.Dates, append(slices.Clone(d), date)) || m.Signal.UpVotes != 0 || m.DownVotes != 3 {
		t.Fatalf("unexpected preopen market %+v, err=%v", m, err)
	}
	want := []float64{-1, 100. / 98, -1, -150. / 100.5, -1000. / 110}
	for i, v := range []float64{m.Signal.Market, m.Signal.Intraday, m.MA5, m.Signal.MA20, m.Signal.Prior5} {
		if math.Abs(v-want[i]) > 1e-10 {
			t.Errorf("feature %d: %v want %v", i, v, want[i])
		}
	}
	for _, bars := range data {
		bars[date+" 09:45"] = aStockRobustBar{Open: 800, Close: 900}
		bars[date+" 15:00"] = aStockRobustBar{Close: 990}
	}
	if late, err := aStockRobustIndexSignal(date, "09:27", data); err != nil || late.Signal != m.Signal {
		t.Fatalf("later bars changed the preopen signal %+v, err=%v", late, err)
	}
	delete(data[0], d[20]+" 15:00")
	if _, err := aStockRobustIndexSignal(date, "09:27", data); err == nil {
		t.Fatal("missing prior close was accepted")
	}
	if _, err := aStockRobustIndexSignal("2026-12-16", "09:27", data); err == nil {
		t.Fatal("stale data was accepted")
	}
	bars := map[string]aStockRobustBar{
		d[14] + " 15:00": {Close: 50}, d[15] + " 15:00": {Close: 103},
		d[19] + " 15:00": {Close: 90}, d[20] + " 09:45": {Open: 98},
		d[20] + " 15:00": {Close: 101}, date + " 09:45": {Open: 888, Close: 888},
	}
	p := aStockRobustPricesAt(m, bars)
	q, ok := aStockRobustStockFeatures(p)
	if !ok || !p.preopen || q.Price != 101 || q.PreviousClose != 101 || q.Ret5 != -1.94175 ||
		q.Move != 12.22222 || q.Impulse != 3.06122 {
		t.Fatalf("wrong preopen quote or premature move filter: %+v", q)
	}
	delete(bars, d[20]+" 15:00")
	if _, ok := aStockRobustStockFeatures(aStockRobustPricesAt(m, bars)); ok {
		t.Fatal("accepted a missing previous close before open")
	}
}

func TestAStockRobustQuoteIntegration(t *testing.T) {
	dates := aStockRobustTestDates()
	now := time.Date(2026, 12, 11, 13, 16, 0, 0, aStockLocation())
	setAStockNowForTest(t, now)
	var mu sync.Mutex
	var failPeer atomic.Bool
	calls := map[string]int{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path == "/api/v1/a-stock/sector-constituents" {
			typ, name := q.Get("sector_type"), q.Get("sector_name")
			resp := model.AStockSectorConstituentListResult{SectorType: typ, SectorName: name}
			if typ == "行业资金流" && (name == "半导体" || name == "银行") {
				for i := 0; i < 13; i++ {
					prior := now.AddDate(0, 0, -1)
					item := model.AStockSectorConstituent{Code: fmt.Sprintf("600%03d", i), CreatedAt: prior, FetchedAt: prior, UpdatedAt: prior}
					if i == 11 {
						item.UpdatedAt = now
					}
					if i == 12 {
						item.CreatedAt = time.Time{}
					}
					resp.Items = append(resp.Items, item)
				}
			}
			resp.Total = len(resp.Items)
			writeEnvelope(w, http.StatusOK, "ok", resp)
			return
		}
		symbol := q.Get("symbol")
		if symbol == "sh600010" && failPeer.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("X-Service-Token") != "" || q.Get("scale") != "15" || q.Get("ma") != "no" {
			t.Error("unexpected credentials or query for quote provider")
		}
		mu.Lock()
		calls[symbol]++
		mu.Unlock()
		var rows []map[string]any
		bar := func(day string, open, close float64) {
			rows = append(rows, map[string]any{"day": day + ":00", "open": open, "close": close, "volume": "10"})
		}
		switch {
		case slices.Contains(aStockRobustIndices, symbol):
			for _, day := range dates[:20] {
				bar(day+" 15:00", 100, 100)
			}
			bar("2026-12-11 09:45", 98, 98)
			bar("2026-12-11 13:15", 998, 99)
			bar("2026-12-11 15:00", 100, 99)
		case strings.HasPrefix(symbol, "sh600"):
			bar(dates[14]+" 15:00", 110, 110)
			if q.Get("datalen") != "32" && q.Get("datalen") != "48" {
				bar(dates[15]+" 15:00", 105, 105)
			}
			bar(dates[19]+" 15:00", 100, 100)
			bar("2026-12-11 09:45", 98, 99)
			value := 99.
			if symbol == "sh600000" {
				value = 96
			} else if symbol > "sh600005" {
				value = 101
			}
			bar("2026-12-11 13:15", 97, value)
			bar("2026-12-11 15:00", 97, value+1)
		default:
			t.Errorf("unexpected symbol %q", symbol)
		}
		data, _ := json.Marshal(rows)
		fmt.Fprintf(w, "/*jsonp*/=(%s);", data)
	}))
	defer upstream.Close()
	setAStockSinaMinuteURLForTest(t, upstream.URL+"/minute")
	s := &Server{cfg: config.Config{ContentURL: upstream.URL}, client: resty.New().SetHeader("X-Service-Token", "internal-test")}
	m, quotes, err := s.loadAStockRobustQuotes(context.Background(), "2026-12-11", "13:15", []string{"600000", "600000", "600011"})
	if err != nil || len(quotes) != 1 || m.PrevDate != dates[19] {
		t.Fatalf("quotes=%+v market=%+v err=%v", quotes, m, err)
	}
	got := quotes["600000"]
	if got.Peers != 10 || got.Breadth != 50 || math.Abs(got.Strength) > 1e-10 ||
		math.Abs(got.Bounce-(100./98-1)*100) > 1e-10 || !slices.Equal(got.Boards, []string{"行业资金流_半导体", "行业资金流_银行"}) {
		t.Fatalf("overlapping sectors, self exclusion or median wrong: %+v", got)
	}
	if len(calls) != 14 {
		t.Errorf("expected 3 index and 11 distinct stock requests: %v", calls)
	}
	for c, count := range calls {
		if count != 1 {
			t.Errorf("%s fetched %d times", c, count)
		}
	}
	if _, err := s.loadAStockRobustMarket(context.Background(), "2026-12-11", "13:30"); err == nil {
		t.Error("accepted unfinished bar")
	}
	setAStockNowForTest(t, time.Date(2026, 12, 14, 9, 19, 59, 0, aStockLocation()))
	if _, err := s.loadAStockRobustMarket(context.Background(), "2026-12-14", "09:27"); err == nil {
		t.Fatal("prewarming allowed before 09:20")
	}
	for i, minute := range []int{20, 27} {
		setAStockNowForTest(t, time.Date(2026, 12, 14, 9, minute, 0, 0, aStockLocation()))
		m, err := s.loadAStockRobustMarket(context.Background(), "2026-12-14", "09:27")
		if err != nil || m.Date != "2026-12-14" || m.PrevDate != dates[20] || m.Dates[0] != dates[0] {
			t.Fatalf("missing or corrupted market on attempt %d: %+v, err=%v", i, m, err)
		}
		quotes, err := s.loadAStockRobustStocks(context.Background(), m, []string{"600000"})
		got := quotes["600000"]
		if err != nil || got.Price != 97 || got.PreviousClose != 97 || got.Ret5 != -7.61905 ||
			got.Peers != 11 || math.Abs(got.Strength-2) > 1e-10 || math.Abs(got.Bounce-400./98) > 1e-10 {
			t.Fatalf("wrong prior session peers or candidate: %+v, err=%v", got, err)
		}
		m.Dates[0] = "mutated"
	}
	if len(calls) != 15 || calls["sh600011"] != 1 {
		t.Fatalf("expected prior-day constituent to become eligible on Monday: %v", calls)
	}
	for c, count := range calls {
		if c != "sh600011" && count != 2 {
			t.Errorf("%s fetched %d times across two selection windows", c, count)
		}
	}
	m, err = s.loadAStockRobustMarket(context.Background(), "2026-12-14", "09:27")
	if err != nil {
		t.Fatal(err)
	}
	quotes, err = s.loadAStockRobustStocks(context.Background(), m, []string{"600001"})
	if err != nil || quotes["600001"].Ret5 != -4.7619 || calls["sh600001"] != 3 {
		t.Fatalf("peer history used without five-day return: %v, err=%v", quotes, err)
	}
	failPeer.Store(true)
	other := &Server{cfg: s.cfg, client: s.client}
	if partial, err := other.loadAStockRobustStocks(context.Background(), m, []string{"600000"}); err == nil || len(partial) != 0 {
		t.Fatalf("returned partial preopen quotes on peer service failure: %+v, err=%v", partial, err)
	}
	failPeer.Store(false)
	if retried, err := other.loadAStockRobustStocks(context.Background(), m, []string{"600000"}); err != nil || len(retried) != 1 {
		t.Fatalf("failed peer was not reloaded: %+v, err=%v", retried, err)
	}
}

func TestAStockRobustQuoteMissingPeersAndCancellation(t *testing.T) {
	b := aStockRobustBoard{name: "A", codes: map[string]bool{}}
	prices := map[string]aStockRobustPrices{}
	for i := 0; i < 10; i++ {
		code := fmt.Sprint(i)
		b.codes[code] = true
		prices[code] = aStockRobustPrices{prev: 100, open: 100, now: 101}
	}
	prices["2"] = aStockRobustPrices{prev: 100, now: 101}
	if aStockRobustPeerFeatures(&aStockRobustQuote{}, "other", []aStockRobustBoard{b}, prices) {
		t.Fatal("accepted fewer than 10 valid peer quotes")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := aStockRobustBatch(ctx, 50, 3, func(ctx context.Context, i int) (int, error) { return i, ctx.Err() }); err == nil {
		t.Fatal("cancelled batch returned data")
	}
}
