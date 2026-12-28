package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/pkg/agent"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// WorkBuddy's platform-driven login. Unlike Doubao (which launches a separate
// Edge profile helper), WorkBuddy uses the standard web OAuth state/token
// flow from dsh-connect-workbuddy: request auth/state, open the returned
// authUrl in the user's browser to scan/confirm, poll auth/token, then fetch
// the account profile and save a CodeBuddy-CLI-compatible auth file under
// ~/.multica/workbuddy-auth.json. The WorkBuddy CLI wrapper points
// CODEBUDDY_AUTH_FILE_PATH at that file, so the same login powers both tasks
// and points probing.

type workbuddyAccountStatusResponse struct {
	Provider   string     `json:"provider"`
	Configured bool       `json:"configured"`
	SavedAt    *time.Time `json:"saved_at,omitempty"`
	State      string     `json:"state"`
	Message    string     `json:"message,omitempty"`
	Running    bool       `json:"running"`
	LoginURL   string     `json:"login_url,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type workbuddyLoginRun struct {
	state      string
	message    string
	loginURL   string
	startedAt  time.Time
	finishedAt *time.Time
	cancel     context.CancelFunc
	done       chan struct{}
}

var (
	workbuddyLoginMu  sync.Mutex
	workbuddyLoginCur *workbuddyLoginRun
)

func isWorkBuddyLoginRunning(state string) bool {
	switch state {
	case "starting", "waiting_scan", "verifying":
		return true
	default:
		return false
	}
}

func currentWorkBuddyAccountStatus() workbuddyAccountStatusResponse {
	configured, savedAt := agent.WorkBuddyCredentialInfo()
	workbuddyLoginMu.Lock()
	run := workbuddyLoginCur
	var state, message, loginURL string
	var startedAt, finishedAt *time.Time
	running := false
	if run != nil {
		state, message, loginURL = run.state, run.message, run.loginURL
		running = isWorkBuddyLoginRunning(state)
		t := run.startedAt
		if !t.IsZero() {
			startedAt = &t
		}
		finishedAt = run.finishedAt
	}
	workbuddyLoginMu.Unlock()

	resp := workbuddyAccountStatusResponse{
		Provider:   "workbuddy",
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
	if run != nil {
		resp.State = state
		resp.Message = message
		resp.LoginURL = loginURL
		if resp.State == "" {
			resp.State = "idle"
		}
		if resp.State == "succeeded" && !configured {
			resp.State = "idle"
			resp.Message = ""
			resp.LoginURL = ""
		}
	}
	return resp
}

// GetWorkBuddyAccount reports the WorkBuddy scan-login state without exposing
// the access token or refresh token.
func (h *Handler) GetWorkBuddyAccount(w http.ResponseWriter, r *http.Request) {
	rt, _, ok := h.requireRuntimeReadAccess(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if rt.Provider != "workbuddy" {
		writeError(w, http.StatusBadRequest, "workbuddy account status is only available for workbuddy runtimes")
		return
	}
	writeJSON(w, http.StatusOK, currentWorkBuddyAccountStatus())
}

// StartWorkBuddyAccountLogin starts the official WorkBuddy web login flow and
// opens the returned authUrl in the browser on this machine.
func (h *Handler) StartWorkBuddyAccountLogin(w http.ResponseWriter, r *http.Request) {
	rt, member, ok := h.requireRuntimeReadAccess(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if rt.Provider != "workbuddy" {
		writeError(w, http.StatusBadRequest, "workbuddy account login is only available for workbuddy runtimes")
		return
	}
	if !h.canManageRuntimeCLITool(r, member, rt) {
		writeError(w, http.StatusForbidden, "you do not have permission to manage this runtime")
		return
	}
	if rt.RuntimeMode != "local" {
		writeError(w, http.StatusBadRequest, "workbuddy login is only available for local runtimes")
		return
	}

	workbuddyLoginMu.Lock()
	if workbuddyLoginCur != nil && isWorkBuddyLoginRunning(workbuddyLoginCur.state) {
		workbuddyLoginMu.Unlock()
		writeJSON(w, http.StatusAccepted, currentWorkBuddyAccountStatus())
		return
	}
	run := &workbuddyLoginRun{
		state:     "starting",
		message:   "正在获取 WorkBuddy 登录二维码…",
		startedAt: time.Now().UTC(),
		done:      make(chan struct{}),
	}
	workbuddyLoginCur = run
	workbuddyLoginMu.Unlock()

	fail := func(status int, message string) {
		now := time.Now().UTC()
		workbuddyLoginMu.Lock()
		run.state = "failed"
		run.message = message
		run.finishedAt = &now
		workbuddyLoginMu.Unlock()
		writeError(w, status, message)
	}

	startCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	session, err := agent.StartWorkBuddyOAuth(startCtx)
	if err != nil {
		slog.Warn("start workbuddy oauth failed", "runtime_id", uuidToString(rt.ID), "error", err)
		fail(http.StatusBadGateway, err.Error())
		return
	}

	loginCtx, loginCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	workbuddyLoginMu.Lock()
	run.state = "waiting_scan"
	run.message = "请在弹出的官方登录页面用 WorkBuddy 手机 App 扫码并确认登录"
	run.loginURL = session.AuthURL
	run.cancel = loginCancel
	workbuddyLoginMu.Unlock()

	if err := openWorkBuddyLoginURL(session.AuthURL); err != nil {
		slog.Warn("open workbuddy login browser failed", "runtime_id", uuidToString(rt.ID), "error", err)
	}
	go h.pollWorkBuddyLogin(loginCtx, run, rt, session.State)

	writeJSON(w, http.StatusAccepted, currentWorkBuddyAccountStatus())
}

func openWorkBuddyLoginURL(authURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", authURL)
	case "darwin":
		cmd = exec.Command("open", authURL)
	default:
		cmd = exec.Command("xdg-open", authURL)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func (h *Handler) pollWorkBuddyLogin(ctx context.Context, run *workbuddyLoginRun, rt db.AgentRuntime, state string) {
	defer close(run.done)
	defer func() {
		if run.cancel != nil {
			run.cancel()
		}
	}()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			now := time.Now().UTC()
			workbuddyLoginMu.Lock()
			if isWorkBuddyLoginRunning(run.state) {
				run.state = "failed"
				run.message = "WorkBuddy 登录超时，请重新点击登录"
				run.finishedAt = &now
			}
			workbuddyLoginMu.Unlock()
			return
		case <-ticker.C:
			pollCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			tok, err := agent.PollWorkBuddyOAuthToken(pollCtx, state)
			cancel()
			if err != nil || tok == nil {
				continue
			}
			workbuddyLoginMu.Lock()
			run.state = "verifying"
			run.message = "扫码成功，正在读取账号信息和积分…"
			workbuddyLoginMu.Unlock()

			completeCtx, completeCancel := context.WithTimeout(ctx, 40*time.Second)
			err = agent.CompleteWorkBuddyOAuth(completeCtx, tok)
			completeCancel()
			now := time.Now().UTC()
			if err != nil {
				workbuddyLoginMu.Lock()
				run.state = "failed"
				run.message = err.Error()
				run.finishedAt = &now
				workbuddyLoginMu.Unlock()
				return
			}
			workbuddyLoginMu.Lock()
			run.state = "succeeded"
			run.message = "WorkBuddy 账号已登录，正在刷新积分"
			run.loginURL = ""
			run.finishedAt = &now
			workbuddyLoginMu.Unlock()
			h.refreshWorkBuddyRateLimits(rt)
			workbuddyLoginMu.Lock()
			if run.state == "succeeded" {
				run.message = "WorkBuddy 账号已登录 · 积分已刷新"
			}
			workbuddyLoginMu.Unlock()
			return
		}
	}
}

func (h *Handler) refreshWorkBuddyRateLimits(rt db.AgentRuntime) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	snap, err := agent.ProbeRateLimits(ctx, "workbuddy", agent.Command{})
	if err != nil {
		slog.Warn("refresh workbuddy rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	if snap == nil {
		slog.Warn("refresh workbuddy rate limits after login returned no snapshot", "runtime_id", uuidToString(rt.ID))
		return
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		slog.Warn("encode workbuddy rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	var normalized runtimeRateLimitSnapshot
	if err := json.Unmarshal(raw, &normalized); err != nil || !normalized.normalize(time.Now()) {
		slog.Warn("normalize workbuddy rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	stored, err := json.Marshal(&normalized)
	if err != nil {
		slog.Warn("marshal workbuddy rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	if err := h.Queries.UpsertRuntimeRateLimit(ctx, db.UpsertRuntimeRateLimitParams{
		RuntimeID:   rt.ID,
		WorkspaceID: rt.WorkspaceID,
		Snapshot:    stored,
		ObservedAt:  pgtype.Timestamptz{Time: normalized.ObservedAt, Valid: true},
	}); err != nil {
		slog.Warn("store workbuddy rate limits after login failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return
	}
	h.publishRuntimeRateLimitsUpdated(rt)
}