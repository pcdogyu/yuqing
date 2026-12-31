package portal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/astockcalendar"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

const aStockRobustLabel = model.AStockRobustV2Label
const aStockRobustStart = model.AStockRobustV2Start

func aStockRobustActive(date, period string) bool {
	return date >= aStockRobustStart && (period == "morning" || period == "afternoon")
}

func aStockRobustClock(period string) (signal, entry string) {
	if period == "morning" {
		return "09:27", "09:30"
	}
	return "13:15", "13:15"
}

func aStockRobustWaiting(period string) string {
	signal, _ := aStockRobustClock(period)
	return aStockRobustLabel + " · 等待 " + signal + " 确认，本窗口尚未发布推荐"
}

// Only warm data that is final before the call. Never persist or publish
// simulated orders, auction prices or news from the 09:20 job.
func (s *Server) warmAStockRobust(parent context.Context, ctx aStockContext) {
	work, cancel := context.WithTimeout(parent, 110*time.Second)
	defer cancel()
	m, err := s.loadAStockRobustMarket(work, ctx.Date, "09:27")
	if err != nil {
		return
	}
	if state, _, _ := aStockRobustRoute("morning", "guarded", m.Signal); state == "pause" {
		return
	}
	_, codes := aStockRobustCandidates(&ctx)
	flows, err := s.aStockRobustFlows(work, m.PrevDate, codes)
	if err != nil {
		return
	}
	var eligible []string
	for _, code := range codes {
		if flows[code] > 0 && flows[code] < 1e8 {
			eligible = append(eligible, code)
		}
	}
	_, _ = s.loadAStockRobustStocks(work, m, eligible)
}

func aStockRobustWindow(date, period string, now time.Time) bool {
	now = now.In(aStockLocation())
	if date != now.Format("2006-01-02") {
		return false
	}
	stamp := now.Format("15:04")
	if period == "morning" {
		return stamp >= "09:27" && stamp < "09:30"
	}
	return period == "afternoon" && stamp >= "13:15" && stamp < "13:30"
}

var aStockRobustEvidenceRE = regexp.MustCompile("有效证据 ([0-9]+)")

type aStockRobustCandidate struct {
	stock aStockMarketCandidate
	rec   aStockRecommendation
	row   aStockRobustRow
}

func aStockRobustAudit(ctx *aStockContext, run model.AStockRecommendationCandidateAuditRun, cutoff time.Time) error {
	if run.StrategyDate != ctx.Date || run.Period != ctx.Period || run.Phase != aStockRecommendationPhasePreopen ||
		run.CreatedAt.IsZero() || !run.CreatedAt.Before(cutoff) || run.CreatedAt.In(aStockLocation()).Format("2006-01-02") != ctx.Date ||
		run.ValidCandidateCount != len(run.Items) || len(run.Items) == 0 {
		return fmt.Errorf("盘前候选池未完整锁定或生成时间超出信号截点")
	}
	ctx.CandidateAuditRawCount = run.RawCandidateCount
	ctx.robustAuditHotspots = make(map[string][]string, len(run.Items))
	ctx.CandidateAuditExits = map[string]aStockCandidateAuditExit{}
	seen := map[string]bool{}
	for _, it := range run.Items {
		code := normalizeAStockCode(it.Code)
		if code == "" || seen[code] {
			return fmt.Errorf("盘前代码重复或无效")
		}
		seen[code] = true
		ctx.robustAuditHotspots[code] = it.Hotspots
		c := aStockMarketCandidate{Code: code, Name: it.Name, AuctionAmount: it.AuctionAmount, Rank: it.AuctionRank, MatchedScore: it.InitialScore, Sources: it.Sources, Keywords: it.Keywords}
		ctx.CandidateAuditCandidates = append(ctx.CandidateAuditCandidates, c)
		stage := nonEmpty(it.ExitStage, it.Status)
		if stage != "selected" && stage != "ranking" {
			ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{Stage: stage, Reason: it.ExitReason}
		}
		var parts []aStockRecommendationScoreComponent
		if json.Unmarshal([]byte(it.ScoreBreakdown), &parts) != nil || len(parts) == 0 {
			continue
		}
		hotspot := it.MatchedHotspot
		if hotspot == "" && len(it.Hotspots) == 1 {
			hotspot = it.Hotspots[0]
		}
		rec := aStockRecommendation{Code: code, Name: it.Name, Hotspot: hotspot, MarketScore: it.FinalScore, ScoreBreakdown: parts}
		ctx.CandidateAuditScored = append(ctx.CandidateAuditScored, rec)
	}
	ctx.MarketCandidateCount = len(run.Items)
	return nil
}

func aStockRobustCandidates(ctx *aStockContext) (map[string]aStockRobustCandidate, []string) {
	scored := map[string]aStockRecommendation{}
	for _, r := range ctx.CandidateAuditScored {
		scored[r.Code] = r
	}
	eligible := map[string]aStockRobustCandidate{}
	var codes []string
	for _, c := range ctx.CandidateAuditCandidates {
		r, ok := scored[c.Code]
		if !ok || isBlockedAStockRecommendationStock(c.Code, c.Name) || isAStockExDividendMarkedName(c.Name) {
			continue
		}
		stage := nonEmpty(ctx.CandidateAuditExits[c.Code].Stage, "ranking")
		switch stage {
		case "ranking", "selected", "negative_no_evidence", "recent_recommendation":
		default:
			continue
		}
		if isAStockNegativeNoEvidenceRecommendation(r) {
			stage = "negative_no_evidence"
		}
		row := aStockRobustRow{Code: c.Code, Name: c.Name, Stage: stage, Auction: c.AuctionAmount}
		for _, part := range r.ScoreBreakdown {
			if part.Factor == aStockScoreFactorEmotion {
				row.Emotion += part.Score
			}
			if part.Label == "个股证据" {
				if match := aStockRobustEvidenceRE.FindStringSubmatch(part.Detail); len(match) == 2 {
					row.Evidence, _ = strconv.Atoi(match[1])
				}
			}
		}
		row.Emotion = min(300, row.Emotion)
		eligible[c.Code] = aStockRobustCandidate{c, r, row}
		codes = append(codes, c.Code)
	}
	return eligible, codes
}

func (s *Server) aStockRobustFlows(work context.Context, prev string, codes []string) (map[string]float64, error) {
	flows := map[string]float64{}
	for len(codes) > 0 {
		n := min(len(codes), 400)
		q := url.Values{"indicator": {"5日"}, "date": {prev}, "codes": {strings.Join(codes[:n], ",")}, "page_size": {"500"}}
		var data model.AStockStockFundFlowListResult
		if err := s.getJSONWithContext(work, strings.TrimRight(s.cfg.ContentURL, "/")+"/api/v1/a-stock/stock-fund-flows?"+q.Encode(), &data); err != nil || data.Date != prev || data.Indicator != "5日" || len(data.Items) != data.Total {
			return nil, fmt.Errorf("前一交易日资金数据不可核实")
		}
		for _, r := range data.Items {
			if r.TradeDate == prev && r.Indicator == "5日" && r.FetchedAt.In(aStockLocation()).Format("2006-01-02") == prev {
				flows[r.Code] = r.MainNetInflow
			}
		}
		codes = codes[n:]
	}
	return flows, nil
}

func (s *Server) aStockRobustLatest(work context.Context, ctx *aStockContext, codes []string) (map[string]string, error) {
	latest := map[string]string{}
	if len(codes) == 0 {
		return latest, nil
	}
	q := url.Values{"date": {ctx.Date}, "period": {ctx.Period}, "codes": {strings.Join(codes, ",")}}
	var data model.AStockRecommendationLatestDateListResult
	if err := s.getJSONWithContext(work, strings.TrimRight(s.cfg.ContentURL, "/")+"/api/v1/a-stock/recommendation-latest-dates?"+q.Encode(), &data); err != nil || data.StrategyDate != ctx.Date || data.Period != ctx.Period {
		return nil, fmt.Errorf("90 日去重历史读取失败")
	}
	for _, item := range data.Items {
		latest[item.Code] = item.LatestDate
	}
	return latest, nil
}

func aStockRobustCutoff(m aStockRobustMarket) string {
	if len(m.Dates) > aStockRecentLookbackDays {
		return m.Dates[len(m.Dates)-1-aStockRecentLookbackDays]
	}
	date := m.Date
	for i := 0; i < aStockRecentLookbackDays; i++ {
		date = astockcalendar.AdjacentTradingDay(date, -1)
	}
	return date
}

func aStockRobustEmpty(ctx *aStockContext, msg string) {
	ctx.Recommendations = nil
	ctx.Backtests = nil
	ctx.GeneratedRecommendationCount = 0
	ctx.EmptyReason = aStockRobustLabel + " · " + msg
	ctx.BacktestStatus = ctx.EmptyReason
}

func (s *Server) previewAStockRobust(date, period string) aStockContext {
	ctx := newAStockBaseContext(date, period, 1, false, false, false, false, aStockRecommendationPhasePreopen)
	cache := newAStockRequestCache()
	if err := s.populateAStockContextArticleStatsWithCache(&ctx, 1, cache); err != nil {
		ctx.LoadMessage = err.Error()
		return ctx
	}
	return s.runAStockRobust(ctx, cache, false, true, true)
}

func (s *Server) aStockRobustAuction(cutoff time.Time) (map[string]model.AStockAuctionAmount, error) {
	return s.aStockRobustAuctionWithContext(context.Background(), cutoff)
}
func (s *Server) aStockRobustAuctionWithContext(work context.Context, cutoff time.Time) (map[string]model.AStockAuctionAmount, error) {
	date := cutoff.In(aStockLocation()).Format("2006-01-02")
	var page model.AStockAuctionListResult
	if err := s.getJSONWithContext(work, s.cfg.ContentURL+"/api/v1/a-stock/auction?capture_slot=0925&items_only=1&page=1&page_size=6000&date="+date, &page); err != nil || page.Date != date || page.CaptureSlot != "0925" || page.Total != len(page.Items) {
		return nil, fmt.Errorf("09:25 竞价快照不完整")
	}
	result := map[string]model.AStockAuctionAmount{}
	for _, it := range page.Items {
		if it.TradeDate != date || it.CaptureSlot != "0925" || it.AuctionPrice <= 0 || it.AuctionVolume <= 0 && it.AuctionAmount <= 0 {
			continue
		}
		if it.FetchedAt.Before(cutoff.Add(-2*time.Minute)) || it.FetchedAt.After(cutoff) || it.CreatedAt.IsZero() || it.UpdatedAt.IsZero() || it.CreatedAt.After(cutoff) || it.UpdatedAt.After(cutoff) {
			continue
		}
		if _, duplicate := result[it.Code]; duplicate {
			return nil, fmt.Errorf("09:25 竞价代码重复")
		}
		result[it.Code] = it
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("缺少信号前可用的 09:25 竞价")
	}
	return result, nil
}

func (s *Server) robustRows(work context.Context, ctx *aStockContext, market aStockRobustMarket, entry time.Time, cache *aStockRequestCache) ([]aStockRobustRow, map[string]string, map[string]float64, error) {
	eligible, codes := aStockRobustCandidates(ctx)
	flows, err := s.aStockRobustFlows(work, market.PrevDate, codes)
	if err != nil {
		return nil, nil, nil, err
	}
	morning := ctx.Period == "morning"
	auction := ctx.robustAuction
	if morning && len(auction) == 0 {
		auction, err = s.aStockRobustAuctionWithContext(work, entry)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if ctx.CandidateAuditExits == nil {
		ctx.CandidateAuditExits = map[string]aStockCandidateAuditExit{}
	}
	var filtered []string
	for _, code := range codes {
		f, ok := flows[code]
		if !ok {
			ctx.FundFlowMissingCount++
		}
		if !(f > 0 && f < 1e8) {
			ctx.FundFlowFiltered++
			ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{"fund_flow", "昨日 5 日净流入缺失或不在 (0, 1 亿元)"}
			continue
		}
		if morning && auction[code].AuctionPrice <= 0 {
			ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{"auction", "竞价缺失或晚于 09:27"}
			continue
		}
		filtered = append(filtered, code)
	}
	quotes, err := s.loadAStockRobustStocks(work, market, filtered)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("板块及个股行情读取失败")
	}
	var ready []string
	for _, code := range filtered {
		if _, ok := quotes[code]; ok {
			ready = append(ready, code)
		} else {
			ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{"market_risk", "回调条件未通过或有效行情不足"}
		}
	}
	if len(ready) == 0 {
		return nil, nil, nil, nil
	}
	// The three checks use independent upstream resources. Only the event
	// lookup touches the mutable request cache. Join before inspecting results.
	prev, _ := time.ParseInLocation("2006-01-02 15:04", market.PrevDate+" 15:00", aStockLocation())
	var latest map[string]string
	var screen aStockRobustNews
	var latestErr, newsErr error
	var checks sync.WaitGroup
	checks.Add(2)
	go func() {
		defer checks.Done()
		latest, latestErr = s.aStockRobustLatest(work, ctx, ready)
	}()
	go func() {
		defer checks.Done()
		screen, newsErr = s.loadAStockRobustNewsWithContext(work, prev, entry)
	}()
	events, eventErr := s.loadAStockDividendEventsWithContext(work, ctx.Date, ready, cache)
	checks.Wait()
	if latestErr != nil {
		return nil, nil, nil, latestErr
	}
	if newsErr != nil {
		return nil, nil, nil, newsErr
	}
	if eventErr == nil && events.Date != ctx.Date {
		return nil, nil, nil, fmt.Errorf("除权事件日期不匹配")
	}
	excluded, isolated, err := aStockRobustEventFilter(ctx.Period, ready, events, eventErr)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx.robustIsolated = isolated
	inferred := aStockRobustPMTopics(ctx)
	ctx.robustTopicRecovery = make(map[string]string)
	topics := screen.visibleHotspots(ctx.Hotspots)
	cooldown := aStockRobustCutoff(market)
	var rows []aStockRobustRow
	prices := map[string]float64{}
	for _, code := range ready {
		c, q := eligible[code], quotes[code]
		if excluded[code] {
			ctx.ExDividendFiltered++
			ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{"ex_dividend", "除权窗口"}
			continue
		}
		r := c.row
		r.Flow5, r.Ret5, r.Move, r.Impulse = flows[code], q.Ret5, q.Move, q.Impulse
		r.Boards, r.Peers, r.Strength, r.Breadth, r.Bounce = q.Boards, q.Peers, q.Strength, q.Breadth, q.Bounce
		if morning {
			a := auction[code]
			r.Auction = a.AuctionAmount
			r.Move = aStockRobustStockChange(a.AuctionPrice, q.PreviousClose)
			// No session open exists before the auction. Use the gap as the
			// confirmation for rotation; never read a same-day intraday bar.
			r.Impulse = r.Move
		}
		r.Cooldown = latest[code] >= cooldown
		recovered := r.Stage == "negative_no_evidence" && c.rec.Hotspot == "" && inferred[code] != ""
		if recovered {
			c.rec.Hotspot = inferred[code]
		}
		r.Veto = screen.veto(c.rec, c.stock, topics)
		if r.Stage == "negative_no_evidence" && !aStockNewsTopicConfirmed(c.rec, c.stock, topics) {
			if r.Veto == "" {
				r.Veto = "个股证据或题材未核实"
			}
		}
		if isolated[code] {
			r.Veto = "单股除权信息未核实，隔离留空"
		} else if recovered && r.Veto == "" {
			ctx.robustTopicRecovery[code] = c.rec.Hotspot
		}
		rows = append(rows, r)
		prices[code] = q.PreviousClose
	}
	return rows, latest, prices, nil
}

func aStockRobustPublish(ctx *aStockContext, m aStockRobustMarket, result aStockRobustResult, defense string) {
	if ctx.CandidateAuditExits == nil {
		ctx.CandidateAuditExits = map[string]aStockCandidateAuditExit{}
	}
	for code, why := range result.Rejected {
		stage := "robust_filter"
		if why == "cooldown" {
			stage = "recent_recommendation"
			ctx.RecentFiltered++
		}
		ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{stage, why}
	}
	for code := range ctx.robustIsolated {
		ctx.CandidateAuditExits[code] = aStockCandidateAuditExit{"event_isolated", "单股除权信息未核实，隔离留空"}
	}
	signal, entry := aStockRobustClock(ctx.Period)
	labels := map[string]string{"up": "上行回调", "recovery": "午盘修复", "trend": "午盘趋势", "down": "下行修复", "rotation": "轮动回升", "pause": "暂停"}
	info := fmt.Sprintf("%s · %s %s · %s · 大盘 %+.2f%% · 通过 %d · 留空 %d", aStockRobustLabel, signal, labels[result.Branch], defense, m.Signal.Market, result.Passed, result.Withheld)
	if ctx.Period == "morning" {
		info += " · 昨收环境与 09:25 竞价"
	} else if ctx.Period == "afternoon" && result.Branch != "pause" {
		info += fmt.Sprintf(" · 午盘题材复核通过 %d · 单股异常隔离 %d", len(ctx.robustTopicRecovery), len(ctx.robustIsolated))
	}
	ctx.BacktestStatus = info
	ctx.GeneratedRecommendationCount = len(result.Selected)
	if len(result.Selected) == 0 {
		reasons := map[string]string{"weak": "行情过弱", "wait_pm": "等待午盘确认", "above_ma20": "趋势未确认", "unconfirmed": "大盘未确认", "no_match": "无满足条件的候选", "cooldown": "90 日去重", "withheld": "风险复核拦截"}
		ctx.EmptyReason = info + " · " + nonEmpty(reasons[result.Reason], result.Reason)
		return
	}
	scored := map[string]aStockRecommendation{}
	for _, r := range ctx.CandidateAuditScored {
		scored[r.Code] = r
	}
	for i, p := range result.Selected {
		r := scored[p.Code]
		r.Rank = i + 1
		r.EntryTime = entry
		r.StrategyKey = model.AStockRobustV2Strategy
		r.FundFlow5D = fmt.Sprintf("%.2f 万元", p.Flow5/10000)
		r.Reason = fmt.Sprintf("%s · %s · 参考仓位 %.2f%% · 信号 %s · 5日回调 %.2f%% · 前5日净流入 %s · 板块上涨占比 %.1f%% · 板块 %+.2f%% · %s", aStockRobustLabel, labels[result.Branch], p.Weight*100, signal, p.Ret5, r.FundFlow5D, p.Breadth, p.Strength, defense)
		if topic := ctx.robustTopicRecovery[p.Code]; topic != "" {
			r.Hotspot = topic
			r.Reason += " · 同批题材复核通过（" + topic + "）"
		}
		ctx.Recommendations = append(ctx.Recommendations, r)
	}
}

func (s *Server) selectAStockRobust(ctx *aStockContext, cache *aStockRequestCache) (aStockRobustLedger, aStockRobustSession, error) {
	var session aStockRobustSession
	signal, _ := aStockRobustClock(ctx.Period)
	entry, err := time.ParseInLocation("2006-01-02 15:04", ctx.Date+" "+signal, aStockLocation())
	if err != nil || aStockNow().Before(entry) {
		return nil, session, fmt.Errorf("未到 %s 信号时间", signal)
	}
	if len(ctx.CandidateAuditCandidates) == 0 {
		run, ok := s.loadAStockRecommendationCandidateAuditRun(model.AStockRecommendationCandidateAuditFilter{StrategyDate: ctx.Date, Period: ctx.Period, Phase: aStockRecommendationPhasePreopen})
		if !ok {
			return nil, session, fmt.Errorf("盘前候选审计未就绪")
		}
		cutoff := entry
		if ctx.Period == "morning" {
			cutoff = entry.Add(3 * time.Minute)
		}
		if err := aStockRobustAudit(ctx, run, cutoff); err != nil {
			return nil, session, err
		}
	}
	budget := 115 * time.Second
	if cache != nil && cache.morningSignal {
		budget = aStockMorningBudget(aStockNow(), 9, 29, 15)
		if budget <= 0 {
			return nil, session, fmt.Errorf("早盘计算超时，不补发")
		}
	}
	work, cancel := context.WithTimeout(cache.work(), budget)
	defer cancel()
	m, err := s.loadAStockRobustMarket(work, ctx.Date, signal)
	if err != nil {
		return nil, session, fmt.Errorf("三指数行情不完整，暂停推荐")
	}
	ledger, err := readAStockRobustLedger()
	if err != nil {
		return nil, session, fmt.Errorf("滚动记录不可用")
	}
	defense, trainErr := ledger.choose(work, m, ctx.Period, s.loadAStockRobustBars)
	var rows []aStockRobustRow
	var latest map[string]string
	var prev map[string]float64
	if state, _, _ := aStockRobustRoute(ctx.Period, defense, m.Signal); state != "pause" {
		rows, latest, prev, err = s.robustRows(work, ctx, m, entry, cache)
		if err != nil {
			return nil, session, err
		}
	}
	if work.Err() != nil {
		return nil, session, fmt.Errorf("信号计算超时")
	}
	session = ledger.reserve(m, ctx.Period, defense, aStockRobustCutoff(m), rows, latest)
	for _, positions := range session.Shadows {
		for i, p := range positions {
			positions[i].Previous = prev[p.Code]
		}
	}
	result := aStockRobustSelect(ctx.Period, defense, m.Signal, rows)
	aStockRobustPublish(ctx, m, result, defense)
	if trainErr != nil {
		ctx.BacktestStatus += " · 训练数据不足，采用默认防守"
	}
	return ledger, session, nil
}

func (s *Server) runAStockRobust(ctx aStockContext, cache *aStockRequestCache, persist, force, rebuild bool) aStockContext {
	official := isAStockOfficialSelectionContextForDate(ctx.Date, ctx.IgnoreRecent, ctx.IgnoreLimitUp, ctx.IgnoreFundFlow, ctx.TodayMarketFilterEnabled)
	publish := persist && force && official
	if publish {
		s.aStockRobustMu.Lock()
		defer s.aStockRobustMu.Unlock()
	}
	// A refresh outside the live window can mark an existing selection only.
	// It cannot reselect using post-signal data or resurrect a withheld slot.
	live := aStockRobustWindow(ctx.Date, ctx.Period, aStockNow())
	if persist || !force {
		if (!live || !rebuild || !publish || ctx.Period == "morning") && s.applyAStockRecommendationSnapshotReadOnlyWithCache(&ctx, cache) {
			if persist && force && len(ctx.Recommendations) > 0 && !(ctx.Period == "morning" && live) {
				var status string
				ctx.Recommendations, ctx.Backtests, status, ctx.LimitUpFiltered = s.loadAStockLockedMarketView(ctx.Date, ctx.Period, ctx.Recommendations)
				s.restoreAStockBacktestsFromSnapshotWithCache(&ctx, cache)
				ctx.BacktestStatus = appendAStockBacktestStatus(ctx.BacktestStatus, status)
				if err := s.saveAStockRecommendationSnapshot(ctx); err != nil {
					ctx.LoadMessage = "回调分层快照刷新失败"
				}
			}
			return ctx
		}
		if !live || !publish {
			ctx.EmptyReason = aStockRobustWaiting(ctx.Period)
			ctx.BacktestStatus = ctx.EmptyReason
			return ctx
		}
	}
	if publish && ctx.Period == "morning" {
		if cache == nil || !cache.morningSignal || len(ctx.robustAuction) == 0 || len(ctx.CandidateAuditCandidates) == 0 || len(ctx.CandidateAuditScored) == 0 {
			aStockRobustEmpty(&ctx, "缺少本次 09:27 完整竞价候选池，不使用预热名单")
			ctx.LoadMessage = ctx.EmptyReason
			return ctx
		}
		// Freeze the raw pool before any flow, cooldown or market rejections.
		// The handler must not replace it with post-selection exits.
		if aStockMorningBudget(aStockNow(), 9, 29, 15) <= 0 || cache.work().Err() != nil || s.saveAStockRecommendationCandidateAuditWithContext(cache.work(), ctx, aStockRecommendationPhasePreopen) != nil {
			aStockRobustEmpty(&ctx, "早盘候选池未能在时限内锁定")
			ctx.LoadMessage = ctx.EmptyReason
			return ctx
		}
	}
	ledger, session, err := s.selectAStockRobust(&ctx, cache)
	if err != nil {
		aStockRobustEmpty(&ctx, err.Error())
		ctx.LoadMessage = ctx.EmptyReason
		return ctx
	}
	if !publish {
		return ctx
	}
	publishable := func() bool {
		now := aStockNow()
		return aStockRobustWindow(ctx.Date, ctx.Period, now) && cache.work().Err() == nil &&
			(ctx.Period != "morning" || aStockMorningBudget(now, 9, 29, 25) > 0)
	}
	if !publishable() {
		aStockRobustEmpty(&ctx, "错过发布时限，本窗口不补发")
		ctx.LoadMessage = ctx.EmptyReason
		return ctx
	}
	if err := ledger.save(session); err != nil {
		aStockRobustEmpty(&ctx, "滚动记录保存失败")
		ctx.LoadMessage = ctx.EmptyReason
		return ctx
	}
	if !publishable() || s.saveAStockRecommendationSelectionsWithContext(cache.work(), ctx) != nil {
		aStockRobustEmpty(&ctx, "分层选股写入失败或超过时限")
		ctx.LoadMessage = ctx.EmptyReason
		return ctx
	}
	if !publishable() || s.saveAStockRecommendationSnapshotWithContext(cache.work(), ctx) != nil {
		ctx.LoadMessage = "分层快照写入失败或超过时限"
	}
	s.clearAStockPageCaches(ctx.Date)
	return ctx
}
