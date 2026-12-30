package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// OpenAICompatibleConfig is the runtime configuration for a BYOK endpoint.
// APIKey is decrypted in memory by the daemon and must never be logged,
// returned by list APIs, or placed in the tool environment.
type OpenAICompatibleConfig struct {
	BaseURL         string   `json:"base_url"`
	APIKey          string   `json:"api_key"`
	DefaultModel    string   `json:"default_model"`
	AllowedModels   []string `json:"model_allowlist,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	TimeoutSec      int      `json:"timeout_sec,omitempty"`
	CapabilityLevel string   `json:"capability_level,omitempty"`
	AllowPrivate    bool     `json:"allow_private,omitempty"`
}

// OpenAICompatibleProbeStatus is the four-way health verdict required for
// BYOK runtimes.
type OpenAICompatibleProbeStatus string

const (
	OpenAICompatibleProbeUnreachable OpenAICompatibleProbeStatus = "unreachable"
	OpenAICompatibleProbeAuthInvalid OpenAICompatibleProbeStatus = "auth_invalid"
	OpenAICompatibleProbeQuota       OpenAICompatibleProbeStatus = "quota_exhausted"
	OpenAICompatibleProbeAvailable   OpenAICompatibleProbeStatus = "available"
)

type OpenAICompatibleProbeResult struct {
	Status     OpenAICompatibleProbeStatus `json:"status"`
	Detail     string                      `json:"detail,omitempty"`
	ModelCount int                         `json:"model_count,omitempty"`
}

type openAICompatibleModelEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	OwnedBy     string `json:"owned_by"`
}

// ListOpenAICompatibleModels reads GET {base_url}/models and maps the remote
// catalog into the same Model shape CLI runtimes report. The model picker and
// task preflight both consume this catalog, so BYOK runtimes no longer fail
// with "no agent configured".
func ListOpenAICompatibleModels(ctx context.Context, cfg OpenAICompatibleConfig) (Catalog, error) {
	entries, result := fetchOpenAICompatibleModels(ctx, cfg)
	if result.Status != OpenAICompatibleProbeAvailable {
		if result.Detail == "" {
			result.Detail = string(result.Status)
		}
		return Catalog{}, fmt.Errorf("openai_compatible models: %s", result.Detail)
	}
	defaultModel := strings.TrimSpace(cfg.DefaultModel)
	models := make([]Model, 0, len(entries))
	for _, entry := range entries {
		if !openAICompatibleModelAllowed(cfg, entry.ID) {
			continue
		}
		label := strings.TrimSpace(entry.DisplayName)
		if label == "" {
			label = entry.ID
		}
		models = append(models, Model{
			ID:      entry.ID,
			Label:   label,
			Default: entry.ID == defaultModel,
		})
	}
	return Catalog{Models: models}, nil
}

// ProbeOpenAICompatibleModels is the quota probe used by the periodic
// rate-limit loop. It only reads /models so a healthy runtime does not spend
// inference credits every ten minutes; the admin probe above still performs a
// one-token chat to distinguish exhausted quota.
func ProbeOpenAICompatibleModels(ctx context.Context, cfg OpenAICompatibleConfig) OpenAICompatibleProbeResult {
	_, result := fetchOpenAICompatibleModels(ctx, cfg)
	return result
}

func fetchOpenAICompatibleModels(ctx context.Context, cfg OpenAICompatibleConfig) ([]openAICompatibleModelEntry, OpenAICompatibleProbeResult) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if err := validateOpenAIBaseURL(cfg.BaseURL, cfg.AllowPrivate); err != nil {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: err.Error()}
	}
	if cfg.APIKey == "" {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeAuthInvalid, Detail: "api_key is empty"}
	}
	client, err := newOpenAICompatibleHTTPClient(cfg)
	if err != nil {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: err.Error()}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cfg.BaseURL+"/models", nil)
	if err != nil {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: "models request failed: " + err.Error()}
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeAuthInvalid, Detail: fmt.Sprintf("models HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusTooManyRequests {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeQuota, Detail: fmt.Sprintf("models HTTP %d: %s", resp.StatusCode, openAIBriefError(raw))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: fmt.Sprintf("models HTTP %d: %s", resp.StatusCode, openAIBriefError(raw))}
	}
	var payload struct {
		Data []openAICompatibleModelEntry `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: "models response is not valid JSON: " + err.Error()}
	}
	seen := make(map[string]struct{}, len(payload.Data))
	entries := make([]openAICompatibleModelEntry, 0, len(payload.Data))
	for _, item := range payload.Data {
		if item.ID == "" {
			continue
		}
		if _, dup := seen[item.ID]; dup {
			continue
		}
		seen[item.ID] = struct{}{}
		entries = append(entries, item)
		if len(entries) >= 1000 {
			break
		}
	}
	return entries, OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeAvailable, Detail: "models ok", ModelCount: len(entries)}
}

// openAICompatibleTestTLSConfig is set only by tests using httptest's TLS
// certificate. Production always verifies certificates.
var openAICompatibleTestTLSConfig *tls.Config

type openaiCompatibleBackend struct {
	cfg Config
}

const (
	openAICompatibleDefaultMaxTurns = 16
	openAICompatibleToolOutputCap   = 32 * 1024
	openAICompatibleReadFileCap     = 256 * 1024
)

func (b *openaiCompatibleBackend) Execute(ctx context.Context, prompt string, opts ExecOptions) (*Session, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("openai_compatible backend: prompt must not be empty")
	}
	cfg := b.cfg.OpenAICompatible
	if cfg == nil {
		return nil, fmt.Errorf("openai_compatible backend: runtime configuration is missing")
	}
	cliCfg, err := normalizeOpenAICompatibleConfig(*cfg)
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = cliCfg.DefaultModel
	}
	if !openAICompatibleModelAllowed(cliCfg, model) {
		return nil, fmt.Errorf("openai_compatible backend: unsupported model %q", model)
	}
	if opts.ResumeSessionID != "" {
		b.log().Debug("openai_compatible backend is not resumable; starting a fresh in-memory conversation", "runtime_id", b.cfg.RuntimeID)
	}

	timeout := opts.Timeout
	if cliCfg.TimeoutSec > 0 {
		cfgTimeout := time.Duration(cliCfg.TimeoutSec) * time.Second
		if timeout <= 0 || cfgTimeout < timeout {
			timeout = cfgTimeout
		}
	}
	runCtx, cancel := runContext(ctx, timeout)
	if err := runCtx.Err(); err != nil {
		cancel()
		return nil, err
	}

	client, err := newOpenAICompatibleHTTPClient(cliCfg)
	if err != nil {
		cancel()
		return nil, err
	}
	workdir := strings.TrimSpace(opts.Cwd)
	if workdir == "" {
		workdir, err = os.Getwd()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("openai_compatible backend: resolve workdir: %w", err)
		}
	}
	workdir, err = filepath.Abs(workdir)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("openai_compatible backend: resolve workdir: %w", err)
	}

	msgCh := make(chan Message, 256)
	resCh := make(chan Result, 1)
	var terminalObserved atomic.Bool
	go func() {
		defer close(msgCh)
		defer close(resCh)
		defer cancel()
		start := time.Now()
		result := b.runLoop(runCtx, client, cliCfg, model, workdir, prompt, opts, msgCh)
		result.DurationMs = time.Since(start).Milliseconds()
		// The OpenAI Chat Completions transport is stateless and P0 does not
		// replay history, so SessionID is intentionally empty: the platform
		// must treat this runtime as non-resumable.
		result.SessionID = ""
		terminalObserved.Store(true)
		resCh <- result
	}()

	return &Session{
		Messages:         msgCh,
		Result:           resCh,
		TerminalObserved: func() bool { return terminalObserved.Load() },
	}, nil
}

func (b *openaiCompatibleBackend) log() *slog.Logger {
	if b.cfg.Logger != nil {
		return b.cfg.Logger
	}
	return slog.Default()
}

func (b *openaiCompatibleBackend) runLoop(
	ctx context.Context,
	client *http.Client,
	cfg OpenAICompatibleConfig,
	model, workdir, prompt string,
	opts ExecOptions,
	msgCh chan<- Message,
) Result {
	logger := b.log()
	maxTurns := opts.MaxTurns
	if maxTurns <= 0 {
		maxTurns = openAICompatibleDefaultMaxTurns
	}
	if maxTurns > 64 {
		maxTurns = 64
	}
	useTools := cfg.CapabilityLevel != "L0"
	messages := make([]openAIChatMessage, 0, 16)
	system := strings.TrimSpace(opts.SystemPrompt)
	if system == "" {
		system = "You are a Multica agent running in a local workspace. Use the provided file and shell tools to inspect and change files in the task workspace. Be concise and report concrete results."
	}
	if useTools {
		system += "\n\nYou are running as an L1 tool-capable OpenAI-compatible agent. Tools run locally in the task workspace with the same environment as other Multica CLI agents, including MULTICA_TOKEN and the `multica` CLI. Use `multica issue ...` through the shell tool for issue reads, comments, and status updates. Do not print secrets."
	} else {
		system += "\n\nYou are running as an L0 chat-only agent. No local tools are available; answer from the prompt only."
	}
	messages = append(messages,
		openAIChatMessage{Role: "system", Content: system},
		openAIChatMessage{Role: "user", Content: prompt},
	)

	tools := openAICompatibleToolDefinitions()
	if !useTools {
		tools = nil
	}
	usage := map[string]TokenUsage{}
	totalUsage := TokenUsage{}
	reportUsage := func() {
		usage[model] = totalUsage
		if opts.OnUsage != nil {
			snapshot := make(map[string]TokenUsage, len(usage))
			for k, v := range usage {
				snapshot[k] = v
			}
			opts.OnUsage(snapshot)
		}
	}

	trySend(msgCh, Message{Type: MessageStatus, Status: "running"})
	repeated := map[string]int{}
	finalText := ""

	for turn := 0; turn < maxTurns; turn++ {
		if ctx.Err() != nil {
			return openAICompatibleContextResult(ctx, opts.Timeout)
		}
		call, err := b.streamChatCompletion(ctx, client, cfg, model, messages, tools, opts, msgCh)
		if err != nil {
			if ctx.Err() != nil {
				return openAICompatibleContextResult(ctx, opts.Timeout)
			}
			if errors.Is(err, errOpenAIEmptyOutput) {
				return Result{Status: "failed", Error: "returned empty output: " + err.Error()}
			}
			return Result{Status: "failed", Error: err.Error()}
		}
		if call.Usage != nil {
			totalUsage.InputTokens += call.Usage.inputTokens
			totalUsage.OutputTokens += call.Usage.outputTokens
			totalUsage.CacheReadTokens += call.Usage.cacheReadTokens
			totalUsage.CacheWriteTokens += call.Usage.cacheWriteTokens
			reportUsage()
		}

		if len(call.ToolCalls) == 0 {
			finalText = strings.TrimSpace(call.Content)
			if finalText == "" {
				return Result{Status: "failed", Error: "returned empty output: model produced no assistant text and no tool calls", Usage: usage}
			}
			return Result{Status: "completed", Output: finalText, Usage: usage}
		}

		// Append the assistant's tool-call turn exactly as received so the
		// provider can correlate the following tool results.
		assistant := openAIChatMessage{Role: "assistant", Content: call.Content, ToolCalls: call.ToolCalls}
		messages = append(messages, assistant)

		progress := false
		for _, tc := range call.ToolCalls {
			if tc.Function.Name == "" || !json.Valid([]byte(tc.Function.Arguments)) {
				return Result{Status: "failed", Error: fmt.Sprintf("returned no parseable output: malformed tool_calls for %q", tc.Function.Name), Usage: usage}
			}
			args, err := decodeOpenAIArguments(tc.Function.Arguments)
			if err != nil {
				return Result{Status: "failed", Error: fmt.Sprintf("returned no parseable output: malformed tool_calls arguments for %q: %v", tc.Function.Name, err), Usage: usage}
			}
			callID := tc.ID
			if callID == "" {
				callID = fmt.Sprintf("call_%d_%s", turn, tc.Function.Name)
			}
			trySend(msgCh, Message{Type: MessageToolUse, Tool: tc.Function.Name, CallID: callID, Input: args})
			sig := tc.Function.Name + "\x00" + tc.Function.Arguments
			repeated[sig]++
			if repeated[sig] >= 3 {
				errText := fmt.Sprintf("iteration limit: stalled tool loop repeated %s three times with identical arguments", tc.Function.Name)
				trySend(msgCh, Message{Type: MessageToolResult, Tool: tc.Function.Name, CallID: callID, Output: errText})
				return Result{Status: "failed", Error: errText, Usage: usage}
			}
			output, toolErr := runOpenAICompatibleTool(ctx, cfg, workdir, b.cfg.Env, tc.Function.Name, args, logger)
			if toolErr != nil {
				output = "tool error: " + toolErr.Error()
			}
			output = truncateOpenAIOutput(output, openAICompatibleToolOutputCap)
			trySend(msgCh, Message{Type: MessageToolResult, Tool: tc.Function.Name, CallID: callID, Output: output})
			messages = append(messages, openAIChatMessage{Role: "tool", ToolCallID: callID, Content: output})
			if strings.TrimSpace(output) != "" && !strings.HasPrefix(output, "tool error:") {
				progress = true
			}
		}
		if !progress && turn+1 >= 3 {
			errText := "iteration limit: tool loop made no progress for three consecutive turns"
			return Result{Status: "failed", Error: errText, Usage: usage}
		}
	}
	return Result{Status: "failed", Error: fmt.Sprintf("iteration limit: reached max turns (%d) without a final answer", maxTurns), Usage: usage}
}

func openAICompatibleContextResult(ctx context.Context, timeout time.Duration) Result {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if timeout > 0 {
			return Result{Status: "timeout", Error: fmt.Sprintf("openai_compatible execution timed out after %s", timeout)}
		}
		return Result{Status: "timeout", Error: "openai_compatible execution timed out"}
	}
	return Result{Status: "cancelled", Error: "openai_compatible execution cancelled"}
}

func normalizeOpenAICompatibleConfig(cfg OpenAICompatibleConfig) (OpenAICompatibleConfig, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.DefaultModel = strings.TrimSpace(cfg.DefaultModel)
	cfg.CapabilityLevel = strings.ToUpper(strings.TrimSpace(cfg.CapabilityLevel))
	if cfg.CapabilityLevel == "" {
		cfg.CapabilityLevel = "L1"
	}
	if cfg.MaxOutputTokens <= 0 {
		cfg.MaxOutputTokens = 4096
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = 600
	}
	if cfg.BaseURL == "" {
		return cfg, fmt.Errorf("openai_compatible backend: base_url is required")
	}
	if err := validateOpenAIBaseURL(cfg.BaseURL, cfg.AllowPrivate); err != nil {
		return cfg, err
	}
	if cfg.APIKey == "" {
		return cfg, fmt.Errorf("openai_compatible backend: api_key is required")
	}
	if cfg.DefaultModel == "" {
		return cfg, fmt.Errorf("openai_compatible backend: default_model is required")
	}
	if cfg.CapabilityLevel != "L0" && cfg.CapabilityLevel != "L1" {
		return cfg, fmt.Errorf("openai_compatible backend: capability_level must be L0 or L1")
	}
	return cfg, nil
}

func openAICompatibleModelAllowed(cfg OpenAICompatibleConfig, model string) bool {
	if len(cfg.AllowedModels) == 0 {
		return true
	}
	for _, m := range cfg.AllowedModels {
		if strings.TrimSpace(m) == model {
			return true
		}
	}
	return false
}

func validateOpenAIBaseURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("openai_compatible backend: invalid base_url: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("openai_compatible backend: base_url must use https")
	}
	if u.User != nil {
		return fmt.Errorf("openai_compatible backend: base_url must not contain user info")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("openai_compatible backend: base_url host is required")
	}
	if strings.TrimSpace(u.RawQuery) != "" || strings.TrimSpace(u.Fragment) != "" {
		return fmt.Errorf("openai_compatible backend: base_url must not contain query or fragment")
	}
	if isMetadataHostname(u.Hostname()) {
		return fmt.Errorf("openai_compatible backend: metadata endpoint is not allowed")
	}
	if !allowPrivate && isLoopbackHostname(u.Hostname()) {
		return fmt.Errorf("openai_compatible backend: private or loopback base_url requires allow_private")
	}
	return nil
}

func isMetadataHostname(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	switch h {
	case "metadata.google.internal", "metadata", "instance-data", "169.254.169.254", "100.100.100.200", "fd00:ec2::254":
		return true
	}
	return false
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func newOpenAICompatibleHTTPClient(cfg OpenAICompatibleConfig) (*http.Client, error) {
	transport := &http.Transport{
		Proxy:                 nil, // never send a BYOK credential through an ambient proxy
		DialContext:           newOpenAISafeDialer(cfg.AllowPrivate),
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 3 * time.Minute,
		IdleConnTimeout:       60 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if openAICompatibleTestTLSConfig != nil {
		transport.TLSClientConfig = openAICompatibleTestTLSConfig
	}
	return &http.Client{Transport: transport}, nil
}

func newOpenAISafeDialer(allowPrivate bool) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 20 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if isMetadataHostname(host) {
			return nil, fmt.Errorf("openai_compatible backend: metadata endpoint is not allowed")
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ipAddr := range ips {
			if err := checkOpenAIAllowedIP(ipAddr.IP, allowPrivate); err != nil {
				lastErr = err
				continue
			}
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("openai_compatible backend: no allowed address for %s", host)
		}
		return nil, lastErr
	}
}

func checkOpenAIAllowedIP(ip net.IP, allowPrivate bool) error {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("openai_compatible backend: invalid destination address")
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return fmt.Errorf("openai_compatible backend: link-local, multicast, or unspecified destination is not allowed")
	}
	if addr.IsLoopback() || addr.IsPrivate() {
		if !allowPrivate {
			return fmt.Errorf("openai_compatible backend: private or loopback destination requires allow_private")
		}
		return nil
	}
	return nil
}

// ProbeOpenAICompatible implements the BYOK replacement for CLI version probe.
// It first checks GET {base_url}/models for reachability and credentials, then
// optionally sends a max_tokens=1 Chat Completions request to distinguish a
// valid key with exhausted credits from a usable key.
func ProbeOpenAICompatible(ctx context.Context, cfg OpenAICompatibleConfig) OpenAICompatibleProbeResult {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.DefaultModel = strings.TrimSpace(cfg.DefaultModel)
	_, result := fetchOpenAICompatibleModels(ctx, cfg)
	if result.Status != OpenAICompatibleProbeAvailable {
		return result
	}
	modelCount := result.ModelCount
	if cfg.DefaultModel == "" {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeAvailable, Detail: "models ok", ModelCount: modelCount}
	}
	client, err := newOpenAICompatibleHTTPClient(cfg)
	if err != nil {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: err.Error(), ModelCount: modelCount}
	}

	// /models cannot prove billing/quota. A one-token chat call is the
	// smallest portable check and keeps the four-way verdict honest.
	body, _ := json.Marshal(map[string]any{
		"model":      cfg.DefaultModel,
		"messages":   []map[string]string{{"role": "user", "content": "ping"}},
		"max_tokens": 1,
		"stream":     false,
	})
	chatCtx, chatCancel := context.WithTimeout(ctx, 25*time.Second)
	defer chatCancel()
	chatReq, err := http.NewRequestWithContext(chatCtx, http.MethodPost, cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: err.Error(), ModelCount: modelCount}
	}
	chatReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp, err := client.Do(chatReq)
	if err != nil {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: "chat probe failed: " + err.Error(), ModelCount: modelCount}
	}
	chatRaw, _ := io.ReadAll(io.LimitReader(chatResp.Body, 1<<20))
	chatResp.Body.Close()
	if chatResp.StatusCode == http.StatusUnauthorized || chatResp.StatusCode == http.StatusForbidden {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeAuthInvalid, Detail: fmt.Sprintf("chat HTTP %d", chatResp.StatusCode), ModelCount: modelCount}
	}
	lower := strings.ToLower(string(chatRaw))
	if chatResp.StatusCode == http.StatusPaymentRequired || openAIIsQuotaError(chatResp.StatusCode, lower) {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeQuota, Detail: fmt.Sprintf("chat HTTP %d: %s", chatResp.StatusCode, openAIBriefError(chatRaw)), ModelCount: modelCount}
	}
	if chatResp.StatusCode < 200 || chatResp.StatusCode >= 300 {
		return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeUnreachable, Detail: fmt.Sprintf("chat HTTP %d: %s", chatResp.StatusCode, openAIBriefError(chatRaw)), ModelCount: modelCount}
	}
	return OpenAICompatibleProbeResult{Status: OpenAICompatibleProbeAvailable, Detail: "models and one-token chat ok", ModelCount: modelCount}
}

func openAIIsQuotaError(status int, lowerBody string) bool {
	if status == http.StatusPaymentRequired {
		return true
	}
	return strings.Contains(lowerBody, "insufficient_quota") ||
		strings.Contains(lowerBody, "insufficient quota") ||
		strings.Contains(lowerBody, "insufficient_balance") ||
		strings.Contains(lowerBody, "credits exhausted") ||
		strings.Contains(lowerBody, "quota exceeded") ||
		strings.Contains(lowerBody, "billing")
}

func openAIBriefError(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 300 {
		s = s[:300]
	}
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

type openAIChatMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIChatRequest struct {
	Model         string              `json:"model"`
	Messages      []openAIChatMessage `json:"messages"`
	Tools         []openAIToolDef     `json:"tools,omitempty"`
	ToolChoice    string              `json:"tool_choice,omitempty"`
	Stream        bool                `json:"stream"`
	StreamOptions *openAIStreamOpts   `json:"stream_options,omitempty"`
	MaxTokens     int                 `json:"max_tokens,omitempty"`
}

type openAIStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

type openAIToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type openAIUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *openAIUsage) normalized() openAIRequestUsage {
	cached := u.PromptTokensDetails.CachedTokens
	input := u.PromptTokens - cached
	if input < 0 {
		input = u.PromptTokens
		cached = 0
	}
	return openAIRequestUsage{
		inputTokens:     int64(input),
		outputTokens:    int64(u.CompletionTokens),
		cacheReadTokens: int64(cached),
	}
}

type openAIRequestUsage struct {
	inputTokens      int64
	outputTokens     int64
	cacheReadTokens  int64
	cacheWriteTokens int64
}

type openAICallResult struct {
	Content   string
	ToolCalls []openAIToolCall
	Usage     *openAIRequestUsage
}

var errOpenAIEmptyOutput = errors.New("empty output")

// streamChatCompletion performs one model turn. It supports SSE streaming
// (preferred) and a non-streaming JSON response as a graceful fallback.
func (b *openaiCompatibleBackend) streamChatCompletion(
	ctx context.Context,
	client *http.Client,
	cfg OpenAICompatibleConfig,
	model string,
	messages []openAIChatMessage,
	tools []openAIToolDef,
	opts ExecOptions,
	msgCh chan<- Message,
) (*openAICallResult, error) {
	reqBody := openAIChatRequest{
		Model:     model,
		Messages:  messages,
		Tools:     tools,
		Stream:    true,
		MaxTokens: cfg.MaxOutputTokens,
	}
	if len(tools) > 0 {
		reqBody.ToolChoice = "auto"
		reqBody.StreamOptions = &openAIStreamOpts{IncludeUsage: true}
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("openai_compatible backend: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("openai_compatible backend: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("openai_compatible backend: provider network error: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, classifyOpenAIHTTPError(resp.StatusCode, raw)
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		return parseOpenAIStream(resp.Body, model, msgCh)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("openai_compatible backend: read response: %w", err)
	}
	return parseOpenAINonStream(raw, msgCh)
}

func classifyOpenAIHTTPError(status int, raw []byte) error {
	lower := strings.ToLower(string(raw))
	brief := openAIBriefError(raw)
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("openai_compatible provider auth error: HTTP %d unauthorized: %s", status, brief)
	case status == http.StatusPaymentRequired || openAIIsQuotaError(status, lower):
		return fmt.Errorf("openai_compatible provider quota limit: HTTP %d insufficient_quota: %s", status, brief)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("openai_compatible provider rate limit: HTTP 429 rate limit: %s", brief)
	case status >= 500:
		return fmt.Errorf("openai_compatible provider server error: HTTP %d service unavailable: %s", status, brief)
	case status == http.StatusRequestTimeout || status == http.StatusGatewayTimeout:
		return fmt.Errorf("openai_compatible provider network error: HTTP %d timeout exceeded: %s", status, brief)
	case openAIContextOverflowText(lower):
		return fmt.Errorf("openai_compatible context overflow: context length exceeded: %s", brief)
	case status == http.StatusBadRequest:
		return fmt.Errorf("openai_compatible invalid request: HTTP 400: %s", brief)
	default:
		return fmt.Errorf("openai_compatible provider server error: HTTP %d: %s", status, brief)
	}
}

func openAIContextOverflowText(lower string) bool {
	return strings.Contains(lower, "context_length_exceeded") ||
		strings.Contains(lower, "context length") ||
		strings.Contains(lower, "maximum context") ||
		strings.Contains(lower, "too many tokens") ||
		strings.Contains(lower, "prompt is too long")
}

func parseOpenAINonStream(raw []byte, msgCh chan<- Message) (*openAICallResult, error) {
	var resp struct {
		Choices []struct {
			Message      openAIChatMessage `json:"message"`
			FinishReason string            `json:"finish_reason"`
		} `json:"choices"`
		Usage *openAIUsage `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("openai_compatible backend: provider returned unparseable output: %w", err)
	}
	if resp.Error != nil {
		lower := strings.ToLower(resp.Error.Message + " " + resp.Error.Type)
		if openAIContextOverflowText(lower) {
			return nil, fmt.Errorf("openai_compatible context overflow: context length exceeded: %s", resp.Error.Message)
		}
		if openAIIsQuotaError(0, lower) {
			return nil, fmt.Errorf("openai_compatible provider quota limit: insufficient_quota: %s", resp.Error.Message)
		}
		return nil, fmt.Errorf("openai_compatible provider server error: %s", resp.Error.Message)
	}
	if len(resp.Choices) == 0 {
		return nil, errOpenAIEmptyOutput
	}
	msg := resp.Choices[0].Message
	if msg.Content != "" {
		trySend(msgCh, Message{Type: MessageText, Content: msg.Content})
	}
	out := &openAICallResult{Content: msg.Content, ToolCalls: msg.ToolCalls}
	if resp.Usage != nil {
		u := resp.Usage.normalized()
		out.Usage = &u
	}
	return out, nil
}

func parseOpenAIStream(r io.Reader, model string, msgCh chan<- Message) (*openAICallResult, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var content strings.Builder
	toolCalls := map[int]*openAIToolCall{}
	var usage *openAIRequestUsage
	sawData := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		sawData = true
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *openAIUsage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil, fmt.Errorf("openai_compatible backend: provider returned unparseable output in stream: %w", err)
		}
		if chunk.Error != nil {
			lower := strings.ToLower(chunk.Error.Message + " " + chunk.Error.Type)
			if openAIContextOverflowText(lower) {
				return nil, fmt.Errorf("openai_compatible context overflow: context length exceeded: %s", chunk.Error.Message)
			}
			if openAIIsQuotaError(0, lower) {
				return nil, fmt.Errorf("openai_compatible provider quota limit: insufficient_quota: %s", chunk.Error.Message)
			}
			return nil, fmt.Errorf("openai_compatible provider server error: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			u := chunk.Usage.normalized()
			usage = &u
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		d := chunk.Choices[0].Delta
		if d.ReasoningContent != "" {
			trySend(msgCh, Message{Type: MessageThinking, Content: d.ReasoningContent})
		}
		if d.Content != "" {
			content.WriteString(d.Content)
			trySend(msgCh, Message{Type: MessageText, Content: d.Content})
		}
		for _, tc := range d.ToolCalls {
			idx := tc.Index
			cur, ok := toolCalls[idx]
			if !ok {
				cur = &openAIToolCall{Type: "function"}
				toolCalls[idx] = cur
			}
			if tc.ID != "" {
				cur.ID = tc.ID
			}
			if tc.Type != "" {
				cur.Type = tc.Type
			}
			if tc.Function.Name != "" {
				cur.Function.Name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				cur.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("openai_compatible provider network error: stream read failed: %w", err)
	}
	if !sawData {
		return nil, fmt.Errorf("openai_compatible backend: provider returned unparseable output: empty event stream")
	}
	indices := make([]int, 0, len(toolCalls))
	for idx := range toolCalls {
		indices = append(indices, idx)
	}
	// Tool call deltas normally arrive in index order; sort defensively.
	for i := 0; i < len(indices); i++ {
		for j := i + 1; j < len(indices); j++ {
			if indices[j] < indices[i] {
				indices[i], indices[j] = indices[j], indices[i]
			}
		}
	}
	calls := make([]openAIToolCall, 0, len(indices))
	for _, idx := range indices {
		calls = append(calls, *toolCalls[idx])
	}
	return &openAICallResult{Content: content.String(), ToolCalls: calls, Usage: usage}, nil
}

func decodeOpenAIArguments(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, err
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

func openAICompatibleToolDefinitions() []openAIToolDef {
	mk := func(name, desc string, props map[string]any, required []string) openAIToolDef {
		var t openAIToolDef
		t.Type = "function"
		t.Function.Name = name
		t.Function.Description = desc
		t.Function.Parameters = map[string]any{
			"type":       "object",
			"properties": props,
			"required":   required,
		}
		return t
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	boolean := func(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }
	return []openAIToolDef{
		mk("shell", "Run a shell command in the task workspace. Output is captured and truncated to a safe size. On Windows this executes cmd.exe (not PowerShell): use direct commands such as `multica issue get ...`, `%VAR%` for environment variables, and do NOT prefix commands with `&`.", map[string]any{
			"command":     str("Shell command to execute"),
			"timeout_sec": map[string]any{"type": "integer", "description": "Optional timeout in seconds (1-300, default 60)"},
		}, []string{"command"}),
		mk("read_file", "Read a UTF-8 text file inside the task workspace.", map[string]any{
			"path": str("Path relative to the task workspace"),
		}, []string{"path"}),
		mk("write_file", "Create or overwrite a UTF-8 text file inside the task workspace.", map[string]any{
			"path":    str("Path relative to the task workspace"),
			"content": str("Full file content to write"),
		}, []string{"path", "content"}),
		mk("edit_file", "Replace an exact string in a UTF-8 text file inside the task workspace.", map[string]any{
			"path":        str("Path relative to the task workspace"),
			"old_string":  str("Exact text to replace"),
			"new_string":  str("Replacement text"),
			"replace_all": boolean("Replace all occurrences instead of exactly one"),
		}, []string{"path", "old_string", "new_string"}),
	}
}

func runOpenAICompatibleTool(parent context.Context, cfg OpenAICompatibleConfig, workdir string, extraEnv map[string]string, name string, args map[string]any, logger *slog.Logger) (string, error) {
	switch name {
	case "shell":
		command := stringArg(args, "command")
		if strings.TrimSpace(command) == "" {
			return "", errors.New("command is required")
		}
		timeoutSec := intArg(args, "timeout_sec", 60)
		if timeoutSec <= 0 {
			timeoutSec = 60
		}
		if timeoutSec > 300 {
			timeoutSec = 300
		}
		return runOpenAIShellCommand(parent, workdir, extraEnv, command, time.Duration(timeoutSec)*time.Second, logger)
	case "read_file":
		return runOpenAIReadFile(workdir, stringArg(args, "path"))
	case "write_file":
		return runOpenAIWriteFile(workdir, stringArg(args, "path"), stringArg(args, "content"))
	case "edit_file":
		return runOpenAIEditFile(workdir, stringArg(args, "path"), stringArg(args, "old_string"), stringArg(args, "new_string"), boolArg(args, "replace_all"))
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func runOpenAIShellCommand(parent context.Context, workdir string, extraEnv map[string]string, command string, timeout time.Duration, logger *slog.Logger) (string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd.exe", "/C", "chcp 65001>nul & "+command)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", command)
	}
	cmd.Dir = workdir
	cmd.Env = mergedOpenAIEnv(extraEnv)
	hideAgentWindow(cmd)
	configureProcessGroup(cmd)
	out := &cappedBuffer{limit: openAICompatibleToolOutputCap}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := startOwnedProcessTree(cmd, logger); err != nil {
		return "", err
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-ctx.Done():
		signalProcessGroup(cmd, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		waitErr = <-waitDone
	}
	releaseProcessGroup(cmd)
	text := out.String()
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if text == "" {
			text = fmt.Sprintf("command timed out after %s", timeout)
		} else {
			text += fmt.Sprintf("\n[command timed out after %s]", timeout)
		}
		return text, nil
	}
	if waitErr != nil {
		if text == "" {
			text = waitErr.Error()
		} else {
			text += "\n" + waitErr.Error()
		}
	}
	if strings.TrimSpace(text) == "" {
		text = "(command completed with no output)"
	}
	return text, nil
}

func mergedOpenAIEnv(extra map[string]string) []string {
	env := os.Environ()
	if len(extra) == 0 {
		return env
	}
	// Explicit task env wins over inherited host variables.
	keys := make(map[string]struct{}, len(extra))
	for k := range extra {
		keys[strings.ToUpper(k)] = struct{}{}
	}
	out := make([]string, 0, len(env)+len(extra))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, overridden := keys[strings.ToUpper(k)]; overridden {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func resolveOpenAIWorkspacePath(workdir, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", errors.New("path is required")
	}
	root, err := filepath.Abs(workdir)
	if err != nil {
		return "", err
	}
	var target string
	if filepath.IsAbs(rel) {
		target = filepath.Clean(rel)
	} else {
		target = filepath.Join(root, rel)
	}
	target = filepath.Clean(target)
	inside := func(base, candidate string) bool {
		r, err := filepath.Rel(base, candidate)
		return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator))
	}
	if !inside(root, target) {
		return "", fmt.Errorf("path escapes task workspace: %s", rel)
	}
	// Resolve symlinks on the deepest existing ancestor so a workspace link
	// cannot redirect a file tool outside the task directory.
	probe := target
	for {
		if resolved, err := filepath.EvalSymlinks(probe); err == nil {
			if !inside(root, resolved) {
				return "", fmt.Errorf("path escapes task workspace via symlink: %s", rel)
			}
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	return target, nil
}

func runOpenAIReadFile(workdir, rel string) (string, error) {
	p, err := resolveOpenAIWorkspacePath(workdir, rel)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", rel)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	if len(data) > openAICompatibleReadFileCap {
		return fmt.Sprintf("%s\n\n[truncated: file is %d bytes, showing first %d bytes]", string(data[:openAICompatibleReadFileCap]), len(data), openAICompatibleReadFileCap), nil
	}
	return string(data), nil
}

func runOpenAIWriteFile(workdir, rel, content string) (string, error) {
	p, err := resolveOpenAIWorkspacePath(workdir, rel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(content), rel), nil
}

func runOpenAIEditFile(workdir, rel, oldStr, newStr string, replaceAll bool) (string, error) {
	if oldStr == "" {
		return "", errors.New("old_string must not be empty")
	}
	p, err := resolveOpenAIWorkspacePath(workdir, rel)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	text := string(data)
	count := strings.Count(text, oldStr)
	if count == 0 {
		return "", fmt.Errorf("old_string was not found in %s", rel)
	}
	if count > 1 && !replaceAll {
		return "", fmt.Errorf("old_string matched %d locations in %s; provide more context or set replace_all", count, rel)
	}
	replaced := 1
	if replaceAll {
		replaced = count
		text = strings.ReplaceAll(text, oldStr, newStr)
	} else {
		text = strings.Replace(text, oldStr, newStr, 1)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("replaced %d occurrence(s) in %s", replaced, rel), nil
}

func stringArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func boolArg(args map[string]any, key string) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return false
}

func intArg(args map[string]any, key string, fallback int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return fallback
}

func truncateOpenAIOutput(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n...[truncated: output was %d bytes]", len(s))
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
			b.truncated = true
		}
	} else {
		b.truncated = true
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if b.truncated {
		s += fmt.Sprintf("\n...[truncated: output exceeded %d bytes]", b.limit)
	}
	return s
}
