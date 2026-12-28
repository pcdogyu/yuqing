package portal

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pcdogyu/yuqing/go/internal/model"
)

// Mirror scripts/astock_news.py. Both material events and ambiguous reports
// block a pick. A tag can link a report, but cannot establish causation.
var (
	aStockNewsMaterial       = regexp.MustCompile(`立案(?:调查|告知|通知)|被立案|行政处罚|财务造假|重大违法|退市风险|终止上市|强制退市|风险警示|债务违约|逾期未偿|破产(?:清算|重整)|重大诉讼|重大事故|停产整顿|预亏|亏损|转亏|净利(?:润)?(?:为|约|达|[:：])?\s*[-负]\d|计提.{0,10}减值准备|(?:拟|计划|将|预披露)减持|终止(?:重大资产重组|收购)`)
	aStockNewsCaution        = regexp.MustCompile(`分行.{0,22}(?:罚|处罚)|被罚|遭罚|罚款|减值计提增加|评级.{0,6}(?:下调|调低)|下调评级|折价成交|大宗交易.{0,40}折价|减持|诉讼|仲裁|终止.{0,12}(?:发行|项目)|(?:项目|重组).{0,8}终止|监管函|警示函|跌停|跳水|暴跌|大跌|领跌|跌超`)
	aStockNewsAmbiguous      = regexp.MustCompile(`否认|未发现|未收到|澄清|不涉及|不存在|并无|未被|撤销|扭亏|不再|终止减持|取消减持|传言|传闻|分行|支行|研报|分析师|亏损收窄|上年同期亏损`)
	aStockNewsProfitBoundary = regexp.MustCompile(`营收|收入|增长|增加|上涨`)
	aStockNewsProfitDrop     = regexp.MustCompile(`净利(?:润)?.{0,24}?(?:下滑|下降|减少|下跌|降幅|大降|降)\s*(\d+(?:\.\d+)?)\s*[%％]`)
	aStockNewsSentence       = regexp.MustCompile(`[。！？；;\n]`)
	aStockNewsClause         = regexp.MustCompile(`[，,]`)
	aStockNewsPositiveCount  = regexp.MustCompile(`^负面新闻\s+[1-9]\d*\s+条`)
)

type aStockNewsRisk int

const (
	aStockNewsNone aStockNewsRisk = iota
	aStockNewsReview
	aStockNewsHard
)

func aStockNewsTextRisk(text string) aStockNewsRisk {
	if aStockNewsMaterial.MatchString(text) {
		return aStockNewsHard
	}
	risk := aStockNewsNone
	if strings.Contains(text, "净利") {
		// RE2 has no lookahead. Never attribute a revenue drop to net profit.
		for _, part := range aStockNewsProfitBoundary.Split(text, -1) {
			for _, drop := range aStockNewsProfitDrop.FindAllStringSubmatch(part, -1) {
				if n, err := strconv.ParseFloat(drop[1], 64); err == nil && n >= 30 {
					return aStockNewsHard
				}
				risk = aStockNewsReview
			}
		}
	}
	if aStockNewsCaution.MatchString(text) {
		return aStockNewsReview
	}
	return risk
}

func aStockNewsContainsCode(text, code string) bool {
	if code == "" {
		return false
	}
	for {
		at := strings.Index(text, code)
		if at < 0 {
			return false
		}
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		text = text[at+len(code):]
		after, _ := utf8.DecodeRuneInString(text)
		if !unicode.IsDigit(before) && !unicode.IsDigit(after) {
			return true
		}
	}
}

type aStockRiskArticle struct {
	id                   int64
	title, summary, tags string
}

// Run the more expensive language rules only after a name, code or tag
// match. The window can contain tens of thousands of unrelated articles.
func (a aStockRiskArticle) classify(name, code string) aStockNewsRisk {
	issuer := func(text string) bool {
		return strings.Contains(text, name) || aStockNewsContainsCode(text, code)
	}
	headline := issuer(a.title)
	if !headline && !issuer(a.summary) && !aStockNewsContainsCode(a.tags, code) {
		return aStockNewsNone
	}
	risk := aStockNewsNone
	for i, text := range []string{a.title, a.summary} {
		for _, sentence := range aStockNewsSentence.Split(text, -1) {
			if !issuer(sentence) {
				if i == 1 && headline && aStockNewsTextRisk(sentence) != aStockNewsNone {
					risk = aStockNewsReview
				}
				continue
			}
			sentenceRisk := aStockNewsTextRisk(sentence)
			if sentenceRisk != aStockNewsNone {
				risk = aStockNewsReview
			}
			clauses := aStockNewsClause.Split(sentence, -1)
			for _, clause := range clauses {
				if !issuer(clause) {
					continue
				}
				level := sentenceRisk
				if len(clauses) > 1 {
					level = aStockNewsTextRisk(clause)
				}
				if level == aStockNewsHard && !aStockNewsAmbiguous.MatchString(sentence) {
					return aStockNewsHard
				}
				if level != aStockNewsNone {
					risk = aStockNewsReview
				}
			}
		}
	}
	if risk == aStockNewsNone && aStockNewsTextRisk(a.title) != aStockNewsNone {
		return aStockNewsReview
	}
	return risk
}

type aStockRobustNews struct {
	articles []aStockRiskArticle
}

func aStockNewsKnown(item model.Item, start, entry time.Time, loc *time.Location) bool {
	if item.CapturedAt.Before(start) || !item.CapturedAt.Before(entry) ||
		item.CreatedAt.IsZero() || !item.CreatedAt.Before(entry) ||
		item.UpdatedAt.IsZero() || !item.UpdatedAt.Before(entry) {
		return false
	}
	// No relative timestamps or captured-at fallback for an unknown publish time.
	raw := strings.TrimSpace(item.PublishTime)
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if published, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return !published.IsZero() && published.Before(entry)
		}
	}
	return false
}

// The display cache omits non-market items and does not retain page totals.
// Verify the raw lite pages here, including IDs of items outside the as-of cut.
func (s *Server) loadAStockRobustNews(previousClose, entry time.Time) (aStockRobustNews, error) {
	return s.loadAStockRobustNewsWithContext(context.Background(), previousClose, entry)
}

func (s *Server) loadAStockRobustNewsWithContext(work context.Context, previousClose, entry time.Time) (aStockRobustNews, error) {
	if previousClose.IsZero() || !previousClose.Before(entry) {
		return aStockRobustNews{}, fmt.Errorf("新闻复核窗口无效")
	}
	loc := aStockLocation()
	var screen aStockRobustNews
	seen := make(map[int64]struct{})
	total := 0
	for page := 1; page <= aStockArticleFetchMaxPages; page++ {
		if err := work.Err(); err != nil {
			return aStockRobustNews{}, err
		}
		var result model.ItemListResult
		query := aStockWindowArticlesQuery("captured_at", previousClose, entry, page, 4000)
		if err := s.getJSONWithContext(work, s.cfg.ContentURL+query, &result); err != nil {
			return aStockRobustNews{}, fmt.Errorf("新闻复核第 %d 页失败: %w", page, err)
		}
		if page == 1 {
			total = result.Total
		}
		if total <= 0 || result.Total != total || len(result.Items) == 0 ||
			len(seen)+len(result.Items) > total || (result.Page != 0 && result.Page != page) {
			return aStockRobustNews{}, fmt.Errorf("新闻复核分页不完整，第 %d 页", page)
		}
		for _, item := range result.Items {
			if _, dup := seen[item.ID]; dup || item.ID <= 0 {
				return aStockRobustNews{}, fmt.Errorf("新闻复核记录重复或缺少编号，第 %d 页", page)
			}
			seen[item.ID] = struct{}{}
			if !aStockNewsKnown(item, previousClose, entry, loc) {
				continue
			}
			screen.articles = append(screen.articles, aStockRiskArticle{
				id: item.ID, title: strings.ToLower(item.Title), summary: strings.ToLower(item.Summary),
				tags: item.TagFlags,
			})
		}
		if err := work.Err(); err != nil {
			return aStockRobustNews{}, err
		}
		if len(seen) == total {
			if len(screen.articles) == 0 {
				return aStockRobustNews{}, fmt.Errorf("信号前无可核实的新闻记录")
			}
			return screen, nil
		}
	}
	return aStockRobustNews{}, fmt.Errorf("新闻复核未读完，共 %d 条，已读 %d 条", total, len(seen))
}

// The display topics can include late arrivals when a historical signal is
// reopened. Preserve the topic identity, but use only the version of each
// article verified in this signal's captured-at window for issuer checks.
// Do not mutate the display topics or require equal negative article counts.
func (screen aStockRobustNews) visibleHotspots(hotspots []aStockHotspot) []aStockHotspot {
	known := make(map[int64]*aStockRiskArticle, len(screen.articles))
	for i := range screen.articles {
		article := &screen.articles[i]
		known[article.id] = article
	}
	var visible []aStockHotspot
	for _, topic := range hotspots {
		matches := topic.MatchedItems
		topic.MatchedItems = nil
		for _, item := range matches {
			if a := known[item.ID]; a != nil {
				topic.MatchedItems = append(topic.MatchedItems, model.Item{
					ID: a.id, Title: a.title, Summary: a.summary, TagFlags: a.tags,
				})
			}
		}
		if len(topic.MatchedItems) != 0 {
			visible = append(visible, topic)
		}
	}
	return visible
}

// Reopen an old negative_no_evidence veto only for an identified topic
// and genuinely zero issuer evidence, including weak or negative mentions.
func aStockNewsTopicConfirmed(rec aStockRecommendation, candidate aStockMarketCandidate, hotspots []aStockHotspot) bool {
	name := strings.TrimSpace(rec.Hotspot)
	if name == "" || hasAStockCandidateSource(candidate, aStockCandidateSourceNews) ||
		candidate.StrongEvidence != 0 || candidate.Evidence != 0 ||
		candidate.WeakEvidence != 0 || candidate.BadEvidence != 0 {
		return false
	}
	var topic *aStockHotspot
	for i := range hotspots {
		if strings.TrimSpace(hotspots[i].Name) == name {
			if topic != nil {
				return false
			}
			topic = &hotspots[i]
		}
	}
	if topic == nil || aStockStockEvidenceCount(topic.MatchedItems, candidate) != 0 {
		return false
	}
	negative, evidence := false, false
	for _, part := range rec.ScoreBreakdown {
		switch strings.TrimSpace(part.Label) {
		case "候选来源":
			if strings.Contains(part.Detail, aStockCandidateSourceNews) {
				return false
			}
		case "负面新闻":
			// issuer_only requires a positive original count and an identified
			// topic. The reconstructed topic can have a different count.
			if negative || !aStockNewsPositiveCount.MatchString(part.Detail) {
				return false
			}
			negative = true
		case "个股证据":
			if evidence || part.Detail != "有效证据 0 条 / 总证据 0 条" {
				return false
			}
			evidence = true
		}
	}
	return negative && evidence
}

func (screen aStockRobustNews) veto(rec aStockRecommendation, candidate aStockMarketCandidate, hotspots []aStockHotspot) string {
	if len(screen.articles) == 0 {
		return "信号前新闻不完整"
	}
	name := strings.ToLower(strings.TrimSpace(candidate.Name))
	code := normalizeAStockCode(candidate.Code)
	if code == "" || code != normalizeAStockCode(rec.Code) || name == "" ||
		!strings.EqualFold(name, strings.TrimSpace(rec.Name)) {
		return "个股身份无法核实"
	}
	var review int64
	for _, article := range screen.articles {
		switch article.classify(name, code) {
		case aStockNewsHard:
			return fmt.Sprintf("个股实质性利空（新闻 %d）", article.id)
		case aStockNewsReview:
			if review == 0 {
				review = article.id
			}
		}
	}
	if review != 0 {
		return fmt.Sprintf("个股风险待核实（新闻 %d）", review)
	}
	if isAStockNegativeNoEvidenceRecommendation(rec) && !aStockNewsTopicConfirmed(rec, candidate, hotspots) {
		return "负面题材或个股证据无法核实"
	}
	return ""
}
