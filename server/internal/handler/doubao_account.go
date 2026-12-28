package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Doubao's CLI can verify that it is signed in, but it cannot read package
// credits. The quota probe reads a browser session captured once by
// tools/doubao-quota-login.mjs; these endpoints let the agent settings page
// start that capture (official Doubao browser login window) and follow its
// progress, instead of asking the user to run a terminal command.

const (
	doubaoLoginTimeout       = 240 * time.Second
	doubaoLoginWatchdogAfter = 5 * time.Minute
)

type doubaoLoginStateFile struct {
	State     string    `json:"state"`
	Message   string    `json:"message,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

type doubaoAccountStatusResponse struct {
	Provider   string     `json:"provider"`
	Configured bool       `json:"configured"`
	SavedAt    *time.Time `json:"saved_at,omitempty"`
	State      string     `json:"state"`
	Message    string     `json:"message,omitempty"`
	Running    bool       `json:"running"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type doubaoLoginProcess struct {
	cmd        *exec.Cmd
	logFile    *os.File
	startedAt  time.Time
	finishedAt *time.Time
	lastError  string
	state      string
	message    string
	done       chan struct{}
}

var (
	doubaoLoginMu  sync.Mutex
	doubaoLoginRun *doubaoLoginProcess
)

func doubaoLoginStatePath() string {
	return agent.DoubaoQuotaLoginStatePath()
}

func doubaoLoginLogPath() string {
	statePath := doubaoLoginStatePath()
	if statePath == "" {
		return ""
	}
	return strings.TrimSuffix(statePath, ".json") + ".log"
}

func readDoubaoLoginStateFile() (doubaoLoginStateFile, bool) {
	path := doubaoLoginStatePath()
	if path == "" {
		return doubaoLoginStateFile{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return doubaoLoginStateFile{}, false
	}
	var state doubaoLoginStateFile
	if err := json.Unmarshal(raw, &state); err != nil {
		return doubaoLoginStateFile{}, false
	}
	return state, true
}

func writeDoubaoLoginStateFile(state, message string) {
	path := doubaoLoginStatePath()
	if path == "" {
		return
	}
	payload, err := json.Marshal(doubaoLoginStateFile{
		State:     state,
		Message:   message,
		UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	temp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	if err := os.WriteFile(temp, payload, 0o600); err == nil {
		if err := os.Rename(temp, path); err == nil {
			return
		}
		_ = os.Remove(temp)
	}
	_ = os.WriteFile(path, payload, 0o600)
}

func isDoubaoLoginRunningState(state string) bool {
	switch state {
	case "starting", "waiting_scan", "verifying":
		return true
	default:
		return false
	}
}

// currentDoubaoAccountStatus merges the sealed-credential file (persisted
// truth) with the in-memory login process and the helper's progress file.
func currentDoubaoAccountStatus() doubaoAccountStatusResponse {
	configured, savedAt := agent.DoubaoQuotaCredentialInfo()
	fileState, hasFile := readDoubaoLoginStateFile()

	doubaoLoginMu.Lock()
	proc := doubaoLoginRun
	running := proc != nil
	var runningState, runningMessage string
	var startedAt, finishedAt *time.Time
	if proc != nil {
		runningState, runningMessage = proc.state, proc.message
		t := proc.startedAt
		startedAt = &t
		finishedAt = proc.finishedAt
		if hasFile && fileState.UpdatedAt.After(t) {
			runningState, runningMessage = fileState.State, fileState.Message
		}
		if runningState == "" {
			runningState = "starting"
		}
	}
	doubaoLoginMu.Unlock()

	resp := doubaoAccountStatusResponse{
		Provider:   "doubao",
		Configured: configured,
		State:      "idle",
		Running:    running,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
	if configured {
		t := savedAt
		resp.SavedAt = &t
	}
	if running {
		resp.State = runningState
		resp.Message = runningMessage
		if resp.Message == "" {
			resp.Message = "正在打开豆包官方登录窗口，请用豆包 App 扫码或短信登录"
		}
		return resp
	}
	if hasFile {
		if isDoubaoLoginRunningState(fileState.State) {
			// The helper died or the server restarted mid-login; never leave a
			// spinner stuck forever.
			resp.State = "failed"
			resp.Message = "上次登录进程已结束，请重新点击扫码登录"
		} else if fileState.State == "succeeded" || fileState.State == "failed" {
			resp.State = fileState.State
			resp.Message = fileState.Message
		}
		t := fileState.UpdatedAt
		resp.FinishedAt = &t
	}
	if resp.State == "succeeded" && !configured {
		// A stale "succeeded" file after credentials were removed elsewhere.
		resp.State = "idle"
		resp.Message = ""
	}
	return resp
}

func findDoubaoProjectRoot() string {
	var roots []string
	if env := strings.TrimSpace(os.Getenv("MULTICA_PROJECT_ROOT")); env != "" {
		roots = append(roots, env)
	}
	if wd, err := os.Getwd(); err == nil {
		roots = append(roots, wd, filepath.Clean(filepath.Join(wd, "..", "..")))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		roots = append(roots, filepath.Clean(filepath.Join(exeDir, "..", "..")))
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, "tools", "doubao-quota-login.mjs")); err == nil {
			return root
		}
	}
	return ""
}

func resolveDoubaoLoginCommand() (nodePath, scriptPath string, err error) {
	scriptPath = strings.TrimSpace(os.Getenv("MULTICA_DOUBAO_LOGIN_SCRIPT"))
	root := findDoubaoProjectRoot()
	if scriptPath == "" && root != "" {
		scriptPath = filepath.Join(root, "tools", "doubao-quota-login.mjs")
	}
	if scriptPath == "" {
		return "", "", errors.New("找不到豆包扫码登录助手 tools/doubao-quota-login.mjs")
	}
	if _, statErr := os.Stat(scriptPath); statErr != nil {
		return "", "", fmt.Errorf("找不到豆包扫码登录助手：%s", scriptPath)
	}

	nodePath = strings.TrimSpace(os.Getenv("MULTICA_NODE_PATH"))
	if nodePath == "" && root != "" {
		candidate := filepath.Join(root, "runtime", "node", "node.exe")
		if _, statErr := os.Stat(candidate); statErr == nil {
			nodePath = candidate
		}
	}
	if nodePath == "" {
		if resolved, lookErr := exec.LookPath("node"); lookErr == nil {
			nodePath = resolved
		}
	}
	if nodePath == "" {
		return "", "", errors.New("找不到 Node.js 运行时（可用 MULTICA_NODE_PATH 指定）")
	}
	if _, statErr := os.Stat(nodePath); statErr != nil {
		return "", "", fmt.Errorf("找不到 Node.js 运行时：%s", nodePath)
	}
	return nodePath, scriptPath, nil
}

// GetDoubaoAccount reports the one-time Doubao browser-login state for a local
// Doubao runtime. It never returns cookies, tokens or the sealed blob.
func (h *Handler) GetDoubaoAccount(w http.ResponseWriter, r *http.Request) {
	rt, _, ok := h.requireRuntimeReadAccess(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if rt.Provider != "doubao" {
		writeError(w, http.StatusBadRequest, "doubao account status is only available for doubao runtimes")
		return
	}
	writeJSON(w, http.StatusOK, currentDoubaoAccountStatus())
}

// StartDoubaoAccountLogin starts the platform-driven official Doubao browser
// login on this Windows machine. The helper opens the browser window, the UI
// polls GetDoubaoAccount, and the authenticated service refreshes quota as
// soon as the helper succeeds.
func (h *Handler) StartDoubaoAccountLogin(w http.ResponseWriter, r *http.Request) {
	rt, member, ok := h.requireRuntimeReadAccess(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if rt.Provider != "doubao" {
		writeError(w, http.StatusBadRequest, "doubao account login is only available for doubao runtimes")
		return
	}
	if !h.canManageRuntimeCLITool(r, member, rt) {
		writeError(w, http.StatusForbidden, "you do not have permission to manage this runtime")
		return
	}
	if rt.RuntimeMode != "local" {
		writeError(w, http.StatusBadRequest, "doubao browser login is only available for local runtimes")
		return
	}
	if runtime.GOOS != "windows" {
		writeError(w, http.StatusNotImplemented, "doubao browser login is only supported on Windows")
		return
	}

	doubaoLoginMu.Lock()
	if doubaoLoginRun != nil {
		// A login browser is already open; report its current state instead of
		// spawning a second Edge window.
		doubaoLoginMu.Unlock()
		writeJSON(w, http.StatusAccepted, currentDoubaoAccountStatus())
		return
	}
	// Reserve the slot before doing filesystem/exec work so two quick clicks
	// cannot race two browsers into the same profile directory.
	placeholder := &doubaoLoginProcess{
		startedAt: time.Now().UTC(),
		state:     "starting",
		message:   "正在打开豆包官方登录窗口…",
		done:      make(chan struct{}),
	}
	doubaoLoginRun = placeholder
	doubaoLoginMu.Unlock()

	failStart := func(status int, message string) {
		doubaoLoginMu.Lock()
		if doubaoLoginRun == placeholder {
			doubaoLoginRun = nil
		}
		doubaoLoginMu.Unlock()
		writeDoubaoLoginStateFile("failed", message)
		writeError(w, status, message)
	}

	nodePath, scriptPath, err := resolveDoubaoLoginCommand()
	if err != nil {
		slog.Warn("resolve doubao login helper failed", "runtime_id", uuidToString(rt.ID), "error", err)
		failStart(http.StatusServiceUnavailable, err.Error())
		return
	}

	statePath := doubaoLoginStatePath()
	if statePath == "" {
		failStart(http.StatusInternalServerError, "无法定位豆包登录状态文件目录")
		return
	}
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		failStart(http.StatusInternalServerError, "无法创建豆包登录状态目录")
		return
	}
	writeDoubaoLoginStateFile("starting", "正在打开豆包官方登录窗口…")

	logPath := doubaoLoginLogPath()
	logFile, logErr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if logErr != nil {
		slog.Warn("open doubao login log failed", "path", logPath, "error", logErr)
		logFile = nil
	}

	cmd := exec.Command(nodePath, scriptPath)
	cmd.Env = append(os.Environ(),
		fmt.Sprintf("MULTICA_DOUBAO_LOGIN_TIMEOUT_MS=%d", int(doubaoLoginTimeout/time.Millisecond)),
		"MULTICA_DOUBAO_LOGIN_STATE_FILE="+statePath,
	)
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	configureDoubaoLoginCommand(cmd)
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		slog.Warn("start doubao login helper failed", "runtime_id", uuidToString(rt.ID), "error", err)
		failStart(http.StatusInternalServerError, "无法启动豆包扫码登录进程")
		return
	}

	doubaoLoginMu.Lock()
	placeholder.cmd = cmd
	placeholder.logFile = logFile
	doubaoLoginMu.Unlock()

	go h.waitDoubaoLoginProcess(placeholder, rt)

	writeJSON(w, http.StatusAccepted, currentDoubaoAccountStatus())
}

func (h *Handler) waitDoubaoLoginProcess(proc *doubaoLoginProcess, rt db.AgentRuntime) {
	defer close(proc.done)

	// If the helper wedges, tear down the whole process tree (Node + browser)
	// so the account tab cannot stay on "waiting" forever.
	go func() {
		timer := time.NewTimer(doubaoLoginWatchdogAfter)
		defer timer.Stop()
		select {
		case <-proc.done:
		case <-timer.C:
			slog.Warn("doubao login helper timed out; killing process tree", "runtime_id", uuidToString(rt.ID))
			killDoubaoLoginProcess(proc.cmd)
		}
	}()

	waitErr := proc.cmd.Wait()
	finishedAt := time.Now().UTC()
	if proc.logFile != nil {
		_ = proc.logFile.Close()
	}

	fileState, hasFile := readDoubaoLoginStateFile()
	state := "failed"
	message := ""
	if hasFile {
		state = fileState.State
		message = fileState.Message
	}
	// The helper writes the terminal state before returning. If it was killed
	// or crashed without doing so, close the state out here.
	if waitErr != nil {
		if state != "failed" {
			state = "failed"
			message = "豆包扫码登录进程异常退出，请重试"
			if hasFile && strings.TrimSpace(fileState.Message) != "" {
				message = fileState.Message
			}
			writeDoubaoLoginStateFile(state, message)
		}
	} else if state != "succeeded" && state != "failed" {
		state = "failed"
		message = "豆包登录未返回明确结果，请重试"
		writeDoubaoLoginStateFile(state, message)
	}

	doubaoLoginMu.Lock()
	proc.state = state
	proc.message = message
	proc.finishedAt = &finishedAt
	if doubaoLoginRun == proc {
		doubaoLoginRun = nil
	}
	doubaoLoginMu.Unlock()

	configured, _ := agent.DoubaoQuotaCredentialInfo()
	ok := waitErr == nil && state == "succeeded" && configured
	if ok {
		h.refreshDoubaoRateLimits(rt)
	}
}

func (h *Handler) refreshDoubaoRateLimits(rt db.AgentRuntime) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	snap, err := agent.ProbeRateLimits(ctx, "doubao", agent.Command{})
	if err != nil {
		slog.Warn("refresh doubao rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	if snap == nil {
		slog.Warn("refresh doubao rate limits after login returned no snapshot", "runtime_id", uuidToString(rt.ID))
		return
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		slog.Warn("encode doubao rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	var normalized runtimeRateLimitSnapshot
	if err := json.Unmarshal(raw, &normalized); err != nil || !normalized.normalize(time.Now()) {
		slog.Warn("normalize doubao rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	stored, err := json.Marshal(&normalized)
	if err != nil {
		slog.Warn("marshal doubao rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	if err := h.Queries.UpsertRuntimeRateLimit(ctx, db.UpsertRuntimeRateLimitParams{
		RuntimeID:   rt.ID,
		WorkspaceID: rt.WorkspaceID,
		Snapshot:    stored,
		ObservedAt:  pgtype.Timestamptz{Time: normalized.ObservedAt, Valid: true},
	}); err != nil {
		slog.Warn("store doubao rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	h.publishRuntimeRateLimitsUpdated(rt)
}
