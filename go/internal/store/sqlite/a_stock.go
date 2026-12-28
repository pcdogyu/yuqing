package sqlite

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/astockcode"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

var aStockAuctionSHSZFilterSQL = astockcode.SQLWhere()

const (
	aStockAuctionCaptureSlot0920 = "0920"
	aStockAuctionCaptureSlot0925 = "0925"
	aStockAuctionCaptureSlot0929 = "0929"
	aStockAuctionCaptureSlot0930 = "0930"
)

func (s *Store) UpsertAStockAuctionAmounts(ctx context.Context, tradeDate string, items []model.AStockAuctionAmount, replace bool) (model.AStockAuctionUpsertResult, error) {
	tradeDate = strings.TrimSpace(tradeDate)
	items = normalizeAStockAuctionSnapshotUnits(items)
	defaultCaptureSlot := aStockAuctionCaptureSlot0929
	for _, item := range items {
		if slot := normalizeAStockAuctionCaptureSlot(item.CaptureSlot); slot != "" {
			defaultCaptureSlot = slot
			break
		}
	}
	result := model.AStockAuctionUpsertResult{Date: tradeDate, CaptureSlot: defaultCaptureSlot, Total: len(items)}
	if tradeDate == "" {
		for _, item := range items {
			if strings.TrimSpace(item.TradeDate) != "" {
				tradeDate = strings.TrimSpace(item.TradeDate)
				result.Date = tradeDate
				break
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if replace {
		replaceKeys := map[string]string{}
		if tradeDate != "" {
			replaceKeys[tradeDate+"|"+defaultCaptureSlot] = defaultCaptureSlot
		}
		for _, item := range items {
			if date := strings.TrimSpace(item.TradeDate); date != "" {
				slot := normalizeAStockAuctionCaptureSlot(item.CaptureSlot)
				if slot == "" {
					slot = defaultCaptureSlot
				}
				replaceKeys[date+"|"+slot] = slot
			}
		}
		for key, slot := range replaceKeys {
			date := strings.SplitN(key, "|", 2)[0]
			if _, err = tx.ExecContext(ctx, `DELETE FROM a_stock_auction_amounts WHERE trade_date = ? AND capture_slot = ?`, date, slot); err != nil {
				return result, err
			}
		}
	}

	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO a_stock_auction_amounts (trade_date, capture_slot, code, name, auction_price, auction_volume, auction_amount, source, status, fetched_at, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(trade_date, capture_slot, code) DO UPDATE SET
	name = excluded.name,
	auction_price = excluded.auction_price,
	auction_volume = excluded.auction_volume,
	auction_amount = excluded.auction_amount,
	source = excluded.source,
	status = excluded.status,
	fetched_at = excluded.fetched_at,
	updated_at = excluded.updated_at`)
	if err != nil {
		return result, err
	}
	defer stmt.Close()

	codeNames := make([]string, 0, len(items))
	for _, item := range items {
		if code := astockcode.Normalize(item.Code); code != "" {
			codeNames = append(codeNames, code)
		}
	}
	resolvedNames, err := loadAStockCodeNameMapTx(ctx, tx, codeNames)
	if err != nil {
		return result, err
	}

	now := time.Now().UTC()
	for _, item := range items {
		date := nonEmpty(strings.TrimSpace(item.TradeDate), tradeDate)
		captureSlot := normalizeAStockAuctionCaptureSlot(item.CaptureSlot)
		if captureSlot == "" {
			captureSlot = defaultCaptureSlot
		}
		code := astockcode.Normalize(item.Code)
		name := astockcode.DisplayName(code, item.Name)
		if resolved := astockcode.DisplayName(code, resolvedNames[code]); astockcode.HasResolvedName(code, resolved) {
			name = resolved
		}
		if date == "" || !astockcode.IsShanghaiShenzhen(code) || !astockcode.HasResolvedName(code, name) {
			continue
		}
		existed := false
		if !replace {
			if scanErr := tx.QueryRowContext(ctx, `SELECT 1 FROM a_stock_auction_amounts WHERE trade_date = ? AND capture_slot = ? AND code = ?`, date, captureSlot, code).Scan(new(int)); scanErr == nil {
				existed = true
			} else if scanErr != sql.ErrNoRows {
				err = scanErr
				return result, err
			}
		}
		fetchedAt := item.FetchedAt
		if fetchedAt.IsZero() {
			fetchedAt = now
		}
		createdAt := item.CreatedAt
		if createdAt.IsZero() {
			createdAt = now
		}
		updatedAt := item.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = now
		}
		if _, err = stmt.ExecContext(
			ctx,
			date,
			captureSlot,
			code,
			name,
			item.AuctionPrice,
			item.AuctionVolume,
			item.AuctionAmount,
			strings.TrimSpace(item.Source),
			nonEmpty(strings.TrimSpace(item.Status), "ok"),
			fetchedAt.UTC().Format(time.RFC3339),
			createdAt.UTC().Format(time.RFC3339),
			updatedAt.UTC().Format(time.RFC3339),
		); err != nil {
			return result, err
		}
		if existed {
			result.Updated++
		} else {
			result.Inserted++
		}
	}
	err = tx.Commit()
	return result, err
}

func normalizeAStockAuctionCaptureSlot(value string) string {
	switch strings.TrimSpace(value) {
	case aStockAuctionCaptureSlot0920:
		return aStockAuctionCaptureSlot0920
	case aStockAuctionCaptureSlot0925:
		return aStockAuctionCaptureSlot0925
	case aStockAuctionCaptureSlot0929:
		return aStockAuctionCaptureSlot0929
	case aStockAuctionCaptureSlot0930:
		return aStockAuctionCaptureSlot0930
	default:
		return ""
	}
}

func normalizeAStockAuctionSnapshotUnits(items []model.AStockAuctionAmount) []model.AStockAuctionAmount {
	if !shouldNormalizeAStockAuctionSnapshotUnits(items) {
		return items
	}
	normalized := append([]model.AStockAuctionAmount(nil), items...)
	for i := range normalized {
		if normalized[i].AuctionVolume > 0 {
			normalized[i].AuctionVolume = normalized[i].AuctionVolume / 100
		}
		if normalized[i].AuctionAmount > 0 {
			normalized[i].AuctionAmount = normalized[i].AuctionAmount / 100
		}
	}
	return normalized
}

func shouldNormalizeAStockAuctionSnapshotUnits(items []model.AStockAuctionAmount) bool {
	if len(items) < 1000 {
		return false
	}
	snapshotSourceCount := 0
	totalVolume := 0.0
	totalAmount := 0.0
	for _, item := range items {
		switch strings.TrimSpace(item.Source) {
		case "eastmoney_clist", "akshare_spot_em":
			snapshotSourceCount++
		}
		totalVolume += item.AuctionVolume
		totalAmount += item.AuctionAmount
	}
	if snapshotSourceCount*2 < len(items) {
		return false
	}
	return totalAmount >= 1000000000000 || totalVolume >= 100000000
}

func (s *Store) ListAStockAuctionAmounts(ctx context.Context, filter model.AStockAuctionFilter) (model.AStockAuctionListResult, error) {
	filter.Page = max(filter.Page, 1)
	filter.PageSize = max(filter.PageSize, 1)
	if filter.PageSize > 6000 {
		filter.PageSize = 6000
	}
	filter.TrendDays = normalizeAStockAuctionTrendDays(filter.TrendDays)
	requestedCaptureSlot := strings.TrimSpace(filter.CaptureSlot)
	filter.CaptureSlot = normalizeAStockAuctionCaptureSlot(filter.CaptureSlot)
	result := model.AStockAuctionListResult{Page: filter.Page, PageSize: filter.PageSize, Keyword: strings.TrimSpace(filter.Keyword)}
	// The pre-open selector needs one exact capture. Do not scan historical
	// trends or substitute an adjacent slot when the requested one is absent.
	if filter.ItemsOnly && strings.TrimSpace(filter.Date) != "" && filter.CaptureSlot != "" {
		result.Date, result.CaptureSlot = strings.TrimSpace(filter.Date), filter.CaptureSlot
		return s.listAStockAuctionItems(ctx, result, true)
	}
	dates, err := s.latestAStockAuctionDates(ctx, 7)
	if err != nil {
		return result, err
	}
	result.Dates = dates
	trendSeries, err := s.listAStockAuctionTrendSeries(ctx, filter.TrendDays)
	if err != nil {
		return result, err
	}
	finalTrend := mergeAStockAuctionFinalTrendSeries(trendSeries[aStockAuctionCaptureSlot0929], trendSeries[aStockAuctionCaptureSlot0930])
	if len(finalTrend) > 0 {
		trendSeries[aStockAuctionCaptureSlot0929] = finalTrend
	}
	result.TrendSeries = trendSeries
	result.Trend = finalTrend
	result.LatestDate = ""
	if len(dates) > 0 {
		result.LatestDate = dates[0]
	}
	result.Date = strings.TrimSpace(filter.Date)
	if result.Date == "" {
		result.Date = result.LatestDate
	}
	if result.Date == "" {
		result.Items = []model.AStockAuctionAmount{}
		return result, nil
	}
	if requestedCaptureSlot != "" && filter.CaptureSlot == "" {
		result.Items = []model.AStockAuctionAmount{}
		result.CaptureSlot = requestedCaptureSlot
		return result, nil
	}
	result.CaptureSlot, err = s.resolveAStockAuctionCaptureSlot(ctx, result.Date, filter.CaptureSlot)
	if err != nil {
		return result, err
	}
	if result.CaptureSlot == "" {
		result.Items = []model.AStockAuctionAmount{}
		return result, nil
	}
	return s.listAStockAuctionItems(ctx, result, false)
}

func (s *Store) listAStockAuctionItems(ctx context.Context, result model.AStockAuctionListResult, itemsOnly bool) (model.AStockAuctionListResult, error) {
	where := withAStockAuctionSHSZWhere(`WHERE trade_date = ? AND capture_slot = ?`)
	args := []any{result.Date, result.CaptureSlot}
	keyword := result.Keyword
	if keyword != "" {
		like := "%" + keyword + "%"
		where += ` AND (code LIKE ? OR name LIKE ?)`
		args = append(args, like, like)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM a_stock_auction_amounts `+where, args...).Scan(&result.Total); err != nil {
		return result, err
	}

	if !itemsOnly {
		if err := s.loadAStockAuctionSummary(ctx, &result); err != nil {
			return result, err
		}
	}

	offset := (result.Page - 1) * result.PageSize
	queryArgs := append(args, result.PageSize, offset)
	rows, err := s.db.QueryContext(ctx, `
SELECT trade_date, capture_slot, code, name, auction_price, auction_volume, auction_amount, source, status, fetched_at, created_at, updated_at
FROM a_stock_auction_amounts `+where+`
ORDER BY auction_amount DESC, code ASC
LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	items := make([]model.AStockAuctionAmount, 0, result.PageSize)
	for rows.Next() {
		item, scanErr := scanAStockAuctionAmount(rows)
		if scanErr != nil {
			return result, scanErr
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	result.Items = items
	return result, nil
}

func (s *Store) resolveAStockAuctionCaptureSlot(ctx context.Context, date string, requested string) (string, error) {
	requested = normalizeAStockAuctionCaptureSlot(requested)
	if requested != "" {
		if requested == aStockAuctionCaptureSlot0929 {
			count, err := s.countAStockAuctionRows(ctx, date, aStockAuctionCaptureSlot0929)
			if err != nil {
				return "", err
			}
			if count > 0 {
				return aStockAuctionCaptureSlot0929, nil
			}
			legacyCount, err := s.countAStockAuctionRows(ctx, date, aStockAuctionCaptureSlot0930)
			if err != nil {
				return "", err
			}
			if legacyCount > 0 {
				return aStockAuctionCaptureSlot0930, nil
			}
		}
		return requested, nil
	}
	for _, slot := range []string{aStockAuctionCaptureSlot0929, aStockAuctionCaptureSlot0930, aStockAuctionCaptureSlot0925, aStockAuctionCaptureSlot0920} {
		count, err := s.countAStockAuctionRows(ctx, date, slot)
		if err != nil {
			return "", err
		}
		if count > 0 {
			return slot, nil
		}
	}
	return "", nil
}

func (s *Store) countAStockAuctionRows(ctx context.Context, date string, captureSlot string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM a_stock_auction_amounts WHERE trade_date = ? AND capture_slot = ? AND `+aStockAuctionSHSZFilterSQL, date, captureSlot).Scan(&count)
	return count, err
}

func mergeAStockAuctionFinalTrendSeries(current0929 []model.AStockAuctionTrend, legacy0930 []model.AStockAuctionTrend) []model.AStockAuctionTrend {
	byDate := make(map[string]model.AStockAuctionTrend, len(current0929)+len(legacy0930))
	for _, point := range legacy0930 {
		date := strings.TrimSpace(point.Date)
		if date == "" {
			continue
		}
		byDate[date] = point
	}
	for _, point := range current0929 {
		date := strings.TrimSpace(point.Date)
		if date == "" {
			continue
		}
		byDate[date] = point
	}
	if len(byDate) == 0 {
		return nil
	}
	out := make([]model.AStockAuctionTrend, 0, len(byDate))
	for _, point := range byDate {
		out = append(out, point)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Date < out[j].Date
	})
	return out
}

func normalizeAStockAuctionTrendDays(days int) int {
	switch days {
	case 7:
		return 7
	case 14:
		return 14
	case 30:
		return 30
	default:
		return 14
	}
}

func (s *Store) latestAStockAuctionDates(ctx context.Context, limit int) ([]string, error) {
	limit = max(limit, 1)
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT trade_date FROM a_stock_auction_amounts WHERE `+aStockAuctionSHSZFilterSQL+` ORDER BY trade_date DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dates := make([]string, 0, limit)
	for rows.Next() {
		var date string
		if err := rows.Scan(&date); err != nil {
			return nil, err
		}
		dates = append(dates, date)
	}
	return dates, rows.Err()
}

func (s *Store) listAStockAuctionTrendSeries(ctx context.Context, limit int) (map[string][]model.AStockAuctionTrend, error) {
	limit = max(limit, 1)
	out := map[string][]model.AStockAuctionTrend{
		aStockAuctionCaptureSlot0920: {},
		aStockAuctionCaptureSlot0925: {},
		aStockAuctionCaptureSlot0929: {},
		aStockAuctionCaptureSlot0930: {},
	}
	rows, err := s.db.QueryContext(ctx, `
WITH recent_dates AS (
	SELECT DISTINCT trade_date
	FROM a_stock_auction_amounts
	WHERE `+aStockAuctionSHSZFilterSQL+`
	ORDER BY trade_date DESC
	LIMIT ?
),
filtered AS (
	SELECT trade_date, capture_slot, code, name, auction_volume, auction_amount
	FROM a_stock_auction_amounts
	WHERE trade_date IN (SELECT trade_date FROM recent_dates)
	  AND capture_slot IN ('0920', '0925', '0929', '0930')
	  AND `+aStockAuctionSHSZFilterSQL+`
),
daily AS (
	SELECT trade_date, capture_slot, COUNT(*) AS stock_count, COALESCE(SUM(auction_volume), 0) AS total_volume, COALESCE(SUM(auction_amount), 0) AS total_amount
	FROM filtered
	GROUP BY trade_date, capture_slot
),
max_rows AS (
	SELECT trade_date, capture_slot, code, name,
		ROW_NUMBER() OVER (PARTITION BY trade_date, capture_slot ORDER BY auction_amount DESC, code ASC) AS rn
	FROM filtered
)
SELECT daily.trade_date, daily.capture_slot, daily.stock_count, daily.total_volume, daily.total_amount, COALESCE(max_rows.code, ''), COALESCE(max_rows.name, '')
FROM daily
LEFT JOIN max_rows ON max_rows.trade_date = daily.trade_date AND max_rows.capture_slot = daily.capture_slot AND max_rows.rn = 1
ORDER BY daily.trade_date ASC, daily.capture_slot ASC`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var point model.AStockAuctionTrend
		if err := rows.Scan(&point.Date, &point.CaptureSlot, &point.StockCount, &point.TotalVolume, &point.TotalAmount, &point.MaxStockCode, &point.MaxStockName); err != nil {
			return nil, err
		}
		out[point.CaptureSlot] = append(out[point.CaptureSlot], point)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	marketTop, err := s.listAStockAuctionTrendMarketTopSeries(ctx, limit)
	if err != nil {
		return nil, err
	}
	for slot := range out {
		for i := range out[slot] {
			out[slot][i].MarketTop = marketTop[slot][out[slot][i].Date]
		}
	}
	return out, nil
}

func (s *Store) listAStockAuctionTrendMarketTopSeries(ctx context.Context, limit int) (map[string]map[string][]model.AStockAuctionMarketTop, error) {
	limit = max(limit, 1)
	rows, err := s.db.QueryContext(ctx, `
WITH recent_dates AS (
	SELECT DISTINCT trade_date
	FROM a_stock_auction_amounts
	WHERE `+aStockAuctionSHSZFilterSQL+`
	ORDER BY trade_date DESC
	LIMIT ?
),
classified AS (
	SELECT
		trade_date,
		CASE
			WHEN code LIKE '6%' THEN '沪市'
			WHEN code LIKE '0%' OR code LIKE '3%' THEN '深市'
			ELSE ''
		END AS market,
		capture_slot, code, name, auction_price, auction_volume, auction_amount, source, status, fetched_at, created_at, updated_at
	FROM a_stock_auction_amounts
	WHERE trade_date IN (SELECT trade_date FROM recent_dates)
	  AND capture_slot IN ('0920', '0925', '0929', '0930')
	  AND `+aStockAuctionSHSZFilterSQL+`
	  AND auction_amount > 0
),
ranked AS (
	SELECT
		*,
		ROW_NUMBER() OVER (
		PARTITION BY trade_date, capture_slot, market
			ORDER BY auction_amount DESC, code ASC
		) AS rn
	FROM classified
)
SELECT trade_date, capture_slot, market, code, name, auction_price, auction_volume, auction_amount, source, status, fetched_at, created_at, updated_at
FROM ranked
WHERE rn <= 3
  AND market <> ''
ORDER BY trade_date ASC,
	CASE market
		WHEN '沪市' THEN 1
		WHEN '深市' THEN 2
		ELSE 3
	END,
	rn ASC`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byDateMarket := map[string]map[string][]model.AStockAuctionAmount{}
	for rows.Next() {
		var item model.AStockAuctionAmount
		var market string
		var fetchedAt, createdAt, updatedAt string
		if err := rows.Scan(
			&item.TradeDate,
			&item.CaptureSlot,
			&market,
			&item.Code,
			&item.Name,
			&item.AuctionPrice,
			&item.AuctionVolume,
			&item.AuctionAmount,
			&item.Source,
			&item.Status,
			&fetchedAt,
			&createdAt,
			&updatedAt,
		); err != nil {
			return nil, err
		}
		item.FetchedAt = mustParseRFC3339(fetchedAt)
		item.CreatedAt = mustParseRFC3339(createdAt)
		item.UpdatedAt = mustParseRFC3339(updatedAt)
		slotDate := item.CaptureSlot + "\x00" + item.TradeDate
		if byDateMarket[slotDate] == nil {
			byDateMarket[slotDate] = map[string][]model.AStockAuctionAmount{}
		}
		byDateMarket[slotDate][market] = append(byDateMarket[slotDate][market], item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]map[string][]model.AStockAuctionMarketTop)
	marketOrder := []string{"沪市", "深市"}
	for slotDate, markets := range byDateMarket {
		groups := make([]model.AStockAuctionMarketTop, 0, len(markets))
		for _, market := range marketOrder {
			items := markets[market]
			if len(items) == 0 {
				continue
			}
			groups = append(groups, model.AStockAuctionMarketTop{Market: market, Items: items})
		}
		parts := strings.SplitN(slotDate, "\x00", 2)
		if len(parts) != 2 {
			continue
		}
		if out[parts[0]] == nil {
			out[parts[0]] = map[string][]model.AStockAuctionMarketTop{}
		}
		out[parts[0]][parts[1]] = groups
	}
	return out, nil
}

func (s *Store) loadAStockAuctionSummary(ctx context.Context, result *model.AStockAuctionListResult) error {
	var fetchedAt sql.NullString
	if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(auction_amount), 0), MAX(fetched_at)
FROM a_stock_auction_amounts
WHERE trade_date = ?
  AND capture_slot = ?
  AND `+aStockAuctionSHSZFilterSQL, result.Date, result.CaptureSlot).Scan(&result.SummaryCount, &result.TotalAmount, &fetchedAt); err != nil {
		return err
	}
	if fetchedAt.Valid {
		value := mustParseRFC3339(fetchedAt.String)
		result.FetchedAt = &value
	}
	row := s.db.QueryRowContext(ctx, `
SELECT trade_date, capture_slot, code, name, auction_price, auction_volume, auction_amount, source, status, fetched_at, created_at, updated_at
FROM a_stock_auction_amounts
WHERE trade_date = ?
  AND capture_slot = ?
  AND `+aStockAuctionSHSZFilterSQL+`
ORDER BY auction_amount DESC, code ASC
LIMIT 1`, result.Date, result.CaptureSlot)
	maxItem, err := scanAStockAuctionAmount(row)
	if err != nil {
		if errorsIsNoRows(err) {
			return nil
		}
		return err
	}
	result.MaxItem = &maxItem
	return nil
}

func scanAStockAuctionAmount(scanner scanner) (model.AStockAuctionAmount, error) {
	var item model.AStockAuctionAmount
	var fetchedAt, createdAt, updatedAt string
	if err := scanner.Scan(
		&item.TradeDate,
		&item.CaptureSlot,
		&item.Code,
		&item.Name,
		&item.AuctionPrice,
		&item.AuctionVolume,
		&item.AuctionAmount,
		&item.Source,
		&item.Status,
		&fetchedAt,
		&createdAt,
		&updatedAt,
	); err != nil {
		return model.AStockAuctionAmount{}, err
	}
	item.FetchedAt = mustParseRFC3339(fetchedAt)
	item.CreatedAt = mustParseRFC3339(createdAt)
	item.UpdatedAt = mustParseRFC3339(updatedAt)
	return item, nil
}

func errorsIsNoRows(err error) bool {
	return err == sql.ErrNoRows
}

func withAStockAuctionSHSZWhere(where string) string {
	where = strings.TrimSpace(where)
	if where == "" {
		return `WHERE ` + aStockAuctionSHSZFilterSQL
	}
	return where + ` AND ` + aStockAuctionSHSZFilterSQL
}
