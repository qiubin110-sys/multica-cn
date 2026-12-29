package daemon

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/internal/vpnconfig"
	"github.com/multica-ai/multica/server/pkg/httptransport"
)

// vpnGateState keeps the "overseas agent CLIs are only online while the VPN is
// up and their upstream is actually reachable through it" rule for this host.
//
// Rules (set by the operator of this deployment):
//   - Providers listed in MULTICA_VPN_GATE_PROVIDERS (default codex, grok,
//     antigravity, muse) must be reported OFFLINE in Multica whenever the local
//     VPN listener configured in Settings → VPN Proxy is not accepting
//     connections — regardless of whether the daemon/CLI itself is alive.
//   - After the VPN comes up, the daemon runs up to TWO egress probe rounds per
//     provider through the configured local HTTP proxy: the first after MULTICA_VPN_PROBE_DELAY
//     (5s by default) and, for providers that did not pass, a second one
//     MULTICA_VPN_PROBE_RETRY_DELAY later (5s by default → at +10s). A provider
//     whose upstream answers through the proxy becomes online; the rest stay
//     offline until the VPN is toggled again. If the first round passes every
//     provider, the second round is skipped.
//   - When the VPN goes away, gated runtimes are deregistered (offline) again.
//
// The gate lives entirely on the daemon side: blocked providers are hidden
// from the availability set, so every registration path (initial register,
// discovery convergence, version refresh, workspace sync) skips them, and
// late register responses are rejected the same way a demoted provider is.
type vpnGateState struct {
	mu      sync.Mutex
	inited  bool
	enabled bool
	scheme  string
	host    string
	port    int
	// configLoaded/config mirror the machine-local vpn.json last applied so
	// the gate loop can hot-reload Settings → VPN Proxy changes without a
	// daemon restart.
	configLoaded bool
	config       vpnconfig.Config
	// providers is the gated set, in config order.
	providers []string
	// probeDelay is how long after the VPN comes up the first probe round runs.
	// probeRetryDelay is the gap before the second (retry) round for providers
	// that did not pass the first one.
	probeDelay      time.Duration
	probeRetryDelay time.Duration
	// targets maps provider -> upstream URLs probed through the proxy.
	targets map[string][]string
	// startupUp records whether the VPN listener was up when the daemon
	// started (arming the one-shot probe immediately after start).
	startupUp bool

	// blockedSnapshot is the lock-free read view: provider -> true means the
	// provider is currently forced offline. nil = gate disabled.
	blockedSnapshot atomic.Pointer[map[string]bool]
}

func vpnGateEnvFlag(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func vpnGateDefaultTargets() map[string][]string {
	return map[string][]string{
		// OpenAI — Codex CLI (ChatGPT backend and API).
		"codex": {"https://api.openai.com/v1/models", "https://chatgpt.com/"},
		// xAI — Grok CLI.
		"grok": {"https://api.x.ai/v1/models", "https://grok.com/"},
		// Google — Antigravity CLI (Gemini Code Assist / Antigravity backend).
		"antigravity": {
			"https://cloudcode-pa.googleapis.com/",
			"https://daily-cloudcode-pa.googleapis.com/",
			"https://www.google.com/generate_204",
		},
		// Meta — Muse Code (Meta API channel manifest and OIDC login).
		"muse": {
			"https://api.meta.ai/muse-code/channels/muse-stable",
			"https://auth.meta.com/",
		},
	}
}

// ensureInit loads the gate configuration once. A machine-local vpn.json
// written from Settings → VPN Proxy takes precedence over the legacy
// MULTICA_VPN_* environment variables; the env vars remain a fallback for
// deployments without a config file.
func (g *vpnGateState) ensureInit(logger func(format string, args ...any)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inited {
		return
	}
	g.inited = true
	g.scheme = ""
	g.host = ""
	g.port = 0
	rawProviders := strings.TrimSpace(os.Getenv("MULTICA_VPN_GATE_PROVIDERS"))
	if rawProviders == "" {
		rawProviders = "codex,grok,antigravity,muse"
	}
	seen := map[string]struct{}{}
	for _, p := range strings.Split(rawProviders, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		g.providers = append(g.providers, p)
	}
	g.probeDelay = 5 * time.Second
	if v := strings.TrimSpace(os.Getenv("MULTICA_VPN_PROBE_DELAY")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			g.probeDelay = d
		}
	}
	g.probeRetryDelay = 5 * time.Second
	if v := strings.TrimSpace(os.Getenv("MULTICA_VPN_PROBE_RETRY_DELAY")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			g.probeRetryDelay = d
		}
	}
	g.targets = vpnGateDefaultTargets()

	if cfg, exists, err := vpnconfig.Load(); err == nil && exists {
		g.configLoaded = true
		g.config = cfg
		if ep, parseErr := vpnconfig.ParseProxy(cfg.ProxyURL); parseErr == nil {
			g.enabled = cfg.Enabled
			g.scheme = ep.Scheme
			g.host = ep.Host
			g.port = ep.Port
		} else if cfg.Enabled && logger != nil {
			logger("vpn gate: local VPN proxy URL is missing or invalid; gate disabled",
				"config", vpnconfig.Path(), "error", parseErr)
		}
	} else {
		if err != nil && logger != nil {
			logger("vpn gate: unreadable local VPN config ignored", "config", vpnconfig.Path(), "error", err)
		}
		if vpnGateEnvFlag("MULTICA_VPN_GATE") {
			if raw := strings.TrimSpace(os.Getenv("MULTICA_VPN_PROXY_URL")); raw != "" {
				if ep, parseErr := vpnconfig.ParseProxy(raw); parseErr == nil {
					g.enabled = true
					g.scheme = ep.Scheme
					g.host = ep.Host
					g.port = ep.Port
				} else if logger != nil {
					logger("vpn gate: MULTICA_VPN_PROXY_URL is invalid; gate disabled", "error", parseErr)
				}
			} else if v := strings.TrimSpace(os.Getenv("MULTICA_VPN_PORT")); v != "" {
				if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 65536 {
					host := strings.TrimSpace(os.Getenv("MULTICA_VPN_HOST"))
					if host == "" {
						host = "127.0.0.1"
					}
					scheme := strings.TrimSpace(os.Getenv("MULTICA_VPN_SCHEME"))
					if scheme == "" {
						scheme = "http"
					}
					g.enabled = true
					g.scheme = scheme
					g.host = host
					g.port = n
				}
			}
		}
	}
	if !g.enabled {
		g.blockedSnapshot.Store(nil)
		return
	}
	// Everything starts blocked: a fresh daemon process must always wait for
	// its own probe (or for the VPN to come up) before gated providers go online.
	snap := make(map[string]bool, len(g.providers))
	for _, p := range g.providers {
		snap[p] = true
	}
	g.blockedSnapshot.Store(&snap)
	if logger != nil {
		logger("vpn gate enabled: gated providers stay offline until VPN proxy is up and the egress probe passes",
			"proxy", net.JoinHostPort(g.host, strconv.Itoa(g.port)), "scheme", g.scheme,
			"providers", g.providers,
			"first_probe_in", g.probeDelay.String(), "second_probe_at", (g.probeDelay + g.probeRetryDelay).String())
	}
}

// reloadConfig re-reads the local VPN config file and applies changes. It
// reports whether the file changed, whether the gate endpoint/enabled state
// changed (so the loop must re-arm), and the previous enabled state.
func (g *vpnGateState) reloadConfig() (changed bool, gateChanged bool, wasEnabled bool, err error) {
	cfg, exists, loadErr := vpnconfig.Load()
	if loadErr != nil {
		return false, false, g.isEnabled(), loadErr
	}
	if !exists {
		return false, false, g.isEnabled(), nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.configLoaded && g.config == cfg {
		return false, false, g.enabled, nil
	}
	wasEnabled = g.enabled
	g.configLoaded = true
	g.config = cfg
	ep, parseErr := vpnconfig.ParseProxy(cfg.ProxyURL)
	if parseErr != nil {
		// Missing/invalid proxy URL means the gate cannot function: cool the
		// gate down instead of keeping a stale endpoint active.
		g.enabled = false
		g.scheme = ""
		g.host = ""
		g.port = 0
		g.blockedSnapshot.Store(nil)
		return true, wasEnabled, wasEnabled, parseErr
	}
	endpointChanged := g.host != ep.Host || g.port != ep.Port || g.scheme != ep.Scheme
	g.enabled = cfg.Enabled
	g.scheme = ep.Scheme
	g.host = ep.Host
	g.port = ep.Port
	if !g.enabled {
		g.blockedSnapshot.Store(nil)
	} else if !wasEnabled || endpointChanged || g.blockedSnapshot.Load() == nil {
		snap := make(map[string]bool, len(g.providers))
		for _, p := range g.providers {
			snap[p] = true
		}
		g.blockedSnapshot.Store(&snap)
	}
	gateChanged = wasEnabled != g.enabled || endpointChanged
	return true, gateChanged, wasEnabled, nil
}

func (g *vpnGateState) isEnabled() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.enabled
}

func (g *vpnGateState) gatedProviders() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, len(g.providers))
	copy(out, g.providers)
	return out
}

func (g *vpnGateState) delay() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.probeDelay
}

func (g *vpnGateState) retryDelay() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.probeRetryDelay
}

func (g *vpnGateState) proxyPort() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.port
}

func (g *vpnGateState) proxyEndpoint() (scheme, host string, port int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.scheme, g.host, g.port
}

func (g *vpnGateState) proxyURL() *url.URL {
	scheme, host, port := g.proxyEndpoint()
	if scheme == "" || host == "" || port <= 0 {
		return nil
	}
	return &url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}
}

// isBlocked reports whether provider is currently forced offline by the gate.
// Lock-free: safe to call while holding d.mu.
func (g *vpnGateState) isBlocked(provider string) bool {
	snap := g.blockedSnapshot.Load()
	if snap == nil {
		return false
	}
	return (*snap)[provider]
}

// anyUnblocked reports whether at least one gated provider is currently allowed
// online.
func (g *vpnGateState) anyUnblocked() bool {
	snap := g.blockedSnapshot.Load()
	if snap == nil {
		return false
	}
	for _, blocked := range *snap {
		if !blocked {
			return true
		}
	}
	return false
}

// anyBlocked reports whether at least one gated provider is currently forced
// offline. False when the gate is disabled (nil snapshot). Lock-free.
func (g *vpnGateState) anyBlocked() bool {
	snap := g.blockedSnapshot.Load()
	if snap == nil {
		return false
	}
	for _, blocked := range *snap {
		if blocked {
			return true
		}
	}
	return false
}

// blockAll forces every gated provider offline. It reports whether anything
// changed (i.e. some provider was previously allowed online).
func (g *vpnGateState) blockAll() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return false
	}
	old := g.blockedSnapshot.Load()
	changed := false
	snap := make(map[string]bool, len(g.providers))
	for _, p := range g.providers {
		snap[p] = true
		if old == nil || !(*old)[p] {
			changed = true
		}
	}
	g.blockedSnapshot.Store(&snap)
	return changed
}

// applyProbeResult stores which providers stay blocked after an egress probe
// round. reachable is cumulative across rounds: any provider already marked
// reachable stays unblocked. It reports every currently reachable gated
// provider (so the caller can kick discovery to register them).
func (g *vpnGateState) applyProbeResult(reachable map[string]bool) (unblocked []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return nil
	}
	snap := make(map[string]bool, len(g.providers))
	for _, p := range g.providers {
		if reachable[p] {
			snap[p] = false
			unblocked = append(unblocked, p)
		} else {
			snap[p] = true
		}
	}
	g.blockedSnapshot.Store(&snap)
	return unblocked
}

func vpnPortUp(host string, port int) bool {
	if host == "" || port <= 0 || port >= 65536 {
		return false
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 400*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (g *vpnGateState) portUp() bool {
	_, host, port := g.proxyEndpoint()
	return vpnPortUp(host, port)
}

// startupWasUp reports whether the VPN listener was up when the daemon started.
func (g *vpnGateState) startupWasUp() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.startupUp
}

// probeTargetViaProxy issues one GET for target through the local HTTP proxy.
// Any HTTP response (including 4xx/5xx) counts as reachable: it proves DNS+TLS+
// request path through the proxy works; only transport-level failures fail.
func probeTargetViaProxy(ctx context.Context, proxyURL *url.URL, target string, timeout time.Duration) (bool, string) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tr := &http.Transport{
		Proxy:                  http.ProxyURL(proxyURL),
		TLSClientConfig:        httptransport.TLSClientConfig(),
		TLSHandshakeTimeout:    6 * time.Second,
		ResponseHeaderTimeout:  8 * time.Second,
		DisableKeepAlives:      true,
		ForceAttemptHTTP2:      false,
		MaxResponseHeaderBytes: 64 << 10,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, target, nil)
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("User-Agent", "multica-vpn-gate/1")
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return true, fmt.Sprintf("http %d", resp.StatusCode)
}

// probeAll runs one egress probe round for the gated providers through the
// local proxy. A provider counts as reachable when ANY of its upstream targets
// answers through the proxy. onlyBlocked=true restricts the round to providers
// still blocked by the gate (the retry round skips ones already unblocked).
func (g *vpnGateState) probeAll(ctx context.Context, logf func(msg string, args ...any), onlyBlocked bool) map[string]bool {
	return g.probeAllFiltered(ctx, logf, onlyBlocked, nil)
}

// probeAllFiltered is probeAll with an optional active-provider filter. A nil
// filter preserves legacy behavior (probe every gated provider); a non-nil set
// restricts probes to providers that currently have an active agent.
func (g *vpnGateState) probeAllFiltered(ctx context.Context, logf func(msg string, args ...any), onlyBlocked bool, allowed map[string]struct{}) map[string]bool {
	providers := g.gatedProviders()
	g.mu.Lock()
	targets := g.targets
	g.mu.Unlock()
	proxyURL := g.proxyURL()
	if proxyURL == nil {
		return map[string]bool{}
	}

	results := make(map[string]bool, len(providers))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, p := range providers {
		if onlyBlocked && !g.isBlocked(p) {
			continue
		}
		if allowed != nil {
			if _, ok := allowed[strings.ToLower(strings.TrimSpace(p))]; !ok {
				continue
			}
		}
		urls := targets[p]
		wg.Add(1)
		go func(provider string, urls []string) {
			defer wg.Done()
			ok := false
			for _, target := range urls {
				reachable, detail := probeTargetViaProxy(ctx, proxyURL, target, 12*time.Second)
				if logf != nil {
					logf("vpn gate probe target", "provider", provider, "target", target, "reachable", reachable, "detail", detail)
				}
				if reachable {
					ok = true
					break
				}
			}
			mu.Lock()
			results[provider] = ok
			mu.Unlock()
		}(p, urls)
	}
	wg.Wait()
	return results
}

// initVPNGate prepares the gate before the first workspace registration, so a
// daemon started with the VPN down never registers gated runtimes online even
// briefly.
func (d *Daemon) initVPNGate() {
	d.vpnGate.ensureInit(func(format string, args ...any) {
		d.logger.Info(format, args...)
	})
	if !d.vpnGate.isEnabled() {
		return
	}
	// Read the port/probe without holding vpnGate.mu across the dial: portUp
	// takes the same lock via proxyEndpoint().
	_, host, port := d.vpnGate.proxyEndpoint()
	startupUp := vpnPortUp(host, port)
	d.vpnGate.mu.Lock()
	d.vpnGate.startupUp = startupUp
	d.vpnGate.mu.Unlock()
	d.logger.Info("vpn gate initial state", "proxy", net.JoinHostPort(host, strconv.Itoa(port)), "vpn_port_up", startupUp)
}

// vpnGateLoop watches the VPN listener and drives the gated providers'
// online/offline state:
//
//	VPN down            -> all gated providers offline (deregistered)
//	VPN up (edge/start) -> probe round #1 after delay (5s), then a retry round
//	                       #2 for providers still offline retryDelay later
//	                       (+10s); reachable providers go online, the rest
//	                       stay offline until the VPN is toggled again.
func (d *Daemon) vpnGateLoop(ctx context.Context) {
	log := d.logger
	delay := d.vpnGate.delay()
	retryDelay := d.vpnGate.retryDelay()
	_, host, port := d.vpnGate.proxyEndpoint()
	proxyLabel := func() string { return net.JoinHostPort(host, strconv.Itoa(port)) }

	const (
		phaseOff       = "off"
		phaseArmed     = "armed"
		phaseDone      = "done"
		maxProbeRounds = 2
	)
	phase := phaseOff
	var armedAt time.Time
	roundsDone := 0
	reachableSoFar := map[string]bool{}
	probedActiveSig := d.activeGatedProviderSignature()
	lastConfigErr := ""

	reset := func() {
		roundsDone = 0
		reachableSoFar = map[string]bool{}
	}

	runProbeRound := func(round int) {
		probedActiveSig = d.activeGatedProviderSignature()
		results := d.vpnGate.probeAllFiltered(ctx, func(msg string, args ...any) {
			log.Info(msg, args...)
		}, round > 1, d.activeProviderFilter())
		for p, ok := range results {
			if ok {
				reachableSoFar[p] = true
			}
		}
		unblocked := d.vpnGate.applyProbeResult(reachableSoFar)
		var blocked []string
		for _, p := range d.vpnGate.gatedProviders() {
			if !reachableSoFar[p] {
				blocked = append(blocked, p)
			}
		}
		sort.Strings(unblocked)
		sort.Strings(blocked)
		log.Info("vpn gate: egress probe finished",
			"round", round, "of", maxProbeRounds, "reachable", unblocked, "still_offline", blocked)
		if len(unblocked) > 0 {
			d.kickAgentDiscovery()
			// If the daemon came up with nothing registered (every provider
			// was held offline by the gate / a credential check), no
			// workspace is tracked yet and discovery convergence has nothing
			// to walk. Pick the workspace up now instead of waiting for the
			// next bootstrap sync tick.
			if d.trackedWorkspaceCount() == 0 {
				syncCtx := ctx
				go func() {
					if err := d.syncWorkspacesFromAPI(syncCtx, false); err != nil {
						d.logger.Warn("workspace sync after VPN gate unblocked providers failed; the periodic sync is the backstop",
							"error", err)
					}
				}()
			}
		}
	}

	if !d.vpnGate.isEnabled() {
		log.Info("vpn gate: local VPN proxy is disabled in settings; overseas runtimes are not gated")
	} else if d.vpnGate.startupWasUp() {
		phase = phaseArmed
		armedAt = time.Now()
		log.Info("vpn gate: VPN proxy is up at startup; waiting before first probe",
			"proxy", proxyLabel(), "first_probe_in", delay.String(), "second_probe_at", (delay + retryDelay).String())
	} else {
		log.Info("vpn gate: VPN proxy is down; gated providers are offline",
			"proxy", proxyLabel())
	}

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		changed, gateChanged, oldEnabled, cfgErr := d.vpnGate.reloadConfig()
		if cfgErr != nil {
			if msg := cfgErr.Error(); msg != lastConfigErr {
				lastConfigErr = msg
				log.Warn("vpn gate: local VPN settings could not be reloaded", "error", cfgErr)
			}
		} else {
			lastConfigErr = ""
		}
		if changed {
			_, host, port = d.vpnGate.proxyEndpoint()
			log.Info("vpn gate: local VPN settings updated",
				"enabled", d.vpnGate.isEnabled(), "proxy", proxyLabel())
			if gateChanged {
				phase = phaseOff
				reset()
				probedActiveSig = ""
				if d.vpnGate.isEnabled() {
					if d.vpnGate.anyBlocked() {
						d.dropGatedRuntimes(ctx)
					}
				} else if oldEnabled {
					// Gate disabled: previously dropped overseas runtimes can register again.
					d.kickAgentDiscovery()
				}
			}
		}
		if !d.vpnGate.isEnabled() {
			continue
		}
		up := d.vpnGate.portUp()
		switch {
		case !up:
			if phase != phaseOff {
				phase = phaseOff
				reset()
				if d.vpnGate.blockAll() {
					d.dropGatedRuntimes(ctx)
				}
				log.Info("vpn gate: VPN proxy went down; gated providers taken offline", "proxy", proxyLabel())
			}
		case up && phase == phaseOff:
			phase = phaseArmed
			armedAt = time.Now()
			reset()
			log.Info("vpn gate: VPN proxy is up; waiting before first probe",
				"proxy", proxyLabel(), "first_probe_in", delay.String(), "second_probe_at", (delay + retryDelay).String())
		case up && phase == phaseArmed && roundsDone == 0 && time.Since(armedAt) >= delay:
			roundsDone++
			runProbeRound(1)
			if !d.vpnGate.anyBlocked() || roundsDone >= maxProbeRounds {
				phase = phaseDone
				reset()
				if !d.vpnGate.anyBlocked() {
					log.Info("vpn gate: all gated providers reachable on round 1; retry round skipped")
				}
			}
		case up && phase == phaseArmed && roundsDone == 1 && time.Since(armedAt) >= delay+retryDelay:
			roundsDone++
			runProbeRound(2)
			phase = phaseDone
			reset()
		}
		// An active gated provider can appear after the startup probe already
		// finished (agent created/restored). Re-arm one probe cycle for the new
		// active set without polling providers while they stay dormant.
		if up && phase == phaseDone {
			if sig := d.activeGatedProviderSignature(); sig != probedActiveSig {
				phase = phaseArmed
				armedAt = time.Now()
				probedActiveSig = sig
				reset()
				log.Info("vpn gate: active agent provider set changed; re-arming egress probe", "providers", sig)
			}
		}
	}
}

// activeGatedProviderSignature returns a stable signature of the gated
// providers that currently have an active agent. nil active-set info (legacy
// server) means all gated providers remain eligible.
func (d *Daemon) activeGatedProviderSignature() string {
	active := d.activeProviderFilter()
	gated := d.vpnGate.gatedProviders()
	out := make([]string, 0, len(gated))
	for _, provider := range gated {
		key := strings.ToLower(strings.TrimSpace(provider))
		if active != nil {
			if _, ok := active[key]; !ok {
				continue
			}
		}
		out = append(out, key)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// dropGatedRuntimes removes every tracked built-in runtime whose provider is
// currently blocked by the gate from local tracking (so no further heartbeats
// are sent for it) and takes the server rows offline.
func (d *Daemon) dropGatedRuntimes(ctx context.Context) {
	d.mu.Lock()
	byWS := make(map[string][]string)
	for wsID, ws := range d.workspaces {
		kept := make([]string, 0, len(ws.runtimeIDs))
		for _, rid := range ws.runtimeIDs {
			rt, ok := d.runtimeIndex[rid]
			if ok && rt.ProfileID == "" && d.vpnGate.isBlocked(rt.Provider) {
				delete(d.runtimeIndex, rid)
				delete(ws.builtinVersions, rt.Provider)
				byWS[wsID] = append(byWS[wsID], rid)
				continue
			}
			kept = append(kept, rid)
		}
		ws.runtimeIDs = kept
	}
	d.mu.Unlock()
	if len(byWS) == 0 {
		return
	}
	wsIDs := make([]string, 0, len(byWS))
	var allIDs []string
	for wsID, ids := range byWS {
		wsIDs = append(wsIDs, wsID)
		allIDs = append(allIDs, ids...)
	}
	sort.Strings(wsIDs)

	for _, wsID := range wsIDs {
		ids := byWS[wsID]
		_ = d.withWorkspaceRegisterLock(wsID, func() error {
			d.deregisterDroppedRuntimes(ctx, wsID, ids, "vpn gate", nil)
			return nil
		})
	}
	d.notifyRuntimeSetChanged()
	d.logger.Info("vpn gate: gated runtimes removed from tracking and taken offline", "runtime_ids", allIDs)

	// The task-wakeup WebSocket reconnects asynchronously with the new runtime
	// set; a heartbeat sent on the old connection's snapshot in the meantime
	// could flip a just-dropped row back online. Re-assert once after the
	// reconnect window — deregistering an already-offline row is harmless.
	go func(wsIDs []string, snapshot map[string][]string) {
		timer := time.NewTimer(4 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for _, wsID := range wsIDs {
			ids := snapshot[wsID]
			_ = d.withWorkspaceRegisterLock(wsID, func() error {
				d.deregisterDroppedRuntimes(ctx, wsID, ids, "vpn gate reassert", nil)
				return nil
			})
		}
	}(wsIDs, byWS)
}
