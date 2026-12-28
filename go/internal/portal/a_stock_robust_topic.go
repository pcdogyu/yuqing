package portal

import "strings"

// The three fixed slots are 新闻热度, 热点关键词, 负面新闻. Both the awarded
// score and its exact detail must agree; a sum or a shared penalty is not enough.
type aStockRobustPMTopicKey [3]struct {
	score  int
	detail string
}

func aStockRobustPMTopicSignature(parts []aStockRecommendationScoreComponent) (aStockRobustPMTopicKey, bool) {
	var key aStockRobustPMTopicKey
	var seen [3]bool
	for _, part := range parts {
		var i int
		switch part.Label {
		case "新闻热度":
			i = 0
		case "热点关键词":
			i = 1
		case "负面新闻":
			i = 2
		default:
			continue
		}
		if seen[i] {
			return key, false
		}
		seen[i] = true
		key[i].score = part.Score
		key[i].detail = part.Detail
	}
	return key, seen[0] && seen[1] && seen[2]
}

// aStockRobustPMTopics mirrors astock_open_news.topic_groups on one validated
// preopen audit. Collect all original votes first, including non-selected rows.
// A recovered label is never a vote, never written back to the original audit,
// and still requires the normal time, issuer and visible-topic veto checks.
func aStockRobustPMTopics(ctx *aStockContext) map[string]string {
	if ctx == nil || ctx.Period != "afternoon" || len(ctx.robustAuditHotspots) == 0 {
		return nil
	}
	sector := make(map[string]bool, len(ctx.CandidateAuditCandidates))
	for _, c := range ctx.CandidateAuditCandidates {
		if _, duplicate := sector[c.Code]; duplicate {
			return nil
		}
		sector[c.Code] = hasAStockCandidateSource(c, aStockCandidateSourceSector)
	}
	votes := make(map[aStockRobustPMTopicKey]map[string]int)
	pending := make(map[string]aStockRobustPMTopicKey)
	seen := make(map[string]bool, len(ctx.CandidateAuditScored))
	for _, rec := range ctx.CandidateAuditScored {
		code := rec.Code
		names, recorded := ctx.robustAuditHotspots[code]
		fromSector, candidate := sector[code]
		// A missing list cannot be distinguished from an ambiguous original.
		if !recorded || !candidate || code == "" || seen[code] {
			return nil
		}
		seen[code] = true
		key, ok := aStockRobustPMTopicSignature(rec.ScoreBreakdown)
		if !ok {
			continue
		}
		name := rec.Hotspot
		if name == "" && len(names) == 1 {
			name = names[0]
		}
		if name = strings.TrimSpace(name); name != "" {
			if votes[key] == nil {
				votes[key] = make(map[string]int)
			}
			votes[key][name]++
		} else if len(names) == 0 && fromSector {
			pending[code] = key
		}
	}

	result := make(map[string]string)
	for code, key := range pending {
		if len(votes[key]) != 1 {
			continue
		}
		for name, count := range votes[key] {
			if count >= 3 {
				result[code] = name
			}
		}
	}
	return result
}
