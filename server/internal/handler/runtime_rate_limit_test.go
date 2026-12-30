package handler

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func rateLimitFixture(t *testing.T, label string) (runtimeID, taskID string) {
	t.Helper()
	name := "rate-limits " + label
	runtimeID = dbfx.Runtime(t, name+" runtime")
	agentID := dbfx.Agent(t, name+" agent", runtimeID)
	issueID := dbfx.Issue(t, name+" issue")
	taskID = dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "running"})
	dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id = $1`, runtimeID)
	return runtimeID, taskID
}

func sampleRateLimits(observedAt time.Time, sessionUsed float64) map[string]any {
	return map[string]any{
		"plan_type": "pro",
		"status":    "warning",
		"windows": []map[string]any{
			{"kind": "session", "used_percent": sessionUsed, "window_minutes": 300, "resets_at": "2026-11-16T06:00:00Z", "status": "warning"},
			{"kind": "weekly", "used_percent": 41, "window_minutes": 10080, "resets_at": "2026-11-19T01:00:00Z"},
			// A window kind this server cannot label is dropped, not rejected.
			{"kind": "monthly_future", "used_percent": 3},
		},
		"credits":     map[string]any{"has_credits": true, "unlimited": false, "balance": "240"},
		"observed_at": observedAt.UTC().Format(time.RFC3339Nano),
		// A field this server does not know must not reach the column.
		"account_email": "someone@example.com",
	}
}

func reportRateLimits(t *testing.T, taskID string, snapshot any) *testutil.Response {
	t.Helper()
	req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/rate-limits",
		map[string]any{"rate_limits": snapshot}), "taskId", taskID)
	return testutil.Call(t, testHandler.ReportTaskRateLimits, req)
}

type rateLimitsResponse struct {
	RateLimits *runtimeRateLimitSnapshot `json:"rate_limits"`
}

func getRateLimits(t *testing.T, runtimeID string) rateLimitsResponse {
	t.Helper()
	req := withURLParam(newRequest(http.MethodGet, "/api/runtimes/"+runtimeID+"/rate-limits", nil), "runtimeId", runtimeID)
	var resp rateLimitsResponse
	testutil.Call(t, testHandler.GetRuntimeRateLimits, req).Want(http.StatusOK).JSON(&resp)
	return resp
}

func TestRuntimeRateLimits_ReportThenRead(t *testing.T) {
	runtimeID, taskID := rateLimitFixture(t, "report")

	// Before any report the reader gets an explicit null.
	if got := getRateLimits(t, runtimeID); got.RateLimits != nil {
		t.Fatalf("rate limits before report = %+v, want null", got.RateLimits)
	}

	observed := time.Now().Add(-time.Minute).Truncate(time.Second)
	reportRateLimits(t, taskID, sampleRateLimits(observed, 72)).Want(http.StatusNoContent)

	got := getRateLimits(t, runtimeID).RateLimits
	if got == nil || got.PlanType != "pro" || got.Status != "warning" || len(got.Windows) != 2 {
		t.Fatalf("rate limits = %+v", got)
	}
	if w := got.Windows[0]; w.Kind != "session" || w.UsedPercent == nil || *w.UsedPercent != 72 || w.WindowMinutes != 300 || w.ResetsAt == nil {
		t.Fatalf("session window = %+v", w)
	}
	if got.Credits == nil || got.Credits.Balance != "240" || !got.ObservedAt.Equal(observed) {
		t.Fatalf("credits=%+v observed_at=%v", got.Credits, got.ObservedAt)
	}

	var stored string
	if err := testPool.QueryRow(context.Background(),
		`SELECT snapshot::text FROM runtime_rate_limit WHERE runtime_id = $1 AND workspace_id = $2`, runtimeID, testWorkspaceID,
	).Scan(&stored); err != nil {
		t.Fatalf("load stored snapshot: %v", err)
	}
	if strings.Contains(stored, "someone@example.com") || strings.Contains(stored, "monthly_future") {
		t.Fatalf("unknown data reached storage: %s", stored)
	}

	// A late report from an older run cannot roll the snapshot back.
	reportRateLimits(t, taskID, sampleRateLimits(observed.Add(-time.Hour), 10)).Want(http.StatusNoContent)
	if w := getRateLimits(t, runtimeID).RateLimits.Windows[0]; *w.UsedPercent != 72 {
		t.Fatalf("older observation replaced the snapshot: %+v", w)
	}

	// A newer one replaces it in place.
	reportRateLimits(t, taskID, sampleRateLimits(observed.Add(30*time.Second), 80)).Want(http.StatusNoContent)
	if w := getRateLimits(t, runtimeID).RateLimits.Windows[0]; *w.UsedPercent != 80 {
		t.Fatalf("newer observation did not replace the snapshot: %+v", w)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM runtime_rate_limit WHERE runtime_id = $1`, runtimeID); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

func TestRuntimeRateLimits_DshBalanceRequiresActiveAgent(t *testing.T) {
	runtimeID := dbfx.Runtime(t, "dsh balance runtime", testutil.Cols{"provider": "dsh"})
	agentID := dbfx.Agent(t, "dsh balance agent", runtimeID)
	issueID := dbfx.Issue(t, "dsh balance issue")
	taskID := dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "running"})
	dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id = $1`, runtimeID)

	observed := time.Now().Add(-time.Minute).Truncate(time.Second)
	snap := map[string]any{
		"windows": []map[string]any{{
			"kind": "other", "label": "今日额度", "used_percent": 1.95,
			"status": "allowed",
		}},
		"credits": map[string]any{
			"has_credits": true, "unlimited": false,
			"balance": "¥10.19", "today_used": "¥0.20", "today_total": "¥10.39",
		},
		"observed_at": observed.UTC().Format(time.RFC3339Nano),
	}
	reportRateLimits(t, taskID, snap).Want(http.StatusNoContent)

	// With an active agent the wallet balance is visible and preserves today's fields.
	got := getRateLimits(t, runtimeID).RateLimits
	if got == nil || got.Credits == nil || got.Credits.Balance != "¥10.19" ||
		got.Credits.TodayUsed != "¥0.20" || got.Credits.TodayTotal != "¥10.39" {
		t.Fatalf("dsh credits = %+v, want today fields preserved", got)
	}

	// Archiving the DeepSeek agent hides the balance again.
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET archived_at = now() WHERE id = $1`, agentID); err != nil {
		t.Fatalf("archive agent: %v", err)
	}
	if got := getRateLimits(t, runtimeID); got.RateLimits != nil {
		t.Fatalf("rate limits without active dsh agent = %+v, want null", got.RateLimits)
	}

	// Restoring the agent brings the stored snapshot back immediately.
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET archived_at = NULL WHERE id = $1`, agentID); err != nil {
		t.Fatalf("restore agent: %v", err)
	}
	if got := getRateLimits(t, runtimeID); got.RateLimits == nil {
		t.Fatalf("rate limits after restoring dsh agent = nil, want snapshot")
	}
}

func TestRuntimeRateLimits_HiddenWhenAllBoundAgentsArchived(t *testing.T) {
	runtimeID := dbfx.Runtime(t, "archived antigravity runtime", testutil.Cols{"provider": "antigravity"})
	archivedAgentID := dbfx.Agent(t, "archived antigravity agent", runtimeID)
	issueID := dbfx.Issue(t, "archived antigravity issue")
	taskID := dbfx.Task(t, archivedAgentID, testutil.Cols{
		"issue_id": issueID, "runtime_id": runtimeID, "status": "running",
	})
	dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id = $1`, runtimeID)
	reportRateLimits(t, taskID, sampleRateLimits(time.Now().Add(-time.Minute), 30)).Want(http.StatusNoContent)

	// No bound agents: the stored snapshot remains inspectable.
	if got := getRateLimits(t, runtimeID).RateLimits; got == nil {
		t.Fatalf("runtime without bound agents should keep its rate limits")
	}

	// Archiving the only bound agent hides the runtime from the quota feed.
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET archived_at = now() WHERE id = $1`, archivedAgentID); err != nil {
		t.Fatalf("archive agent: %v", err)
	}
	if got := getRateLimits(t, runtimeID).RateLimits; got != nil {
		t.Fatalf("rate limits with only archived agents = %+v, want null", got)
	}

	// An active sibling sharing the same runtime keeps the snapshot visible.
	activeAgentID := dbfx.Agent(t, "active antigravity agent", runtimeID)
	if got := getRateLimits(t, runtimeID).RateLimits; got == nil {
		t.Fatalf("rate limits with an active sibling agent = nil, want snapshot")
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET archived_at = now() WHERE id = $1`, activeAgentID); err != nil {
		t.Fatalf("archive second agent: %v", err)
	}
	if got := getRateLimits(t, runtimeID).RateLimits; got != nil {
		t.Fatalf("rate limits after archiving every agent = %+v, want null", got)
	}
}

func TestRuntimeRateLimits_FutureObservationIsClamped(t *testing.T) {
	runtimeID, taskID := rateLimitFixture(t, "clock skew")
	reportRateLimits(t, taskID, sampleRateLimits(time.Now().Add(48*time.Hour), 50)).Want(http.StatusNoContent)
	got := getRateLimits(t, runtimeID).RateLimits
	if got == nil || got.ObservedAt.After(time.Now().Add(time.Minute)) {
		t.Fatalf("observed_at not clamped: %+v", got)
	}
	// The clamp keeps the runtime updatable by the next honest report.
	reportRateLimits(t, taskID, sampleRateLimits(time.Now().Add(time.Second), 60)).Want(http.StatusNoContent)
	if w := getRateLimits(t, runtimeID).RateLimits.Windows[0]; *w.UsedPercent != 60 {
		t.Fatalf("report after a skewed one was ignored: %+v", w)
	}
}

func TestRuntimeRateLimits_RejectsMalformed(t *testing.T) {
	_, taskID := rateLimitFixture(t, "malformed")
	now := time.Now()

	noTime := sampleRateLimits(now, 10)
	delete(noTime, "observed_at")
	reportRateLimits(t, taskID, noTime).Want(http.StatusBadRequest)

	badStatus := sampleRateLimits(now, 10)
	badStatus["status"] = "throttled"
	reportRateLimits(t, taskID, badStatus).Want(http.StatusBadRequest)

	reportRateLimits(t, taskID, sampleRateLimits(now, maxRateLimitPercent+1)).Want(http.StatusBadRequest)
	reportRateLimits(t, taskID, sampleRateLimits(now, -1)).Want(http.StatusBadRequest)

	longPlan := sampleRateLimits(now, 10)
	longPlan["plan_type"] = strings.Repeat("p", maxRateLimitString+1)
	reportRateLimits(t, taskID, longPlan).Want(http.StatusBadRequest)

	reportRateLimits(t, taskID, nil).Want(http.StatusBadRequest)
}

func TestRuntimeRateLimits_DeletedWithRuntime(t *testing.T) {
	runtimeID, taskID := rateLimitFixture(t, "delete")
	reportRateLimits(t, taskID, sampleRateLimits(time.Now(), 10)).Want(http.StatusNoContent)

	// The runtime-delete handlers unbind agents first; do the same here.
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET runtime_id = NULL WHERE runtime_id = $1`, runtimeID); err != nil {
		t.Fatalf("unbind agent: %v", err)
	}
	if err := testHandler.Queries.DeleteAgentRuntime(context.Background(), parseUUID(runtimeID)); err != nil {
		t.Fatalf("delete runtime: %v", err)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM runtime_rate_limit WHERE runtime_id = $1`, runtimeID); n != 0 {
		t.Fatalf("rate-limit rows after runtime delete = %d, want 0", n)
	}
}

func TestRuntimeRateLimits_ReportByRuntimeAndWorkspaceList(t *testing.T) {
	ownRuntimeID := dbfx.Runtime(t, "rate-limits own runtime")
	otherUserID := dbfx.User(t, "rate-limits-other@example.com", "Other Member")
	dbfx.Member(t, testWorkspaceID, otherUserID, "member")
	privateOtherRuntimeID := dbfx.Runtime(t, "rate-limits private other", testutil.Cols{
		"owner_id":   otherUserID,
		"visibility": "private",
	})
	publicOtherRuntimeID := dbfx.Runtime(t, "rate-limits public other", testutil.Cols{
		"owner_id":   otherUserID,
		"visibility": "public",
	})
	dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id = ANY($1::uuid[])`,
		[]string{ownRuntimeID, privateOtherRuntimeID, publicOtherRuntimeID})

	now := time.Now().Add(-time.Minute).Truncate(time.Second)
	snap := map[string]any{
		"plan_type": "max_20x",
		"status":    "allowed",
		"windows": []map[string]any{
			{"kind": "session", "used_percent": 32, "window_minutes": 300, "resets_at": "2026-11-16T06:00:00Z"},
			{"kind": "monthly", "label": "Premium requests", "used_percent": 15, "window_minutes": 43200},
		},
		"observed_at": now.UTC().Format(time.RFC3339Nano),
	}

	// Report via runtime-scoped daemon endpoint for ownRuntimeID.
	req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+ownRuntimeID+"/rate-limits",
		map[string]any{"rate_limits": snap}), "runtimeId", ownRuntimeID)
	testutil.Call(t, testHandler.ReportRuntimeRateLimits, req).Want(http.StatusNoContent)

	// Seed snapshots directly for the other two runtimes.
	for _, rid := range []string{privateOtherRuntimeID, publicOtherRuntimeID} {
		if _, err := testPool.Exec(context.Background(),
			`INSERT INTO runtime_rate_limit (runtime_id, workspace_id, snapshot, observed_at)
			 VALUES ($1, $2, '{"windows":[{"kind":"session","used_percent":55,"window_minutes":300}],"observed_at":"2026-11-16T05:00:00Z"}'::jsonb, $3)`,
			rid, testWorkspaceID, now,
		); err != nil {
			t.Fatalf("seed rate limit for %s: %v", rid, err)
		}
	}

	var listResp struct {
		RateLimits map[string]*runtimeRateLimitSnapshot `json:"rate_limits"`
	}
	listReq := newRequest(http.MethodGet, "/api/runtimes/rate-limits", nil)
	testutil.Call(t, testHandler.ListRuntimeRateLimits, listReq).Want(http.StatusOK).JSON(&listResp)

	gotOwn := listResp.RateLimits[ownRuntimeID]
	if gotOwn == nil || len(gotOwn.Windows) != 2 {
		t.Fatalf("own runtime snapshot = %+v, want 2 windows", gotOwn)
	}
	if gotOwn.Windows[1].Kind != "monthly" || gotOwn.Windows[1].Label != "Premium requests" {
		t.Fatalf("monthly window = %+v", gotOwn.Windows[1])
	}
	if listResp.RateLimits[publicOtherRuntimeID] == nil {
		t.Fatalf("expected public runtime snapshot to be included")
	}
	if listResp.RateLimits[privateOtherRuntimeID] != nil {
		t.Fatalf("private runtime belonging to another member leaked into workspace list: %+v", listResp.RateLimits[privateOtherRuntimeID])
	}
}

func TestRuntimeRateLimits_RealtimeVisibilityScope(t *testing.T) {
	sharedUserID := dbfx.User(t, "rate-limits-shared-recipient@example.com", "Shared Recipient")
	dbfx.Member(t, testWorkspaceID, sharedUserID, "member")

	privateRuntimeID := dbfx.Runtime(t, "rate-limits ws private", testutil.Cols{
		"owner_id":   testUserID,
		"visibility": "private",
	})
	privateAgentID := dbfx.Agent(t, "rate-limits ws private agent", privateRuntimeID)
	privateIssueID := dbfx.Issue(t, "rate-limits ws private issue")
	privateTaskID := dbfx.Task(t, privateAgentID, testutil.Cols{
		"issue_id":   privateIssueID,
		"runtime_id": privateRuntimeID,
		"status":     "running",
	})

	sharedPrivateRuntimeID := dbfx.Runtime(t, "rate-limits ws shared private", testutil.Cols{
		"owner_id":    testUserID,
		"visibility":  "private",
		"shared_with": []string{sharedUserID},
	})
	publicRuntimeID := dbfx.Runtime(t, "rate-limits ws public", testutil.Cols{
		"owner_id":   testUserID,
		"visibility": "public",
	})
	dbfx.Cleanup(t, `DELETE FROM runtime_rate_limit WHERE runtime_id = ANY($1::uuid[])`,
		[]string{privateRuntimeID, sharedPrivateRuntimeID, publicRuntimeID})

	var (
		mu       sync.Mutex
		captured []events.Event
	)
	testHandler.Bus.Subscribe(protocol.EventRuntimeRateLimitsUpdated, func(e events.Event) {
		mu.Lock()
		captured = append(captured, e)
		mu.Unlock()
	})
	drainFor := func(runtimeID string) []events.Event {
		mu.Lock()
		defer mu.Unlock()
		var out []events.Event
		for _, e := range captured {
			if m, ok := e.Payload.(map[string]any); ok && m["runtime_id"] == runtimeID {
				out = append(out, e)
			}
		}
		captured = nil
		return out
	}

	now := time.Now().Add(-time.Minute).Truncate(time.Second)

	// 1. Private runtime via periodic daemon route: owner-only private delivery.
	req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+privateRuntimeID+"/rate-limits",
		map[string]any{"rate_limits": sampleRateLimits(now, 25)}), "runtimeId", privateRuntimeID)
	testutil.Call(t, testHandler.ReportRuntimeRateLimits, req).Want(http.StatusNoContent)
	evts := drainFor(privateRuntimeID)
	if len(evts) != 1 || evts[0].MemberPrivateUserID != testUserID {
		t.Fatalf("private runtime daemon report events = %+v, want 1 event scoped to owner %s", evts, testUserID)
	}

	// 2. Private runtime via task report route: also owner-only private delivery.
	reportRateLimits(t, privateTaskID, sampleRateLimits(now.Add(time.Second), 35)).Want(http.StatusNoContent)
	evts = drainFor(privateRuntimeID)
	if len(evts) != 1 || evts[0].MemberPrivateUserID != testUserID {
		t.Fatalf("private runtime task report events = %+v, want 1 event scoped to owner %s", evts, testUserID)
	}

	// 3. Private runtime shared with a specific member: delivers only to owner + shared member.
	reqShared := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+sharedPrivateRuntimeID+"/rate-limits",
		map[string]any{"rate_limits": sampleRateLimits(now, 45)}), "runtimeId", sharedPrivateRuntimeID)
	testutil.Call(t, testHandler.ReportRuntimeRateLimits, reqShared).Want(http.StatusNoContent)
	evts = drainFor(sharedPrivateRuntimeID)
	var recipients []string
	for _, e := range evts {
		if e.MemberPrivateUserID == "" {
			t.Fatalf("shared private runtime leaked to workspace fanout: %+v", e)
		}
		recipients = append(recipients, e.MemberPrivateUserID)
	}
	slices.Sort(recipients)
	wantRecipients := []string{testUserID, sharedUserID}
	slices.Sort(wantRecipients)
	if !slices.Equal(recipients, wantRecipients) {
		t.Fatalf("shared private runtime recipients = %v, want %v", recipients, wantRecipients)
	}

	// 4. Public runtime: fans out to workspace scope (MemberPrivateUserID == "").
	reqPub := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+publicRuntimeID+"/rate-limits",
		map[string]any{"rate_limits": sampleRateLimits(now, 55)}), "runtimeId", publicRuntimeID)
	testutil.Call(t, testHandler.ReportRuntimeRateLimits, reqPub).Want(http.StatusNoContent)
	evts = drainFor(publicRuntimeID)
	if len(evts) != 1 || evts[0].MemberPrivateUserID != "" {
		t.Fatalf("public runtime events = %+v, want 1 workspace-scoped event", evts)
	}
}

func TestRuntimeRateLimits_DoubaoUsageRoundTripAndMalformedDrop(t *testing.T) {
	runtimeID, taskID := rateLimitFixture(t, "doubao-usage")
	observed := time.Now().Add(-time.Minute).Truncate(time.Second)

	snapshot := sampleRateLimits(observed, 12)
	snapshot["windows"] = []map[string]any{
		{"kind": "other", "label": "活动赠送积分", "detail": "剩余 913 / 8,200", "status": "warning"},
	}
	snapshot["usage"] = map[string]any{
		"unit":     "points",
		"days":     2,
		"total":    15.5,
		"deducted": 12.5,
		"exempted": 3,
		"daily": []map[string]any{
			{"date": "2026-12-26", "total": 0.5, "deducted": 0.5, "exempted": 0},
			{"date": "2026-12-27", "total": 15, "deducted": 12, "exempted": 3},
		},
	}
	reportRateLimits(t, taskID, snapshot).Want(http.StatusNoContent)
	got := getRateLimits(t, runtimeID).RateLimits
	if got == nil || got.Usage == nil {
		t.Fatalf("rate limits = %+v, want usage block", got)
	}
	if got.Usage.Unit != "points" || got.Usage.Days != 2 || got.Usage.Total != 15.5 || len(got.Usage.Daily) != 2 {
		t.Fatalf("usage = %+v, want points/2/15.5/2 days", got.Usage)
	}
	if got.Usage.Daily[1].Date != "2026-12-27" || got.Usage.Daily[1].Deducted != 12 {
		t.Fatalf("daily = %+v", got.Usage.Daily)
	}

	// A malformed additive usage block is dropped while the points balance
	// snapshot itself is still accepted.
	bad := sampleRateLimits(observed.Add(2*time.Second), 13)
	bad["usage"] = map[string]any{
		"unit": "points", "days": 1, "total": -1, "deducted": 0, "exempted": 0,
		"daily": []map[string]any{{"date": "2026-12-27", "total": -1, "deducted": 0, "exempted": 0}},
	}
	reportRateLimits(t, taskID, bad).Want(http.StatusNoContent)
	got = getRateLimits(t, runtimeID).RateLimits
	if got == nil || len(got.Windows) != 2 {
		t.Fatalf("rate limits after malformed usage = %+v, want windows preserved", got)
	}
	if got.Usage != nil {
		t.Fatalf("malformed usage = %+v, want dropped", got.Usage)
	}
}

func TestRuntimeRateLimits_BYOKActiveModelFollowsAgentModel(t *testing.T) {
	runtimeID := dbfx.Runtime(t, "byok active model runtime", testutil.Cols{"provider": "openai_compatible"})
	agentID := dbfx.Agent(t, "byok active model agent", runtimeID, testutil.Cols{"model": "qwen4-35b-a3b"})
	issueID := dbfx.Issue(t, "byok active model issue")
	taskID := dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": runtimeID, "status": "running"})
	observed := time.Now().Add(-time.Minute).Truncate(time.Second)
	reportRateLimits(t, taskID, map[string]any{
		"windows": []map[string]any{},
		"byok": map[string]any{
			"provider":         "openai_compatible",
			"status":           "available",
			"model_count":      9,
			"default_model":    "deepseek-v4.1-flash-1017",
			"capability_level": "L1",
		},
		"observed_at": observed.Format(time.RFC3339Nano),
	}).Want(http.StatusNoContent)

	got := getRateLimits(t, runtimeID).RateLimits
	if got == nil || got.BYOK == nil {
		t.Fatalf("rate limits = %+v, want BYOK snapshot", got)
	}
	if got.BYOK.ActiveModel != "qwen4-35b-a3b" || got.BYOK.DefaultModel != "deepseek-v4.1-flash-1017" {
		t.Fatalf("byok models = active %q default %q, want qwen4-35b-a3b / deepseek-v4.1-flash-1017", got.BYOK.ActiveModel, got.BYOK.DefaultModel)
	}

	// Changing the agent's model is reflected on the next read, with no new probe.
	if _, err := testPool.Exec(context.Background(), `UPDATE agent SET model = $1 WHERE id = $2`, "glm-5.2", agentID); err != nil {
		t.Fatalf("update agent model: %v", err)
	}
	if got := getRateLimits(t, runtimeID).RateLimits.BYOK; got == nil || got.ActiveModel != "glm-5.2" {
		t.Fatalf("byok active model after update = %+v, want glm-5.2", got)
	}

	// Multiple active agents selecting different models is ambiguous; leave
	// active_model empty so the UI falls back to the runtime default.
	_ = dbfx.Agent(t, "byok active model agent 2", runtimeID, testutil.Cols{"model": "qwen4-35b-a3b"})
	if got := getRateLimits(t, runtimeID).RateLimits.BYOK; got == nil || got.ActiveModel != "" {
		t.Fatalf("byok active model with mixed agents = %+v, want empty", got)
	}
}
