package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

func TestCachedProviderAccountCachesOnlySignedIn(t *testing.T) {
	origProbe := probeProviderAccount
	origInterval := agentAccountRefreshInterval
	t.Cleanup(func() {
		probeProviderAccount = origProbe
		agentAccountRefreshInterval = origInterval
	})
	agentAccountRefreshInterval = time.Hour

	calls := 0
	verdict := accountProbeOK
	probeProviderAccount = func(context.Context, string, string) accountProbeResult {
		calls++
		return accountProbeResult{verdict: verdict, detail: "checked"}
	}

	d := freshDaemon("")
	ctx := context.Background()

	// First signed-in probe populates the cache; the second call reuses it.
	first := d.cachedProviderAccount(ctx, "codex", "/opt/codex")
	if first.verdict != accountProbeOK || calls != 1 {
		t.Fatalf("first probe: verdict=%v calls=%d", first.verdict, calls)
	}
	second := d.cachedProviderAccount(ctx, "codex", "/opt/codex")
	if second.verdict != accountProbeOK || calls != 1 {
		t.Fatalf("cached probe should not rerun: verdict=%v calls=%d", second.verdict, calls)
	}

	// Expiring the cache forces the next version refresh round to re-probe.
	d.accountProbeMu.Lock()
	entry := d.accountProbes["codex"]
	entry.checkedAt = time.Now().Add(-2 * agentAccountRefreshInterval)
	d.accountProbes["codex"] = entry
	d.accountProbeMu.Unlock()
	if got := d.cachedProviderAccount(ctx, "codex", "/opt/codex"); got.verdict != accountProbeOK || calls != 2 {
		t.Fatalf("expired cache should re-probe: calls=%d", calls)
	}

	// A different executable path invalidates the cached verdict immediately.
	if got := d.cachedProviderAccount(ctx, "codex", "/new/codex"); got.verdict != accountProbeOK || calls != 3 {
		t.Fatalf("path change should re-probe: calls=%d", calls)
	}

	// A not-logged-in verdict is never reused, and clears any stale OK cache.
	// Expire the cached OK first so the next call actually reaches the probe.
	d.accountProbeMu.Lock()
	entry = d.accountProbes["codex"]
	entry.checkedAt = time.Now().Add(-2 * agentAccountRefreshInterval)
	d.accountProbes["codex"] = entry
	d.accountProbeMu.Unlock()
	verdict = accountProbeNotLoggedIn
	if got := d.cachedProviderAccount(ctx, "codex", "/new/codex"); got.verdict != accountProbeNotLoggedIn || calls != 4 {
		t.Fatalf("not-logged-in probe: verdict=%v calls=%d", got.verdict, calls)
	}
	if _, ok := d.accountProbes["codex"]; ok {
		t.Fatalf("not-logged-in verdict should drop the signed-in cache entry")
	}
	if got := d.cachedProviderAccount(ctx, "codex", "/new/codex"); got.verdict != accountProbeNotLoggedIn || calls != 5 {
		t.Fatalf("not-logged-in should be retried next round: calls=%d", calls)
	}
}

func TestDetectBuiltinRuntimesReportsAccountFailureSeparately(t *testing.T) {
	stubProbeRetry(t, time.Millisecond, time.Second)
	origDetect := detectAgentVersion
	origCheck := checkAgentMinVersion
	origAccount := probeProviderAccount
	t.Cleanup(func() {
		detectAgentVersion = origDetect
		checkAgentMinVersion = origCheck
		probeProviderAccount = origAccount
	})
	detectAgentVersion = func(context.Context, agent.Command) (string, error) { return "9.9.9", nil }
	checkAgentMinVersion = func(string, string) error { return nil }
	probeProviderAccount = func(context.Context, string, string) accountProbeResult {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: "auth status: not logged in"}
	}

	d := freshDaemon("")
	d.cfg.Agents = map[string]AgentEntry{"codex": {Path: "/usr/bin/true"}}
	d.detectBuiltinRuntimes(context.Background())

	failures := d.accountProbeFailuresSnapshot()
	reason := failures["codex"]
	if !strings.Contains(reason, "Codex CLI has no signed-in account") {
		t.Fatalf("expected account failure reason, got %q", reason)
	}
	if !strings.Contains(reason, "auth status: not logged in") {
		t.Fatalf("expected account probe detail in reason, got %q", reason)
	}
}

func TestDetectBuiltinRuntimesReportsTransientAccountFailure(t *testing.T) {
	stubProbeRetry(t, time.Millisecond, time.Second)
	origDetect := detectAgentVersion
	origCheck := checkAgentMinVersion
	origAccount := probeProviderAccount
	t.Cleanup(func() {
		detectAgentVersion = origDetect
		checkAgentMinVersion = origCheck
		probeProviderAccount = origAccount
	})
	detectAgentVersion = func(context.Context, agent.Command) (string, error) { return "9.9.9", nil }
	checkAgentMinVersion = func(string, string) error { return nil }
	probeProviderAccount = func(context.Context, string, string) accountProbeResult {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "CLI timed out after 15s"}
	}

	d := freshDaemon("")
	d.cfg.Agents = map[string]AgentEntry{"codex": {Path: "/usr/bin/true"}}
	d.detectBuiltinRuntimes(context.Background())

	failures := d.accountProbeFailuresSnapshot()
	reason := failures["codex"]
	if !strings.Contains(reason, providerAccountProbeFailedReason) || !strings.Contains(reason, "CLI timed out after 15s") {
		t.Fatalf("expected transient account failure with detail, got %q", reason)
	}
}
