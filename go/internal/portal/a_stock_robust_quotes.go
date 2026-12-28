package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/astockcode"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

type aStockRobustMarket struct {
	Date, SignalTime, PrevDate string
	Dates                      []string // exchange dates in ascending order, including Date
	Signal                     aStockRobustSignal
	MA5                        float64
	DownVotes                  int
}

type aStockRobustQuote struct {
	Price, PreviousClose, Move, Ret5, Impulse float64
	Strength, Breadth, Bounce                 float64
	Peers                                     int
	Boards                                    []string
}

type aStockRobustBar struct {
	Open, Close float64
}

// Cache completed bars only. Keep a single selection window and store the
// extracted features rather than a full intraday history for each symbol.
type aStockRobustQuoteCache struct {
	sync.Mutex
	key    string
	market aStockRobustMarket
	prices map[string]aStockRobustPrices
}

func (c *aStockRobustQuoteCache) window(date, stamp string) (string, aStockRobustMarket) {
	key := aStockSinaMinuteURL + "|" + date + " " + stamp
	c.Lock()
	defer c.Unlock()
	if c.key != key {
		c.key, c.market, c.prices = key, aStockRobustMarket{}, make(map[string]aStockRobustPrices)
	}
	m := c.market
	m.Dates = slices.Clone(m.Dates)
	return key, m
}

func (c *aStockRobustQuoteCache) savePrice(key, code string, p aStockRobustPrices) {
	if p.now <= 0 || p.prev <= 0 || p.open <= 0 {
		return
	}
	c.Lock()
	defer c.Unlock()
	// An overlapping short peer lookup must not replace a complete stock history.
	if c.key == key && (p.prior5 > 0 || c.prices[code].prior5 == 0) {
		c.prices[code] = p
	}
}

var aStockRobustIndices = []string{"sh000300", "sh000905", "sh000852"}

// A Sina bar is stamped at the end of the 15-minute interval. Historical
// settlement can also use this reader, but signal construction reads only
// explicitly named bars ending at or before its cutoff.
func (s *Server) loadAStockRobustBars(ctx context.Context, symbol string, length int) (map[string]aStockRobustBar, error) {
	if len(symbol) == 6 && astockcode.IsShanghaiShenzhen(symbol) {
		symbol = sinaAStockSymbol(symbol)
	} else if symbol != "sh000300" && symbol != "sh000905" && symbol != "sh000852" {
		return nil, fmt.Errorf("invalid A-share symbol %q", symbol)
	}
	if length < 1 || length > 1970 {
		return nil, fmt.Errorf("invalid 15-minute bar count %d", length)
	}
	endpoint, err := url.Parse(aStockSinaMinuteURL)
	if err != nil || endpoint.Host == "" {
		return nil, errors.New("invalid Sina minute endpoint")
	}
	query := endpoint.Query()
	query.Set("symbol", symbol)
	query.Set("datalen", strconv.Itoa(length))
	query.Set("scale", "15")
	query.Set("ma", "no")
	endpoint.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", nonEmpty(strings.TrimSpace(s.cfg.UserAgent), "Mozilla/5.0"))
	// Never send the portal's internal service-token header to an external provider.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s 15-minute HTTP %d", symbol, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	return decodeAStockRobustBars(body, aStockNow())
}

func decodeAStockRobustBars(body []byte, now time.Time) (map[string]aStockRobustBar, error) {
	payload := strings.TrimSpace(string(body))
	if !strings.HasPrefix(payload, "[") {
		payload = strings.TrimSuffix(extractSinaAStockJSONPBody(payload), ")")
	}
	var rows []struct {
		Day                 string
		Open, Close, Volume json.RawMessage
	}
	if err := json.Unmarshal([]byte(payload), &rows); err != nil {
		return nil, fmt.Errorf("invalid 15-minute data: %w", err)
	}
	positive := func(v json.RawMessage) float64 {
		n, err := strconv.ParseFloat(strings.Trim(string(v), "\""), 64)
		if err != nil || n <= 0 || !aStockRobustFinite(n) {
			return 0
		}
		return n
	}
	bars := make(map[string]aStockRobustBar, len(rows))
	loc := aStockLocation()
	for _, r := range rows {
		end, err := time.ParseInLocation("2006-01-02 15:04:05", r.Day, loc)
		if err != nil || end.After(now) || end.Minute()%15 != 0 || end.Second() != 0 || positive(r.Volume) == 0 {
			continue
		}
		key := end.Format("2006-01-02 15:04")
		bar := aStockRobustBar{Open: positive(r.Open), Close: positive(r.Close)}
		if old, ok := bars[key]; ok && old != bar {
			return nil, fmt.Errorf("conflicting 15-minute bars at %s", key)
		}
		bars[key] = bar
	}
	return bars, nil
}

// Bound calls per batch, stop scheduling work when the request is cancelled,
// and let each worker write its own output slot.
func aStockRobustBatch[T any](ctx context.Context, n, workers int, load func(context.Context, int) (T, error)) ([]T, error) {
	out := make([]T, n)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var once sync.Once
	var failure error
	jobs := make(chan int)
	for i := 0; i < min(n, workers); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				v, err := load(ctx, j)
				if err != nil {
					once.Do(func() { failure = err; cancel() })
					return
				}
				out[j] = v
			}
		}()
	}
send:
	for i := range out {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	if failure != nil {
		return nil, failure
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func aStockRobustMedian(v []float64) float64 {
	sort.Float64s(v)
	k := len(v) / 2
	if len(v)%2 != 0 {
		return v[k]
	}
	return (v[k-1] + v[k]) / 2
}

func aStockRobustChange(value, prior float64) float64 {
	return 100 * (value/prior - 1)
}

// The offline panel rounds just the three stock features to five decimals.
func aStockRobustStockChange(value, prior float64) float64 {
	text := strconv.FormatFloat(aStockRobustChange(value, prior), 'f', 5, 64)
	result, _ := strconv.ParseFloat(text, 64)
	return result
}

func aStockRobustBarLength(date string, sessions int) int {
	day, _ := time.ParseInLocation("2006-01-02", date, aStockLocation())
	// The feed returns the most recent bars, including those after a historical cutoff.
	extra := max(0, int(aStockNow().Sub(day).Hours()/24))
	return min(1970, (sessions+1+extra)*16)
}

func (s *Server) loadAStockRobustMarket(ctx context.Context, strategyDate, signalTime string) (aStockRobustMarket, error) {
	if err := ctx.Err(); err != nil {
		return aStockRobustMarket{}, err
	}
	cutoff, err := time.ParseInLocation("2006-01-02 15:04", strategyDate+" "+signalTime, aStockLocation())
	// The auction window uses only completed prior-session bars, so allow
	// prewarming at 09:20. Publication still requires the 09:27 auction gate.
	if signalTime == "09:27" {
		cutoff = cutoff.Add(-7 * time.Minute)
	}
	if err != nil || cutoff.After(aStockNow()) || (signalTime != "09:27" && signalTime != "09:45" && signalTime != "13:15" && signalTime != "13:30") || !isLocalAStockTradingDay(strategyDate) {
		return aStockRobustMarket{}, fmt.Errorf("invalid or unfinished A-share signal %s %s", strategyDate, signalTime)
	}
	cache := &s.robustQuotes
	key, market := cache.window(strategyDate, signalTime)
	if market.Date != "" {
		return market, nil
	}
	length := aStockRobustBarLength(strategyDate, 100)
	data, err := aStockRobustBatch(ctx, len(aStockRobustIndices), 3, func(ctx context.Context, i int) (map[string]aStockRobustBar, error) {
		return s.loadAStockRobustBars(ctx, aStockRobustIndices[i], length)
	})
	if err != nil {
		return aStockRobustMarket{}, err
	}
	market, err = aStockRobustIndexSignal(strategyDate, signalTime, data)
	if err == nil {
		cache.Lock()
		if cache.key == key {
			cache.market = market
			cache.market.Dates = slices.Clone(market.Dates)
		}
		cache.Unlock()
	}
	return market, err
}

func aStockRobustIndexSignal(date, stamp string, data []map[string]aStockRobustBar) (aStockRobustMarket, error) {
	var m aStockRobustMarket
	calendar := map[string]bool{}
	for _, bars := range data {
		for key := range bars {
			if len(key) == 16 && key[:10] < date {
				calendar[key[:10]] = true
			}
		}
	}
	if len(data) != 3 || len(calendar) < 20 || (stamp == "09:27" && len(calendar) < 21) {
		return m, errors.New("need all three A-share indices and 20 prior closes")
	}
	for day := range calendar {
		m.Dates = append(m.Dates, day)
	}
	sort.Strings(m.Dates)
	m.Date, m.SignalTime, m.PrevDate = date, stamp, m.Dates[len(m.Dates)-1]
	history := m.Dates
	// After the opening auction the freshest *completed*
	// market and peer session is yesterday. Do not shift the order date.
	if stamp == "09:27" {
		if m.PrevDate != localAStockAdjacentTradingDay(date, -1) {
			return aStockRobustMarket{}, fmt.Errorf("stale A-share index data before %s", date)
		}
		date, stamp = m.PrevDate, "15:00"
		history = history[:len(history)-1]
	}
	history = history[len(history)-20:]
	m.Dates = append(m.Dates, m.Date)
	var move, intraday, ma5, ma20, prior5 []float64
	for i, bars := range data {
		now, open := bars[date+" "+stamp].Close, bars[date+" 09:45"].Open
		if now <= 0 || open <= 0 {
			return aStockRobustMarket{}, fmt.Errorf("missing %s signal bar at %s %s", aStockRobustIndices[i], date, stamp)
		}
		var sum5, sum20 float64
		for j, day := range history {
			close := bars[day+" 15:00"].Close
			if close <= 0 {
				return aStockRobustMarket{}, fmt.Errorf("missing %s close on %s", aStockRobustIndices[i], day)
			}
			sum20 += close
			if j >= 15 {
				sum5 += close
			}
		}
		prev := bars[history[19]+" 15:00"].Close
		move = append(move, aStockRobustChange(now, prev))
		intraday = append(intraday, aStockRobustChange(now, open))
		ma5 = append(ma5, aStockRobustChange(now, sum5/5))
		ma20 = append(ma20, aStockRobustChange(now, sum20/20))
		prior5 = append(prior5, aStockRobustChange(prev, bars[history[14]+" 15:00"].Close))
		if now > math.Max(prev, open) {
			m.Signal.UpVotes++
		}
		if open < now && now < prev {
			m.DownVotes++
		}
	}
	m.Signal.Market = aStockRobustMedian(move)
	m.Signal.Intraday = aStockRobustMedian(intraday)
	m.Signal.MA20 = aStockRobustMedian(ma20)
	m.Signal.Prior5 = aStockRobustMedian(prior5)
	m.MA5 = aStockRobustMedian(ma5)
	return m, nil
}

type aStockRobustBoard struct {
	name  string
	codes map[string]bool
}

// Read only the stored membership. Refreshing it during selection would
// introduce members not known on the day before the signal.
func (s *Server) loadAStockRobustBoards(ctx context.Context, date string) ([]aStockRobustBoard, error) {
	if strings.TrimSpace(s.cfg.ContentURL) == "" {
		return nil, errors.New("missing content service for A-share boards")
	}
	cutoff, err := time.ParseInLocation("2006-01-02", date, aStockLocation())
	if err != nil {
		return nil, err
	}
	var aliases []aStockHotspotSectorAlias
	seen := map[aStockHotspotSectorAlias]bool{}
	for _, topic := range aStockTopicRules() {
		for _, alias := range aStockHotspotSectorAliases(topic.Name) {
			if !seen[alias] {
				aliases = append(aliases, alias)
				seen[alias] = true
			}
		}
	}
	return aStockRobustBatch(ctx, len(aliases), 4, func(ctx context.Context, i int) (aStockRobustBoard, error) {
		a := aliases[i]
		board := aStockRobustBoard{name: a.SectorType + "_" + a.SectorName, codes: map[string]bool{}}
		q := url.Values{"sector_type": {a.SectorType}, "sector_name": {a.SectorName}, "limit": {"500"}}
		var result model.AStockSectorConstituentListResult
		err := s.getJSONWithContext(ctx, strings.TrimRight(s.cfg.ContentURL, "/")+"/api/v1/a-stock/sector-constituents?"+q.Encode(), &result)
		if err != nil {
			return board, fmt.Errorf("load %s: %w", board.name, err)
		}
		if len(result.Items) != result.Total || result.SectorType != a.SectorType || result.SectorName != a.SectorName {
			return board, fmt.Errorf("incomplete or mismatched sector list %s", board.name)
		}
		for _, r := range result.Items {
			if r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() || r.FetchedAt.IsZero() ||
				!r.CreatedAt.Before(cutoff) || !r.UpdatedAt.Before(cutoff) || !r.FetchedAt.Before(cutoff) {
				continue
			}
			if len(r.Code) == 6 && astockcode.IsShanghaiShenzhen(r.Code) {
				board.codes[r.Code] = true
			}
		}
		return board, nil
	})
}

type aStockRobustPrices struct {
	open, sessionOpen, now, prev, prior5 float64
	preopen                              bool
}

func aStockRobustPricesAt(m aStockRobustMarket, bars map[string]aStockRobustBar) aStockRobustPrices {
	if m.SignalTime == "09:27" {
		open := bars[m.PrevDate+" 09:45"].Open
		return aStockRobustPrices{
			preopen: true, open: open, sessionOpen: open,
			now:    bars[m.PrevDate+" 15:00"].Close,
			prev:   bars[m.Dates[len(m.Dates)-3]+" 15:00"].Close,
			prior5: bars[m.Dates[len(m.Dates)-7]+" 15:00"].Close,
		}
	}
	session := "09:45"
	if m.SignalTime != "09:45" {
		session = "13:15"
	}
	return aStockRobustPrices{
		open:        bars[m.Date+" 09:45"].Open,
		sessionOpen: bars[m.Date+" "+session].Open,
		now:         bars[m.Date+" "+m.SignalTime].Close,
		prev:        bars[m.PrevDate+" 15:00"].Close,
		prior5:      bars[m.Dates[len(m.Dates)-7]+" 15:00"].Close,
	}
}

func aStockRobustStockFeatures(p aStockRobustPrices) (aStockRobustQuote, bool) {
	if p.now <= 0 || p.prev <= 0 || p.prior5 <= 0 || p.sessionOpen <= 0 {
		return aStockRobustQuote{}, false
	}
	previousClose := p.prev
	if p.preopen {
		previousClose = p.now
	}
	q := aStockRobustQuote{Price: p.now, PreviousClose: previousClose,
		Ret5: aStockRobustStockChange(previousClose, p.prior5), Move: aStockRobustStockChange(p.now, p.prev),
		Impulse: aStockRobustStockChange(p.now, p.sessionOpen)}
	// The pre-open stock move is provisional. The caller applies the 09:25
	// auction price and the selector tests that move, never yesterday's.
	return q, q.Ret5 >= -10 && q.Ret5 < 0 && (p.preopen || (q.Move > -8 && q.Move < 8))
}

func aStockRobustPeerFeatures(q *aStockRobustQuote, code string, related []aStockRobustBoard, prices map[string]aStockRobustPrices) bool {
	seen := map[string]bool{code: true}
	rising := 0
	var moves, bounces []float64
	for _, b := range related {
		q.Boards = append(q.Boards, b.name)
		for peer := range b.codes {
			if seen[peer] {
				continue
			}
			seen[peer] = true
			p := prices[peer]
			if p.open <= 0 || p.now <= 0 || p.prev <= 0 {
				continue
			}
			moves = append(moves, aStockRobustChange(p.now, p.prev))
			bounces = append(bounces, aStockRobustChange(p.now, p.open))
			if p.now > p.prev {
				rising++
			}
		}
	}
	sort.Strings(q.Boards)
	q.Peers = len(moves)
	if q.Peers < 10 {
		return false
	}
	q.Strength = aStockRobustMedian(moves)
	q.Bounce = aStockRobustMedian(bounces)
	q.Breadth = 100 * float64(rising) / float64(q.Peers)
	return true
}

func (s *Server) loadAStockRobustStocks(ctx context.Context, m aStockRobustMarket, codes []string) (map[string]aStockRobustQuote, error) {
	out := map[string]aStockRobustQuote{}
	if len(m.Dates) < 21 || m.Dates[len(m.Dates)-1] != m.Date || m.Dates[len(m.Dates)-2] != m.PrevDate {
		return nil, errors.New("missing A-share market calendar")
	}
	if len(codes) == 0 {
		return out, nil
	}
	boards, err := s.loadAStockRobustBoards(ctx, m.Date)
	if err != nil {
		return nil, err
	}
	related := map[string][]aStockRobustBoard{}
	for _, b := range boards {
		for c := range b.codes {
			related[c] = append(related[c], b)
		}
	}
	if len(related) == 0 {
		return nil, errors.New("no A-share board membership known before the signal day")
	}
	// Share candidate bars with peer calculations. Exclude missing bars rather
	// than substituting a later tick, a stale close or a synthetic zero return.
	prices := map[string]aStockRobustPrices{}
	cache := &s.robustQuotes
	key, _ := cache.window(m.Date, m.SignalTime)
	load := func(target map[string]bool, sessions int) error {
		symbols := make([]string, 0, len(target))
		cache.Lock()
		for code := range target {
			if _, loaded := prices[code]; loaded {
				continue
			}
			if p, ok := cache.prices[code]; cache.key == key && ok && (sessions <= 2 || (p.prior5 > 0 && p.sessionOpen > 0)) {
				prices[code] = p
				continue
			}
			symbols = append(symbols, code)
		}
		cache.Unlock()
		sort.Strings(symbols)
		length := aStockRobustBarLength(m.Date, sessions)
		values, err := aStockRobustBatch(ctx, len(symbols), 16, func(ctx context.Context, i int) (aStockRobustPrices, error) {
			bars, err := s.loadAStockRobustBars(ctx, symbols[i], length)
			if err != nil {
				return aStockRobustPrices{}, err
			}
			p := aStockRobustPricesAt(m, bars)
			cache.savePrice(key, symbols[i], p)
			return p, nil
		})
		if err != nil {
			return err
		}
		for i, c := range symbols {
			prices[c] = values[i]
		}
		return nil
	}
	candidates := map[string]bool{}
	for _, c := range codes {
		if len(related[c]) > 0 {
			candidates[c] = true
		}
	}
	if err := load(candidates, 6); err != nil {
		return nil, err
	}
	peers := map[string]bool{}
	for code := range candidates {
		q, ok := aStockRobustStockFeatures(prices[code])
		if !ok {
			continue
		}
		out[code] = q
		for _, b := range related[code] {
			for c := range b.codes {
				peers[c] = true
			}
		}
	}
	peerSessions := 1
	if m.SignalTime == "09:27" {
		// Replaying after the close also needs the session before yesterday.
		peerSessions = 2
	}
	if err := load(peers, peerSessions); err != nil {
		return nil, err
	}
	for code, q := range out {
		if aStockRobustPeerFeatures(&q, code, related[code], prices) {
			out[code] = q
		} else {
			delete(out, code)
		}
	}
	return out, nil
}

func (s *Server) loadAStockRobustQuotes(ctx context.Context, strategyDate, signalTime string, codes []string) (aStockRobustMarket, map[string]aStockRobustQuote, error) {
	market, err := s.loadAStockRobustMarket(ctx, strategyDate, signalTime)
	if err != nil {
		return market, nil, err
	}
	period := "morning"
	if signalTime != "09:45" && signalTime != "09:27" {
		period = "afternoon"
	}
	if state, _, _ := aStockRobustRoute(period, "guarded", market.Signal); state == "pause" {
		return market, nil, nil
	}
	prices, err := s.loadAStockRobustStocks(ctx, market, codes)
	return market, prices, err
}
