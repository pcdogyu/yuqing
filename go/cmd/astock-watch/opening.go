package main

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type cpuSample struct{ idle, total uint64 }

func (w *watch) sampleCPU() {
	last := w.load
	w.load = cpuTimes()
	if last.total > 0 && w.load.total > last.total && w.load.idle >= last.idle {
		used := 100 * (1 - float64(w.load.idle-last.idle)/float64(w.load.total-last.total))
		w.peakCPU = max(w.peakCPU, used)
	}
}

var referenceOK = regexp.MustCompile("^prior=([0-9-]+) count=([0-9]+) attempt=([0-9]+) elapsed=([0-9.]+)s$")
var referenceRetry = regexp.MustCompile("^attempt=([0-9]+) error=([^\\r\\n]{1,100}) retry_in=")

// The collector prints one flushed line per attempt. A fallback file on disk
// is not proof the new HTTP request succeeded.
func (w *watch) openingLog(text string) {
	for _, line := range strings.Split(text, "\n") {
		fields, ok := strings.CutPrefix(strings.TrimSpace(line), "opening reference day="+w.day+" ")
		if !ok {
			continue
		}
		if r := referenceRetry.FindStringSubmatch(fields); r != nil {
			w.note("reference-retry", fmt.Sprintf("09:20 清单第 %s 次请求异常 %s，采集端正在退避重试", r[1], r[2]), true)
		}
		if r := referenceOK.FindStringSubmatch(fields); r != nil {
			load := "CPU 未采到"
			if w.load.total > 0 {
				load = fmt.Sprintf("服务器 CPU 采样峰值 %.1f%%", w.peakCPU)
			}
			w.note("reference-performance", fmt.Sprintf("09:20 新版清单，参考日 %s，%s 条，第 %s 次成功，耗时 %s 秒，%s", r[1], r[2], r[3], r[4], load), false)
		}
	}
}

func (w *watch) trackOpening(now time.Time) {
	if w.period != "morning" || w.python == "" || now.Before(w.at("09:20:00")) || !now.Before(w.at("09:25:00")) {
		return
	}
	if !w.has("reference-performance") {
		for _, dir := range []string{"runtime-logs", w.dir} {
			paths, _ := filepath.Glob(filepath.Join(dir, "akshare-service*.out.log"))
			for _, p := range paths {
				// On Windows an open log's directory timestamp may stay at
				// process startup. Filter by the collector's own trading date.
				f, err := os.Open(p)
				if err != nil {
					continue
				}
				size, _ := f.Seek(0, io.SeekEnd)
				_, _ = f.Seek(max(0, size-(256<<10)), io.SeekStart)
				b, err := io.ReadAll(io.LimitReader(f, 256<<10))
				f.Close()
				if err == nil {
					w.openingLog(string(b))
				}
			}
		}
		if !w.has("reference-performance") && !now.Before(w.at("09:21:20")) {
			w.note("reference-delay", "未见新版清单在 70 秒预算内成功的日志，核查清单及采集服务", true)
		}
	}
	if !w.canRepairReference(now) {
		return
	}
	path := filepath.Join("data", "akshare-cache", "a-stock-auction", "universe", w.day+".json")
	if fi, err := os.Stat(path); err == nil && !fi.ModTime().Before(w.at("09:20:00")) {
		return
	}
	var cal struct {
		Date     string
		Open     bool   `json:"is_trading_day"`
		Previous string `json:"previous_trading_day"`
	}
	if request(8086, "/api/v1/scheduler/a-stock/trading-day?date="+w.day, nil, &cal) != nil || !cal.Open || cal.Date != w.day || cal.Previous == "" || cal.Previous >= w.day {
		w.issue("repair-calendar", "交易日或参考日无法确认，暂缓清单修复")
		return
	}
	w.note("repair-reference", "原采集窗口已过，尚无新清单，使用独立目录补查。仅允许在竞价前恢复清单", true)
	if err := w.recoverReference(cal.Previous); err != nil {
		w.note("repair-reference-failed", "清单补查未完成，保留原文件，请核查。"+err.Error(), true)
		return
	}
	w.note("repair-reference-ready", "补查清单已逐项校验并复读，参考日 "+cal.Previous+"。未触发选股、补行情或发布", false)
}

func (w *watch) canRepairReference(now time.Time) bool {
	return w.period == "morning" && w.python != "" && !w.has("repair-reference") &&
		!now.Before(w.at("09:22:00")) && now.Before(w.at("09:23:40"))
}

// Reuse exactly the deployed adapter validation. Only promote a verified
// supplement, never quote data, and never replace a fresh production result.
//
//go:embed recover_reference.py
var recoverScript string

func (w *watch) recoverReference(prior string) error {
	ctx, stop := context.WithDeadline(context.Background(), minTime(w.at("09:24:25"), time.Now().Add(36*time.Second)))
	defer stop()
	cmd := exec.CommandContext(ctx, w.python, "-B", "-c", recoverScript, w.day, prior, filepath.Join(w.dir, "reference-repair"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
