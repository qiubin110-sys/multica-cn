package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/processtree"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// shellResolveTTL bounds how long one login-shell PATH resolution is reused
// across probeAgentCLIs calls.
//
// This is deliberately much longer than agentDiscoveryInterval so the frequent
// discovery round stays a pure exec.LookPath sweep: resolveAgentsViaLoginShell
// forks the user's login shell and runs their rc files, and there is almost
// always at least one uninstalled provider to miss LookPath on, so a short TTL
// would turn discovery into a shell fork every few minutes for the life of the
// daemon.
//
// The practical effect: a CLI on the daemon's own PATH is discovered within
// agentDiscoveryInterval, while one reachable only through the login shell
// (nvm/fnm shims, a ~/.local/bin that only ~/.zshrc adds) takes up to this long
// — still without a restart, which is the part that was previously impossible.
var shellResolveTTL = 30 * time.Minute

// agentAccountRefreshInterval is the cadence of our fork's account-availability
// probe layer. Official Multica version/profile probes stay at 10 minutes;
// these account checks spawn extra CLI commands (and some network calls), so a
// confirmed signed-in verdict is cached for an hour and reused by the version
// refresh rounds in between. Overridable for tests.
var agentAccountRefreshInterval = time.Hour

// accountProbeCacheEntry caches only a confirmed signed-in verdict for one
// provider executable path. Failures are intentionally not cached: a user who
// signs in through the platform must be picked up by the next probe round.
type accountProbeCacheEntry struct {
	path      string
	detail    string
	checkedAt time.Time
}

var (
	shellResolveMu    sync.Mutex
	shellResolveCache map[string]string
	shellResolveKey   string
	shellResolvedAt   time.Time
)

// shellResolveEnvKey fingerprints the environment that determines what a login
// shell resolves. A change to any of these invalidates the cache immediately,
// independent of the TTL — the cached answer was for a different environment.
func shellResolveEnvKey() string {
	return strings.Join([]string{
		os.Getenv("PATH"),
		os.Getenv("SHELL"),
		os.Getenv("HOME"),
	}, "\x00")
}

// cachedShellResolvedAgents resolves every standard agent command name through
// the user's login shell, reusing the previous result for shellResolveTTL as
// long as the resolution-relevant environment is unchanged.
//
// resolveAgentsViaLoginShell forks the user's login shell, which runs their rc
// files, so this must stay a cache and not a per-probe call: probeAgentCLIs now
// runs periodically on a live daemon, and there is almost always at least one
// uninstalled provider to miss LookPath on.
func cachedShellResolvedAgents() map[string]string {
	shellResolveMu.Lock()
	defer shellResolveMu.Unlock()
	key := shellResolveEnvKey()
	if shellResolveCache != nil && shellResolveKey == key && time.Since(shellResolvedAt) < shellResolveTTL {
		return shellResolveCache
	}
	resolved := resolveAgentsViaLoginShell(defaultAgentCommandNames)
	if resolved == nil {
		// Distinguish "resolved nothing" from "never resolved" so a failing
		// shell doesn't get re-forked on every probe inside the TTL window.
		resolved = map[string]string{}
	}
	shellResolveCache = resolved
	shellResolveKey = key
	shellResolvedAt = time.Now()
	return shellResolveCache
}

// probeAgentCLIs discovers which built-in agent CLIs are installed on this
// machine and returns one AgentEntry per provider that resolved.
//
// This is pure discovery: no version detection and no minimum-version gate
// (detectBuiltinRuntimes owns those, per registration round). The result is
// therefore the machine's *availability* set, which is exactly what
// /health.agents reports and what `multica daemon probe-runtimes` prints.
//
// It is called once from LoadConfig at startup and again from the periodic
// workspace sync (refreshAgentAvailability), so a CLI the user installs while
// the daemon is already running gets picked up without a restart (MUL-5439).
// Everything it reads is process-external (PATH, MULTICA_*_PATH, MULTICA_*_MODEL),
// so re-running it is the only way to observe such an install.
//
// A var so tests can stub discovery without installing real CLIs.
var probeAgentCLIs = func() map[string]AgentEntry {
	// Windows only: pick up directories installers added to PATH since the
	// daemon started, before anything below looks at it.
	adoptPersistedPath()

	// Probe available agent CLIs. exec.LookPath is the primary path, but on
	// macOS/Linux a GUI-launched daemon (Electron, Launchpad) does not
	// inherit the user's interactive shell PATH — fnm/nvm/volta multishells,
	// the Anthropic native installer prefix, and per-user npm prefixes all
	// live in dirs that only get added to PATH by ~/.zshrc or ~/.bashrc.
	// shellResolvedAgents asks the user's login shell, lazily on first miss,
	// to resolve every standard agent name to its canonical absolute path,
	// so we can find binaries the bare daemon process can't see. See
	// resolveAgentsViaLoginShell for the details and constraints.
	//
	// Laziness matters: the happy path (every agent on the daemon's PATH or
	// pinned to an explicit MULTICA_*_PATH) must not pay the cost of
	// spawning the user's login shell — that touches their rc files and
	// adds startup latency that scales with whatever they put in there. We
	// only fork a shell when a bare command name actually missed LookPath.
	//
	// The resolution is cached process-wide with a TTL (not per call) because
	// this function now also runs periodically on a live daemon: a per-call
	// sync.Once would fork a login shell on every discovery round, since there
	// is almost always at least one uninstalled provider to miss on. The TTL
	// still lets a CLI installed into a login-shell-only PATH dir (nvm, fnm,
	// ~/.local/bin via ~/.zshrc) be discovered without a restart (MUL-5439).
	getShellResolved := cachedShellResolvedAgents
	probe := func(envVar, defaultCmd, modelEnv string) (AgentEntry, bool) {
		cmd := envOrDefault(envVar, defaultCmd)
		if path, err := resolveAgentExecutablePath(cmd); err == nil {
			return AgentEntry{
				Path:    path,
				Command: cmd,
				Model:   strings.TrimSpace(os.Getenv(modelEnv)),
			}, true
		}
		// The shell fallback only rescues bare command names. An operator
		// who pinned MULTICA_*_PATH to an absolute or relative path that
		// doesn't exist should hard-miss, not silently get a different
		// binary.
		if strings.ContainsAny(cmd, "/\\") {
			return AgentEntry{}, false
		}
		if path, ok := getShellResolved()[cmd]; ok {
			return AgentEntry{
				Path:    path,
				Command: cmd,
				Model:   strings.TrimSpace(os.Getenv(modelEnv)),
			}, true
		}
		if defaultCmd == "codex" && cmd == defaultCmd {
			// Codex Desktop bundles its CLI inside the macOS app, or on
			// Windows inside the MSIX package / per-user runtime directory,
			// instead of installing it onto PATH (#11467).
			for _, p := range codexDesktopAppBundlePaths() {
				if executableCandidate(p) {
					return AgentEntry{
						Path:    p,
						Command: cmd,
						Model:   strings.TrimSpace(os.Getenv(modelEnv)),
					}, true
				}
			}
		}
		if defaultCmd == "dsh" && cmd == defaultCmd {
			// The DSH desktop apps bundle their CLI instead of installing
			// `dsh` onto PATH, and the login-shell fallback above cannot
			// rescue it: no rc file knows that path.
			// The candidate is a script rather than a native binary, so
			// it only counts while it is executable — an entry discovered
			// without the executable bit would be advertised as a healthy
			// runtime and then fail on every spawn.
			//
			// The Multica runtime profile gate in the caller still applies:
			// a bundled CLI without the `multica` profile is not a runtime.
			for _, p := range dshDesktopAppBundlePaths() {
				if executableCandidate(p) {
					return AgentEntry{
						Path:    p,
						Command: cmd,
						Model:   strings.TrimSpace(os.Getenv(modelEnv)),
					}, true
				}
			}
		}
		return AgentEntry{}, false
	}

	agents := map[string]AgentEntry{}
	if e, ok := probe("MULTICA_CLAUDE_PATH", "claude", "MULTICA_CLAUDE_MODEL"); ok {
		agents["claude"] = e
	}
	if e, ok := probe("MULTICA_CODEX_PATH", "codex", "MULTICA_CODEX_MODEL"); ok {
		agents["codex"] = e
	}
	if e, ok := probe("MULTICA_OPENCODE_PATH", "opencode", "MULTICA_OPENCODE_MODEL"); ok {
		agents["opencode"] = e
	}
	if e, ok := probe("MULTICA_CODEARTS_PATH", "codearts", "MULTICA_CODEARTS_MODEL"); ok {
		agents["codearts"] = e
	} else if strings.TrimSpace(os.Getenv("MULTICA_CODEARTS_PATH")) == "" {
		// The native CodeArts installer may update PATH only for future
		// terminals. A GUI-launched daemon can still discover its stable
		// user-level launcher. An explicit but invalid override remains a hard
		// miss and never falls back here.
		home, err := os.UserHomeDir()
		if err == nil {
			for _, name := range []string{"codearts.cmd", "codearts"} {
				candidate := filepath.Join(home, ".codeartsdoer", "installers", name)
				path, resolveErr := resolveAgentExecutablePath(candidate)
				if resolveErr != nil {
					continue
				}
				agents["codearts"] = AgentEntry{
					Path:    path,
					Command: "codearts",
					Model:   strings.TrimSpace(os.Getenv("MULTICA_CODEARTS_MODEL")),
				}
				break
			}
		}
	}
	if e, ok := probe("MULTICA_DEVECO_PATH", "deveco", "MULTICA_DEVECO_MODEL"); ok {
		agents["deveco"] = e
	}
	if e, ok := probe("MULTICA_OPENCLAW_PATH", "openclaw", "MULTICA_OPENCLAW_MODEL"); ok {
		agents["openclaw"] = e
	}
	if e, ok := probe("MULTICA_HERMES_PATH", "hermes", "MULTICA_HERMES_MODEL"); ok {
		agents["hermes"] = e
	}
	if e, ok := probe("MULTICA_PI_PATH", "pi", "MULTICA_PI_MODEL"); ok {
		agents["pi"] = e
	}
	// Built-in runtime identities (e.g. omp) are derived from the descriptor
	// registry in server/pkg/agent/builtin_runtimes.go. Each one probes a
	// separate CLI independently so a host with both pi and omp installed gets
	// two runtimes. The env prefix and default command come from the
	// descriptor, so adding a new fork is a descriptor entry, not a probe edit.
	for _, desc := range agent.BuiltinRuntimes {
		pathEnv := desc.EnvPrefix + "_PATH"
		modelEnv := desc.EnvPrefix + "_MODEL"
		if e, ok := probe(pathEnv, desc.DefaultCommand, modelEnv); ok {
			agents[desc.ID] = e
		}
	}
	if e, ok := probe("MULTICA_CURSOR_PATH", "cursor-agent", "MULTICA_CURSOR_MODEL"); ok {
		agents["cursor"] = e
	}
	if e, ok := probe("MULTICA_COPILOT_PATH", "copilot", "MULTICA_COPILOT_MODEL"); ok {
		agents["copilot"] = e
	}
	if e, ok := probe("MULTICA_KIMI_PATH", "kimi", "MULTICA_KIMI_MODEL"); ok {
		agents["kimi"] = e
	}
	if e, ok := probe("MULTICA_REASONIX_PATH", "reasonix", "MULTICA_REASONIX_MODEL"); ok {
		agents["reasonix"] = e
	}
	// DSH resolves here like any other CLI. Whether it is *usable* is decided
	// one layer up: the Multica runtime profile is what gives it the --stdio
	// protocol, so a bare `dsh` prints a version and still cannot run a task.
	// That check lives in probeBuiltinRuntime, where a failure produces a
	// verdict the user can actually see — /health reports it as a skipped
	// agent carrying the repair command, and the daemon logs it. Gating here
	// instead made the drop invisible: the provider vanished from the
	// availability set with nothing anywhere saying why.
	if e, ok := probe("MULTICA_DSH_PATH", "dsh", "MULTICA_DSH_MODEL"); ok {
		agents["dsh"] = e
	}
	if e, ok := probe("MULTICA_KIRO_PATH", "kiro-cli", "MULTICA_KIRO_MODEL"); ok {
		agents["kiro"] = e
	}
	if e, ok := probe("MULTICA_CODEBUDDY_PATH", "codebuddy", "MULTICA_CODEBUDDY_MODEL"); ok {
		agents["codebuddy"] = e
	}
	// WorkBuddy uses the CodeBuddy CLI bundled with the WorkBuddy desktop app
	// through a wrapper that selects the lite WB bundle and platform auth file.
	if e, ok := probe("MULTICA_WORKBUDDY_PATH", "workbuddy", "MULTICA_WORKBUDDY_MODEL"); ok {
		agents["workbuddy"] = e
	}
	// agy 1.0.6 added a `--model` flag (MUL-3125), so Antigravity now takes a
	// model env like every other backend. MULTICA_ANTIGRAVITY_MODEL seeds the
	// daemon-wide default; its value is the exact `agy models` display string
	// (e.g. "Claude Opus 4.6 (Thinking)"), not a provider/model slug.
	if e, ok := probe("MULTICA_ANTIGRAVITY_PATH", "agy", "MULTICA_ANTIGRAVITY_MODEL"); ok {
		agents["antigravity"] = e
	}
	// Meta Muse Code (`muse`) exposes its session protocol (MSP) through
	// `muse serve`. The launcher script installs and updates the real binary
	// under ~/.local/bin, so the PATH entry is what a host actually has.
	if e, ok := probe("MULTICA_MUSE_PATH", "muse", "MULTICA_MUSE_MODEL"); ok {
		agents["muse"] = e
	}
	if e, ok := probe("MULTICA_DEVIN_PATH", "devin", "MULTICA_DEVIN_MODEL"); ok {
		agents["devin"] = e
	}
	// Qoder CLI ships as the `qodercli` binary (Qoder Desktop does not put it
	// on PATH; users install it separately, often via an npm global prefix).
	// It must go through probe() like every other provider so the login-shell
	// fallback applies: a GUI/Launchpad-started daemon does not inherit the
	// interactive shell PATH, and without the fallback a perfectly good
	// qodercli install stayed invisible across restarts (MUL-5524).
	if e, ok := probe("MULTICA_QODER_PATH", "qodercli", "MULTICA_QODER_MODEL"); ok {
		agents["qoder"] = e
	}
	// Qoder CN CLI exposes the same ACP transport as Qoder CLI under a
	// separate `qoderclicn` binary and account/config root. Register it as an
	// independent provider so hosts with either or both editions get the
	// matching runtime without a custom profile.
	if e, ok := probe("MULTICA_QODERCLICN_PATH", "qoderclicn", "MULTICA_QODERCLICN_MODEL"); ok {
		agents["qoderclicn"] = e
	}
	// ByteDance official TRAE CLI (the `traecli` binary from https://docs.trae.cn/cli),
	// driven over ACP via `traecli acp serve --yolo`. MULTICA_TRAECLI_MODEL seeds
	// the daemon-wide default model (a model id from the user's logged-in traecli
	// catalog).
	if e, ok := probe("MULTICA_TRAECLI_PATH", "traecli", "MULTICA_TRAECLI_MODEL"); ok {
		agents["traecli"] = e
	}
	// xAI Grok Build CLI (`grok`), driven over ACP via
	// `grok agent --always-approve stdio`. MULTICA_GROK_MODEL seeds the
	// daemon-wide default (e.g. grok-4.5).
	if e, ok := probe("MULTICA_GROK_PATH", "grok", "MULTICA_GROK_MODEL"); ok {
		agents["grok"] = e
	}
	// 豆包工作 CLI (`doubao`, domestic — not in the VPN-gated set), driven
	// over ACP via `doubao acp serve --yolo`. MULTICA_DOUBAO_MODEL seeds the
	// daemon-wide default (a model id from the signed-in account catalog, e.g.
	// person-deepseek-v4-1-flash-261017 or seed-2-2-preview).
	if e, ok := probe("MULTICA_DOUBAO_PATH", "doubao", "MULTICA_DOUBAO_MODEL"); ok {
		agents["doubao"] = e
	}
	// Qwen Code (`qwen`) runs headlessly with -p and stream-json. Its native
	// QWEN.md and .qwen/skills task context is prepared by execenv.
	if e, ok := probe("MULTICA_QWEN_PATH", "qwen", "MULTICA_QWEN_MODEL"); ok {
		agents["qwen"] = e
	}
	if e, ok := probe("MULTICA_AMP_PATH", "amp", "MULTICA_AMP_MODEL"); ok {
		agents["amp"] = e
	}
	if e, ok := probe("MULTICA_DROID_PATH", "droid", "MULTICA_DROID_MODEL"); ok {
		agents["droid"] = e
	}
	// QwenPaw (`qwenpaw`) is the QwenPaw CLI agent, driven over ACP via
	// `qwenpaw acp`. It takes no model env var: the backend never calls
	// session/set_model (it would rewrite QwenPaw's shared agent config), so
	// ExecOptions.Model is ignored — see ModelSelectionSupported. Reading one
	// here would only advertise a knob that silently does nothing.
	if e, ok := probe("MULTICA_QWENPAW_PATH", "qwenpaw", ""); ok {
		agents["qwenpaw"] = e
	}
	// Dim (`dim`) is the DimCode CLI agent, driven over ACP via `dim acp`.
	// MULTICA_DIM_MODEL seeds the daemon-wide default (a model id from the
	// user's logged-in dim catalog).
	if e, ok := probe("MULTICA_DIM_PATH", "dim", "MULTICA_DIM_MODEL"); ok {
		agents["dim"] = e
	}
	// MiniMax Code (`mcode`) exposes an ACP v1 server through `mcode acp`.
	// The agent's model is applied per session, so there is no model env.
	if e, ok := probe("MULTICA_MCODE_PATH", "mcode", ""); ok {
		agents["mcode"] = e
	}
	// ZeroClaw (`zeroclaw`) is a Rust-based generic agent CLI, driven over
	// ACP via `zeroclaw acp`. It takes no model env var: its ACP server has no
	// `session/set_model` and no handler reads a model param, so the model
	// comes from ZeroClaw's own agent profile and ExecOptions.Model can never
	// be applied — see ModelSelectionSupported. Reading one here would only
	// advertise a knob that silently does nothing.
	if e, ok := probe("MULTICA_ZEROCLAW_PATH", "zeroclaw", ""); ok {
		agents["zeroclaw"] = e
	}
	// museapp (muse.ai) is not a CLI: there is no binary to discover. The
	// daemon advertises a museapp runtime exactly when
	// MULTICA_MUSEAPP_ENDPOINT points at a Muse receptionist; reachability and
	// protocol version are verified against the receptionist itself in
	// probeBuiltinRuntime (there is no --version to run).
	// MULTICA_MUSEAPP_MODEL is informational only — the backend's wire
	// protocol has no model parameter, see ModelSelectionSupported.
	if strings.TrimSpace(os.Getenv("MULTICA_MUSEAPP_ENDPOINT")) != "" {
		agents["museapp"] = AgentEntry{
			Command: "museapp",
			Model:   strings.TrimSpace(os.Getenv("MULTICA_MUSEAPP_MODEL")),
		}
	}
	if e, ok := probe("MULTICA_ZCODE_PATH", "zcode", "MULTICA_ZCODE_MODEL"); ok {
		agents["zcode"] = e
	} else if strings.TrimSpace(os.Getenv("MULTICA_ZCODE_PATH")) == "" {
		for _, candidate := range zcodeDesktopAppBundlePaths() {
			if executableCandidate(candidate) && zcodeDesktopHasCLI(candidate) {
				agents["zcode"] = AgentEntry{
					Path: candidate, Command: "zcode",
					Model: os.Getenv("MULTICA_ZCODE_MODEL"),
				}
				break
			}
		}
	}
	return agents
}

// zcodeDesktopHasCLI reports whether a default-folder candidate can run
// headlessly. ZCode.exe alone is the GUI: a partial install without the bundled
// CLI must neither be started nor hide a complete one in the next folder.
func zcodeDesktopHasCLI(candidate string) bool {
	if filepath.Base(candidate) != "ZCode.exe" {
		return true
	}
	info, err := os.Stat(filepath.Join(filepath.Dir(candidate), "resources", "glm", "zcode.cjs"))
	return err == nil && info.Mode().IsRegular()
}

// executableCandidate reports whether a Desktop-app bundle candidate can be
// spawned directly. Bundle candidates reached through probe() never went
// through exec.LookPath, which is what normally enforces this.
//
// "Executable" is not the same fact on both platforms, and the difference is
// not cosmetic. On Unix it is the executable bit — a macOS candidate is a
// script that runs through its shebang, and one that lost its bit would be
// advertised as a healthy runtime and then fail on every spawn.
//
// Windows has no such bit: Go synthesizes a regular file's mode from the
// read-only attribute and never sets 0111 on one, so the Unix test would reject
// every candidate and the whole fallback would be dead code there. What decides
// on Windows is the extension, and exec.LookPath is the component that already
// knows the rule (PATHEXT) — the same check agentExecutablePresent makes, so a
// candidate accepted here is one the launcher can actually start.
func executableCandidate(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		_, err := exec.LookPath(path)
		return err == nil
	}
	return info.Mode().Perm()&0o111 != 0
}

// dshProbeFrame is the discovery frame a Multica-capable DSH profile prints for
// `--probe`. Only these fields are read; the bundle owns everything else.
type dshProbeFrame struct {
	Version         int    `json:"v"`
	Type            string `json:"type"`
	Runtime         string `json:"runtime"`
	ProtocolVersion int    `json:"protocol_version"`
}

// dshProbeVerdict is what `dsh --profile multica --probe` actually said.
//
// The distinction is the point. "The profile is not installed" is a confirmed,
// locally repairable fact that justifies installing it and taking a live
// runtime offline; a timeout or an unparseable answer is evidence about this
// instant and nothing more. Collapsing both into one bool is what let a
// momentary failure during a DSH upgrade demote a working runtime, and — with a
// bundle configured — start overwriting an installation that was already there.
type dshProbeVerdict int

const (
	// dshProbeOK: the profile answered with the protocol version this backend drives.
	dshProbeOK dshProbeVerdict = iota
	// An existing profile needs manual repair, never provisioning over it.
	dshProbeNeedsMigration
	// dshProbeMissingProfile: the manifest does not name the Multica runtime.
	// A file that merely exists is not enough — a refused install leaves one.
	// This is the only verdict that may install a bundle.
	dshProbeMissingProfile
	// dshProbeIncompatible: something answered, with a protocol this daemon does
	// not drive. The profile is installed, so installing over it would replace a
	// deliberate configuration with one this daemon still cannot drive.
	dshProbeIncompatible
	// dshProbeUnavailable: nothing usable was learned — the probe timed out,
	// could not be executed, or printed something unparseable. Transient.
	dshProbeUnavailable
)

type dshProbeResult struct {
	verdict       dshProbeVerdict
	detail        string
	repairSummary string
}

// dshProbeTimeout bounds one `--probe`.
//
// The healthy path boots a whole DSH process — on a Desktop install that means
// starting the app's Electron binary as node — and then prints one line. Five
// seconds was too thin for that on a cold VM, and cutting a slow-but-healthy
// probe short reports it as unusable. This is generous instead, because the
// cost is paid only by a probe that has nothing to say, and it stays well
// inside the daemon's own 45s startup window.
//
// A manifest that does not name the runtime returns before this budget.
// Probing that state hangs, and the manifest is enough to call it missing.
// The budget is spent only when a manifest that does name the runtime
// produces no frame.
//
// A var so tests can shrink it instead of waiting out a real timeout.
var dshProbeTimeout = 15 * time.Second

// parseDshProbeFrame returns the first decodable probe frame in the output.
func parseDshProbeFrame(output string) (dshProbeFrame, bool) {
	for _, line := range strings.Split(output, "\n") {
		var frame dshProbeFrame
		if json.Unmarshal([]byte(line), &frame) != nil {
			continue
		}
		if frame.Type == "probe" && frame.Runtime != "" {
			return frame, true
		}
	}
	return dshProbeFrame{}, false
}

// probeDshMulticaProfile classifies one `--probe` attempt. See dshProbeVerdict
// for why this is not a bool.
//
// Scoped to the caller's context as well as its own timeout: `--probe` boots a
// whole DSH process, and a round abandoned by a shutting-down daemon should not
// go on holding one for the rest of the timeout — once per retry, per provider.
func probeDshMulticaProfile(ctx context.Context, executablePath string) dshProbeResult {
	// A cancelled round says nothing about the profile, and it must be decided
	// before the manifest: a shutdown is not evidence the profile is missing.
	if ctx.Err() != nil {
		return dshProbeResult{verdict: dshProbeUnavailable}
	}
	if dshMulticaProfileNeedsMigration() {
		return dshProbeResult{verdict: dshProbeNeedsMigration}
	}
	// A manifest that does not name the runtime is missing. Decide that before
	// starting dsh: on current DSH, --probe against the skeleton a refused
	// install leaves hangs until this timeout, and the file is already the answer.
	if !dshMulticaProfilePresent() {
		return dshProbeResult{verdict: dshProbeMissingProfile}
	}

	parent := ctx
	ctx, cancel := context.WithTimeout(parent, dshProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executablePath, "--profile", dshMulticaProfileName, "--probe")
	// processtree, not cmd.Output: `--probe` boots a whole DSH profile, so the
	// process it starts is a tree. Killing only the direct child leaves
	// grandchildren holding the stdout pipe open — which is both a leaked
	// process and, as this probe's own tests showed, a wait that outlives the
	// timeout it was supposed to be bounded by.
	// Keep protocol stdout separate from diagnostics: stderr must never turn
	// a failed startup into an affirmative probe response. Run uses the same
	// ownership/lifetime as Output, while retaining stderr on timeout too.
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := processtree.Run(ctx, cmd, time.Second)

	// The frame decides, not the exit status. A profile that printed a valid
	// answer has answered, whatever the process did on its way out — and the
	// run helper reports a lifecycle error for a tree that outlived its leader,
	// which says nothing about the protocol.
	//
	// agent.DshProtocolVersion, not a local copy: this decides whether the
	// daemon may drive the profile, and the code that drives it is the only
	// honest source for that number.
	if frame, ok := parseDshProbeFrame(stdout.String()); ok {
		if frame.Version == 1 && frame.Runtime == "dsh" && frame.ProtocolVersion == agent.DshProtocolVersion {
			return dshProbeResult{verdict: dshProbeOK}
		}
		return dshProbeResult{verdict: dshProbeIncompatible}
	}

	// No usable answer. A cancelled ROUND is the one case that says nothing
	// about the profile: the daemon is shutting down, or this round was
	// abandoned, and the probe never got to finish on its own terms.
	if parent.Err() != nil {
		return dshProbeResult{verdict: dshProbeUnavailable, detail: dshProbeDiagnostic(runErr, stdout.Bytes(), stderr.Bytes())}
	}

	// Otherwise the manifest decides, and how the probe failed does not.
	//
	// Timeouts used to be classed transient on the reasoning that a busy
	// machine is not a missing profile. That reasoning does not survive
	// contact with DSH: asked for a profile it does not have, `--probe` does
	// not refuse — it HANGS, printing nothing, until something kills it. So a
	// timeout is the ordinary way a missing profile presents, and treating it
	// as transient made the profile undetectable on exactly the host the
	// install exists for: the daemon reported "the probe returned no usable
	// answer", never started the install, and exited for want of a runtime.
	//
	// The manifest is the same file DSH's own loadProfile consults before it
	// refuses to boot, so a confirmed-absent one is evidence, not a guess —
	// A present manifest must never authorize installation. Unknown failures
	// stay transient; a completed core-compatibility refusal below is manual
	// repair and uses the existing confirmation lifecycle before demotion.
	if !dshMulticaProfilePresent() {
		return dshProbeResult{verdict: dshProbeMissingProfile}
	}
	detail := dshProbeDiagnostic(runErr, stdout.Bytes(), stderr.Bytes())
	var exitErr *exec.ExitError
	completed := runErr == nil || (errors.As(runErr, &exitErr) && exitErr.ProcessState.Exited())
	if ctx.Err() == nil && completed {
		if summary := dshCompatibilitySummary(stderr.String(), dshBridgeCompatibilityRefusal); summary != "" {
			repairSummary := fmt.Sprintf(
				"%s; back up and inspect %q, update the Multica bridge to a build compatible with the installed DSH, and rerun dsh --profile multica --probe.",
				summary, dshMulticaProfileManifestPath())
			return dshProbeResult{verdict: dshProbeNeedsMigration, repairSummary: repairSummary, detail: repairSummary + " " + detail}
		}
		if summary := dshCompatibilitySummary(stderr.String(), dshCoreCompatibilityRefusal); summary != "" {
			repairSummary := fmt.Sprintf(
				"%s; back up and inspect %q to align profile-local DSH core dependencies with the application packages, retain required independent plugins, and rerun dsh --profile multica --probe.",
				summary, dshMulticaProfileManifestPath())
			return dshProbeResult{verdict: dshProbeNeedsMigration, repairSummary: repairSummary, detail: repairSummary + " " + detail}
		}
	}
	return dshProbeResult{verdict: dshProbeUnavailable, detail: detail}
}

// dshModelCatalogFrame is the discovery frame a Multica-capable DSH profile
// prints for `--list-models`. Only the frame type and the number of model
// entries are read; the models themselves stay DSH's concern.
type dshModelCatalogFrame struct {
	Version int               `json:"v"`
	Type    string            `json:"type"`
	Models  []json.RawMessage `json:"models"`
}

// dshCatalogVerdict is what `dsh --profile multica --list-models` said about
// whether the profile has a usable model credential.
//
// A DSH whose Multica bridge is installed, and whose `--probe` answers
// protocol v1, can still be unusable: with no model credential (no
// DEEPSEEK_API_KEY in the launching environment and no account login the
// profile can use) the bridge boots fine, lists zero models, and every task
// fails at launch with MISSING_CREDENTIAL. `--probe` says nothing about that,
// so its pass alone used to register a runtime that answered every message
// with "configuration incomplete".
type dshCatalogVerdict int

const (
	// dshCatalogOK: the profile listed at least one model it can serve.
	dshCatalogOK dshCatalogVerdict = iota
	// dshCatalogEmpty: the profile answered with a valid models frame holding
	// zero models — no usable credential. Confirmed and deterministic while
	// the credential stays absent.
	dshCatalogEmpty
	// dshCatalogUnavailable: nothing usable was learned (timeout, exec error,
	// unparseable output). Transient, says nothing about the credential.
	dshCatalogUnavailable
)

type dshCatalogResult struct {
	verdict dshCatalogVerdict
	models  int
	detail  string
}

// dshModelListTimeout bounds one `--list-models`. A profile with a credential
// reaches the provider's /models endpoint while listing; without one it
// answers from the bundled catalog or with an empty list.
var dshModelListTimeout = 30 * time.Second

// parseDshModelCatalogFrame returns the first decodable models frame in the
// output.
func parseDshModelCatalogFrame(output string) (dshModelCatalogFrame, bool) {
	for _, line := range strings.Split(output, "\n") {
		var frame dshModelCatalogFrame
		if json.Unmarshal([]byte(line), &frame) != nil {
			continue
		}
		if frame.Type == "models" {
			return frame, true
		}
	}
	return dshModelCatalogFrame{}, false
}

// probeDshModelCatalog asks the multica profile which models it can serve.
// Zero models means no usable credential: the runtime cannot answer a single
// turn and must not be advertised as online.
func probeDshModelCatalog(ctx context.Context, executablePath string) dshCatalogResult {
	if ctx.Err() != nil {
		return dshCatalogResult{verdict: dshCatalogUnavailable, detail: "context canceled"}
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, dshModelListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executablePath, "--profile", dshMulticaProfileName, "--list-models")
	// Same ownership as `--probe`: the CLI boots the whole profile (a process
	// tree), so the tree runner is what keeps grandchildren from holding the
	// stdout pipe open past the timeout.
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := processtree.Run(ctx, cmd, time.Second)

	// The frame decides, not the exit status — a profile that printed a valid
	// models frame has answered whatever it did on its way out.
	if frame, ok := parseDshModelCatalogFrame(stdout.String()); ok {
		if len(frame.Models) == 0 {
			return dshCatalogResult{verdict: dshCatalogEmpty, models: 0}
		}
		return dshCatalogResult{verdict: dshCatalogOK, models: len(frame.Models)}
	}
	if parent.Err() != nil {
		return dshCatalogResult{verdict: dshCatalogUnavailable, detail: "attempt canceled"}
	}
	return dshCatalogResult{verdict: dshCatalogUnavailable, detail: dshProbeDiagnostic(runErr, stdout.Bytes(), stderr.Bytes())}
}

// ---------------------------------------------------------------------------
// Provider account availability probes
// ---------------------------------------------------------------------------
//
// Every CLI the daemon advertises is probed in two layers:
//
//  1. Camp gate. Overseas providers (the VPN-gated set, MULTICA_VPN_GATE_PROVIDERS,
//     default codex/grok/antigravity) are held offline by vpnGate until the local
//     VPN listener is up and the one-shot egress probe through it passes;
//     domestic providers (dsh) skip this layer entirely.
//  2. Availability: the binary runs and reports a usable version (existing
//     version probe), AND the CLI has a usable signed-in account and can list
//     its models. Version alone only proves the binary starts — a CLI with no
//     login would still be advertised online and fail every task.
//
// DSH's availability probe lives above (probeDshMulticaProfile + the model
// catalog check); the three below cover the rest of this deployment.

type accountProbeVerdict int

const (
	// accountProbeOK: the CLI answered and has a usable account / model catalog.
	accountProbeOK accountProbeVerdict = iota
	// accountProbeNotLoggedIn: the CLI answered and said there is no usable
	// signed-in account (or listed no models for it). Confirmed while the state
	// stays; demotable after confirmation.
	accountProbeNotLoggedIn
	// accountProbeUnavailable: nothing usable was learned (timeout, exec error,
	// unparseable output). Transient — says nothing about the account.
	accountProbeUnavailable
)

type accountProbeResult struct {
	verdict accountProbeVerdict
	models  int
	detail  string
}

// Timeouts. A var so tests can shrink them instead of waiting out a real
// timeout. Antigravity's `agy models` is the slowest (it may refresh the model
// list over the network); codex's login check is local.
var (
	codexAccountProbeTimeout       = 20 * time.Second
	grokAccountProbeTimeout        = 30 * time.Second
	antigravityAccountProbeTimeout = 40 * time.Second
	doubaoAccountProbeTimeout      = 20 * time.Second
	doubaoConflictRetryDelay       = 2 * time.Second
	doubaoConflictRetryAttempts    = 4
	museAccountProbeTimeout        = 20 * time.Second
)

// accountProbeTimeoutError marks an attempt that ran out of time rather than
// answered. Kept as a sentinel so callers can tell a slow CLI from a broken
// one without parsing error strings.
var errAccountProbeTimeout = errors.New("account probe timed out")

// probeProviderAccount runs the availability probe for one provider.
// Providers without an entry are treated as OK (their status stays governed by
// the version probe + VPN gate alone).
var probeProviderAccount = func(ctx context.Context, provider, executablePath string) accountProbeResult {
	switch provider {
	case "codex":
		return probeCodexAccount(ctx, executablePath)
	case "grok":
		return probeGrokAccount(ctx, executablePath)
	case "antigravity":
		return probeAntigravityAccount(ctx, executablePath)
	case "doubao":
		return probeDoubaoAccount(ctx, executablePath)
	case "workbuddy":
		return probeWorkBuddyAccount(ctx, executablePath)
	case "muse":
		return probeMuseAccount(ctx, executablePath)
	default:
		return accountProbeResult{verdict: accountProbeOK}
	}
}

// cachedProviderAccount returns a cached signed-in verdict while it is fresh,
// otherwise runs the real account probe. Only accountProbeOK is cached; a
// not-logged-in or transient failure is rechecked on the next round so login
// recovery is not delayed by the slower account cadence.
func (d *Daemon) cachedProviderAccount(ctx context.Context, provider, executablePath string) accountProbeResult {
	d.accountProbeMu.Lock()
	if d.accountProbes != nil {
		if entry, ok := d.accountProbes[provider]; ok &&
			entry.path == executablePath &&
			time.Since(entry.checkedAt) < agentAccountRefreshInterval {
			d.accountProbeMu.Unlock()
			return accountProbeResult{verdict: accountProbeOK, detail: entry.detail}
		}
	}
	d.accountProbeMu.Unlock()

	result := probeProviderAccount(ctx, provider, executablePath)
	d.accountProbeMu.Lock()
	switch result.verdict {
	case accountProbeOK:
		if d.accountProbes == nil {
			d.accountProbes = make(map[string]accountProbeCacheEntry)
		}
		d.accountProbes[provider] = accountProbeCacheEntry{
			path:      executablePath,
			detail:    result.detail,
			checkedAt: time.Now(),
		}
	case accountProbeNotLoggedIn:
		// Drop any stale signed-in entry so the UI cannot keep relying on it.
		delete(d.accountProbes, provider)
	}
	d.accountProbeMu.Unlock()
	return result
}

// runAccountProbeCommand launches the CLI with a bounded timeout and returns
// what it printed. The returned timedOut is true when this call's own timeout
// (not the parent round's cancellation) was what ended it.
func runAccountProbeCommand(parent context.Context, executablePath string, timeout time.Duration, args ...string) (stdout, stderr string, runErr error, timedOut bool) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executablePath, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	runErr = processtree.Run(ctx, cmd, time.Second)
	return out.String(), errBuf.String(), runErr, errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// firstOutputLine returns the first non-empty trimmed line of the joined
// outputs — used as the short detail attached to a not-logged-in verdict.
func firstOutputLine(outputs ...string) string {
	for _, out := range outputs {
		for _, line := range strings.Split(out, "\n") {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func outputMentionsAuthFailure(output string) bool {
	lower := strings.ToLower(output)
	for _, needle := range []string{
		"not authenticated",
		"not logged in",
		"login required",
		"please log in",
		"please login",
		"sign in to",
		"unauthenticated",
		"尚未完成身份验证",
		"尚未登录",
		"请先登录",
		"未登录",
		"登录失败",
		"登录已过期",
		"登录状态已过期",
		"未通过验证",
		"请运行 doubao login",
		"auth token expired",
	} {
		if strings.Contains(lower, needle) || strings.Contains(output, needle) {
			return true
		}
	}
	return false
}

// parseCodexLoginStatus classifies `codex login status` output.
// The success line is "Logged in using ChatGPT" (or an API key); a signed-out
// CLI prints "Not logged in".
func parseCodexLoginStatus(stdout, stderr string) accountProbeVerdict {
	combined := stdout + "\n" + stderr
	lower := strings.ToLower(combined)
	if strings.Contains(lower, "not logged in") || outputMentionsAuthFailure(combined) {
		return accountProbeNotLoggedIn
	}
	if strings.Contains(lower, "logged in") {
		return accountProbeOK
	}
	return accountProbeUnavailable
}

func probeCodexAccount(parent context.Context, executablePath string) accountProbeResult {
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "context canceled"}
	}
	stdout, stderr, runErr, timedOut := runAccountProbeCommand(parent, executablePath, codexAccountProbeTimeout, "login", "status")
	switch parseCodexLoginStatus(stdout, stderr) {
	case accountProbeOK:
		return accountProbeResult{verdict: accountProbeOK}
	case accountProbeNotLoggedIn:
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: firstOutputLine(stdout, stderr)}
	}
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
	}
	if timedOut {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
	}
	return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
}

// countListedModels counts the model lines of `grok models` output: the
// lines starting with "*" or "-" that follow the "Available models" header.
func countListedModels(output string) int {
	count := 0
	inList := false
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if strings.Contains(lower, "available models") || strings.Contains(trimmed, "可用模型") {
			inList = true
			continue
		}
		if !inList || trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "-") {
			count++
		}
	}
	return count
}

// parseGrokModelsOutput classifies `grok models` output (official 2.x prints
// English; grok-zh printed Chinese). The CLI prints "You are not authenticated."
// (or "尚未完成身份验证。") yet still exits 0 and lists a bundled model catalog,
// so the message — not the exit status — decides.
func parseGrokModelsOutput(stdout, stderr string) (accountProbeVerdict, int) {
	combined := stdout + "\n" + stderr
	if outputMentionsAuthFailure(combined) {
		return accountProbeNotLoggedIn, 0
	}
	models := countListedModels(stdout)
	if models > 0 {
		return accountProbeOK, models
	}
	return accountProbeUnavailable, 0
}

func probeGrokAccount(parent context.Context, executablePath string) accountProbeResult {
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "context canceled"}
	}
	stdout, stderr, runErr, timedOut := runAccountProbeCommand(parent, executablePath, grokAccountProbeTimeout, "models")
	verdict, models := parseGrokModelsOutput(stdout, stderr)
	if verdict == accountProbeNotLoggedIn {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: firstOutputLine(stdout, stderr)}
	}
	if verdict == accountProbeOK {
		return accountProbeResult{verdict: accountProbeOK, models: models}
	}
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
	}
	if timedOut {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
	}
	return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
}

// probeWorkBuddyAccount checks that the WorkBuddy wrapper starts and that the
// platform-managed WorkBuddy login file exists. The account only goes online
// after the scan login in the agent settings has saved credentials, so a
// fresh runtime stays offline until the in-platform login completes.
func probeWorkBuddyAccount(parent context.Context, executablePath string) accountProbeResult {
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "context canceled"}
	}
	if !agent.WorkBuddyCredentialConfigured() {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: "workbuddy account not logged in"}
	}
	stdout, stderr, runErr, timedOut := runAccountProbeCommand(parent, executablePath, 15*time.Second, "--version")
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
	}
	if timedOut {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
	}
	if runErr != nil {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
	}
	return accountProbeResult{verdict: accountProbeOK}
}

// doubaoAuthOutputLoggedIn reports whether `doubao auth status` gave a positive
// signed-in signal. The CLI prints `登录成功，账号已通过验证` when the stored
// credential is valid; anything else is not treated as proof of login (an
// explicit failure is caught by outputMentionsAuthFailure first).
func doubaoAuthOutputLoggedIn(output string) bool {
	for _, needle := range []string{"登录成功", "已通过验证", "已登录", "logged in", "authenticated"} {
		if strings.Contains(output, needle) {
			return true
		}
	}
	return false
}

// doubaoProbeConflict reports whether a Doubao CLI invocation failed because
// its login session was momentarily held by another CLI process (for example,
// when the 豆包工作 desktop client is starting or shutting down). Opening the
// desktop app can briefly take the shared session lock; treating that single
// failure as "not signed in" or "runtime missing" made Multica drop Doubao on
// startup. Retry these transient conflicts before deciding the account state.
func doubaoProbeConflict(output string, runErr error) bool {
	text := output
	if runErr != nil {
		text += "\n" + runErr.Error()
	}
	lower := strings.ToLower(text)
	for _, needle := range []string{
		"登录会话正被其他 cli 进程使用",
		"登录会话正被其他cli进程使用",
		"登录会话正被其它 cli 进程使用",
		"登录会话正被其它cli进程使用",
		"conflict:",
		"exit status 7",
	} {
		if strings.Contains(lower, strings.ToLower(needle)) {
			return true
		}
	}
	return false
}

func runDoubaoProbeCommand(parent context.Context, executablePath string, args ...string) (string, string, error, bool) {
	var stdout, stderr string
	var runErr error
	var timedOut bool
	for attempt := 1; attempt <= doubaoConflictRetryAttempts; attempt++ {
		stdout, stderr, runErr, timedOut = runAccountProbeCommand(parent, executablePath, doubaoAccountProbeTimeout, args...)
		if !doubaoProbeConflict(stdout+"\n"+stderr, runErr) || attempt == doubaoConflictRetryAttempts {
			return stdout, stderr, runErr, timedOut
		}
		if parent.Err() != nil {
			return stdout, stderr, runErr, timedOut
		}
		timer := time.NewTimer(doubaoConflictRetryDelay)
		select {
		case <-parent.Done():
			timer.Stop()
			return stdout, stderr, runErr, timedOut
		case <-timer.C:
		}
	}
	return stdout, stderr, runErr, timedOut
}

// probeDoubaoAccount checks 豆包工作 CLI account availability in two layers:
//  1. `doubao auth status` must report a verified signed-in account (a
//     logged-out CLI says so / asks to run `doubao login`).
//  2. `doubao model list --json` must list at least one usable model.
func probeDoubaoAccount(parent context.Context, executablePath string) accountProbeResult {
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "context canceled"}
	}
	stdout, stderr, runErr, timedOut := runDoubaoProbeCommand(parent, executablePath, "auth", "status")
	combined := stdout + "\n" + stderr
	if doubaoProbeConflict(combined, runErr) {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
	}
	if outputMentionsAuthFailure(combined) {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: firstOutputLine(stdout, stderr)}
	}
	if !doubaoAuthOutputLoggedIn(combined) {
		if parent.Err() != nil {
			return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
		}
		if timedOut {
			return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
		}
		return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
	}

	modelOut, modelErr, modelRunErr, modelTimedOut := runDoubaoProbeCommand(parent, executablePath, "model", "list", "--json")
	modelCombined := modelOut + "\n" + modelErr
	if doubaoProbeConflict(modelCombined, modelRunErr) {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(modelRunErr, []byte(modelOut), []byte(modelErr))}
	}
	if outputMentionsAuthFailure(modelCombined) {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: firstOutputLine(modelOut, modelErr)}
	}
	if models := len(agent.ParseDoubaoModelCatalog(modelOut)); models > 0 {
		return accountProbeResult{verdict: accountProbeOK, models: models}
	}
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
	}
	if modelTimedOut {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
	}
	return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(modelRunErr, []byte(modelOut), []byte(modelErr))}
}

// parseAntigravityModelsOutput counts `agy models` rows. agy 1.1.11 emits
// "id<TAB>display label"; older versions emit one value per line. Lines that
// are status banners rather than model rows are skipped.
func parseAntigravityModelsOutput(stdout string) int {
	count := 0
	for _, line := range strings.Split(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "fetching") || strings.HasPrefix(lower, "available models") ||
			strings.HasPrefix(lower, "error") || strings.HasPrefix(trimmed, "错误") {
			continue
		}
		if strings.Contains(trimmed, "\t") {
			count++
			continue
		}
		// Legacy one-per-line output: a bare model id with no spaces.
		if !strings.ContainsAny(trimmed, " \t:") {
			count++
		}
	}
	return count
}

func probeAntigravityAccount(parent context.Context, executablePath string) accountProbeResult {
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "context canceled"}
	}
	stdout, stderr, runErr, timedOut := runAccountProbeCommand(parent, executablePath, antigravityAccountProbeTimeout, "models")
	combined := stdout + "\n" + stderr
	if outputMentionsAuthFailure(combined) {
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: firstOutputLine(stdout, stderr)}
	}
	if models := parseAntigravityModelsOutput(stdout); models > 0 {
		return accountProbeResult{verdict: accountProbeOK, models: models}
	}
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
	}
	if timedOut {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
	}
	return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
}

// parseMuseUsageOutput classifies `muse usage --json`. A signed-out Muse
// exits non-zero with "muse usage: not logged in: run `muse login` first";
// a signed-in account prints one JSON object describing the subscription
// allowance. Exact auth failure text wins over exit status because the
// launcher wraps the binary and propagates its exit code.
func parseMuseUsageOutput(stdout, stderr string) accountProbeVerdict {
	combined := stdout + "\n" + stderr
	if outputMentionsAuthFailure(combined) {
		return accountProbeNotLoggedIn
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return accountProbeUnavailable
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil || len(payload) == 0 {
		return accountProbeUnavailable
	}
	return accountProbeOK
}

// probeMuseAccount checks Meta Muse Code account availability via
// `muse usage --json` (no model turn, network request through the daemon's
// proxy env). Logged-out or unavailable accounts stay offline instead of
// being advertised as online and failing every task.
func probeMuseAccount(parent context.Context, executablePath string) accountProbeResult {
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "context canceled"}
	}
	stdout, stderr, runErr, timedOut := runAccountProbeCommand(parent, executablePath, museAccountProbeTimeout, "usage", "--json")
	switch parseMuseUsageOutput(stdout, stderr) {
	case accountProbeOK:
		return accountProbeResult{verdict: accountProbeOK}
	case accountProbeNotLoggedIn:
		return accountProbeResult{verdict: accountProbeNotLoggedIn, detail: firstOutputLine(stdout, stderr)}
	}
	if parent.Err() != nil {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: "attempt canceled"}
	}
	if timedOut {
		return accountProbeResult{verdict: accountProbeUnavailable, detail: errAccountProbeTimeout.Error()}
	}
	return accountProbeResult{verdict: accountProbeUnavailable, detail: dshProbeDiagnostic(runErr, []byte(stdout), []byte(stderr))}
}
