package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Runtime rate limits (MUL-9427). While a task runs, the daemon forwards the
// subscription rate-limit state the agent CLI reports for its account (Claude
// Code's 5-hour / weekly windows, Codex's primary / secondary windows) and the
// server keeps the newest snapshot per runtime. Members who may read the
// runtime see it on the runtime pages.

const (
	maxRateLimitBodyBytes  = 32 << 10
	maxRateLimitWindows    = 16
	maxRateLimitString     = 64
	maxRateLimitDetail     = 160
	maxRateLimitPercent    = 1000
	maxRateLimitWindowMins = 366 * 24 * 60
	// Usage daily rows are small, but bound them so a malformed daemon report
	// cannot grow the snapshot past the request budget.
	maxRateLimitUsageDays  = 62
	maxRateLimitUsageValue = 1e9
	// rateLimitClockSkew bounds how far in the future a daemon's observation
	// time may sit before it is pulled back to the server clock, so a fast
	// daemon clock cannot pin a snapshot no later report can replace.
	rateLimitClockSkew = 5 * time.Minute
)

var rateLimitWindowKinds = map[string]bool{
	"session":       true,
	"weekly":        true,
	"weekly_opus":   true,
	"weekly_sonnet": true,
	"monthly":       true,
	"other":         true,
}

var rateLimitStatuses = map[string]bool{
	"":         true,
	"allowed":  true,
	"warning":  true,
	"rejected": true,
}

// runtimeRateLimitSnapshot is the stored shape. Decoding into it drops any
// field this server does not know, so the column only holds what readers
// are built for.
type runtimeRateLimitSnapshot struct {
	PlanType       string                          `json:"plan_type,omitempty"`
	Status         string                          `json:"status,omitempty"`
	Windows        []runtimeRateLimitWindow        `json:"windows"`
	Credits        *runtimeRateLimitCredits        `json:"credits,omitempty"`
	Usage          *runtimeRateLimitUsage          `json:"usage,omitempty"`
	AccountCredits *runtimeRateLimitAccountCredits `json:"account_credits,omitempty"`
	BYOK           *runtimeRateLimitBYOK           `json:"byok,omitempty"`
	ObservedAt     time.Time                       `json:"observed_at"`
}

// runtimeRateLimitBYOK is the BYOK runtime's quota-card snapshot. The
// upstream OpenAI-compatible platform exposes no balance API, so Status is the
// four-way health verdict and the token counters are this runtime's local
// consumption, not an account balance.
type runtimeRateLimitBYOK struct {
	Provider     string `json:"provider,omitempty"`
	Status       string `json:"status"`
	Detail       string `json:"detail,omitempty"`
	ModelCount   int    `json:"model_count,omitempty"`
	DefaultModel string `json:"default_model,omitempty"`
	// ActiveModel is the model the runtime's bound active agent(s) actually
	// select. It is resolved at read time so changing an agent's model updates
	// the quota card without waiting for another probe. Empty when active
	// agents use different models or none select one, in which case readers
	// fall back to DefaultModel.
	ActiveModel           string `json:"active_model,omitempty"`
	CapabilityLevel       string `json:"capability_level,omitempty"`
	UsageTodayTokens      int64  `json:"usage_today_tokens,omitempty"`
	UsageTodayLimitTokens int64  `json:"usage_today_limit_tokens,omitempty"`
	Usage30dTokens        int64  `json:"usage_30d_tokens,omitempty"`
}

var byokProbeStatuses = map[string]bool{
	"available":       true,
	"unreachable":     true,
	"auth_invalid":    true,
	"quota_exhausted": true,
}

func (b *runtimeRateLimitBYOK) normalize() bool {
	if b == nil {
		return true
	}
	if len(b.Provider) > maxRateLimitString || len(b.DefaultModel) > 120 || len(b.ActiveModel) > 120 ||
		len(b.CapabilityLevel) > 8 || len(b.Detail) > maxRateLimitDetail ||
		!byokProbeStatuses[b.Status] || b.ModelCount < 0 || b.ModelCount > 10000 ||
		b.UsageTodayTokens < 0 || b.UsageTodayLimitTokens < 0 || b.Usage30dTokens < 0 {
		return false
	}
	if b.CapabilityLevel != "" && b.CapabilityLevel != "L0" && b.CapabilityLevel != "L1" {
		return false
	}
	return true
}

type runtimeRateLimitAccountCredits struct {
	Provider      string                          `json:"provider,omitempty"`
	Total         float64                         `json:"total"`
	TotalSize     float64                         `json:"total_size"`
	Used          float64                         `json:"used"`
	Currency      string                          `json:"currency,omitempty"`
	Enterprise    bool                            `json:"enterprise,omitempty"`
	Packages      []runtimeRateLimitCreditPackage `json:"packages,omitempty"`
	NearestExpiry *time.Time                      `json:"nearest_expiry,omitempty"`
	UpdatedAt     time.Time                       `json:"updated_at"`
}

type runtimeRateLimitCreditPackage struct {
	Name      string     `json:"name"`
	Remain    float64    `json:"remain"`
	Size      float64    `json:"size"`
	Monthly   bool       `json:"monthly,omitempty"`
	RefreshAt *time.Time `json:"refresh_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func (c *runtimeRateLimitAccountCredits) normalize(now time.Time) bool {
	if c == nil {
		return true
	}
	if len(c.Provider) > maxRateLimitString || len(c.Currency) > maxRateLimitString ||
		len(c.Packages) > 50 ||
		!validRateLimitUsageValue(c.Total) || !validRateLimitUsageValue(c.TotalSize) ||
		!validRateLimitUsageValue(c.Used) {
		return false
	}
	for i := range c.Packages {
		p := &c.Packages[i]
		if len(p.Name) > 80 || !validRateLimitUsageValue(p.Remain) || !validRateLimitUsageValue(p.Size) {
			return false
		}
		if p.RefreshAt != nil {
			t := p.RefreshAt.UTC()
			if t.After(now.Add(rateLimitClockSkew)) {
				// Future refresh dates are legitimate; keep them as reported.
			}
			p.RefreshAt = &t
		}
		if p.ExpiresAt != nil {
			t := p.ExpiresAt.UTC()
			p.ExpiresAt = &t
		}
	}
	if c.NearestExpiry != nil {
		t := c.NearestExpiry.UTC()
		c.NearestExpiry = &t
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now.UTC()
	} else {
		c.UpdatedAt = c.UpdatedAt.UTC()
	}
	return true
}

type runtimeRateLimitWindow struct {
	Kind          string     `json:"kind"`
	Label         string     `json:"label,omitempty"`
	UsedPercent   *float64   `json:"used_percent,omitempty"`
	Detail        string     `json:"detail,omitempty"`
	WindowMinutes int64      `json:"window_minutes,omitempty"`
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
	Status        string     `json:"status,omitempty"`
}

type runtimeRateLimitCredits struct {
	HasCredits bool   `json:"has_credits"`
	Unlimited  bool   `json:"unlimited"`
	Balance    string `json:"balance,omitempty"`
	TodayUsed  string `json:"today_used,omitempty"`
	TodayTotal string `json:"today_total,omitempty"`
}

type runtimeRateLimitUsage struct {
	Unit     string                     `json:"unit"`
	Days     int                        `json:"days"`
	Total    float64                    `json:"total"`
	Deducted float64                    `json:"deducted"`
	Exempted float64                    `json:"exempted"`
	Daily    []runtimeRateLimitUsageDay `json:"daily"`
}

type runtimeRateLimitUsageDay struct {
	Date     string  `json:"date"`
	Total    float64 `json:"total"`
	Deducted float64 `json:"deducted"`
	Exempted float64 `json:"exempted"`
}

func validRateLimitUsageValue(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= maxRateLimitUsageValue
}

func (u *runtimeRateLimitUsage) normalize() bool {
	if u == nil {
		return true
	}
	if len(u.Unit) == 0 || len(u.Unit) > maxRateLimitString ||
		u.Days <= 0 || u.Days > maxRateLimitUsageDays ||
		len(u.Daily) == 0 || len(u.Daily) > maxRateLimitUsageDays ||
		!validRateLimitUsageValue(u.Total) ||
		!validRateLimitUsageValue(u.Deducted) ||
		!validRateLimitUsageValue(u.Exempted) {
		return false
	}
	for _, d := range u.Daily {
		if _, err := time.Parse("2006-01-02", d.Date); err != nil ||
			!validRateLimitUsageValue(d.Total) ||
			!validRateLimitUsageValue(d.Deducted) ||
			!validRateLimitUsageValue(d.Exempted) {
			return false
		}
	}
	return true
}

// normalize validates a daemon report in place. Windows of a kind this server
// cannot label are dropped rather than rejected, so a newer daemon that learns
// a new window still reports the ones this server understands.
func (s *runtimeRateLimitSnapshot) normalize(now time.Time) bool {
	if s.ObservedAt.IsZero() || len(s.Windows) > maxRateLimitWindows {
		return false
	}
	if len(s.PlanType) > maxRateLimitString || !rateLimitStatuses[s.Status] {
		return false
	}
	if s.Credits != nil && (len(s.Credits.Balance) > maxRateLimitString ||
		len(s.Credits.TodayUsed) > maxRateLimitString ||
		len(s.Credits.TodayTotal) > maxRateLimitString) {
		return false
	}
	if s.Usage != nil && !s.Usage.normalize() {
		// The usage block is additive metadata; a malformed block must not
		// discard a valid points-balance snapshot that older readers use.
		s.Usage = nil
	}
	if s.AccountCredits != nil && !s.AccountCredits.normalize(now) {
		// Same additive contract as Usage: malformed package metadata must not
		// throw away the points-balance windows above.
		s.AccountCredits = nil
	}
	if s.BYOK != nil && !s.BYOK.normalize() {
		return false
	}
	if s.ObservedAt.After(now.Add(rateLimitClockSkew)) {
		s.ObservedAt = now
	}
	s.ObservedAt = s.ObservedAt.UTC()
	windows := make([]runtimeRateLimitWindow, 0, len(s.Windows))
	for _, w := range s.Windows {
		if !rateLimitWindowKinds[w.Kind] {
			continue
		}
		if !rateLimitStatuses[w.Status] || w.WindowMinutes < 0 || w.WindowMinutes > maxRateLimitWindowMins ||
			len(w.Label) > maxRateLimitString || len(w.Detail) > maxRateLimitDetail {
			return false
		}
		if w.UsedPercent != nil {
			v := *w.UsedPercent
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxRateLimitPercent {
				return false
			}
		}
		if w.ResetsAt != nil {
			reset := w.ResetsAt.UTC()
			w.ResetsAt = &reset
		}
		windows = append(windows, w)
	}
	s.Windows = windows
	return true
}

// publishRuntimeRateLimitsUpdated routes a rate-limit refresh signal strictly
// to members permitted to view rt (matching service.RuntimeAllowsUser):
//   - public runtimes fan out to the workspace scope
//   - private (or non-public) runtimes route only to rt.OwnerID and rt.SharedWith
//     via MemberPrivateUserID so private runtime IDs and timestamps never reach
//     unauthorized workspace members over WebSocket
//   - ownerless runtimes fail closed and drop the broadcast
func (h *Handler) publishRuntimeRateLimitsUpdated(rt db.AgentRuntime) {
	if !rt.OwnerID.Valid {
		return
	}
	wsID := uuidToString(rt.WorkspaceID)
	payload := map[string]any{
		"runtime_id": uuidToString(rt.ID),
	}
	if rt.Visibility == "public" {
		h.publish(protocol.EventRuntimeRateLimitsUpdated, wsID, "system", "", payload)
		return
	}
	seen := make(map[string]struct{}, 1+len(rt.SharedWith))
	send := func(id pgtype.UUID) {
		if !id.Valid {
			return
		}
		uid := uuidToString(id)
		if uid == "" {
			return
		}
		if _, dup := seen[uid]; dup {
			return
		}
		seen[uid] = struct{}{}
		h.Bus.Publish(events.Event{
			Type:                protocol.EventRuntimeRateLimitsUpdated,
			WorkspaceID:         wsID,
			ActorType:           "system",
			Payload:             payload,
			MemberPrivateUserID: uid,
		})
	}
	send(rt.OwnerID)
	for _, recipient := range rt.SharedWith {
		send(recipient)
	}
}

// runtimeRateLimitsVisible reports whether a runtime's stored balance/quota
// snapshot should be exposed. DeepSeek Harness is pay-as-you-go: its balance
// only belongs in the UI once at least one active user agent uses that
// runtime, matching "add the DeepSeek agent to see its balance".
//
// For every other provider, a runtime that has bound user agents but whose
// agents are all archived is hidden as well: archiving an agent removes it
// from the runtime quota bar even though the host daemon still reports the
// underlying CLI runtime as online. A runtime with no bound agents keeps its
// existing behavior so pre-setup runtimes can still be inspected.
func (h *Handler) runtimeRateLimitsVisible(ctx context.Context, rt db.AgentRuntime) bool {
	active, err := h.Queries.ListActiveAgentsByRuntime(ctx, rt.ID)
	if err != nil {
		slog.Warn("load active agents for runtime balance gate failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return false
	}
	if rt.Provider == "dsh" {
		return len(active) > 0
	}
	if len(active) > 0 {
		return true
	}
	all, err := h.Queries.ListUserAgentIDsByRuntime(ctx, rt.ID)
	if err != nil {
		slog.Warn("load bound agents for runtime balance gate failed", "runtime_id", uuidToString(rt.ID), "error", err)
		return false
	}
	return len(all) == 0
}

// activeBYOKModel resolves the actual model used by the runtime's active
// agents. Only an unambiguous single effective model is reported: if bound
// agents select different models, the caller keeps DefaultModel as fallback.
func (h *Handler) activeBYOKModel(ctx context.Context, runtimeID pgtype.UUID, defaultModel string) string {
	agents, err := h.Queries.ListActiveAgentsByRuntime(ctx, runtimeID)
	if err != nil {
		slog.Warn("load active agents for BYOK model failed", "runtime_id", uuidToString(runtimeID), "error", err)
		return ""
	}
	effective := make(map[string]struct{}, len(agents))
	for _, a := range agents {
		model := ""
		if a.Model.Valid {
			model = strings.TrimSpace(a.Model.String)
		}
		if model == "" {
			model = strings.TrimSpace(defaultModel)
		}
		if model != "" {
			effective[model] = struct{}{}
		}
	}
	if len(effective) != 1 {
		return ""
	}
	for model := range effective {
		return model
	}
	return ""
}

// withBYOKUsage fills a BYOK snapshot's local token counters from
// task_usage_hourly at read time. The upstream platform does not expose an
// account balance API, so these counters describe what Multica itself ran
// through this runtime: today and the trailing 30 calendar days in the
// viewer's timezone. Any lookup failure leaves the snapshot untouched.
func (h *Handler) withBYOKUsage(ctx context.Context, rt db.AgentRuntime, raw json.RawMessage, tz string) json.RawMessage {
	if rt.Provider != "openai_compatible" || len(raw) == 0 {
		return raw
	}
	var snap runtimeRateLimitSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil || snap.BYOK == nil {
		return raw
	}
	changed := false
	if model := h.activeBYOKModel(ctx, rt.ID, snap.BYOK.DefaultModel); model != "" {
		snap.BYOK.ActiveModel = model
		changed = true
	}
	rows, err := h.Queries.ListRuntimeUsage(ctx, db.ListRuntimeUsageParams{
		RuntimeID: rt.ID,
		Since:     pgtype.Timestamptz{Time: time.Now().AddDate(0, 0, -30), Valid: true},
		Tz:        tz,
	})
	if err != nil {
		slog.Warn("load BYOK usage for rate-limit snapshot failed", "runtime_id", uuidToString(rt.ID), "error", err)
		if !changed {
			return raw
		}
		enriched, marshalErr := json.Marshal(snap)
		if marshalErr != nil {
			return raw
		}
		return enriched
	}
	today := time.Now().Format("2006-01-02")
	if loc, err := time.LoadLocation(tz); err == nil && loc != nil {
		today = time.Now().In(loc).Format("2006-01-02")
	}
	var todayTokens, totalTokens int64
	for _, row := range rows {
		tokens := row.InputTokens + row.OutputTokens
		totalTokens += tokens
		if row.Date.Valid && row.Date.Time.Format("2006-01-02") == today {
			todayTokens += tokens
		}
	}
	snap.BYOK.UsageTodayTokens = todayTokens
	snap.BYOK.Usage30dTokens = totalTokens
	enriched, err := json.Marshal(snap)
	if err != nil {
		return raw
	}
	return enriched
}

func (h *Handler) storeRuntimeRateLimits(w http.ResponseWriter, r *http.Request, rt db.AgentRuntime, logAttrKey, logAttrVal string) {
	var req struct {
		RateLimits *runtimeRateLimitSnapshot `json:"rate_limits"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RateLimits == nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !req.RateLimits.normalize(time.Now()) {
		writeError(w, http.StatusBadRequest, "invalid rate limits")
		return
	}
	stored, err := json.Marshal(req.RateLimits)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode rate limits")
		return
	}
	if err := h.Queries.UpsertRuntimeRateLimit(r.Context(), db.UpsertRuntimeRateLimitParams{
		RuntimeID:   rt.ID,
		WorkspaceID: rt.WorkspaceID,
		Snapshot:    stored,
		ObservedAt:  pgtype.Timestamptz{Time: req.RateLimits.ObservedAt, Valid: true},
	}); err != nil {
		slog.Warn("store runtime rate limits failed", logAttrKey, logAttrVal, "runtime_id", uuidToString(rt.ID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to store rate limits")
		return
	}
	h.publishRuntimeRateLimitsUpdated(rt)
	w.WriteHeader(http.StatusNoContent)
}

// ReportTaskRateLimits stores the rate-limit snapshot the daemon observed
// while running a task, as the latest state of that task's runtime.
func (h *Handler) ReportTaskRateLimits(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRateLimitBodyBytes)
	task, workspaceID, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	if !task.RuntimeID.Valid {
		writeError(w, http.StatusConflict, "task has no runtime")
		return
	}
	rt, err := h.getAgentRuntime(r.Context(), obsmetrics.RuntimeLookupSourceDaemonAPI, task.RuntimeID)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, "runtime not found")
			return
		}
		slog.Warn("load runtime for task rate limits failed", "task_id", uuidToString(task.ID), "runtime_id", uuidToString(task.RuntimeID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load runtime")
		return
	}
	if uuidToString(rt.WorkspaceID) != workspaceID {
		writeError(w, http.StatusNotFound, "runtime not found")
		return
	}
	h.storeRuntimeRateLimits(w, r, rt, "task_id", uuidToString(task.ID))
}

// ReportRuntimeRateLimits stores a rate-limit snapshot probed directly by the
// daemon for a registered runtime (even when no task is currently running).
func (h *Handler) ReportRuntimeRateLimits(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRateLimitBodyBytes)
	rt, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	h.storeRuntimeRateLimits(w, r, rt, "daemon_id", rt.DaemonID.String)
}

// ListRuntimeRateLimits returns the latest rate-limit snapshots for every
// runtime in the workspace that the caller is permitted to read. This serves
// the bottom-bar quota popover and runtime list in a single request without
// N+1 polling, while enforcing the exact same per-runtime access gate as
// GetRuntimeRateLimits.
func (h *Handler) ListRuntimeRateLimits(w http.ResponseWriter, r *http.Request) {
	workspaceID := h.resolveWorkspaceID(r)
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	member, ok := h.requireWorkspaceMember(w, r, workspaceID, "workspace not found")
	if !ok {
		return
	}
	wsUUID := parseUUID(workspaceID)
	runtimes, err := h.Queries.ListVisibleAgentRuntimes(r.Context(), db.ListVisibleAgentRuntimesParams{
		WorkspaceID: wsUUID,
		OwnerID:     parseUUID(userID),
	})
	if err != nil {
		if writeQueryCancellation(w, r, err) {
			return
		}
		slog.Warn("list runtimes for rate limits failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load rate limits")
		return
	}
	allowed := make(map[string]struct{}, len(runtimes))
	runtimeByID := make(map[string]db.AgentRuntime, len(runtimes))
	for _, rt := range runtimes {
		if h.canUseRuntimeForAgent(r, member, rt) && h.runtimeRateLimitsVisible(r.Context(), rt) {
			id := uuidToString(rt.ID)
			allowed[id] = struct{}{}
			runtimeByID[id] = rt
		}
	}
	if len(allowed) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"rate_limits": map[string]json.RawMessage{}})
		return
	}
	rows, err := h.Queries.ListWorkspaceRuntimeRateLimits(r.Context(), wsUUID)
	if err != nil {
		if writeQueryCancellation(w, r, err) {
			return
		}
		slog.Warn("list workspace runtime rate limits failed", "workspace_id", workspaceID, "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load rate limits")
		return
	}
	viewTZ := h.resolveViewingTZ(r)
	result := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		rid := uuidToString(row.RuntimeID)
		if _, ok := allowed[rid]; ok {
			result[rid] = h.withBYOKUsage(r.Context(), runtimeByID[rid], json.RawMessage(row.Snapshot), viewTZ)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rate_limits": result})
}

// GetRuntimeRateLimits returns a runtime's latest rate-limit snapshot to a
// member who may read the runtime. A runtime that has not reported one (no
// task yet, an older daemon, an API-key account, or a CLI that reports no
// limits) answers 200 with null so the page can say so without an error.
func (h *Handler) GetRuntimeRateLimits(w http.ResponseWriter, r *http.Request) {
	rt, _, ok := h.requireRuntimeReadAccess(w, r, obsmetrics.RuntimeLookupSourceRuntimeAPI, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	if !h.runtimeRateLimitsVisible(r.Context(), rt) {
		writeJSON(w, http.StatusOK, map[string]any{"rate_limits": nil})
		return
	}
	row, err := h.Queries.GetRuntimeRateLimit(r.Context(), rt.ID)
	if err != nil {
		if isNotFound(err) {
			writeJSON(w, http.StatusOK, map[string]any{"rate_limits": nil})
			return
		}
		if writeQueryCancellation(w, r, err) {
			return
		}
		slog.Warn("load runtime rate limits failed", "runtime_id", uuidToString(rt.ID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to load rate limits")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rate_limits": h.withBYOKUsage(r.Context(), rt, json.RawMessage(row.Snapshot), h.resolveViewingTZ(r))})
}
