package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Active rate-limit probing for agent CLIs (MUL-11464).
//
// Alongside passive observations emitted during Claude Code and Codex tasks,
// the daemon periodically probes CLIs that expose an official, read-only local
// quota interface (Codex app-server `account/rateLimits/read`, Antigravity
// `agy usage --output-format json`, and Grok `grok usage --json`).
//
// Safety invariants:
//   - Official CLI-only: never reads local OAuth token files or OS keychains,
//     never spoofs CLI headers, and never calls undocumented internal web APIs.
//     Each prober invokes the runtime's own configured CLI binary and lets the
//     CLI handle its own authentication. Exceptions: DeepSeek Harness (dsh) has
//     no read-only usage CLI, so its prober reads DSH's own configured account
//     credential file (~/.dsh/.credentials.yaml) and calls the same account
//     summary / usage endpoints the DSH desktop client uses. Doubao's CLI also
//     exposes no quota command, so its prober reads a session captured once by
//     the official browser login helper (DPAPI-sealed under ~/.multica) and
//     calls the same read-only subscription summary endpoint the official
//     Doubao page calls, direct (no proxy), with zero model prompts.
//   - Strictly bounded: every subprocess runs in an owned process tree with an
//     explicit timeout and stdout byte limit.
//   - Zero billed prompts: Antigravity requires >= 1.5.22 (`agy usage --output-format json`,
//     never `-p`), rejects truncated output (fail-closed on stdout overflow), and
//     permanently skips if any output envelope reports model-turn evidence; API-key
//     sessions skip cleanly.

// ErrRateLimitProbePermanentSkip tells the daemon to stop probing a runtime
// until the daemon restarts (for example, an older CLI build that lacks the
// non-interactive usage subcommand or an Antigravity build whose output cannot
// be proven turn-free).
var ErrRateLimitProbePermanentSkip = errors.New("rate limit probe unsupported for this runtime")

// errProbeOutputOverflow is returned when a probe subprocess writes more bytes
// to stdout than rateLimitProbeMaxBodyBytes, making it impossible to confirm
// that trailing safety markers were not truncated.
var errProbeOutputOverflow = errors.New("rate limit probe stdout exceeded limit")

const (
	rateLimitProbeMaxBodyBytes = 512 << 10
	codexRPCProbeTimeout       = 10 * time.Second
	antigravityVersionTimeout  = 5 * time.Second
	antigravityUsageTimeout    = 25 * time.Second
	// `grok usage --json` runs an authenticated network check and routinely takes
	// ~9-14s on this Windows host; 8s killed the probe before it could answer.
	grokUsageTimeout = 25 * time.Second
)

var rateLimitProbeProviders = map[string]bool{
	"codex":       true,
	"antigravity": true,
	"grok":        true,
	"dsh":         true,
	"doubao":      true,
	"workbuddy":   true,
}

// SupportsRateLimitProbe reports whether provider has an active official-CLI
// rate-limit prober the daemon can run periodically.
func SupportsRateLimitProbe(provider string) bool {
	return rateLimitProbeProviders[provider]
}

// ProbeRateLimits queries the current account quota/rate-limit snapshot for
// provider using cmd. Returning (nil, nil) means no quota applies or the CLI
// is not signed in with a subscription account (not an error).
func ProbeRateLimits(ctx context.Context, provider string, cmd Command) (*RateLimitSnapshot, error) {
	switch provider {
	case "codex":
		return probeCodexRateLimits(ctx, cmd)
	case "antigravity":
		return probeAntigravityRateLimits(ctx, cmd)
	case "grok":
		return probeGrokRateLimits(ctx, cmd)
	case "dsh":
		return probeDshRateLimits(ctx, cmd)
	case "doubao":
		return probeDoubaoRateLimits(ctx, cmd)
	case "workbuddy":
		return probeWorkBuddyRateLimits(ctx, cmd)
	default:
		return nil, nil
	}
}

func sortRateLimitWindows(windows []RateLimitWindow) {
	sort.SliceStable(windows, func(i, j int) bool {
		a, b := windows[i], windows[j]
		if rateLimitWindowOrder[a.Kind] != rateLimitWindowOrder[b.Kind] {
			return rateLimitWindowOrder[a.Kind] < rateLimitWindowOrder[b.Kind]
		}
		if a.WindowMinutes != b.WindowMinutes {
			return a.WindowMinutes < b.WindowMinutes
		}
		return a.Label < b.Label
	})
}

func clampPercent(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return &v
}

func parseFlexibleTimestamp(raw any) *time.Time {
	switch v := raw.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return nil
		}
		sec := int64(v)
		if v > 1e10 {
			t := time.UnixMilli(int64(v)).UTC()
			return &t
		}
		t := time.Unix(sec, 0).UTC()
		return &t
	case int64:
		if v <= 0 {
			return nil
		}
		if v > 1e10 {
			t := time.UnixMilli(v).UTC()
			return &t
		}
		t := time.Unix(v, 0).UTC()
		return &t
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		if n, err := strconv.ParseFloat(s, 64); err == nil && n > 0 {
			return parseFlexibleTimestamp(n)
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				u := t.UTC()
				if u.IsZero() || u.Unix() <= 0 {
					return nil
				}
				return &u
			}
		}
	}
	return nil
}

// prepareProbeCommand isolates a rate-limit probe in an empty temporary working
// directory (never the daemon's inherited HOME) and runs the same Unix mise shim
// pre-check + offline env used by detectCLIVersion so missing mise-managed tools
// never trigger an automatic download during background probing.
func prepareProbeCommand(ctx context.Context, cmd Command, defaultBin string) (Command, []string, func(), error) {
	if strings.TrimSpace(cmd.Path) == "" {
		cmd.Path = defaultBin
	}
	probeCmd, cleanup, err := cmd.withProbeDirectory()
	if err != nil {
		return cmd, nil, nil, err
	}
	miseEnv, err := probeCmd.miseVersionProbeEnv(ctx)
	if err != nil {
		cleanup()
		return cmd, nil, nil, err
	}
	return probeCmd, miseEnv, cleanup, nil
}

func runProbeCommand(ctx context.Context, timeout time.Duration, extraEnv []string, cmd Command, args ...string) ([]byte, []byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	proc := cmd.exec(cmdCtx, args...)
	var env []string
	if len(extraEnv) > 0 {
		// Append to proc.Environ() (not os.Environ()) so PWD matches proc.Dir
		// rather than leaking the daemon's inherited HOME.
		env = append(proc.Environ(), extraEnv...)
	}
	col, err := startCollector(proc, env)
	if err != nil {
		return nil, nil, err
	}
	col.stdout.mu.Lock()
	col.stdout.max = rateLimitProbeMaxBodyBytes
	col.stdout.mu.Unlock()

	finalize := func(runErr error) ([]byte, []byte, error) {
		out := col.stdout.snapshot()
		errOut := col.stderr.snapshot()
		overflowed := col.stdout.overflowed() || len(out) > rateLimitProbeMaxBodyBytes
		if len(out) > rateLimitProbeMaxBodyBytes {
			out = out[:rateLimitProbeMaxBodyBytes]
		}
		if overflowed {
			if runErr != nil {
				return out, errOut, fmt.Errorf("%w: %w", runErr, errProbeOutputOverflow)
			}
			return out, errOut, errProbeOutputOverflow
		}
		return out, errOut, runErr
	}

	select {
	case <-col.waitDone:
		col.awaitOutputAfterExit(cmdCtx, nil)
		col.finish()
		return finalize(col.waitErr)
	case <-cmdCtx.Done():
		col.finish()
		return finalize(cmdCtx.Err())
	}
}

// --- Codex (codex app-server JSON-RPC account/rateLimits/read) -------------

func probeCodexRateLimits(ctx context.Context, cmd Command) (*RateLimitSnapshot, error) {
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != "" {
		return nil, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, codexRPCProbeTimeout)
	defer cancel()

	probeCmd, miseEnv, cleanup, err := prepareProbeCommand(probeCtx, cmd, "codex")
	if err != nil {
		return nil, err
	}
	defer cleanup()

	proc := probeCmd.exec(probeCtx, "app-server")
	if len(miseEnv) > 0 {
		proc.Env = append(proc.Environ(), miseEnv...)
	}
	hideAgentWindow(proc)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}
	proc.Stdin = stdinR
	proc.Stdout = stdoutW
	// Leave Stderr nil so os/exec wires fd 2 directly to os.DevNull with no
	// extra pipe or io.Copy goroutine (io.Discard creates a pipe that blocks
	// proc.Wait() if a detached grandchild inherits stderr).
	proc.Stderr = nil

	if err := startOwnedProcessTree(proc, slog.Default()); err != nil {
		releaseProcessGroup(proc)
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	// Drop child ends immediately so parent never holds write end of stdout open.
	_ = stdinR.Close()
	_ = stdoutW.Close()

	// On context expiry/cancel, kill the full process tree and close the pipe
	// read end immediately so scanner.Scan() unblocks even if a descendant
	// inherited stdout.
	stopWatch := context.AfterFunc(probeCtx, func() {
		reapProcessTree(proc)
		_ = stdinW.Close()
		_ = stdoutR.Close()
	})
	defer func() {
		stopWatch()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		killOwnedProcessTree(proc)
	}()

	writeRPC := func(msg any) error {
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		_, err = stdinW.Write(append(b, '\n'))
		return err
	}
	if err := writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"clientInfo": map[string]any{"name": "multica", "version": "1.0.0"},
		},
	}); err != nil {
		if probeCtx.Err() != nil {
			return nil, probeCtx.Err()
		}
		return nil, err
	}

	scanner := bufio.NewScanner(stdoutR)
	scanner.Buffer(make([]byte, 0, 64<<10), rateLimitProbeMaxBodyBytes)
	sentRead := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var env struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &env); err != nil || env.ID == nil {
			continue
		}
		if *env.ID == 1 && !sentRead {
			if env.Error != nil {
				return nil, fmt.Errorf("codex initialize rpc error %d: %s", env.Error.Code, env.Error.Message)
			}
			sentRead = true
			_ = writeRPC(map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
			if err := writeRPC(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "account/rateLimits/read", "params": map[string]any{}}); err != nil {
				if probeCtx.Err() != nil {
					return nil, probeCtx.Err()
				}
				return nil, err
			}
			continue
		}
		if *env.ID == 2 {
			if env.Error != nil {
				// Method not found or unauthenticated/API-key account: skip cleanly.
				if env.Error.Code == -32601 || strings.Contains(strings.ToLower(env.Error.Message), "auth") || strings.Contains(strings.ToLower(env.Error.Message), "api key") {
					return nil, nil
				}
				return nil, fmt.Errorf("codex rateLimits/read rpc error %d: %s", env.Error.Code, env.Error.Message)
			}
			var resultMap map[string]any
			if err := json.Unmarshal(env.Result, &resultMap); err != nil {
				return nil, err
			}
			u, ok := parseCodexRateLimitsUpdated(resultMap)
			if !ok || len(u.windows) == 0 {
				return nil, nil
			}
			sortRateLimitWindows(u.windows)
			return &RateLimitSnapshot{
				PlanType:   u.planType,
				Status:     u.status,
				Windows:    u.windows,
				Credits:    u.credits,
				ObservedAt: time.Now().UTC(),
			}, nil
		}
	}
	if probeCtx.Err() != nil {
		return nil, probeCtx.Err()
	}
	return nil, scanner.Err()
}

// --- Antigravity (agy usage --output-format json) --------------------------

var semverExtractRe = regexp.MustCompile(`\b(\d+)\.(\d+)\.(\d+)\b`)

func parseSemverTriple(raw string) (major, minor, patch int, ok bool) {
	m := semverExtractRe.FindStringSubmatch(raw)
	if len(m) != 4 {
		return 0, 0, 0, false
	}
	a, err1 := strconv.Atoi(m[1])
	b, err2 := strconv.Atoi(m[2])
	c, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return a, b, c, true
}

func semverAtLeast(raw string, minMajor, minMinor, minPatch int) bool {
	a, b, c, ok := parseSemverTriple(raw)
	if !ok {
		return false
	}
	if a != minMajor {
		return a > minMajor
	}
	if b != minMinor {
		return b > minMinor
	}
	return c >= minPatch
}

type antigravityRawBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         any      `json:"reset_time"`
	Disabled          bool     `json:"disabled"`
}

type antigravityRawGroup struct {
	Name    string                 `json:"name"`
	Buckets []antigravityRawBucket `json:"buckets"`
}

type antigravityEnvelope struct {
	Status         string `json:"status"`
	NumTurns       int    `json:"num_turns"`
	ConversationID string `json:"conversation_id"`
	DeniedActions  []any  `json:"denied_actions"`
	Command        *struct {
		Name string `json:"name"`
		Data *struct {
			Groups []antigravityRawGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

func antigravityWindowKindAndMinutes(window string) (string, int64) {
	w := strings.ToLower(strings.TrimSpace(window))
	switch {
	case w == "5h" || w == "5_hour" || w == "five_hour" || w == "session":
		return RateLimitWindowSession, sessionWindowMinutes
	case w == "weekly" || w == "7d" || w == "7_day" || w == "seven_day" || w == "week":
		return RateLimitWindowWeekly, weeklyWindowMinutes
	case w == "monthly" || w == "30d" || w == "month":
		return RateLimitWindowMonthly, monthlyWindowMinutes
	default:
		return RateLimitWindowOther, 0
	}
}

func isAntigravityEnvelope(env antigravityEnvelope) bool {
	return env.Status != "" || env.NumTurns > 0 || strings.TrimSpace(env.ConversationID) != "" || len(env.DeniedActions) > 0 || env.Command != nil
}

func decodeAntigravityEnvelopes(stdout []byte) []antigravityEnvelope {
	var out []antigravityEnvelope
	rest := stdout
	for len(rest) > 0 {
		idx := bytes.IndexByte(rest, '{')
		if idx < 0 {
			break
		}
		rest = rest[idx:]
		dec := json.NewDecoder(bytes.NewReader(rest))
		var env antigravityEnvelope
		if err := dec.Decode(&env); err == nil {
			if isAntigravityEnvelope(env) {
				out = append(out, env)
			}
			consumed := int(dec.InputOffset())
			if consumed <= 0 {
				consumed = 1
			}
			rest = rest[consumed:]
			continue
		}
		rest = rest[1:]
	}
	return out
}

func parseAntigravityUsageStdout(stdout []byte, now time.Time) (*RateLimitSnapshot, bool, error) {
	envelopes := decodeAntigravityEnvelopes(stdout)
	// Safety guard: inspect the entire output first. If ANY envelope indicates
	// agy ran a billed model turn, reject the snapshot and signal permanent skip
	// even if an earlier line contained usage data.
	for _, env := range envelopes {
		if env.NumTurns > 0 || strings.TrimSpace(env.ConversationID) != "" || len(env.DeniedActions) > 0 {
			return nil, true, nil
		}
	}
	for _, env := range envelopes {
		if env.Status != "SUCCESS" || env.Command == nil || env.Command.Name != "usage" || env.Command.Data == nil {
			continue
		}
		var windows []RateLimitWindow
		for _, g := range env.Command.Data.Groups {
			groupName := strings.TrimSpace(g.Name)
			if groupName == "" {
				continue
			}
			var enabled []antigravityRawBucket
			for _, b := range g.Buckets {
				if !b.Disabled && strings.TrimSpace(b.ID) != "" && b.RemainingFraction != nil {
					enabled = append(enabled, b)
				}
			}
			for _, b := range enabled {
				used := clampPercent((1 - *b.RemainingFraction) * 100)
				if used == nil {
					continue
				}
				kind, mins := antigravityWindowKindAndMinutes(b.Window)
				label := groupName
				bucketName := strings.TrimSpace(b.Name)
				hasBucket := len(enabled) > 1 && bucketName != ""
				if hasBucket {
					label = groupName + " · " + bucketName
				}
				if len(label) > 64 {
					label = strings.TrimSpace(truncateUTF8(label, 64))
					if hasBucket && label == groupName+" ·" {
						label = groupName
					}
				}
				status := RateLimitStatusAllowed
				if *used >= 100 {
					status = RateLimitStatusRejected
				} else if *used >= 70 {
					status = RateLimitStatusWarning
				}
				windows = append(windows, RateLimitWindow{
					Kind:          kind,
					Label:         label,
					UsedPercent:   used,
					WindowMinutes: mins,
					ResetsAt:      parseFlexibleTimestamp(b.ResetTime),
					Status:        status,
				})
			}
		}
		if len(windows) == 0 {
			return nil, false, nil
		}
		sortRateLimitWindows(windows)
		return &RateLimitSnapshot{
			Windows:    windows,
			ObservedAt: now.UTC(),
		}, false, nil
	}
	return nil, false, nil
}

func probeAntigravityRateLimits(ctx context.Context, cmd Command) (*RateLimitSnapshot, error) {
	probeCtx, cancel := context.WithTimeout(ctx, antigravityVersionTimeout+antigravityUsageTimeout)
	defer cancel()
	probeCmd, miseEnv, cleanup, err := prepareProbeCommand(probeCtx, cmd, "agy")
	if err != nil {
		return nil, err
	}
	defer cleanup()

	baseEnv := append(os.Environ(), miseEnv...)
	env := append(antigravityMissingDefaults(baseEnv), miseEnv...)
	verOut, _, err := runProbeCommand(probeCtx, antigravityVersionTimeout, env, probeCmd, "--version")
	if err != nil {
		return nil, err
	}
	verStr := strings.TrimSpace(string(verOut))
	// Require >= 1.5.22 so background probing only ever uses the dedicated
	// read-only `agy usage` subcommand and never risks sending `-p /usage` as a
	// billed prompt when a wrapper or config disables slash commands.
	if !semverAtLeast(verStr, 1, 5, 22) {
		return nil, ErrRateLimitProbePermanentSkip
	}
	stdout, _, err := runProbeCommand(probeCtx, antigravityUsageTimeout, env, probeCmd, "usage", "--output-format", "json")
	if errors.Is(err, errProbeOutputOverflow) {
		// Stdout was truncated, so trailing billed-turn evidence may have been
		// dropped. Fail closed: discard any partial snapshot and permanently
		// skip further automatic retries.
		return nil, ErrRateLimitProbePermanentSkip
	}
	snap, ranTurn, parseErr := parseAntigravityUsageStdout(stdout, time.Now())
	if ranTurn {
		return nil, ErrRateLimitProbePermanentSkip
	}
	if parseErr != nil {
		return nil, parseErr
	}
	if snap != nil {
		return snap, nil
	}
	return nil, err
}

// --- Grok CLI (grok usage --json) ------------------------------------------

type grokCLIUsageResponse struct {
	Status      string   `json:"status"`
	Plan        string   `json:"plan"`
	Period      string   `json:"period"`
	UsedPercent *float64 `json:"usedPercent"`
	ResetsAt    any      `json:"resetsAt"`
}

func parseGrokUsageStdout(stdout []byte, now time.Time) (*RateLimitSnapshot, error) {
	// The official CLI pretty-prints this JSON across multiple lines (and may
	// emit log lines around it), so scan for a decodable JSON object rather than
	// assuming the whole response sits on one line.
	for i := 0; i < len(stdout); i++ {
		if stdout[i] != '{' {
			continue
		}
		dec := json.NewDecoder(bytes.NewReader(stdout[i:]))
		var resp grokCLIUsageResponse
		if err := dec.Decode(&resp); err != nil || resp.Status != "ok" || resp.UsedPercent == nil {
			continue
		}
		pct := clampPercent(*resp.UsedPercent)
		if pct == nil {
			continue
		}
		kind := RateLimitWindowMonthly
		mins := int64(monthlyWindowMinutes)
		period := strings.ToLower(strings.TrimSpace(resp.Period))
		if strings.Contains(period, "week") || period == "7d" {
			kind = RateLimitWindowWeekly
			mins = weeklyWindowMinutes
		} else if strings.Contains(period, "hour") || strings.Contains(period, "session") || period == "5h" {
			kind = RateLimitWindowSession
			mins = sessionWindowMinutes
		}
		return &RateLimitSnapshot{
			PlanType: strings.TrimSpace(resp.Plan),
			Windows: []RateLimitWindow{{
				Kind:          kind,
				UsedPercent:   pct,
				WindowMinutes: mins,
				ResetsAt:      parseFlexibleTimestamp(resp.ResetsAt),
			}},
			ObservedAt: now.UTC(),
		}, nil
	}
	return nil, nil
}

func probeGrokRateLimits(ctx context.Context, cmd Command) (*RateLimitSnapshot, error) {
	probeCtx, cancel := context.WithTimeout(ctx, grokUsageTimeout)
	defer cancel()
	probeCmd, miseEnv, cleanup, err := prepareProbeCommand(probeCtx, cmd, "grok")
	if err != nil {
		return nil, err
	}
	defer cleanup()

	stdout, stderr, err := runProbeCommand(probeCtx, grokUsageTimeout, miseEnv, probeCmd, "usage", "--json")
	if err != nil {
		msg := strings.ToLower(string(stderr) + " " + string(stdout))
		if strings.Contains(msg, "unknown command") || strings.Contains(msg, "unrecognized subcommand") {
			return nil, ErrRateLimitProbePermanentSkip
		}
		return nil, nil
	}
	return parseGrokUsageStdout(stdout, time.Now())
}

// --- DeepSeek Harness (pay-as-you-go account balance + today's spend) -------

const (
	dshPlatformBaseURL     = "https://platform.deepseek.com"
	dshAccountSummaryPath  = "/api/v0/users/get_user_summary"
	dshTodayCostPath       = "/api/v0/usage/by_api_key/cost"
	dshProbeTimeout        = 12 * time.Second
	dshProbeClientPlatform = "desktop-win"
	dshProbeClientVersion  = "0.4.0-rc.1"
	dshProbeClientLocale   = "zh_CN"
	// The DeepSeek platform edge answers 429 to Go/curl default user agents;
	// the DSH desktop client is Electron, so present a matching browser UA.
	dshProbeUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

type dshCredentialsFile struct {
	Records map[string]struct {
		Payload map[string]any `yaml:"payload"`
	} `yaml:"records"`
}

func dshCredentialsPath() string {
	dshHome := strings.TrimSpace(os.Getenv("DSH_HOME"))
	if dshHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dshHome = filepath.Join(home, ".dsh")
	}
	return filepath.Join(dshHome, ".credentials.yaml")
}

// readDshAccountToken returns the token DSH stores for the DeepSeek account
// platform. A missing file or record means "not signed in" (empty string, no
// error), which the caller treats as no balance to report.
func readDshAccountToken() (string, error) {
	path := dshCredentialsPath()
	if path == "" {
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var creds dshCredentialsFile
	if err := yaml.Unmarshal(data, &creds); err != nil {
		return "", err
	}
	record, ok := creds.Records["deepseek-account-platform/default"]
	if !ok || record.Payload == nil {
		return "", nil
	}
	token, _ := record.Payload["token"].(string)
	return strings.TrimSpace(token), nil
}

type dshWallet struct {
	Currency string `json:"currency"`
	Balance  string `json:"balance"`
	Amount   string `json:"amount"`
}

type dshSummaryResponse struct {
	Code int `json:"code"`
	Data struct {
		BizCode int `json:"biz_code"`
		BizData struct {
			NormalWallets []dshWallet `json:"normal_wallets"`
			BonusWallets  []dshWallet `json:"bonus_wallets"`
		} `json:"biz_data"`
	} `json:"data"`
}

type dshCostResponse struct {
	Code int `json:"code"`
	Data struct {
		BizCode int `json:"biz_code"`
		BizData struct {
			Data []struct {
				Currency string `json:"currency"`
				Series   []struct {
					Buckets []struct {
						Time int64  `json:"time"`
						Cost string `json:"cost"`
					} `json:"buckets"`
				} `json:"series"`
			} `json:"data"`
		} `json:"biz_data"`
	} `json:"data"`
}

func dshPlatformRequest(ctx context.Context, client *http.Client, token, endpoint string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", dshProbeUserAgent)
	req.Header.Set("x-dsh-auth-token", token)
	req.Header.Set("x-client-platform", dshProbeClientPlatform)
	req.Header.Set("x-client-version", dshProbeClientVersion)
	req.Header.Set("x-client-locale", dshProbeClientLocale)
	_, offset := time.Now().Zone()
	req.Header.Set("x-client-timezone-offset", strconv.Itoa(-offset))
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, rateLimitProbeMaxBodyBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if len(body) > rateLimitProbeMaxBodyBytes {
		return nil, resp.StatusCode, errProbeOutputOverflow
	}
	return body, resp.StatusCode, nil
}

func dshWalletSum(wallets []dshWallet) (float64, string) {
	byCurrency := make(map[string]float64)
	var order []string
	for _, w := range wallets {
		v, err := strconv.ParseFloat(strings.TrimSpace(w.Balance), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			if amt, err2 := strconv.ParseFloat(strings.TrimSpace(w.Amount), 64); err2 == nil && !math.IsNaN(amt) && !math.IsInf(amt, 0) {
				v = amt
			} else {
				continue
			}
		}
		cur := strings.ToUpper(strings.TrimSpace(w.Currency))
		if cur == "" {
			cur = "CNY"
		}
		if _, seen := byCurrency[cur]; !seen {
			order = append(order, cur)
		}
		byCurrency[cur] += v
	}
	if sum, ok := byCurrency["CNY"]; ok {
		return sum, "CNY"
	}
	if len(order) == 0 {
		return 0, "CNY"
	}
	return byCurrency[order[0]], order[0]
}

func dshParseSummary(body []byte) (float64, string, error) {
	var resp dshSummaryResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, "", err
	}
	if resp.Code != 0 || resp.Data.BizCode != 0 {
		return 0, "", fmt.Errorf("deepseek account summary rejected: code=%d biz_code=%d", resp.Code, resp.Data.BizCode)
	}
	normal, normalCur := dshWalletSum(resp.Data.BizData.NormalWallets)
	bonus, bonusCur := dshWalletSum(resp.Data.BizData.BonusWallets)
	cur := normalCur
	if cur == "" {
		cur = bonusCur
	}
	return normal + bonus, cur, nil
}

func dshParseTodayCost(body []byte) (float64, error) {
	var resp dshCostResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return 0, err
	}
	if resp.Code != 0 || resp.Data.BizCode != 0 {
		return 0, fmt.Errorf("deepseek cost query rejected: code=%d biz_code=%d", resp.Code, resp.Data.BizCode)
	}
	byCurrency := make(map[string]float64)
	var order []string
	for _, group := range resp.Data.BizData.Data {
		cur := strings.ToUpper(strings.TrimSpace(group.Currency))
		if cur == "" {
			cur = "CNY"
		}
		var total float64
		for _, series := range group.Series {
			for _, bucket := range series.Buckets {
				v, err := strconv.ParseFloat(strings.TrimSpace(bucket.Cost), 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
					continue
				}
				total += v
			}
		}
		if _, seen := byCurrency[cur]; !seen {
			order = append(order, cur)
		}
		byCurrency[cur] += total
	}
	if sum, ok := byCurrency["CNY"]; ok {
		return sum, nil
	}
	if len(order) == 0 {
		return 0, nil
	}
	return byCurrency[order[0]], nil
}

func formatDshMoney(currency string, v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return ""
	}
	symbol := ""
	switch strings.ToUpper(currency) {
	case "", "CNY", "RMB":
		symbol = "¥"
	default:
		symbol = strings.ToUpper(currency) + " "
	}
	return fmt.Sprintf("%s%.2f", symbol, v)
}

type dshDailyTotalRecord struct {
	Date       string  `json:"date"`
	Currency   string  `json:"currency"`
	Total      float64 `json:"total"`
	CapturedAt string  `json:"captured_at"`
}

type dshDailyTotalState struct {
	Accounts map[string]dshDailyTotalRecord `json:"accounts"`
}

func dshDailyTotalStatePath() string {
	if p := strings.TrimSpace(os.Getenv("MULTICA_DSH_DAILY_TOTAL_FILE")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".multica", "dsh-daily-total.json")
}

// dshAccountStateKey derives a stable non-secret identifier for the signed-in
// account so switching DSH accounts never reuses another account's daily total.
func dshAccountStateKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", sum[:8])
}

func loadDshDailyTotalState(path string) dshDailyTotalState {
	state := dshDailyTotalState{Accounts: make(map[string]dshDailyTotalRecord)}
	if path == "" {
		return state
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	var loaded dshDailyTotalState
	if err := json.Unmarshal(data, &loaded); err != nil || loaded.Accounts == nil {
		return state
	}
	return loaded
}

func saveDshDailyTotalState(path string, state dshDailyTotalState) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// resolveDshDailyTotal returns the local-day total quota baseline. The first
// probe of each local day captures the starting balance (today's 00:00 wallet
// balance); later probes on the same day reuse that value even if the wallet
// balance moves due to spending or a top-up. If the daemon was not running at
// midnight, the first probe of the day backfills the starting balance as
// current balance + today's spend.
func resolveDshDailyTotal(path, accountKey, currency string, balance, todayUsed float64, costOK bool, now time.Time) float64 {
	date := now.Format("2006-01-02")
	state := loadDshDailyTotalState(path)
	if rec, ok := state.Accounts[accountKey]; ok && rec.Date == date && strings.EqualFold(rec.Currency, currency) && rec.Total >= 0 {
		return rec.Total
	}
	total := balance
	if total < 0 {
		total = 0
	}
	if costOK {
		total = balance + todayUsed
		if total < 0 {
			total = 0
		}
		state.Accounts[accountKey] = dshDailyTotalRecord{
			Date:       date,
			Currency:   currency,
			Total:      total,
			CapturedAt: now.Format(time.RFC3339),
		}
		if err := saveDshDailyTotalState(path, state); err != nil {
			slog.Warn("save dsh daily total failed", "error", err)
		}
	}
	return total
}

// probeDshRateLimits reports the DeepSeek account wallet balance and today's
// spend. DSH's balance is prepaid with no fixed cap, so:
//   - credits.balance is the current remaining wallet balance;
//   - credits.today_total is the local-day total quota captured from the first
//     balance fetch of the day (the 00:00 starting balance), held stable all day;
//   - credits.today_used is today's spend;
//   - one "今日额度" window carries the used share so the existing quota bar
//     shows the remaining percentage like the Codex windows.
func probeDshRateLimits(ctx context.Context, cmd Command) (*RateLimitSnapshot, error) {
	token, err := readDshAccountToken()
	if err != nil || token == "" {
		return nil, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, dshProbeTimeout)
	defer cancel()
	client := &http.Client{Timeout: dshProbeTimeout, Transport: &http.Transport{Proxy: nil}}

	summaryBody, status, err := dshPlatformRequest(probeCtx, client, token, dshPlatformBaseURL+dshAccountSummaryPath)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("deepseek account summary http %d", status)
	}
	balance, currency, err := dshParseSummary(summaryBody)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	loc := now.Location()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	dayEnd := dayStart.AddDate(0, 0, 1)
	_, offset := now.Zone()
	costURL := fmt.Sprintf("%s%s?start=%d&end=%d&tz=%d",
		dshPlatformBaseURL, dshTodayCostPath, dayStart.Unix(), dayEnd.Unix(), offset)
	todayUsed := 0.0
	costOK := false
	costBody, costStatus, costErr := dshPlatformRequest(probeCtx, client, token, costURL)
	if costErr == nil && costStatus >= 200 && costStatus < 300 {
		if parsed, parseErr := dshParseTodayCost(costBody); parseErr == nil {
			todayUsed = parsed
			costOK = true
		}
	}
	if todayUsed < 0 {
		todayUsed = 0
	}

	total := resolveDshDailyTotal(
		dshDailyTotalStatePath(),
		dshAccountStateKey(token),
		currency,
		balance,
		todayUsed,
		costOK,
		now,
	)
	usedPct := 0.0
	if total > 0 {
		usedPct = todayUsed / total * 100
	}
	used := clampPercent(usedPct)
	if used == nil {
		used = new(float64)
	}
	statusKey := RateLimitStatusAllowed
	if *used >= 100 {
		statusKey = RateLimitStatusRejected
	} else if *used >= 70 {
		statusKey = RateLimitStatusWarning
	}
	windows := []RateLimitWindow{{
		Kind:          RateLimitWindowOther,
		Label:         "今日额度",
		UsedPercent:   used,
		WindowMinutes: 0,
		// DeepSeek is pay-as-you-go: there is no quota cap and no reset time.
		// The daily cost query resets at local midnight, but the bar is only
		// today's spend against the daily total quota, so no resets_at is reported.
		Status: statusKey,
	}}
	credits := &RateLimitCredits{
		HasCredits: true,
		Unlimited:  false,
		Balance:    formatDshMoney(currency, balance),
		TodayUsed:  formatDshMoney(currency, todayUsed),
		TodayTotal: formatDshMoney(currency, total),
	}
	return &RateLimitSnapshot{
		Windows:    windows,
		Credits:    credits,
		ObservedAt: time.Now().UTC(),
	}, nil
}
