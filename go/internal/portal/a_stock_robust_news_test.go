package portal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

func TestAStockRobustNewsClassification(t *testing.T) {
	for _, tc := range []struct {
		title, summary, tags string
		want                 aStockNewsRisk
	}{
		{"甲公司业绩预亏", "", "", aStockNewsHard},
		{"600001：前三季净利同比减少56.88%", "", "", aStockNewsHard},
		{"甲公司净利润下降30％", "", "", aStockNewsHard},
		{"甲公司净利润-329万元", "", "", aStockNewsHard},
		{"上市公司公告", "甲公司控股股东拟减持", "", aStockNewsHard},
		{"甲公司否认被立案", "", "", aStockNewsReview},
		{"甲公司分行受到行政处罚", "", "", aStockNewsReview},
		{"甲公司上半年亏损收窄", "", "", aStockNewsReview},
		{"乙公司转亏，甲公司业绩增长", "", "", aStockNewsReview},
		{"甲公司评级被调低", "", "", aStockNewsReview},
		{"甲公司净利润同比减少29.99%", "", "", aStockNewsReview},
		{"甲公司上半年收入增长", "公布中报。净利润为501万元，同比下降94.78%。", "", aStockNewsReview},
		{"乙公司被立案", "甲公司参与调研", "", aStockNewsReview},
		{"上市公司被罚", "", "SH600001", aStockNewsReview},
		{"甲公司净利润增长20% 营业收入同比下降40%", "", "", aStockNewsNone},
		{"银行板块走弱", "甲公司完成回购", "", aStockNewsNone},
		{"银行板块走弱", "乙公司被立案", "SH600001", aStockNewsNone},
		{"乙公司亏损", "", "1600001", aStockNewsNone},
		{"6000011 被立案调查", "", "", aStockNewsNone},
		{"8600001，SH600001被立案调查", "", "", aStockNewsHard},
	} {
		article := aStockRiskArticle{title: tc.title, summary: tc.summary, tags: tc.tags}
		if got := article.classify("甲公司", "600001"); got != tc.want {
			t.Errorf("%s / %s / %s: got %v, want %v", tc.title, tc.summary, tc.tags, got, tc.want)
		}
	}
}

func TestAStockRobustNewsTopic(t *testing.T) {
	topic := aStockHotspot{Name: "金融", NegativeNewsCount: 2, NegativeNewsPenalty: 4,
		MatchedItems: []model.Item{{Title: "银行板块走弱"}, {Title: "金融板块承压"}}}
	candidate := aStockMarketCandidate{Name: "甲公司", Code: "600001"}
	rec := aStockRecommendation{Code: candidate.Code, Name: candidate.Name, Hotspot: topic.Name,
		ScoreBreakdown: []aStockRecommendationScoreComponent{
			{Label: "负面新闻", Detail: formatAStockHotspotNegativeNewsPenaltyReason(topic), Score: -4},
			{Label: "个股证据", Detail: "有效证据 0 条 / 总证据 0 条"},
		}}
	screen := aStockRobustNews{articles: []aStockRiskArticle{{id: 1, title: "银行板块走弱"}}}
	if !isAStockNegativeNoEvidenceRecommendation(rec) {
		t.Fatal("missing score-only veto")
	}
	if reason := screen.veto(rec, candidate, []aStockHotspot{{Name: "金融", NegativeNewsCount: 3, NegativeNewsPenalty: 4}}); reason != "" {
		t.Fatalf("issuer-only policy requires a topic, not identical reconstructed counts: %s", reason)
	}
	if reason := screen.veto(rec, candidate, []aStockHotspot{topic}); reason != "" {
		t.Fatal(reason)
	}
	for _, topics := range [][]aStockHotspot{
		nil, {topic, topic}, {{Name: "银行"}},
		{{Name: "金融", NegativeNewsCount: 2, NegativeNewsPenalty: 4, MatchedItems: []model.Item{{Title: "甲公司召开股东会"}}}},
	} {
		if screen.veto(rec, candidate, topics) == "" {
			t.Errorf("unresolved topic allowed: %+v", topics)
		}
	}
	topics := []aStockHotspot{topic}
	candidate.Sources = []string{aStockCandidateSourceNews}
	if screen.veto(rec, candidate, topics) == "" {
		t.Fatal("news candidate reopened")
	}
	candidate.Sources = nil
	rec.ScoreBreakdown[1].Detail = "有效证据 0 条 / 总证据 1 条"
	if screen.veto(rec, candidate, topics) == "" {
		t.Fatal("weak evidence reopened")
	}
	rec.ScoreBreakdown[1].Detail = ""
	if screen.veto(rec, candidate, topics) == "" {
		t.Fatal("missing evidence treated as zero")
	}
	rec.ScoreBreakdown = nil
	if reason := screen.veto(rec, candidate, nil); reason != "" {
		t.Fatal(reason)
	}
	if (aStockRobustNews{}).veto(rec, candidate, nil) == "" {
		t.Fatal("empty news allowed")
	}
	screen.articles = []aStockRiskArticle{
		{id: 1, title: "甲公司跌停"},
		{id: 2, title: "甲公司预亏"},
	}
	if reason := screen.veto(rec, candidate, nil); !strings.Contains(reason, "实质性利空（新闻 2）") {
		t.Fatalf("did not prioritize material event: %q", reason)
	}
}

func TestAStockRobustNewsTimes(t *testing.T) {
	loc := aStockLocation()
	start := time.Date(2026, 8, 10, 15, 0, 0, 0, loc)
	entry := start.Add(18*time.Hour + 45*time.Minute)
	item := model.Item{ID: 1, Title: "甲公司预亏", PublishTime: "2026-08-10 14:00:00", CapturedAt: start, CreatedAt: start, UpdatedAt: start}
	if !aStockNewsKnown(item, start, entry, loc) {
		t.Fatal("start should be inclusive")
	}
	for key, change := range map[string]func(*model.Item){
		"early":          func(i *model.Item) { i.CapturedAt = start.Add(-time.Second) },
		"capture":        func(i *model.Item) { i.CapturedAt = entry },
		"create":         func(i *model.Item) { i.CreatedAt = entry },
		"update":         func(i *model.Item) { i.UpdatedAt = entry },
		"publish":        func(i *model.Item) { i.PublishTime = entry.UTC().Format(time.RFC3339) },
		"undated":        func(i *model.Item) { i.PublishTime = ""; i.PublishTimeText = "刚刚" },
		"unknown update": func(i *model.Item) { i.UpdatedAt = time.Time{} },
	} {
		invalid := item
		change(&invalid)
		if aStockNewsKnown(invalid, start, entry, loc) {
			t.Errorf("accepted %s", key)
		}
	}
}

func TestAStockRobustNewsVisibleHotspots(t *testing.T) {
	screen := aStockRobustNews{articles: []aStockRiskArticle{
		{id: 1, title: "银行板块走弱"},
		{id: 2, title: "甲公司公告", summary: "召开股东会"},
	}}
	original := []aStockHotspot{
		{Name: "金融", MatchedItems: []model.Item{{ID: 1, Title: "晚间补录甲公司"}, {ID: 3, Title: "甲公司公告"}}},
		{Name: "新能源", MatchedItems: []model.Item{{ID: 4, Title: "晚间补录"}}},
		{Name: "科技", MatchedItems: []model.Item{{ID: 2}}},
	}
	visible := screen.visibleHotspots(original)
	if len(visible) != 2 || visible[0].Name != "金融" || visible[1].Name != "科技" ||
		len(visible[0].MatchedItems) != 1 || visible[0].MatchedItems[0].Title != "银行板块走弱" {
		t.Fatalf("unexpected signal topics: %+v", visible)
	}
	candidate := aStockMarketCandidate{Name: "甲公司", Code: "600001"}
	if aStockStockEvidenceCount(visible[0].MatchedItems, candidate) != 0 ||
		aStockStockEvidenceCount(visible[1].MatchedItems, candidate) != 1 {
		t.Fatal("signal evidence differs from known versions")
	}
	if len(original[0].MatchedItems) != 2 || original[0].MatchedItems[0].Title != "晚间补录甲公司" {
		t.Fatal("display topics mutated")
	}
}

func TestAStockRobustNewsContext(t *testing.T) {
	work, cancel := context.WithCancel(context.Background())
	defer cancel()
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("in-flight news request ignored cancellation")
		}
	}))
	defer content.Close()
	srv := NewServer(config.Config{ContentURL: content.URL, HTTPTimeout: 5 * time.Second})
	start := time.Date(2026, 8, 10, 15, 0, 0, 0, aStockLocation())
	screen, err := srv.loadAStockRobustNewsWithContext(work, start, start.Add(20*time.Hour))
	if !errors.Is(err, context.Canceled) || len(screen.articles) != 0 {
		t.Fatalf("canceled screen returned news or the wrong error: %v", err)
	}
}

func TestAStockRobustNewsPages(t *testing.T) {
	start := time.Date(2026, 8, 10, 15, 0, 0, 0, aStockLocation())
	entry := start.Add(18*time.Hour + 45*time.Minute)
	first := model.Item{ID: 1, Title: "板块分化", PublishTime: "2026-08-10 14:00:00", CapturedAt: start, CreatedAt: start, UpdatedAt: start}
	second := first
	second.ID = 2
	second.Title = "甲公司被立案"
	for _, mode := range []string{"ok", "empty", "duplicate", "missing", "changed", "error", "future"} {
		t.Run(mode, func(t *testing.T) {
			content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				page, _ := strconv.Atoi(q.Get("page"))
				if q.Get("time_field") != "captured_at" || q.Get("lite") != "1" ||
					q.Get("start") != start.UTC().Format(time.RFC3339) || q.Get("end") != entry.UTC().Format(time.RFC3339) {
					t.Errorf("unexpected query %s", r.URL)
				}
				result := model.ItemListResult{Total: 2, Page: page, PageSize: 1, Items: []model.Item{first}}
				if mode == "empty" {
					result.Total = 0
					result.Items = nil
				}
				if page == 2 {
					result.Items = []model.Item{second}
					switch mode {
					case "duplicate":
						result.Items = []model.Item{first}
					case "missing":
						result.Items = nil
					case "changed":
						result.Total = 3
					case "error":
						http.Error(w, "offline", http.StatusBadGateway)
						return
					}
				}
				if mode == "future" {
					result.Items[0].UpdatedAt = entry
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{"data": result}); err != nil {
					t.Error(err)
				}
			}))
			defer content.Close()
			srv := NewServer(config.Config{ContentURL: content.URL, HTTPTimeout: time.Second})
			screen, err := srv.loadAStockRobustNews(start, entry)
			if mode == "ok" {
				if err != nil || len(screen.articles) != 2 || screen.articles[1].id != 2 {
					t.Fatalf("unexpected news: %+v, %v", screen, err)
				}
			} else if err == nil || len(screen.articles) != 0 {
				t.Fatalf("accepted incomplete news: %+v, %v", screen, err)
			}
		})
	}
}
