package portal

import (
	"testing"

	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestAStockNewsCandidatesUseOnlyRealAuctionRanks(t *testing.T) {
	hotspots := []aStockHotspot{{
		Name: "算力", Keywords: []string{"算力"}, Evidence: 2,
		MatchedItems: []model.Item{
			{Title: "协创数据布局算力", RawPayload: `{"stock_list":[{"StockID":"300857.SZ","name":"协创数据"}]}`},
			{Title: "中科曙光发布算力新品", RawPayload: `{"stock_list":[{"StockID":"603019.SH","name":"中科曙光"}]}`},
		},
	}}
	news := newsDerivedAStockMarketCandidates(hotspots)
	if len(news) != 2 || news[0].Code != "300857" || news[1].Code != "603019" {
		t.Fatalf("expected news in mention order, got %+v", news)
	}
	// The first mention ranks well below the cutoff for scoring auction-only
	// candidates. The second mention has no corresponding auction at all.
	auctions := []aStockMarketCandidate{
		{Code: "300857", Name: "协创数据", Rank: 500, AuctionAmount: 800000, AuctionVolume: 20000},
		{Code: "300857", Name: "协创数据", Rank: 157, AuctionAmount: 1500000, AuctionVolume: 50000},
		{Code: "601988", Name: "中国银行", Rank: 1, AuctionAmount: 900000000},
	}
	settings := aStockAlgorithmSettingsForRecommendationPeriod("morning", defaultAStockAlgorithmSettings())
	settings.Auction.HotspotScoredCandidateLimit = 1
	srv := &Server{}
	srv.cfg.AStockAuctionURL = "enabled"
	priority := srv.buildAStockPriorityCandidatePoolWithSettings("2026-08-31", hotspots, auctions, newAStockHotspotSectorGate(), newAStockRequestCache(), settings)
	fallback := aStockRecommendationCandidatesForLimitWithSettings(hotspots, auctions, 5, 3, settings)
	for name, pool := range map[string][]aStockMarketCandidate{"priority": priority, "fallback": fallback} {
		t.Run(name, func(t *testing.T) {
			if len(pool) != 2 {
				t.Fatalf("expected only the two news candidates, got %+v", pool)
			}
			for _, c := range pool {
				if !c.Fallback || !hasAStockCandidateSource(c, aStockCandidateSourceNews) {
					t.Fatalf("lost news evidence: %+v", c)
				}
				switch c.Code {
				case "300857":
					if c.Rank != 157 || c.AuctionAmount != 1500000 || c.AuctionVolume != 50000 || !hasAStockCandidateSource(c, aStockCandidateSourceAuction) {
						t.Fatalf("expected actual auction details, got %+v", c)
					}
				case "603019":
					if c.Rank != 0 || hasAStockCandidateSource(c, aStockCandidateSourceAuction) {
						t.Fatalf("unexpected auction for news-only candidate: %+v", c)
					}
				default:
					t.Fatalf("unexpected stock: %+v", c)
				}
			}
			recs := buildAStockRecommendationsWithLimitAndSectorGateWithSettings(hotspots, pool, 5, 3, nil, settings)
			got := aStockTestRecommendationsByCode(recs)
			for code, rank := range map[string]int{"300857": 157, "603019": 0} {
				rec, ok := got[code]
				if !ok || aStockRecommendationScoreByLabel(rec, "行情排名") != aStockMarketRankScoreWithSettings(rank, settings) ||
					aStockRecommendationScoreByLabel(rec, "候选来源") != settings.Emotion.NewsSourceScore {
					t.Fatalf("wrong auction or news score for %s: %+v", code, rec)
				}
			}
		})
	}
	top := aStockHotspotTopStockCandidatesWithSettings(hotspots, auctions, settings)
	if len(top.scored) != 3 || top.scored[0].Rank != 157 || top.scored[1].Rank != 0 || top.scored[2].Rank != 1 {
		t.Fatalf("unexpected ranks in hotspot display: %+v", top.scored)
	}
}
