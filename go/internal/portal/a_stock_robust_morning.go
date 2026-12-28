package portal

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/model"
)

// Leave 10 s for the two writes and another 5 s for the scheduler response.
// Relative budgets also work with the injected market clock in tests.
func aStockMorningBudget(now time.Time, hour, minute, second int) time.Duration {
	local := now.In(aStockLocation())
	return time.Date(local.Year(), local.Month(), local.Day(), hour, minute, second, 0, local.Location()).Sub(local)
}

func (c *aStockRequestCache) work() context.Context {
	if c != nil && c.request != nil {
		return c.request
	}
	return context.Background()
}

// Keep only completed reference lookups. A new request must acquire its own
// auction, articles, settings, latest recommendations and corporate actions.
// The slices/maps inside successful entries are read-only in the pool builder.
type aStockMorningCache struct {
	sync.Mutex
	date    string
	members map[string]aStockSectorConstituentCodesCacheEntry
	sectors map[string]aStockSectorFundFlowTrendCacheEntry
	stocks  map[string]aStockStockFundFlowTrendCacheEntry
}

func (p *aStockMorningCache) remember(date string, cache *aStockRequestCache) {
	if cache == nil {
		return
	}
	p.Lock()
	defer p.Unlock()
	p.date = date
	p.members = maps.Clone(cache.sectorConstituents)
	maps.DeleteFunc(p.members, func(_ string, v aStockSectorConstituentCodesCacheEntry) bool {
		return !v.found || len(v.codes) == 0
	})
	p.sectors = maps.Clone(cache.sectorFundFlowTrends)
	maps.DeleteFunc(p.sectors, func(_ string, v aStockSectorFundFlowTrendCacheEntry) bool {
		if v.err != nil || len(v.result.Items) == 0 {
			return true
		}
		for _, it := range v.result.Items {
			if it.TradeDate == "" || it.TradeDate >= date {
				return true
			}
		}
		return false
	})
	p.stocks = maps.Clone(cache.stockFundFlowTrends)
	maps.DeleteFunc(p.stocks, func(_ string, v aStockStockFundFlowTrendCacheEntry) bool {
		if v.err != nil || len(v.result.Items) == 0 {
			return true
		}
		for _, it := range v.result.Items {
			if it.TradeDate == "" || it.TradeDate >= date {
				return true
			}
		}
		return false
	})
}

func (p *aStockMorningCache) restore(date string, cache *aStockRequestCache) {
	p.Lock()
	defer p.Unlock()
	if p.date != date || cache == nil {
		return
	}
	if cache.sectorConstituents == nil {
		cache.sectorConstituents = make(map[string]aStockSectorConstituentCodesCacheEntry)
	}
	maps.Copy(cache.sectorConstituents, p.members)
	maps.Copy(cache.sectorFundFlowTrends, p.sectors)
	maps.Copy(cache.stockFundFlowTrends, p.stocks)
}

// Fetch new topics and cold-start data with bounded fan-out. Workers own
// separate request maps. Missing membership never triggers an online refresh
// on the signal path, since that would also admit post-cutoff observations.
func (s *Server) primeAStockMorningSectors(date string, topics []aStockHotspot, cache *aStockRequestCache) error {
	if !s.aStockPriorityExternalSignalsEnabled() {
		return nil
	}
	s.robustMorning.restore(date, cache)
	seen := make(map[aStockHotspotSectorAlias]bool)
	var aliases []aStockHotspotSectorAlias
	for _, h := range topics {
		for _, a := range aStockHotspotSectorAliases(h.Name) {
			if !seen[a] {
				seen[a] = true
				aliases = append(aliases, a)
			}
		}
	}
	results, err := aStockRobustBatch(cache.work(), len(aliases), 4, func(work context.Context, i int) (*aStockRequestCache, error) {
		a := aliases[i]
		key := normalizeSectorFundFlowSectorType(a.SectorType) + "|" + strings.TrimSpace(a.SectorName)
		local := newAStockRequestCache()
		local.request = work
		local.morningSignal = true
		if _, ok := cache.sectorConstituents[key]; !ok {
			s.loadAStockSectorConstituentEntryWithCache(a, local)
		}
		if _, ok := cache.sectorFundFlowTrends[date+"|"+key+"|10"]; !ok {
			_, _ = s.loadAStockSectorFundFlowTrendWithCache(date, a, 10, local)
		}
		return local, work.Err()
	})
	if err != nil {
		return err
	}
	if cache.sectorConstituents == nil {
		cache.sectorConstituents = make(map[string]aStockSectorConstituentCodesCacheEntry)
	}
	for _, r := range results {
		maps.Copy(cache.sectorConstituents, r.sectorConstituents)
		maps.Copy(cache.sectorFundFlowTrends, r.sectorFundFlowTrends)
	}
	return nil
}

// Read both inputs concurrently. Never share the display page cache or
// include late-ingested items with a backdated publication time.
func (s *Server) loadAStockMorningInputs(ctx *aStockContext, cache *aStockRequestCache) error {
	cutoff, err := time.ParseInLocation("2006-01-02 15:04", ctx.Date+" 09:27", aStockLocation())
	if err != nil {
		return err
	}
	var auction map[string]model.AStockAuctionAmount
	var news []model.Item
	_, err = aStockRobustBatch(cache.work(), 2, 2, func(work context.Context, i int) (bool, error) {
		var problem error
		if i == 0 {
			auction, problem = s.aStockRobustAuctionWithContext(work, cutoff)
		} else {
			news, problem = s.readAStockWindowArticlePages(work, "publish_time", ctx.WindowStart, ctx.WindowEnd)
			if problem != nil {
				return false, fmt.Errorf("早盘新闻读取失败")
			}
		}
		return problem == nil, problem
	})
	if err != nil {
		return err
	}
	visible := make([]model.Item, 0, len(news))
	for _, item := range news {
		if aStockNewsKnown(item, ctx.WindowStart, cutoff, aStockLocation()) {
			visible = append(visible, item)
		}
	}
	ctx.robustAuction = auction
	ctx.Articles = visible
	return nil
}
