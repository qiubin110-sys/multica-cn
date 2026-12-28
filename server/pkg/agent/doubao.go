package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// doubaoBlockedArgs are flags hardcoded by the daemon that must not be
// overridden by user-configured custom_args. `acp` and `serve` select the ACP
// v1 stdio server; `--yolo` is daemon-owned so headless runs start in
// bypass_permissions mode instead of blocking on approval prompts. `--model`
// and `--effort` are owned by the daemon (applied per session via
// session/set_model and session/set_config_option). `-p`/`--print` and
// `--output-format` would leave the ACP transport, and `-C` would redirect
// the session working directory.
var doubaoBlockedArgs = map[string]blockedArgMode{
	"acp":               blockedStandalone,
	"serve":             blockedStandalone,
	"-y":                blockedStandalone,
	"--yolo":            blockedStandalone,
	"-p":                blockedStandalone,
	"--print":           blockedStandalone,
	"--output-format":   blockedWithValue,
	"--permission-mode": blockedWithValue,
	"--model":           blockedWithValue,
	"--effort":          blockedWithValue,
	"-C":                blockedWithValue,
}

// doubaoBackend implements Backend by spawning `doubao acp serve --yolo` and
// communicating via the standard ACP (Agent Client Protocol) JSON-RPC 2.0
// transport over stdin/stdout.
//
// Verified against 豆包工作 CLI (`doubao`) 2.38.4:
//   - `initialize` returns protocolVersion 1, agentInfo.name "doubao",
//     loadSession: true, sessionCapabilities.list, an EMPTY authMethods list
//     (the CLI uses its stored `doubao login` credentials — no authenticate
//     handshake), and an empty mcpCapabilities block.
//   - `session/new` returns modes (currentModeId "bypass_permissions" under
//     --yolo), configOptions with the `model` selector and an `effort`
//     selector (category thought_level: low/medium/high/xhigh/max), and the
//     standard `models.availableModels` catalog.
//   - `session/set_model` answers {} and publishes the refreshed options;
//     `session/set_config_option` accepts configId "effort".
//   - `session/prompt` streams `session/update` agent_message_chunk text and
//     answers stopReason "end_turn".
//
// Model selection and reasoning effort are applied per session (the CLI's
// `--model`/`--effort` launch flags stay blocked) so one daemon can drive
// different agents/models.
type doubaoBackend struct {
	cfg Config
}

// Match the shared ACP backends' bound for trailing notifications and pipes.
var doubaoReaderDrainGrace = 2 * time.Second

func (b *doubaoBackend) Execute(ctx context.Context, prompt string, opts ExecOptions) (*Session, error) {
	execPath := b.cfg.ExecutablePath
	if execPath == "" {
		execPath = "doubao"
	}
	if _, err := exec.LookPath(execPath); err != nil {
		return nil, fmt.Errorf("doubao executable not found at %q: %w", execPath, err)
	}
	cwd := opts.Cwd
	if cwd == "" {
		cwd = "."
	}

	// Translate the agent's mcp_config (Claude-style object of objects) into
	// the array shape ACP session/new and session/load expect. Fail closed on
	// malformed JSON so the launch surfaces the real error instead of silently
	// dropping every MCP server.
	mcpServers, err := buildACPMcpServers(opts.McpConfig, b.cfg.Logger)
	if err != nil {
		return nil, fmt.Errorf("doubao: invalid mcp_config: %w", err)
	}

	timeout := opts.Timeout
	runCtx, cancel := runContext(ctx, timeout)

	doubaoArgs := append(
		[]string{"acp", "serve", "--yolo"},
		filterCustomArgs(opts.ExtraArgs, doubaoBlockedArgs, b.cfg.Logger)...,
	)
	doubaoArgs = append(doubaoArgs, filterCustomArgs(opts.CustomArgs, doubaoBlockedArgs, b.cfg.Logger)...)
	cmd := b.cfg.commandAt(execPath).exec(runCtx, doubaoArgs...)
	hideAgentWindow(cmd)
	cmd.WaitDelay = doubaoReaderDrainGrace
	b.cfg.logAgentCommand(cmd, newAgentCommandLogArgs(doubaoArgs,
		trustAgentCommandPositional(0, "acp"),
		trustAgentCommandPositional(1, "serve"),
	))
	cmd.Dir = cwd
	cmd.Env = buildEnv(b.cfg.Env)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("doubao stdout pipe: %w", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("doubao stdin pipe: %w", err)
	}
	// StderrPipe + an explicit copier give us a join point (`stderrDone`)
	// that fires before the failure-promotion decision; see the matching
	// comment in hermes.go for why the io.MultiWriter form races with
	// stopReason=end_turn under load.
	providerErr := newACPProviderErrorSniffer("doubao")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("doubao stderr pipe: %w", err)
	}

	if err := startOwnedProcessTree(cmd, b.cfg.Logger); err != nil {
		cancel()
		return nil, fmt.Errorf("start doubao: %w", err)
	}

	stderrSink := io.MultiWriter(newLogWriter(b.cfg.Logger, "[doubao:stderr] "), providerErr)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(stderrSink, stderr)
	}()

	b.cfg.Logger.Info("doubao acp started", "pid", cmd.Process.Pid, "cwd", opts.Cwd)

	msgCh := make(chan Message, 256)
	resCh := make(chan Result, 1)

	var deliverable acpDeliverableTracker
	var streamingCurrentTurn atomic.Bool
	activity := make(chan struct{}, 1)

	promptDone := make(chan hermesPromptResult, 1)

	c := &hermesClient{
		cfg:          b.cfg,
		stdin:        stdin,
		pending:      make(map[int]*pendingRPC),
		pendingTools: make(map[string]*pendingToolCall),
		acceptNotification: func(string) bool {
			return streamingCurrentTurn.Load()
		},
		onActivity: func() {
			select {
			case activity <- struct{}{}:
			default:
			}
		},
		onMessage: func(msg Message) {
			if !streamingCurrentTurn.Load() {
				return
			}
			if msg.Type == MessageToolUse {
				msg.Tool = kimiToolNameFromTitle(msg.Tool)
			}
			deliverable.observe(msg)
			trySend(msgCh, msg)
		},
		onPromptDone: func(result hermesPromptResult) {
			if !streamingCurrentTurn.Load() {
				return
			}
			select {
			case promptDone <- result:
			default:
			}
		},
	}

	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		scanner := newAgentStreamScanner(stdout)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			c.handleLine(line)
		}
		c.closeAllPending(fmt.Errorf("doubao process exited"))
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			_ = stdin.Close()
			// Cancel before Wait: the child may ignore EOF. Wait closes our pipe
			// ends, releasing readers even if an escaped descendant holds them.
			cancel()
			_ = waitOwnedProcessLeader(cmd)
			<-readerDone
			<-stderrDone
			releaseProcessGroup(cmd)
		})
	}

	go func() {
		defer close(msgCh)
		defer close(resCh)
		defer stop()

		startTime := time.Now()
		finalStatus := "completed"
		var finalError string
		// promptStopReason is the session/prompt stopReason, judged by
		// failACPRunOnStopReason once every more specific outcome check ran.
		var promptStopReason string
		var sessionID string
		var resumeRejected bool
		var sessionResult json.RawMessage
		effectiveModel := strings.TrimSpace(opts.Model)
		effortStateIsCurrent := true

		initResult, err := c.request(runCtx, "initialize", map[string]any{
			"protocolVersion": 1,
			"clientInfo": map[string]any{
				"name":    "multica-agent-sdk",
				"version": "0.2.0",
			},
			"clientCapabilities": map[string]any{},
		})
		if err != nil {
			finalStatus, finalError, _ = classifyACPResumeFailure(runCtx, "doubao", "initialize", err, timeout, b.cfg.Logger)
			resCh <- Result{Status: finalStatus, Error: finalError, DurationMs: time.Since(startTime).Milliseconds()}
			return
		}

		// Doubao's initialize advertises authMethods: [] — it reads its stored
		// `doubao login` credentials, so there is no authenticate step. Remote
		// MCP transports it did not advertise are dropped; see hermes.go for
		// why sending an unsupported transport tanks the whole session/new.
		var mcpDropNotice string
		mcpServers, mcpDropNotice = filterACPMcpServersForTurn(mcpServers, extractACPMcpCapabilities(initResult), "doubao", b.cfg)

		if opts.ResumeSessionID != "" {
			result, err := c.request(runCtx, "session/load", map[string]any{
				"cwd":        cwd,
				"sessionId":  opts.ResumeSessionID,
				"mcpServers": mcpServers,
			})
			if err != nil {
				finalStatus, finalError, resumeRejected = classifyACPResumeFailure(
					runCtx, "doubao", "session/load", err, timeout, b.cfg.Logger)
				resCh <- Result{Status: finalStatus, Error: finalError, DurationMs: time.Since(startTime).Milliseconds(), ResumeRejected: resumeRejected}
				return
			}
			var changed bool
			sessionID, changed = resolveResumedSessionID(opts.ResumeSessionID, result)
			if changed {
				b.cfg.Logger.Warn("agent returned a different session id on resume — original was likely lost; continuing with the new id",
					"backend", "doubao",
					"requested", opts.ResumeSessionID,
					"actual", sessionID,
				)
			}
			sessionResult = result
			if effectiveModel == "" {
				effectiveModel = extractACPCurrentModelID(result)
			}
		} else {
			result, err := c.request(runCtx, "session/new", map[string]any{
				"cwd":        cwd,
				"mcpServers": mcpServers,
			})
			if err != nil {
				finalStatus, finalError, _ = classifyACPResumeFailure(runCtx, "doubao", "session/new", err, timeout, b.cfg.Logger)
				resCh <- Result{Status: finalStatus, Error: finalError, DurationMs: time.Since(startTime).Milliseconds()}
				return
			}
			sessionID = extractACPSessionID(result)
			if sessionID == "" {
				finalStatus = "failed"
				finalError = "doubao session/new returned no session ID"
				resCh <- Result{Status: finalStatus, Error: finalError, DurationMs: time.Since(startTime).Milliseconds()}
				return
			}
			sessionResult = result
			if effectiveModel == "" {
				effectiveModel = extractACPCurrentModelID(result)
			}
		}

		c.sessionID = sessionID
		b.cfg.Logger.Info("doubao session created", "session_id", sessionID)

		if opts.Model != "" {
			modelResult, err := c.request(runCtx, "session/set_model", map[string]any{
				"sessionId": sessionID,
				"modelId":   opts.Model,
			})
			if err != nil {
				b.cfg.Logger.Warn("doubao session/set_model failed", "error", err, "requested_model", opts.Model)
				finalStatus = "failed"
				finalError = fmt.Sprintf("doubao could not switch to model %q: %v", opts.Model, err)
				if setupFailureWithholdsSessionID(opts) {
					sessionID = ""
				} else if isACPSessionNotFound(err) {
					b.cfg.Logger.Warn("resumed session not found at set_model time; clearing session id so the daemon retries fresh",
						"backend", "doubao",
						"session_id", sessionID,
					)
					sessionID = ""
					resumeRejected = true
				}
				resCh <- Result{
					Status:         finalStatus,
					Error:          finalError,
					DurationMs:     time.Since(startTime).Milliseconds(),
					SessionID:      sessionID,
					ResumeRejected: resumeRejected,
				}
				return
			}
			b.cfg.Logger.Info("doubao session model set", "model", opts.Model)
			effectiveModel = opts.Model
			// Effort options may depend on the model, so re-read them once the
			// switch lands (set_model answers {} here; the refresh goes through
			// the advertised `model` config option). A runtime that exposes no
			// post-switch state leaves sessionResult describing the previous
			// model; flag that so the effort helper skips its local check.
			if opts.ThinkingLevel != "" {
				options, err := acpOptionsAfterModelSwitch(runCtx, c.request, sessionID, opts.Model, sessionResult, modelResult)
				if err != nil {
					b.cfg.Logger.Warn("doubao could not refresh model options", "error", err, "requested_model", opts.Model)
				}
				if options != nil {
					sessionResult = options
				} else {
					effortStateIsCurrent = false
				}
			}
		}

		// Apply a persisted thinking override through the advertised `effort`
		// config option (configId "effort", category thought_level). Failure
		// never blocks the task — the prompt still runs at the session default.
		applyACPEffortOption(runCtx, c.request, "doubao", b.cfg.Logger,
			sessionID, sessionResult, opts.ThinkingLevel, effortStateIsCurrent)

		userText := prompt
		if opts.SystemPrompt != "" {
			userText = opts.SystemPrompt + "\n\n---\n\n" + prompt
		}

		// Pin the session for the daemon right before the prompt goes out, once
		// setup succeeded, so a setup failure cannot leave a dead resume pointer.
		trySend(msgCh, Message{Type: MessageStatus, Status: "running", SessionID: sessionID})

		streamingCurrentTurn.Store(true)
		_, err = c.request(runCtx, "session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt": []map[string]any{
				{"type": "text", "text": userText + mcpDropNotice},
			},
		})
		if err != nil {
			if runCtx.Err() == context.DeadlineExceeded {
				finalStatus = "timeout"
				finalError = fmt.Sprintf("doubao timed out after %s", timeout)
			} else if runCtx.Err() == context.Canceled {
				finalStatus = "aborted"
				finalError = "execution cancelled"
			} else {
				finalStatus = "failed"
				finalError = fmt.Sprintf("doubao session/prompt failed: %v", err)
				if opts.ResumeSessionID != "" && isACPSessionNotFound(err) {
					b.cfg.Logger.Warn("resumed session not found at prompt time; clearing session id so the daemon retries fresh",
						"backend", "doubao",
						"session_id", sessionID,
					)
					sessionID = ""
					resumeRejected = true
				}
			}
		} else {
			select {
			case pr := <-promptDone:
				promptStopReason = pr.stopReason
				if pr.stopReason == "cancelled" {
					finalStatus = "aborted"
					finalError = "doubao cancelled the prompt"
				}
				c.mergeUsage(pr.usage)
				if pr.modelID != "" {
					effectiveModel = pr.modelID
				}
			default:
			}
			waitForACPNotificationQuiescence(runCtx, activity, readerDone, acpNotificationQuietTime, doubaoReaderDrainGrace)
		}

		duration := time.Since(startTime)
		b.cfg.Logger.Info("doubao finished", "pid", cmd.Process.Pid, "status", finalStatus, "duration", duration.Round(time.Millisecond).String())

		_ = stdin.Close()
		if runCtx.Err() == nil {
			waitForHermesPipeDrain(readerDone, stderrDone, doubaoReaderDrainGrace)
		}
		stop()
		streamingCurrentTurn.Store(false)
		providerErr.Finalize()
		finalOutput, fullOutput := deliverable.result()

		// Promote completed→failed when stderr or the agent text stream show a
		// terminal upstream-LLM failure (HTTP 4xx / rate-limit / expired token).
		// Mirrors hermes/kimi/devin/traecli.
		finalStatus, finalError = promoteACPResultOnProviderError(finalStatus, finalError, fullOutput, providerErr)
		// session/prompt also answers successfully for a refused or capped turn;
		// fail it here unless a more specific check above already explained it.
		finalStatus, finalError = failACPRunOnStopReason("doubao", finalStatus, finalError, promptStopReason)

		u := c.accumulatedUsage()

		var usageMap map[string]TokenUsage
		if acpUsagePresent(u) {
			model := effectiveModel
			if model == "" {
				model = "unknown"
			}
			usageMap = map[string]TokenUsage{model: u}
		}

		resCh <- Result{
			Status:         finalStatus,
			Output:         finalOutput,
			Error:          finalError,
			DurationMs:     duration.Milliseconds(),
			SessionID:      sessionID,
			Usage:          usageMap,
			ResumeRejected: resumeRejected,
		}
	}()

	return &Session{Messages: msgCh, Result: resCh}, nil
}
