package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var collectionFields = regexp.MustCompile("'(universe|valid|inactive|missing)': ([0-9]+)")

// The daily JSON is overwritten by 09:29. Only use the collector's confirmed
// run to reconcile unavailable symbols, never a later intraday snapshot.
func confirmedCounts(day string, logPaths []string) map[string]int {
	sort.Sort(sort.Reverse(sort.StringSlice(logPaths)))
	for _, p := range logPaths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		if fi, err := f.Stat(); err == nil && fi.Size() > 2<<20 {
			_, _ = f.Seek(-(2 << 20), io.SeekEnd)
		}
		b, err := io.ReadAll(io.LimitReader(f, 2<<20))
		f.Close()
		if err != nil {
			continue
		}
		lines := strings.Split(string(b), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if !strings.HasPrefix(lines[i], "opening "+day+" confirm=True ") {
				continue
			}
			counts := map[string]int{}
			for _, m := range collectionFields.FindAllStringSubmatch(lines[i], -1) {
				counts[m[1]], _ = strconv.Atoi(m[2])
			}
			if len(counts) == 4 {
				return counts
			}
		}
	}
	return nil
}

type symbolFile struct {
	ReferenceDate string                        `json:"reference_date"`
	Names         []struct{ Code, Name string } `json:"code_names"`
}

// Validate the actual 09:25 input, not just yesterday's symbols and totals.
func (w *watch) verifyCapture(codes map[string]bool, valid int) (bool, string) {
	raw, err := os.ReadFile(filepath.Join("data", "akshare-cache", "a-stock-auction", w.day+".json"))
	if err != nil {
		return false, "当日采集文件不可读"
	}
	return w.matchCapture(raw, codes, valid)
}

func (w *watch) matchCapture(raw []byte, codes map[string]bool, valid int) (bool, string) {
	var capture struct {
		Date       string
		Fetched    time.Time               `json:"fetched_at"`
		Names      []struct{ Code string } `json:"code_names"`
		Items      []struct{ Code string }
		Collection map[string]int
	}
	if json.Unmarshal(raw, &capture) != nil || capture.Date != w.day ||
		capture.Fetched.Before(w.at("09:25:00")) || !capture.Fetched.Before(w.signal) {
		return false, "缺少当日 09:25 原始采集文件，不能用其他时段代替"
	}
	all := make(map[string]bool, len(capture.Names))
	for _, r := range capture.Names {
		all[r.Code] = true
	}
	seen := make(map[string]bool, len(capture.Items))
	mismatch := 0
	for _, r := range capture.Items {
		if !codes[r.Code] || !all[r.Code] || seen[r.Code] {
			mismatch++
		}
		seen[r.Code] = true
	}
	for code := range codes {
		if !seen[code] {
			mismatch++
		}
	}
	stats := capture.Collection
	for _, k := range []string{"valid", "universe", "missing", "inactive"} {
		if _, ok := stats[k]; !ok {
			return false, "采集统计缺失 " + k
		}
	}
	pass := len(all) == len(capture.Names) && len(all) >= 5000 && len(all) == stats["universe"] &&
		stats["missing"] == 0 && valid == stats["valid"] && len(all) == len(seen)+stats["inactive"] && mismatch == 0
	return pass, fmt.Sprintf("当日清单 %d，非交易 %d，未解析 %d，原始明细与入库代码差异 %d", len(all), stats["inactive"], stats["missing"], mismatch)
}

func readSymbols(path string) (symbolFile, time.Time, bool) {
	var list symbolFile
	info, err := os.Stat(path)
	if err != nil {
		return list, time.Time{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &list) != nil || len(list.Names) == 0 {
		return list, time.Time{}, false
	}
	seen := map[string]bool{}
	for _, r := range list.Names {
		if len(r.Code) != 6 || r.Name == "" || seen[r.Code] {
			return list, time.Time{}, false
		}
		seen[r.Code] = true
	}
	return list, info.ModTime(), true
}

func (w *watch) checkList(now time.Time) {
	if w.period != "morning" || w.has("reference") || now.Before(w.at("09:20:00")) {
		return
	}
	path := filepath.Join("data", "akshare-cache", "a-stock-auction", "universe", w.day+".json")
	list, modified, ok := readSymbols(path)
	timely := ok && !modified.Before(w.at("09:20:00")) && modified.Before(w.at("09:25:00"))
	if !timely && !w.has("pre-match") && now.Before(w.at("09:22:00")) {
		return
	}
	var d struct {
		Previous string `json:"previous_trading_day"`
	}
	if request(8086, "/api/v1/scheduler/a-stock/trading-day?date="+w.day, nil, &d) != nil || d.Previous == "" {
		w.issue("reference-calendar", "无法校验股票清单的前一交易日")
		return
	}
	failed := !timely || list.ReferenceDate != d.Previous || (w.python != "" && (len(list.Names) < 5000 || len(list.Names) > 7000))
	w.note("reference", fmt.Sprintf("09:20 股票清单刷新，参考日 %s，应为 %s，共 %d 条，文件时间 %s", list.ReferenceDate, d.Previous, len(list.Names), modified.In(sh).Format("2006-01-02 15:04:05")), failed)
	if !failed {
		return
	}
	// A late recheck is separate evidence. It must not change the morning input.
	other, when, read := readSymbols(filepath.Join(w.dir, "recheck", "universe", w.day+".json"))
	if read && !when.Before(w.at("09:25:00")) && when.Before(w.at("23:59:59")) {
		pass := ok && d.Previous == other.ReferenceDate && list.ReferenceDate == other.ReferenceDate && len(list.Names) == len(other.Names)
		if pass {
			for i := range list.Names {
				if list.Names[i] != other.Names[i] {
					pass = false
					break
				}
			}
		}
		msg := "独立重读与预存清单不一致，请核查"
		if pass {
			msg = fmt.Sprintf("独立重读 %d 条，与预存清单逐条相同。未修改竞价与推荐", len(list.Names))
		}
		w.note("reference-recheck", msg, !pass)
	}
}

func (w *watch) timing(key string, start, finish time.Time, status string) (string, bool) {
	if w.period != "afternoon" {
		return "", false
	}
	var plan, cut time.Time
	switch key {
	case "preopen":
		plan, cut = w.at("12:57:00"), w.at("13:14:30")
	case "trigger":
		plan, cut = w.signal, w.deadline
	case "refresh":
		plan, cut = w.refresh, w.end
	default:
		return "", false
	}
	offset := start.Sub(plan)
	bad := offset < 0 || offset >= time.Second || !finish.Before(cut) || finish.Before(start) || status != "success"
	if key == "refresh" && status == "skipped" && w.has("snapshot") && len(w.Locked) == 0 {
		bad = offset < 0 || offset >= time.Second || !finish.Before(cut)
	}
	return fmt.Sprintf("，计划 %s，偏差 %+.3f 秒", stamp(plan), offset.Seconds()), bad
}

func (w *watch) deadlines(now time.Time) {
	if w.period != "afternoon" {
		return
	}
	// Preview includes the news crawl before the generation HTTP request.
	// Task runs are visible only after completion. Allow for one poll interval.
	for _, x := range []struct{ key, at string }{
		{"preopen", "13:14:50"}, {"trigger", "13:18:05"}, {"refresh", "13:38:00"},
	} {
		if !w.has(x.key) && !now.Before(w.at(x.at)) {
			w.note("overdue-"+x.key, "未按时读到 "+x.key+" 完成记录，请核查调度和接口超时", true)
		}
	}
	if !now.Before(w.at("13:38:00")) && len(w.Locked) > 0 && !w.has("refreshed") {
		w.note("refresh-snapshot", "13:35 刷新后未见新版快照，保留原名单", true)
	}
}
