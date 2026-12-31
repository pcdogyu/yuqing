// Command astock-watch observes one trading date using loopback endpoints.
// It never calls a recommendation generator or writes a recommendation.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/config"
	"github.com/pcdogyu/yuqing/go/internal/model"
)

var sh = time.FixedZone("UTC+8", 8*3600)
var services = map[string]int{"gateway-web": 8079, "scheduler-service": 8086, "content-service": 8082, "akshare-service": 8087}

const prefix = "a-stock-watch:"
const base = "/api/v1/a-stock/"

var client = &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 4}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func request(port int, path string, body *model.TaskRun, out any) error {
	timeout := 4 * time.Second
	if path == "/healthz" {
		timeout = 1500 * time.Millisecond
	}
	if strings.Contains(path, "page_size=6000") || strings.Contains(path, "limit=1800") {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	method := "GET"
	var input io.Reader
	if body != nil {
		if port != 8082 || path != "/api/v1/internal/system/task-runs" {
			return errors.New("unsupported write")
		}
		method = "POST"
		b, _ := json.Marshal(body)
		input = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), input)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Service-Token", config.Load().ServiceToken)
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && !(body != nil && res.StatusCode == http.StatusCreated) {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	if path == "/healthz" {
		return json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(out)
	}
	var wrapper struct{ Data json.RawMessage }
	if err = json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(&wrapper); err != nil {
		return err
	}
	return json.Unmarshal(wrapper.Data, out)
}

type watch struct {
	day, period, dir                      string
	start, signal, deadline, refresh, end time.Time
	Seen                                  map[string]string
	Attempts                              map[string]int
	Pending                               []model.TaskRun
	Locked                                []string
	Errors                                int
	runs                                  []model.TaskRun
	bad                                   map[string]int
	python                                string
	load                                  cpuSample
	peakCPU                               float64
}

func newWatch(day, period, dir string) *watch {
	w := &watch{day: day, period: period, dir: dir, Seen: map[string]string{}, Attempts: map[string]int{}, bad: map[string]int{}}
	if period == "morning" {
		w.start, w.signal, w.deadline, w.refresh, w.end = w.at("09:10:00"), w.at("09:27:00"), w.at("09:30:00"), w.at("09:32:00"), w.at("09:42:00")
	} else {
		w.start, w.signal, w.deadline, w.refresh, w.end = w.at("12:50:00"), w.at("13:15:15"), w.at("13:30:00"), w.at("13:35:00"), w.at("13:45:00")
	}
	return w
}
func (w *watch) at(stamp string) time.Time {
	v, err := time.ParseInLocation("2006-01-02 15:04:05", w.day+" "+stamp, sh)
	if err != nil {
		panic(err)
	}
	return v
}
func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.In(sh).Format("15:04:05.000")
}
func (w *watch) save() {
	if w.dir == "" {
		return
	}
	path := filepath.Join(w.dir, w.period+".json")
	b, _ := json.MarshalIndent(w, "", "  ")
	if err := os.WriteFile(path+".tmp", b, 0600); err != nil {
		panic(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		panic(err)
	}
}
func (w *watch) has(key string) bool { _, ok := w.Seen[key]; return ok }
func (w *watch) note(key, msg string, failed bool) {
	if w.has(key) {
		return
	}
	now := time.Now().In(sh)
	if failed {
		w.Errors++
	}
	text := fmt.Sprintf("%s %s %s %s", w.day, w.period, key, msg)
	w.Seen[key] = stamp(now) + " " + msg
	if w.dir == "" {
		return
	}
	fmt.Println(now.Format(time.RFC3339), failed, text)
	run := model.TaskRun{TaskName: prefix + w.period + ":" + key, Message: text, Status: "success", StartedAt: now.UTC()}
	if failed {
		run.Status = "failed"
	}
	end := run.StartedAt
	run.FinishedAt = &end
	w.Pending = append(w.Pending, run)
	w.save()
	if err := event(text, failed); err != nil {
		fmt.Println("event log unavailable", err)
	}
	w.flush()
}
func (w *watch) flush() {
	for len(w.Pending) > 0 {
		if err := request(8082, "/api/v1/internal/system/task-runs", &w.Pending[0], nil); err != nil {
			fmt.Println("operation log queued", err)
			return
		}
		w.Pending = w.Pending[1:]
		w.save()
	}
}
func (w *watch) health(targets map[string]int) bool {
	type check struct {
		name string
		err  error
	}
	ok := true
	ch := make(chan check, len(targets))
	for name, port := range targets {
		go func() { ch <- check{name, request(port, "/healthz", nil, nil)} }()
	}
	for range targets {
		x := <-ch
		name := x.name
		if x.err == nil {
			if w.bad[name] >= 2 {
				w.note(fmt.Sprintf("restored-%s-%d", name, w.Attempts[name]), "服务健康复验通过", false)
			}
			w.bad[name] = 0
			continue
		}
		ok = false
		w.bad[name]++
		if w.bad[name] < 2 {
			continue
		}
		n := w.Attempts[name]
		if n >= 2 {
			w.note("persistent-"+name, "持续异常，停止自动拉起，请检查服务", true)
			continue
		}
		if n == 1 && w.bad[name] < 8 {
			continue
		}
		port := targets[name]
		// No kills or takeover of a busy or occupied port. The launcher also
		// verifies the process, date, port and executable digest independently.
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err == nil {
			c.Close()
			w.note("busy-"+name, "健康探测失败但端口仍在监听，未中断进程", true)
			continue
		}
		w.Attempts[name]++
		w.note(fmt.Sprintf("repair-%s-%d", name, n+1), "连续健康探测失败，尝试按白名单恢复缺失的服务", true)
		ctx, stop := context.WithTimeout(context.Background(), 6*time.Second)
		err := exec.CommandContext(ctx, "schtasks.exe", "/Run", "/TN", "Yuqing-AStock-"+w.day+"-"+name).Run()
		stop()
		if err != nil {
			w.note("repair-failed-"+name, "调度恢复失败，请人工检查", true)
		}
	}
	return ok
}

// The additional dependencies are only eligible during same-day cold start.
func bootTargets() map[string]int {
	targets := maps.Clone(services)
	maps.Copy(targets, map[string]int{
		"auth-service": 8081, "wechat-service": 8088, "crawler-service": 8083,
		"analysis-service": 8084, "nlp-service": 8085, "release-service": 8099,
	})
	return targets
}

func (w *watch) bootWindow(now time.Time) bool {
	return !now.Before(w.at("00:00:00")) && now.Before(w.at("13:45:00"))
}

func (w *watch) boot() bool {
	targets := bootTargets()
	deadline := time.Now().Add(4 * time.Minute)
	w.note("start", "开机后检查服务和调度", false)
	for time.Now().Before(deadline) && w.bootWindow(time.Now()) {
		ready := w.health(targets)
		w.flush()
		if ready && request(80, "/healthz", nil, nil) == nil {
			period := "afternoon"
			if time.Now().Before(w.at("09:42:00")) {
				period = "morning"
			}
			p := newWatch(w.day, period, "")
			if p.calendar() == nil && p.checkJobs() == nil {
				w.note("ready", "10 个服务、网站入口、交易日和"+period+"调度复验通过", false)
				if len(w.Pending) == 0 {
					return true
				}
			}
		}
		time.Sleep(5 * time.Second)
	}
	w.note("incomplete", "开机检查未完成，请核对服务、网站入口、交易日和调度", true)
	return false
}

// Compare posted rows to the latest cached universe from before today.
// Missing names are candidates for investigation, not proof of suspension.
func reference(day string) map[string]bool {
	paths, _ := filepath.Glob(filepath.Join("data", "akshare-cache", "a-stock-auction", "*.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(paths)))
	for _, p := range paths {
		f := filepath.Base(p)
		if len(f) != 15 || f[:10] >= day {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var v struct {
			Names []struct{ Code string } `json:"code_names"`
		}
		if json.Unmarshal(b, &v) != nil || len(v.Names) < 1000 {
			continue
		}
		out := map[string]bool{}
		for _, it := range v.Names {
			out[it.Code] = true
		}
		return out
	}
	return nil
}
func (w *watch) checkAuction(page model.AStockAuctionListResult, ref map[string]bool) (string, bool) {
	codes := map[string]bool{}
	source := map[string]int{}
	late, valid, duplicate, invalid := 0, 0, 0, 0
	var last time.Time
	for _, r := range page.Items {
		if codes[r.Code] {
			duplicate++
			continue
		}
		codes[r.Code] = true
		source[r.Source]++
		if r.UpdatedAt.After(last) {
			last = r.UpdatedAt
		}
		if r.TradeDate != w.day || r.CaptureSlot != "0925" || r.FetchedAt.Before(w.signal.Add(-2*time.Minute)) || r.FetchedAt.After(w.signal) || r.CreatedAt.IsZero() || r.UpdatedAt.IsZero() || r.CreatedAt.After(w.signal) || r.UpdatedAt.After(w.signal) {
			late++
			continue
		}
		if r.AuctionPrice <= 0 || (r.AuctionVolume <= 0 && r.AuctionAmount <= 0) || len(r.Code) != 6 {
			invalid++
			continue
		}
		valid++
	}
	var missing []string
	for code := range ref {
		if !codes[code] {
			missing = append(missing, code)
		}
	}
	sort.Strings(missing)
	paths, _ := filepath.Glob(filepath.Join("runtime-logs", "akshare-service*.out.log"))
	recovered, _ := filepath.Glob(filepath.Join(w.dir, "akshare-service*.out.log"))
	counts := confirmedCounts(w.day, append(paths, recovered...))
	coverage := len(missing) == 0
	info := fmt.Sprintf("历史代码池 %d，差异 %d %v", len(ref), len(missing), missing[:min(len(missing), 8)])
	if counts != nil {
		coverage = counts["missing"] == 0 && counts["valid"] == valid && counts["universe"] == len(codes)+counts["inactive"] && len(missing) <= counts["inactive"]
		info = fmt.Sprintf("采集清单 %d，非交易标记 %d，未解析 %d，按总数核对", counts["universe"], counts["inactive"], counts["missing"])
	}
	if w.python != "" {
		ok, detail := w.verifyCapture(codes, valid)
		coverage = ok && (counts == nil || coverage)
		info += "，" + detail
	}
	warning := page.Date != w.day || page.CaptureSlot != "0925" || page.Total != len(page.Items) || len(ref) == 0 || !coverage || duplicate > 0 || late > 0 || valid == 0 || valid*10 < len(codes)*8
	return fmt.Sprintf("总数 %d，唯一 %d，有效 %d，无有效价量 %d，重复 %d，错档或超时 %d，%s，最后入库 %s，来源 %v", page.Total, len(codes), valid, invalid, duplicate, late, info, stamp(last), source), warning
}
func (w *watch) auction(now time.Time) {
	if now.Before(w.signal.Add(-120 * time.Second)) {
		return
	}
	final := !now.Before(w.signal)
	key := "auction-first"
	if final {
		key = "auction-cutoff"
	}
	if w.has(key) {
		return
	}
	path := base + "auction?capture_slot=0925&items_only=1&page=1&date=" + w.day + "&page_size="
	var result model.AStockAuctionListResult
	if !final {
		if request(8082, path+"1", nil, &result) != nil || result.Total == 0 {
			if !now.Before(w.signal.Add(-25 * time.Second)) {
				w.note("auction-delay", "距选股不足25秒，仍无当日竞价明细", true)
			}
			return
		}
	}
	if request(8082, path+"6000", nil, &result) != nil {
		if final {
			w.note("auction-read", "竞价读取失败，继续重试", true)
		}
		return
	}
	if result.Total == 0 {
		if final {
			w.note("auction-missing", "09:27 未查到当日09:25竞价，不能补用其他档位", true)
		}
		if now.Before(w.signal.Add(time.Minute)) {
			return
		}
	}
	msg, failed := w.checkAuction(result, reference(w.day))
	w.note(key, msg, failed)
}
func (w *watch) query() string { return "?date=" + w.day + "&period=" + w.period }
func (w *watch) audit(phase string) (model.AStockRecommendationCandidateAuditRun, bool) {
	var r struct {
		Found bool
		Run   model.AStockRecommendationCandidateAuditRun
	}
	err := request(8082, base+"recommendation-candidate-audits"+w.query()+"&phase="+phase, nil, &r)
	return r.Run, err == nil && r.Found && r.Run.StrategyDate == w.day && r.Run.Period == w.period && r.Run.Phase == phase
}
func (w *watch) pool(now time.Time) {
	if w.has("pool") {
		return
	}
	from, to := w.signal, w.deadline
	if w.period == "afternoon" {
		from, to = w.at("12:57:00"), w.at("13:15:00")
	}
	if now.Before(from) {
		return
	}
	a, ok := w.audit("preopen")
	if !ok {
		if !now.Before(to.Add(-30 * time.Second)) {
			w.note("pool-delay", "临近截止仍未读到候选池", true)
		}
		return
	}
	fail := a.CreatedAt.Before(from) || !a.CreatedAt.Before(to) || len(a.Items) == 0 || len(a.Items) != a.ValidCandidateCount || a.ScoredCount == 0
	w.note("pool", fmt.Sprintf("锁定 %s，原始 %d，候选 %d，已评分 %d", stamp(a.CreatedAt), a.RawCandidateCount, a.ValidCandidateCount, a.ScoredCount), fail)
}

// A vote must come from an original named candidate. Recovered labels never vote.
func signature(raw string) string {
	var parts []struct {
		Label, Detail string
		Score         int
	}
	if json.Unmarshal([]byte(raw), &parts) != nil {
		return ""
	}
	fields := map[string]string{}
	for _, p := range parts {
		switch p.Label {
		case "新闻热度", "热点关键词", "负面新闻":
			if fields[p.Label] != "" {
				return ""
			}
			fields[p.Label] = fmt.Sprintf("%d/%s", p.Score, p.Detail)
		}
	}
	if len(fields) != 3 {
		return ""
	}
	b, _ := json.Marshal(fields)
	return string(b)
}
func votes(a model.AStockRecommendationCandidateAuditRun, code, topic string) bool {
	var sig string
	for _, r := range a.Items {
		if r.Code == code && len(r.Hotspots) == 0 && r.MatchedHotspot == "" && slices.Contains(r.Sources, "热点板块成分股") && !slices.Contains(r.Sources, "新闻点名") {
			sig = signature(r.ScoreBreakdown)
		}
	}
	if sig == "" || topic == "" {
		return false
	}
	n := 0
	for _, r := range a.Items {
		if r.Code == code || signature(r.ScoreBreakdown) != sig {
			continue
		}
		name := r.MatchedHotspot
		if name == "" && len(r.Hotspots) == 1 {
			name = r.Hotspots[0]
		}
		if name != "" {
			if name != topic {
				return false
			}
			n++
		}
	}
	return n >= 3
}

var counts = regexp.MustCompile("留空 ([0-9]+).*午盘题材复核通过 ([0-9]+).*单股异常隔离 ([0-9]+)")

type pick struct{ Code, Hotspot, Reason, EntryTime string }

func (w *watch) review(status string, picks []pick) {
	if w.has("review") {
		return
	}
	if strings.Contains(status, "新闻复核") && !counts.MatchString(status) {
		w.note("review", "新闻复核未完成，不能视为正常空仓，请检查新闻分页。未自动重发推荐", true)
		return
	}
	m := counts.FindStringSubmatch(status)
	if len(m) == 0 {
		pause := strings.Contains(status, "暂停") || strings.Contains(status, "行情过弱") || strings.Contains(status, "未确认")
		w.note("review", "当窗未进入题材与隔离分支，不能据此验证真实触发", !pause)
		return
	}
	a, ok := w.audit("preopen")
	if !ok {
		return
	}
	b, ok := w.audit("final")
	if !ok {
		return
	}
	empty, _ := strconv.Atoi(m[1])
	recovered, _ := strconv.Atoi(m[2])
	isolated, _ := strconv.Atoi(m[3])
	n := 0
	var codes []string
	fail := isolated > 1 || empty+len(picks) > 2 || b.ValidCandidateCount != len(b.Items) || b.SelectedCount != len(picks)
	for _, item := range b.Items {
		if item.ExitStage != "event_isolated" {
			continue
		}
		codes = append(codes, item.Code)
		for _, p := range picks {
			if p.Code == item.Code {
				fail = true
			}
		}
	}
	for _, p := range picks {
		if strings.Contains(p.Reason, "同批题材复核通过") {
			n++
			if !votes(a, p.Code, p.Hotspot) {
				fail = true
			}
		}
	}
	fail = fail || len(codes) != isolated || n > recovered
	w.note("review", fmt.Sprintf("复核通过 %d，补证入选 %d，异常隔离 %d %v，留空 %d，计数为零表示当日未触发", recovered, n, isolated, codes, empty), fail)
}

func (w *watch) tasks(now time.Time) {
	var runs []model.TaskRun
	limit := 200
	if w.runs == nil {
		limit = 1800
	}
	if err := request(8082, fmt.Sprintf("/api/v1/system/task-runs?limit=%d", limit), nil, &runs); err != nil {
		w.issue("task-api", "任务日志读取失败")
		return
	}
	w.bad["task-api"] = 0
	if w.runs == nil {
		w.runs = []model.TaskRun{}
	}
	root := "a-stock-" + w.period + "-recommendation"
	confirm, post, phase := root, "a-stock-afternoon-open-refresh", "final"
	if w.period == "morning" {
		confirm, post, phase = root+"-preview", root, "preopen"
	}
	popup := "a-stock-popup-ready:" + w.period
	for _, r := range runs {
		if r.StartedAt.Before(w.start) || r.StartedAt.After(now.Add(5*time.Second)) || !strings.HasPrefix(r.TaskName, "a-stock-") || strings.HasPrefix(r.TaskName, prefix) {
			continue
		}
		key := ""
		switch r.TaskName {
		case confirm:
			key = "trigger"
		case post:
			key = "refresh"
		case popup:
			key = "popup"
		case "a-stock-recommendation-generate:" + w.period + ":" + phase:
			if !r.StartedAt.Before(w.signal) {
				key = "generate"
			}
		case "a-stock-auction-crawl":
			if w.period == "morning" && stamp(r.StartedAt)[:5] == "09:20" {
				key = "pre-match"
			}
			if w.period == "morning" && stamp(r.StartedAt)[:5] == "09:25" {
				key = "capture"
			}
		case "a-stock-morning-recommendation-warmup":
			key = "warmup"
		case "a-stock-afternoon-recommendation-preview":
			key = "preopen"
		case "a-stock-midday-news-crawl":
			key = "news"
		}
		if key == "" {
			continue
		}
		if slices.ContainsFunc(w.runs, func(t model.TaskRun) bool { return t.ID == r.ID }) {
			continue
		}
		w.runs = append(w.runs, r)
		fail := r.Status == "failed" || r.FinishedAt == nil
		detail := fmt.Sprintf("%s %s", stamp(r.StartedAt), r.Status)
		if r.FinishedAt != nil {
			detail += fmt.Sprintf("，结束 %s，耗时 %.1f 秒", stamp(*r.FinishedAt), r.FinishedAt.Sub(r.StartedAt).Seconds())
			timing, bad := w.timing(key, r.StartedAt, *r.FinishedAt, r.Status)
			detail += timing
			fail = fail || bad
			if strings.Contains(strings.ToLower(r.Message), "timeout") || strings.Contains(strings.ToLower(r.Message), "deadline exceeded") {
				detail += "，检测到超时"
			}
			if key == "pre-match" && fail {
				detail += "，清单或撮合数据不可用，请核对清单文件时间"
			}
		}
		if key == "trigger" || key == "generate" || key == "popup" {
			fail = fail || r.StartedAt.Before(w.signal) || r.FinishedAt != nil && !r.FinishedAt.Before(w.deadline)
			if key == "trigger" {
				delay := r.StartedAt.Sub(w.signal)
				if w.period == "morning" {
					detail += fmt.Sprintf("，相对计划 %+.3f 秒", delay.Seconds())
				}
				fail = fail || delay >= time.Second || r.Status != "success"
			}
			if key == "popup" {
				ready := strings.Contains(r.Message, "popup_ready=true")
				detail += fmt.Sprintf("，通知就绪 %t", ready)
				if w.has("snapshot") {
					fail = fail || ready != (len(w.Locked) > 0)
				}
			}
		}
		if w.has(key) {
			if key == "popup" || key == "trigger" {
				if !strings.HasPrefix(w.Seen[key][min(len(w.Seen[key]), 13):], stamp(r.StartedAt)) {
					w.note("repeat-"+key, "检测到多次触发 "+detail, true)
				}
			}
			continue
		}
		w.note(key, detail, fail)
	}
}
func (w *watch) issue(key, msg string) {
	w.bad[key]++
	if w.bad[key] >= 2 {
		w.note(key, msg, true)
	}
}
func (w *watch) publication(now time.Time) {
	var s model.AStockRecommendationSnapshot
	var l model.AStockRecommendationSelectionListResult
	q := w.query()
	lim := "0"
	if w.period == "afternoon" {
		lim = "1"
	}
	if request(8082, base+"recommendations"+q+"&limit_up_filter_enabled="+lim+"&today_market_filter_enabled=0&fund_flow_filter_enabled=1", nil, &s) != nil || request(8082, base+"recommendation-selections"+q, nil, &l) != nil {
		w.issue("snapshot-api", "快照或名单暂不可读")
		return
	}
	w.bad["snapshot-api"] = 0
	var picks []pick
	var codes, listed []string
	for _, r := range l.Items {
		listed = append(listed, r.Code)
	}
	if len(listed) > 0 {
		w.note("locked", fmt.Sprintf("名单 %v，写入 %s", listed, stamp(l.UpdatedAt)), !l.Found || l.StrategyDate != w.day || l.Period != w.period || l.UpdatedAt.Before(w.signal) || !l.UpdatedAt.Before(w.deadline))
	}
	if !s.Found {
		if !now.Before(w.deadline.Add(-30 * time.Second)) {
			w.note("deadline-risk", "临近截止仍无推荐快照", true)
		}
		return
	}
	invalid := json.Unmarshal([]byte(s.RecommendationsJSON), &picks) != nil || s.StrategyDate != w.day || s.Period != w.period
	for _, r := range picks {
		codes = append(codes, r.Code)
	}
	if !slices.Equal(codes, listed) {
		w.issue("mismatch", fmt.Sprintf("快照 %v 与锁定名单 %v 不符", codes, listed))
	} else {
		w.bad["mismatch"] = 0
	}
	if w.has("snapshot") {
		if !slices.Equal(w.Locked, codes) || !slices.Equal(w.Locked, listed) {
			w.note("changed", "原名单发生变化，禁止自动覆盖", true)
		}
		if !now.Before(w.refresh) && !s.UpdatedAt.Before(w.refresh) {
			w.note("refreshed", "刷新时间 "+stamp(s.UpdatedAt)+"，已复查名单", invalid)
		}
	}
	if !w.has("snapshot") {
		w.Locked = codes
		signal := "09:27"
		if w.period == "afternoon" {
			signal = "13:15"
		}
		fail := invalid || s.CreatedAt.Before(w.signal) || !s.CreatedAt.Before(w.deadline) || !strings.Contains(s.BacktestStatus, "回调分层 v2") || !strings.Contains(s.BacktestStatus, signal)
		for _, r := range picks {
			if !strings.Contains(r.Reason, "信号 "+signal) {
				fail = true
			}
		}
		w.note("snapshot", fmt.Sprintf("快照创建 %s，观察 %s，名单 %v，%s", stamp(s.CreatedAt), stamp(time.Now()), codes, s.BacktestStatus), fail)
	}
	if w.period == "afternoon" {
		w.review(s.BacktestStatus, picks)
	}
}
func (w *watch) calendar() error {
	var r struct {
		Date string
		Open bool `json:"is_trading_day"`
	}
	if request(8086, "/api/v1/scheduler/a-stock/trading-day?date="+w.day, nil, &r) != nil || r.Date != w.day || !r.Open {
		return errors.New("交易日未确认")
	}
	return nil
}

func (w *watch) checkJobs() error {
	var jobs []struct {
		Name, Cron string
		Enabled    bool
	}
	if err := request(8086, "/api/v1/scheduler/jobs", nil, &jobs); err != nil {
		return err
	}
	expected := map[string]string{"a-stock-morning-recommendation-warmup": "0 20 9 ", "a-stock-morning-recommendation-preview": "0 27 9 ", "a-stock-morning-recommendation": "0 32 9 ", "a-stock-auction-crawl": "0 25 9 "}
	if w.period == "afternoon" {
		expected = map[string]string{"a-stock-afternoon-recommendation-preview": "0 57 12 ", "a-stock-afternoon-recommendation": "15 15 13 ", "a-stock-afternoon-open-refresh": "0 35 13 ", "a-stock-midday-news-crawl": "0 2 13 "}
	}
	for _, j := range jobs {
		if w.period == "morning" && j.Name == "a-stock-auction-crawl" && !strings.Contains(j.Cron, "0 20 9 ") {
			return errors.New("缺少 09:20 清单刷新计划")
		}
		if part, ok := expected[j.Name]; ok && j.Enabled && strings.Contains(j.Cron, part) {
			delete(expected, j.Name)
		}
	}
	if len(expected) != 0 {
		return fmt.Errorf("调度缺失或时间不同 %v", expected)
	}
	return nil
}
func (w *watch) run() {
	state, err := os.ReadFile(filepath.Join(w.dir, w.period+".json"))
	if err == nil {
		if err = json.Unmarshal(state, w); err != nil {
			panic(err)
		}
	} else if !os.IsNotExist(err) {
		panic(err)
	}
	w.flush()
	if w.has("summary") {
		return
	}
	if w.period == "morning" && !time.Now().Before(w.end) {
		now := time.Now().In(sh)
		w.note("start", "早盘事后核验，以实际调度和入库时间为准，未重跑选股", false)
		w.tasks(now)
		w.checkList(now)
		w.auction(now)
		w.pool(now)
	} else {
		w.note("start", "服务器独立跟踪已启动", false)
	}
	var nextHealth, nextLog, nextBusiness, nextConfig time.Time
	for {
		now := time.Now().In(sh)
		if !now.Before(w.end) {
			break
		}
		fast := !now.Before(w.signal.Add(-2*time.Minute)) && now.Before(w.signal.Add(3*time.Minute))
		if w.period == "morning" && !now.Before(w.at("09:19:40")) && now.Before(w.at("09:25:00")) {
			fast = true
			w.sampleCPU()
		}
		if !now.Before(nextHealth) {
			w.health(services)
			w.flush()
			nextHealth = now.Add(15 * time.Second)
			if fast {
				nextHealth = now.Add(5 * time.Second)
			}
		}
		if !now.Before(nextConfig) {
			if err := w.calendar(); err != nil {
				w.note("calendar", err.Error(), true)
			}
			if err := w.checkJobs(); err != nil {
				w.issue("schedule", err.Error())
				nextConfig = now.Add(10 * time.Second)
			} else {
				w.bad["schedule"] = 0
				nextConfig = now.Add(5 * time.Minute)
			}
		}
		if !now.Before(nextBusiness) {
			if w.period == "morning" {
				w.auction(now)
			}
			w.pool(now)
			if !now.Before(w.signal.Add(-10 * time.Second)) {
				w.publication(now)
			}
			nextBusiness = now.Add(12 * time.Second)
			if fast {
				nextBusiness = now.Add(3 * time.Second)
			}
		}
		if !now.Before(nextLog) {
			w.tasks(now)
			w.checkList(now)
			w.trackOpening(now)
			w.deadlines(now)
			nextLog = now.Add(25 * time.Second)
			if fast {
				nextLog = now.Add(6 * time.Second)
			}
		}
		if !now.Before(w.deadline.Add(4 * time.Second)) {
			w.due()
		}
		time.Sleep(time.Second)
	}
	w.tasks(time.Now().In(sh))
	w.publication(time.Now().In(sh))
	w.due()
	if !w.has("refresh") {
		w.note("no-refresh", "未查到盘后刷新或跳过的记录", true)
	}
	if w.period == "afternoon" && !w.has("review") {
		w.note("no-review", "午盘复核审计缺失，请核实", true)
	}
	w.note("summary", fmt.Sprintf("巡检完成，异常记录 %d 条。%s %s %s %s %s", w.Errors, w.Seen["trigger"], w.Seen["snapshot"], w.Seen["popup"], w.Seen["auction-cutoff"], w.Seen["review"]), w.Errors > 0)
}
func (w *watch) due() {
	keys := []string{"pool", "snapshot", "trigger", "generate", "popup"}
	if w.period == "morning" {
		keys = append(keys, "capture", "auction-cutoff", "warmup", "pre-match", "reference")
		if w.python != "" {
			keys = append(keys, "reference-performance")
		}
	} else {
		keys = append(keys, "preopen", "news")
	}
	for _, key := range keys {
		if !w.has(key) {
			w.note("missing-"+key, "已到截止时间，缺少核验记录 "+key, true)
		}
	}
	if w.has("popup") && strings.Contains(w.Seen["popup"], "通知就绪 true") != (len(w.Locked) > 0) {
		w.note("popup-count", "通知就绪标志与名单不一致", true)
	}
}

func checkAdapter() error {
	var h struct {
		Status    string
		Reference string `json:"opening_reference"`
	}
	if err := request(8087, "/healthz", nil, &h); err != nil {
		return err
	}
	if h.Status != "ok" || h.Reference != "single-query-v1" {
		return errors.New("opening reference adapter unavailable")
	}
	return nil
}

func (w *watch) probe() error {
	if w.python != "" {
		if _, err := os.Stat(w.python); err != nil {
			return err
		}
		if err := checkAdapter(); err != nil {
			return err
		}
	}
	for name, port := range services {
		if request(port, "/healthz", nil, nil) != nil {
			return fmt.Errorf("health %s", name)
		}
	}
	if err := w.calendar(); err != nil {
		return err
	}
	if err := w.checkJobs(); err != nil {
		return err
	}
	var logs []model.TaskRun
	if request(8082, "/api/v1/system/task-runs?limit=2", nil, &logs) != nil || len(logs) == 0 {
		return errors.New("task history unavailable")
	}
	msg := w.day + " " + w.period + " 服务器后台巡检预检通过，未触发生产选股或恢复动作"
	if err := event(msg, false); err != nil {
		return err
	}
	now := time.Now().UTC()
	job := model.TaskRun{TaskName: prefix + w.period + ":preflight", Status: "success", StartedAt: now, FinishedAt: &now, Message: msg}
	return request(8082, "/api/v1/internal/system/task-runs", &job, nil)
}
func main() {
	day := flag.String("date", "", "Shanghai trading date")
	period := flag.String("period", "", "morning, afternoon or boot")
	dir := flag.String("dir", "", "state directory")
	review := flag.Bool("review-morning", false, "read completed morning evidence only")
	python := flag.String("reference-python", "", "approved adapter interpreter for pre-match recovery")
	flag.Parse()
	if _, err := time.Parse("2006-01-02", *day); err != nil || (*period != "morning" && *period != "afternoon" && *period != "boot") || *dir == "" {
		os.Exit(2)
	}
	w := newWatch(*day, *period, *dir)
	w.python = *python
	now := time.Now().In(sh)
	if *period == "boot" && !w.bootWindow(now) {
		return
	}
	if *review && (*period != "morning" || now.Before(w.end) || now.Format("2006-01-02") != *day) {
		return
	}
	if !*review && !now.Before(w.end.Add(3*time.Minute)) {
		return
	}
	log, err := os.OpenFile(filepath.Join(*dir, *period+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(3)
	}
	os.Stdout = log
	os.Stderr = log
	defer log.Close()
	defer func() {
		if p := recover(); p != nil {
			fmt.Println(time.Now(), "watch error", p)
			_ = event(w.period+" 巡检进程异常，请检查日志", true)
			os.Exit(4)
		}
	}()
	if *period == "boot" {
		if !w.boot() {
			os.Exit(7)
		}
		return
	}
	if now.Before(w.start) {
		if err := w.probe(); err != nil {
			fmt.Println(now, "preflight failed", err)
			os.Exit(5)
		}
		fmt.Println(now, "preflight OK")
		return
	}
	w.run()
	if len(w.Pending) > 0 {
		os.Exit(6)
	}
}
