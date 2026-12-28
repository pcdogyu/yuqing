package portal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pcdogyu/yuqing/go/internal/app"
	"github.com/pcdogyu/yuqing/go/internal/config"
)

const portalUpgradeTimeout = 10 * time.Minute
const portalUpgradeRestartTimeout = 10 * time.Minute
const portalUpgradeRestartWatchdog = portalUpgradeRestartTimeout + 2*time.Minute
const portalUpgradeCommandHeartbeat = 15 * time.Second
const portalUpgradeStatusFileEnv = "YUQING_PORTAL_UPGRADE_STATUS_FILE"
const portalUpgradeRestartDisabledEnv = "YUQING_PORTAL_UPGRADE_RESTART_DISABLED"
const portalUpgradeStatusFileName = "portal-upgrade-status.json"
const portalUpgradeRestartScriptName = "portal-upgrade-restart.ps1"
const portalUpgradeRestartLogName = "portal-upgrade-restart.log"

var portalUpgradeBuildPackages = []string{
	"./cmd/auth-service",
	"./cmd/wechat-service",
	"./cmd/content-service",
	"./cmd/crawler-service",
	"./cmd/analysis-service",
	"./cmd/nlp-service",
	"./cmd/gateway-web",
	"./cmd/akshare-service",
	"./cmd/scheduler-service",
	"./cmd/release-service",
}

type portalUpgradeProgress func(message string, logText string)

type portalUpgradeRunner interface {
	Run(context.Context, config.Config, portalUpgradeProgress) portalUpgradeResult
}

type portalUpgradeResult struct {
	OK         bool      `json:"ok"`
	Status     string    `json:"status"`
	Message    string    `json:"message"`
	Log        string    `json:"log"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Running    bool      `json:"running"`
}

type defaultPortalUpgradeRunner struct{}

func (defaultPortalUpgradeRunner) Run(ctx context.Context, cfg config.Config, progress portalUpgradeProgress) portalUpgradeResult {
	return runPortalUpgrade(ctx, cfg, progress)
}

func (s *Server) requirePortalUpgradeSession(next func(http.ResponseWriter, *http.Request, any)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || strings.TrimSpace(cookie.Value) == "" {
			writePortalUpgradeFailureJSON(w, http.StatusForbidden, "未登录")
			return
		}
		user, err := s.getSessionUser(cookie.Value)
		if err != nil {
			writePortalUpgradeFailureJSON(w, http.StatusForbidden, "会话无效")
			return
		}
		next(w, r, user)
	}
}

func (s *Server) requirePortalUpgradeStatusSession(next func(http.ResponseWriter, *http.Request, any)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || strings.TrimSpace(cookie.Value) == "" {
			writePortalUpgradeFailureJSON(w, http.StatusForbidden, "未登录")
			return
		}
		user, err := s.getSessionUser(cookie.Value)
		if err == nil {
			next(w, r, user)
			return
		}
		if snapshot := s.portalUpgradeSnapshot(); !isPortalUpgradeStatusReadableWithoutValidSession(snapshot, time.Now()) {
			writePortalUpgradeFailureJSON(w, http.StatusForbidden, "会话无效")
			return
		}
		next(w, r, map[string]any{"upgrade_status_only": true})
	}
}

func isPortalUpgradeStatusReadableWithoutValidSession(snapshot portalUpgradeResult, now time.Time) bool {
	if snapshot.StartedAt.IsZero() {
		return false
	}
	if snapshot.Running || strings.EqualFold(snapshot.Status, "restarting") {
		return true
	}
	if snapshot.FinishedAt.IsZero() {
		return false
	}
	if now.Before(snapshot.FinishedAt) {
		return true
	}
	return now.Sub(snapshot.FinishedAt) <= 30*time.Minute
}

func writePortalUpgradeFailureJSON(w http.ResponseWriter, status int, message string) {
	writeRawJSON(w, status, portalUpgradeResult{
		OK:      false,
		Status:  "failed",
		Message: message,
		Log:     timestampedUpgradeLine("升级请求失败: " + message),
	})
}

func (s *Server) handleSystemUpgrade(w http.ResponseWriter, r *http.Request, _ any) {
	if r.Method != http.MethodPost {
		writeRawJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": "method not allowed"})
		return
	}
	result := s.startPortalUpgrade()
	writeRawJSON(w, http.StatusAccepted, result)
}

func (s *Server) handleSystemUpgradeStatus(w http.ResponseWriter, r *http.Request, _ any) {
	if r.Method != http.MethodGet {
		writeRawJSON(w, http.StatusMethodNotAllowed, map[string]any{"message": "method not allowed"})
		return
	}
	writeRawJSON(w, http.StatusOK, s.portalUpgradeSnapshot())
}

func (s *Server) startPortalUpgrade() portalUpgradeResult {
	s.upgradeMu.Lock()
	if s.upgradeState.Running {
		result := s.upgradeState
		s.upgradeMu.Unlock()
		return result
	}
	runner := s.upgradeRunner
	if runner == nil {
		runner = defaultPortalUpgradeRunner{}
	}
	cfg := s.cfg
	startedAt := time.Now()
	s.upgradeState = portalUpgradeResult{
		OK:        true,
		Status:    "running",
		Message:   "升级执行中",
		Log:       timestampedUpgradeLine("升级已在后台执行，页面会自动刷新状态。"),
		StartedAt: startedAt,
		Running:   true,
	}
	persistPortalUpgradeStatus(s.upgradeState)
	result := s.upgradeState
	s.upgradeMu.Unlock()

	progress := func(message string, logText string) {
		var snapshot portalUpgradeResult
		s.upgradeMu.Lock()
		if !s.upgradeState.Running || !s.upgradeState.StartedAt.Equal(startedAt) {
			s.upgradeMu.Unlock()
			return
		}
		if strings.TrimSpace(message) != "" {
			s.upgradeState.Message = strings.TrimSpace(message)
		}
		if strings.TrimSpace(logText) != "" {
			s.upgradeState.Log = strings.TrimRight(logText, "\r\n")
		}
		snapshot = s.upgradeState
		s.upgradeMu.Unlock()
		persistPortalUpgradeStatus(snapshot)
	}
	go func() {
		completed := runner.Run(context.Background(), cfg, progress)
		if completed.Status != "restarting" {
			completed.Running = false
		}
		persistPortalUpgradeStatus(completed)
		s.upgradeMu.Lock()
		s.upgradeState = completed
		s.upgradeMu.Unlock()
	}()

	return result
}

func (s *Server) portalUpgradeSnapshot() portalUpgradeResult {
	s.upgradeMu.Lock()
	var result portalUpgradeResult
	if s.upgradeState.StartedAt.IsZero() {
		if disk, ok := loadPortalUpgradeStatus(); ok {
			result = disk
		} else {
			result = portalUpgradeResult{
				Status:  "idle",
				Message: "等待执行",
				Log:     "等待升级日志",
			}
		}
	} else {
		result = s.upgradeState
		if disk, ok := loadPortalUpgradeStatus(); ok && (disk.StartedAt.After(result.StartedAt) || disk.FinishedAt.After(result.FinishedAt)) {
			result = disk
			if !disk.Running {
				s.upgradeState = disk
			}
		}
	}
	staleRestart := false
	if stale, ok := stalePortalUpgradeRestartResult(result, time.Now()); ok {
		result = stale
		s.upgradeState = stale
		staleRestart = true
	}
	s.upgradeMu.Unlock()
	if staleRestart {
		persistPortalUpgradeStatus(result)
	}
	return withPortalUpgradeElapsed(result)
}

func stalePortalUpgradeRestartResult(result portalUpgradeResult, now time.Time) (portalUpgradeResult, bool) {
	if !result.Running || !strings.EqualFold(result.Status, "restarting") {
		return result, false
	}
	reference := result.FinishedAt
	if reference.IsZero() {
		reference = result.StartedAt
	}
	if reference.IsZero() || now.Sub(reference) <= portalUpgradeRestartWatchdog {
		return result, false
	}
	waited := now.Sub(reference).Round(time.Second)
	message := fmt.Sprintf("服务重启超时（已等待 %s），请在服务器检查 runtime-logs/%s 并手动执行 run.bat -force", waited, portalUpgradeRestartLogName)
	logText := strings.TrimRight(result.Log, "\r\n")
	if logText != "" {
		logText += "\n"
	}
	logText += timestampedUpgradeLine(message)
	result.OK = false
	result.Status = "failed"
	result.Message = message
	result.Log = logText
	result.FinishedAt = now
	result.Running = false
	return result, true
}

func runPortalUpgrade(parent context.Context, _ config.Config, progress portalUpgradeProgress) portalUpgradeResult {
	startedAt := time.Now()
	ctx, cancel := context.WithTimeout(parent, portalUpgradeTimeout)
	defer cancel()

	var log bytes.Buffer
	publish := func(message string) {
		if progress != nil {
			progress(message, strings.TrimRight(log.String(), "\r\n"))
		}
	}
	stage := func(name string) {
		message := "阶段: " + name
		appendUpgradeLog(&log, message)
		publish(message)
	}
	runStage := func(name string, dir string, allowFailure bool, command string, args ...string) error {
		stage(name)
		err := runPortalUpgradeCommandWithProgress(ctx, &log, dir, allowFailure, progress, "阶段: "+name, portalUpgradeCommandHeartbeat, command, args...)
		publish("阶段: " + name)
		return err
	}

	stage("初始化")
	appendUpgradeLog(&log, "开始系统升级")
	goDir, err := resolvePortalGoDir()
	if err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	repoRoot := filepath.Dir(goDir)
	appendUpgradeLog(&log, "Go 目录: "+goDir)
	appendUpgradeLog(&log, "仓库目录: "+repoRoot)
	publish("阶段: 初始化")

	_ = runStage("准备仓库", repoRoot, true, "git", "fsmonitor--daemon", "stop")
	stage("读取当前分支")
	branch := strings.TrimSpace(portalUpgradeCommandOutput(ctx, repoRoot, "git", "rev-parse", "--abbrev-ref", "HEAD"))
	if branch == "" || strings.EqualFold(branch, "HEAD") {
		branch = "golang"
	}
	appendUpgradeLog(&log, "当前分支: "+branch)
	publish("阶段: 读取当前分支")
	if err := runStage("拉取代码信息", repoRoot, false, "git", "fetch", "--prune", "origin"); err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	stage("版本检测")
	currentCommit := strings.TrimSpace(portalUpgradeCommandOutput(ctx, repoRoot, "git", "rev-parse", "HEAD"))
	latestCommit := strings.TrimSpace(portalUpgradeCommandOutput(ctx, repoRoot, "git", "rev-parse", portalUpgradeRemoteRef(branch)))
	if currentCommit == "" || latestCommit == "" {
		return finishPortalUpgrade(false, startedAt, log.String(), fmt.Errorf("无法读取当前版本或最新版本"))
	}
	appendUpgradeLog(&log, "当前版本: "+shortGitCommit(currentCommit))
	appendUpgradeLog(&log, "最新版本: "+shortGitCommit(latestCommit))
	if currentCommit == latestCommit {
		appendUpgradeLog(&log, "已经是最新版本了")
		runningCommit := shortGitCommit(app.GitCommit)
		targetCommit := shortGitCommit(currentCommit)
		if runningCommit != "" && !strings.EqualFold(runningCommit, "unknown") && !strings.EqualFold(runningCommit, targetCommit) {
			appendUpgradeLog(&log, "运行中版本: "+runningCommit+"；仓库版本: "+targetCommit+"；将重启服务加载已构建版本。")
			return restartPortalUpgradeServices(goDir, repoRoot, startedAt, &log, progress)
		}
		publish("已经是最新版本了")
		return finishPortalUpgradeWithMessage(true, startedAt, log.String(), nil, "已经是最新版本了")
	}
	publish("阶段: 版本检测")
	if err := runStage("拉取代码", repoRoot, false, "git", "pull", "--ff-only", "origin", branch); err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	_ = runStage("清理构建缓存", goDir, true, "go", "clean", "-cache", "-testcache")

	binDir := filepath.Join(goDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	commit := strings.TrimSpace(portalUpgradeCommandOutput(ctx, repoRoot, "git", "rev-parse", "--short", "HEAD"))
	if commit == "" {
		commit = "unknown"
	}
	buildTime := time.Now().Format(time.RFC3339)
	ldflags := strings.Join([]string{
		"-X github.com/pcdogyu/yuqing/go/internal/app.Version=local",
		"-X github.com/pcdogyu/yuqing/go/internal/app.GitCommit=" + commit,
		"-X github.com/pcdogyu/yuqing/go/internal/app.BuildTime=" + buildTime,
		"-X github.com/pcdogyu/yuqing/go/internal/app.BranchName=" + branch,
	}, " ")
	prebuildDir := filepath.Join(goDir, ".upgrade-cache", "portal-upgrade-bin")
	if err := os.MkdirAll(prebuildDir, 0o755); err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	if err := runPortalUpgradeBuildPackages(ctx, &log, progress, goDir, prebuildDir, ldflags, portalUpgradeBuildPackages); err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	appendUpgradeLog(&log, "升级预构建完成。预构建输出目录: "+prebuildDir)
	appendUpgradeLog(&log, "实际服务二进制将在 run.bat 重启流程中写入 "+binDir)
	return restartPortalUpgradeServices(goDir, repoRoot, startedAt, &log, progress)
}

func restartPortalUpgradeServices(goDir string, repoRoot string, startedAt time.Time, log *bytes.Buffer, progress portalUpgradeProgress) portalUpgradeResult {
	appendUpgradeLog(log, "阶段: 重启服务")
	if err := schedulePortalUpgradeServiceRestart(goDir, repoRoot, startedAt, log); err != nil {
		return finishPortalUpgrade(false, startedAt, log.String(), err)
	}
	appendUpgradeLog(log, "正在重启服务，页面会自动重新连接并显示已生效版本。")
	if progress != nil {
		progress("正在重启服务", strings.TrimRight(log.String(), "\r\n"))
	}
	return portalUpgradeResult{
		OK:         true,
		Status:     "restarting",
		Message:    "正在重启服务，页面会自动重新连接并显示已生效版本",
		Log:        strings.TrimRight(log.String(), "\r\n"),
		StartedAt:  startedAt,
		FinishedAt: time.Now(),
		Running:    true,
	}
}

func runPortalUpgradeBuildPackages(ctx context.Context, log *bytes.Buffer, progress portalUpgradeProgress, goDir string, binDir string, ldflags string, packages []string) error {
	stageMessage := "阶段: 打包构建"
	appendUpgradeLog(log, stageMessage)
	appendUpgradeLog(log, fmt.Sprintf("debug: 构建输出目录: %s", binDir))
	serviceNames := portalUpgradePackageServiceNames(packages)
	appendUpgradeLog(log, fmt.Sprintf("debug: 构建服务数量: %d", len(serviceNames)))
	appendUpgradeLog(log, "debug: go version: "+strings.TrimSpace(portalUpgradeCommandOutput(ctx, goDir, "go", "version")))
	if progress != nil {
		progress(stageMessage, strings.TrimRight(log.String(), "\r\n"))
	}
	if len(serviceNames) == 0 {
		return fmt.Errorf("没有可构建的服务")
	}
	buildScript := filepath.Join(goDir, "scripts", "build-services.ps1")
	if _, err := os.Stat(buildScript); err != nil {
		return fmt.Errorf("无法找到构建脚本 %s: %w", buildScript, err)
	}
	appendUpgradeLog(log, "debug: 构建脚本: "+buildScript)
	args := []string{
		"-NoProfile",
		"-ExecutionPolicy", "Bypass",
		"-File", buildScript,
		"-Root", goDir,
		"-BinDir", binDir,
		"-Ldflags", ldflags,
		"-GoBuildFlags", "",
		"-GoCacheDir", portalUpgradeGoCacheDir(goDir),
		"-Services", strings.Join(serviceNames, " "),
	}
	return runPortalUpgradeCommandWithProgress(ctx, log, goDir, false, progress, stageMessage, 2*time.Second, portalUpgradePowerShellCommand(), args...)
}

func stopPortalUpgradePackageBeforeBuild(ctx context.Context, log *bytes.Buffer, goDir string, pkg string) error {
	serviceName := portalUpgradePackageServiceName(pkg)
	if serviceName == "" || serviceName == "gateway-web" {
		return nil
	}
	stopScript := filepath.Join(goDir, "scripts", "stop-service.ps1")
	if _, err := os.Stat(stopScript); err != nil {
		appendUpgradeLog(log, fmt.Sprintf("debug: 跳过构建前停止 %s，未找到 %s", serviceName, stopScript))
		return nil
	}
	expectedPath := filepath.Join(goDir, "bin", serviceName+".exe")
	appendUpgradeLog(log, "debug: 构建前释放 "+serviceName+" 进程")
	return runPortalUpgradeCommand(ctx, log, goDir, false,
		"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass",
		"-File", stopScript,
		"-Name", serviceName,
		"-ExpectedPath", expectedPath,
	)
}

func portalUpgradePackageServiceName(pkg string) string {
	pkg = strings.TrimSpace(filepath.ToSlash(pkg))
	const prefix = "./cmd/"
	if !strings.HasPrefix(pkg, prefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(pkg, prefix))
}

func portalUpgradePackageServiceNames(packages []string) []string {
	serviceNames := make([]string, 0, len(packages))
	seen := map[string]bool{}
	for _, pkg := range packages {
		serviceName := portalUpgradePackageServiceName(pkg)
		if serviceName == "" || seen[serviceName] {
			continue
		}
		seen[serviceName] = true
		serviceNames = append(serviceNames, serviceName)
	}
	return serviceNames
}

func finishPortalUpgrade(ok bool, startedAt time.Time, logText string, err error) portalUpgradeResult {
	return finishPortalUpgradeWithMessage(ok, startedAt, logText, err, "升级完成")
}

func finishPortalUpgradeWithMessage(ok bool, startedAt time.Time, logText string, err error, successMessage string) portalUpgradeResult {
	finishedAt := time.Now()
	status := "success"
	message := successMessage
	if err != nil {
		status = "failed"
		message = err.Error()
		logText = strings.TrimRight(logText, "\r\n") + "\n" + timestampedUpgradeLine("升级失败: "+err.Error())
	}
	return portalUpgradeResult{
		OK:         ok,
		Status:     status,
		Message:    message,
		Log:        strings.TrimRight(logText, "\r\n"),
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
}

func withPortalUpgradeElapsed(result portalUpgradeResult) portalUpgradeResult {
	if result.Running && !result.StartedAt.IsZero() {
		elapsed := time.Since(result.StartedAt).Round(time.Second)
		if elapsed < 0 {
			elapsed = 0
		}
		if result.Message == "" || result.Message == "升级执行中" {
			result.Message = fmt.Sprintf("升级执行中，已运行 %s", elapsed)
		} else if !strings.Contains(result.Message, "已运行") {
			result.Message = fmt.Sprintf("%s，已运行 %s", result.Message, elapsed)
		}
	}
	return result
}

func persistPortalUpgradeStatus(result portalUpgradeResult) {
	path := portalUpgradeStatusPath("")
	if strings.TrimSpace(path) == "" {
		return
	}
	_ = writePortalUpgradeStatusFile(path, result)
}

func loadPortalUpgradeStatus() (portalUpgradeResult, bool) {
	path := portalUpgradeStatusPath("")
	if strings.TrimSpace(path) == "" {
		return portalUpgradeResult{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return portalUpgradeResult{}, false
	}
	var result portalUpgradeResult
	// Windows PowerShell 5.1 writes a UTF-8 BOM with Set-Content -Encoding UTF8.
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\uFEFF")), &result); err != nil {
		return portalUpgradeResult{}, false
	}
	if result.StartedAt.IsZero() {
		return portalUpgradeResult{}, false
	}
	return result, true
}

func writePortalUpgradeStatusFile(path string, result portalUpgradeResult) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if result.FinishedAt.IsZero() && !result.Running {
		result.FinishedAt = time.Now()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	_ = os.Remove(path)
	return os.Rename(tmp, path)
}

func portalUpgradeStatusPath(goDir string) string {
	if override := strings.TrimSpace(os.Getenv(portalUpgradeStatusFileEnv)); override != "" {
		return override
	}
	goDir = strings.TrimSpace(goDir)
	if goDir == "" {
		if resolved, err := resolvePortalGoDir(); err == nil {
			goDir = resolved
		}
	}
	if goDir == "" {
		return ""
	}
	return filepath.Join(goDir, "runtime-logs", portalUpgradeStatusFileName)
}

func schedulePortalUpgradeServiceRestart(goDir string, repoRoot string, startedAt time.Time, log *bytes.Buffer) error {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(portalUpgradeRestartDisabledEnv)), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv(portalUpgradeRestartDisabledEnv)), "true") {
		appendUpgradeLog(log, "debug: 已跳过服务重启调度（测试环境）")
		return nil
	}
	if runtime.GOOS != "windows" {
		return fmt.Errorf("网页升级自动重启目前仅支持 Windows 服务器")
	}
	runBat := filepath.Join(goDir, "run.bat")
	if _, err := os.Stat(runBat); err != nil {
		return fmt.Errorf("无法找到重启脚本 %s: %w", runBat, err)
	}
	logDir := filepath.Join(goDir, "runtime-logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return err
	}
	statusPath := portalUpgradeStatusPath(goDir)
	restartLogPath := filepath.Join(logDir, portalUpgradeRestartLogName)
	scriptPath := filepath.Join(logDir, portalUpgradeRestartScriptName)
	script := portalUpgradeRestartScript(goDir, repoRoot, runBat, statusPath, restartLogPath, startedAt)
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		return err
	}
	appendUpgradeLog(log, "debug: 服务重启脚本: "+scriptPath)
	appendUpgradeLog(log, "debug: 服务重启日志: "+restartLogPath)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	cmd.Dir = goDir
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动服务重启脚本失败: %w", err)
	}
	return nil
}

func portalUpgradeRestartScript(goDir string, repoRoot string, runBat string, statusPath string, restartLogPath string, startedAt time.Time) string {
	// Without the BOM, Windows PowerShell 5.1 parses Chinese strings using the local ANSI code page.
	return "\uFEFF" + `$ErrorActionPreference = 'Continue'
$GoDir = ` + psSingleQuoted(goDir) + `
$RepoRoot = ` + psSingleQuoted(repoRoot) + `
$RunBat = ` + psSingleQuoted(runBat) + `
$StatusPath = ` + psSingleQuoted(statusPath) + `
$RestartLogPath = ` + psSingleQuoted(restartLogPath) + `
$StartedAt = ` + psSingleQuoted(startedAt.Format(time.RFC3339Nano)) + `
$RestartTimeoutSeconds = ` + fmt.Sprintf("%d", int(portalUpgradeRestartTimeout.Seconds())) + `

function Get-UpgradeCommit {
    $commit = ''
    try { $commit = (& git -C $RepoRoot rev-parse --short HEAD 2>$null) } catch { $commit = '' }
    if ([string]::IsNullOrWhiteSpace($commit)) { return 'unknown' }
    return ($commit | Select-Object -First 1).Trim()
}

function Get-RestartLogTail {
    $lines = @()
    if (Test-Path $RestartLogPath) {
        try { $lines += Get-Content -Path $RestartLogPath -Tail 160 -ErrorAction SilentlyContinue } catch {}
    }
    $errPath = $RestartLogPath + '.err'
    if (Test-Path $errPath) {
        try {
            $errLines = Get-Content -Path $errPath -Tail 80 -ErrorAction SilentlyContinue
            if ($errLines.Count -gt 0) {
                $lines += ''
                $lines += '[stderr]'
                $lines += $errLines
            }
        } catch {}
    }
    return ($lines -join [Environment]::NewLine)
}

function Write-UpgradeStatus([string]$Status, [string]$Message, [bool]$Ok, [bool]$Running) {
    $logText = Get-RestartLogTail
    if (-not [string]::IsNullOrWhiteSpace($logText)) {
        $logText += [Environment]::NewLine
    }
    $logText += ((Get-Date).ToString('HH:mm:ss') + ' ' + $Message)
    $obj = [ordered]@{
        ok = $Ok
        status = $Status
        message = $Message
        log = $logText
        started_at = $StartedAt
        finished_at = (Get-Date).ToString('o')
        running = $Running
    }
    $dir = Split-Path -Parent $StatusPath
    if (-not (Test-Path $dir)) { New-Item -ItemType Directory -Path $dir -Force | Out-Null }
    $tmp = $StatusPath + '.tmp'
    $obj | ConvertTo-Json -Depth 5 | Set-Content -Path $tmp -Encoding UTF8
    Move-Item -Path $tmp -Destination $StatusPath -Force
}

function Test-GatewayWebHealthy {
    foreach ($url in @('http://127.0.0.1/healthz', 'http://127.0.0.1:8079/healthz', 'http://127.0.0.1/healthy', 'http://127.0.0.1:8079/healthy')) {
        try {
            $resp = Invoke-WebRequest -UseBasicParsing -Uri $url -TimeoutSec 3 -ErrorAction Stop
            if ($resp.StatusCode -ge 200 -and $resp.StatusCode -lt 500) { return $true }
        } catch {}
    }
    return $false
}

function Ensure-GatewayWeb {
    if (Test-GatewayWebHealthy) { return $true }
    $exe = Join-Path (Join-Path $GoDir 'bin') 'gateway-web.exe'
    if (-not (Test-Path $exe)) {
        try { ('gateway fallback missing exe: ' + $exe) | Out-File -FilePath ($RestartLogPath + '.err') -Encoding UTF8 -Append } catch {}
        return $false
    }
    $outLog = Join-Path (Join-Path $GoDir 'runtime-logs') 'gateway-web.out.log'
    $errLog = Join-Path (Join-Path $GoDir 'runtime-logs') 'gateway-web.err.log'
    $env:YUQING_GATEWAY_HTTP_ADDRS = ':8079,:80'
    $env:YUQING_GATEWAY_ADDR = ':8079'
    $env:YUQING_LOG_LEVEL = 'debug'
    try {
        Start-Process -FilePath $exe -WorkingDirectory $GoDir -RedirectStandardOutput $outLog -RedirectStandardError $errLog -WindowStyle Hidden | Out-Null
    } catch {
        try { $_ | Out-File -FilePath ($RestartLogPath + '.err') -Encoding UTF8 -Append } catch {}
        return $false
    }
    for ($i = 0; $i -lt 20; $i++) {
        Start-Sleep -Seconds 1
        if (Test-GatewayWebHealthy) { return $true }
    }
    return $false
}

function Invoke-RunBatRestart {
    $errPath = $RestartLogPath + '.err'
    try { Remove-Item -Path $RestartLogPath -Force -ErrorAction SilentlyContinue } catch {}
    try { Remove-Item -Path $errPath -Force -ErrorAction SilentlyContinue } catch {}
    $cmdExe = if ($env:ComSpec) { $env:ComSpec } else { 'cmd.exe' }
    $cmdArgs = '/d /c "' + $RunBat + '" -force'
    try {
        $proc = Start-Process -FilePath $cmdExe -ArgumentList $cmdArgs -WorkingDirectory $GoDir -RedirectStandardOutput $RestartLogPath -RedirectStandardError $errPath -PassThru -WindowStyle Hidden
    } catch {
        try { $_ | Out-File -FilePath $errPath -Encoding UTF8 -Append } catch {}
        return 1
    }
    if ($null -eq $proc) { return 1 }
    if (-not $proc.WaitForExit($RestartTimeoutSeconds * 1000)) {
        try { Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue } catch {}
        try { ('run.bat restart timed out after ' + $RestartTimeoutSeconds + ' seconds') | Out-File -FilePath $errPath -Encoding UTF8 -Append } catch {}
        return 124
    }
    try { $proc.Refresh() } catch {}
    if ($null -eq $proc.ExitCode) { return 1 }
    return $proc.ExitCode
}

Start-Sleep -Seconds 2
Write-UpgradeStatus 'restarting' '正在重启服务，页面会自动重新连接...' $true $true
try {
    Push-Location $GoDir
    $exitCode = Invoke-RunBatRestart
    Pop-Location
} catch {
    $exitCode = 1
    try { $_ | Out-File -FilePath ($RestartLogPath + '.err') -Encoding UTF8 -Append } catch {}
}
$gatewayReady = Ensure-GatewayWeb
if (($exitCode -eq 0) -and $gatewayReady) {
    $commit = Get-UpgradeCommit
    Write-UpgradeStatus 'success' ('升级已生效版本: ' + $commit) $true $false
} elseif ($exitCode -eq 0) {
    Write-UpgradeStatus 'failed' '服务重启完成但 gateway-web 未恢复监听' $false $false
} else {
    Write-UpgradeStatus 'failed' ('服务重启失败，run.bat 退出码: ' + $exitCode) $false $false
}
`
}

func psSingleQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func portalUpgradeRemoteRef(branch string) string {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = "golang"
	}
	return "refs/remotes/origin/" + branch
}

func shortGitCommit(commit string) string {
	commit = strings.TrimSpace(commit)
	if len(commit) <= 8 {
		return commit
	}
	return commit[:8]
}

func resolvePortalGoDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := cwd
	for i := 0; i < 8; i++ {
		if fileExists(filepath.Join(dir, "go.mod")) {
			return dir, nil
		}
		nestedGoDir := filepath.Join(dir, "go")
		if fileExists(filepath.Join(nestedGoDir, "go.mod")) {
			return nestedGoDir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("go.mod not found from %s", cwd)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func runPortalUpgradeCommand(ctx context.Context, log *bytes.Buffer, dir string, allowFailure bool, name string, args ...string) error {
	return runPortalUpgradeCommandWithProgress(ctx, log, dir, allowFailure, nil, "", 0, name, args...)
}

func runPortalUpgradeCommandWithProgress(ctx context.Context, log *bytes.Buffer, dir string, allowFailure bool, progress portalUpgradeProgress, message string, heartbeat time.Duration, name string, args ...string) error {
	var mu sync.Mutex
	snapshot := func() string {
		mu.Lock()
		defer mu.Unlock()
		if log == nil {
			return ""
		}
		return strings.TrimRight(log.String(), "\r\n")
	}
	publishSnapshot := func() {
		if progress != nil {
			progress(message, snapshot())
		}
	}
	appendLine := func(line string) {
		mu.Lock()
		appendUpgradeLog(log, line)
		mu.Unlock()
	}
	appendUpgradeLog(log, "$ "+shellQuoteCommand(name, args))
	appendUpgradeLog(log, "debug: 工作目录: "+dir)
	if isPortalUpgradeGoCommand(name) {
		if cacheDir := portalUpgradeGoCacheDir(dir); cacheDir != "" {
			appendUpgradeLog(log, "debug: GOCACHE: "+cacheDir)
		}
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = portalUpgradeCommandEnv(name, dir)
	startedAt := time.Now()
	done := make(chan struct{})
	if heartbeat > 0 && progress != nil {
		ticker := time.NewTicker(heartbeat)
		defer ticker.Stop()
		go func() {
			for {
				select {
				case <-ticker.C:
					appendLine(fmt.Sprintf("debug: 命令仍在运行，已耗时 %s", time.Since(startedAt).Round(time.Second)))
					publishSnapshot()
				case <-done:
					return
				}
			}
		}()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		close(done)
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		close(done)
		return err
	}
	if err := cmd.Start(); err != nil {
		close(done)
		return err
	}
	publishSnapshot()
	var wg sync.WaitGroup
	scanOutput := func(reader io.Reader) {
		defer wg.Done()
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			appendLine(scanner.Text())
			publishSnapshot()
		}
		if err := scanner.Err(); err != nil {
			appendLine("debug: 读取命令输出失败: " + err.Error())
			publishSnapshot()
		}
	}
	wg.Add(2)
	go scanOutput(stdout)
	go scanOutput(stderr)
	err = cmd.Wait()
	close(done)
	wg.Wait()
	appendLine(fmt.Sprintf("debug: 命令结束，耗时 %s", time.Since(startedAt).Round(time.Second)))
	publishSnapshot()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if allowFailure {
			appendUpgradeLog(log, "忽略非关键命令失败: "+err.Error())
			return nil
		}
		return err
	}
	return nil
}

func portalUpgradeCommandOutput(ctx context.Context, dir string, name string, args ...string) string {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = portalUpgradeCommandEnv(name, dir)
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(output)
}

func portalUpgradeCommandEnv(name string, dir string) []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if isPortalUpgradeGoCommand(name) {
		if cacheDir := portalUpgradeGoCacheDir(dir); cacheDir != "" {
			env = append(env, "GOCACHE="+cacheDir)
		}
	}
	return env
}

func isPortalUpgradeGoCommand(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(name))), ".exe")
	return base == "go"
}

func portalUpgradePowerShellCommand() string {
	if runtime.GOOS == "windows" {
		return "powershell.exe"
	}
	return "pwsh"
}

func portalUpgradeGoCacheDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	cacheDir := filepath.Join(dir, ".upgrade-cache", "go-build")
	if abs, err := filepath.Abs(cacheDir); err == nil {
		return abs
	}
	return cacheDir
}

func appendUpgradeLog(log *bytes.Buffer, message string) {
	if log == nil {
		return
	}
	log.WriteString(timestampedUpgradeLine(message))
	log.WriteByte('\n')
}

func timestampedUpgradeLine(message string) string {
	return time.Now().Format("15:04:05") + " " + strings.TrimSpace(message)
}

func shellQuoteCommand(name string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, shellQuotePart(name))
	for _, arg := range args {
		parts = append(parts, shellQuotePart(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuotePart(value string) string {
	if value == "" {
		if runtime.GOOS == "windows" {
			return `""`
		}
		return "''"
	}
	if !strings.ContainsAny(value, " \t\r\n\"'") {
		return value
	}
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(value, `"`, `\"`) + `"`
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
