package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func withOpenAIRecordingServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *[]OpenAICompatibleConfig) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	origTLS := openAICompatibleTestTLSConfig
	openAICompatibleTestTLSConfig = &tls.Config{InsecureSkipVerify: true}
	t.Cleanup(func() {
		openAICompatibleTestTLSConfig = origTLS
		srv.Close()
	})
	return srv, nil
}

func newTestOpenAIBackend(baseURL string) *openaiCompatibleBackend {
	return &openaiCompatibleBackend{cfg: Config{
		Logger: slog.Default(),
		OpenAICompatible: &OpenAICompatibleConfig{
			BaseURL:         baseURL,
			APIKey:          "sk-test-secret-123456",
			DefaultModel:    "test-model",
			AllowPrivate:    true,
			MaxOutputTokens: 512,
			TimeoutSec:      30,
			CapabilityLevel: "L1",
		},
	}}
}

func collectSession(t *testing.T, ses *Session) ([]Message, Result) {
	t.Helper()
	var msgs []Message
	done := make(chan struct{})
	go func() {
		for m := range ses.Messages {
			msgs = append(msgs, m)
		}
		close(done)
	}()
	var res Result
	select {
	case r, ok := <-ses.Result:
		if !ok {
			t.Fatal("result channel closed without a result")
		}
		res = r
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for session result")
	}
	<-done
	return msgs, res
}

func sseChunk(w io.Writer, payload any) {
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
}

func TestOpenAICompatibleProbeFourStates(t *testing.T) {
	t.Run("available", func(t *testing.T) {
		srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
				return
			}
			if r.URL.Path == "/chat/completions" {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"p"}}]}`))
				return
			}
			http.NotFound(w, r)
		})
		got := ProbeOpenAICompatible(context.Background(), OpenAICompatibleConfig{BaseURL: srv.URL, APIKey: "sk-test", DefaultModel: "test-model", AllowPrivate: true})
		if got.Status != OpenAICompatibleProbeAvailable || got.ModelCount != 1 {
			t.Fatalf("probe = %+v, want available with 1 model", got)
		}
	})
	t.Run("auth invalid", func(t *testing.T) {
		srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
		})
		got := ProbeOpenAICompatible(context.Background(), OpenAICompatibleConfig{BaseURL: srv.URL, APIKey: "bad", DefaultModel: "test-model", AllowPrivate: true})
		if got.Status != OpenAICompatibleProbeAuthInvalid {
			t.Fatalf("probe = %+v, want auth_invalid", got)
		}
	})
	t.Run("quota exhausted", func(t *testing.T) {
		srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/models" {
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"insufficient_quota"}}`))
		})
		got := ProbeOpenAICompatible(context.Background(), OpenAICompatibleConfig{BaseURL: srv.URL, APIKey: "sk-test", DefaultModel: "test-model", AllowPrivate: true})
		if got.Status != OpenAICompatibleProbeQuota {
			t.Fatalf("probe = %+v, want quota_exhausted", got)
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		u := srv.URL
		origTLS := openAICompatibleTestTLSConfig
		openAICompatibleTestTLSConfig = &tls.Config{InsecureSkipVerify: true}
		srv.Close()
		t.Cleanup(func() { openAICompatibleTestTLSConfig = origTLS })
		got := ProbeOpenAICompatible(context.Background(), OpenAICompatibleConfig{BaseURL: u, APIKey: "sk-test", DefaultModel: "test-model", AllowPrivate: true})
		if got.Status != OpenAICompatibleProbeUnreachable {
			t.Fatalf("probe = %+v, want unreachable", got)
		}
	})
}

func TestListOpenAICompatibleModels(t *testing.T) {
	srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer sk-list" {
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"model-b","display_name":"Model B"},{"id":"model-a"},{"id":"model-b"}]}`))
	})
	catalog, err := ListOpenAICompatibleModels(context.Background(), OpenAICompatibleConfig{
		BaseURL: srv.URL, APIKey: "sk-list", DefaultModel: "model-a", AllowPrivate: true,
	})
	if err != nil {
		t.Fatalf("ListOpenAICompatibleModels: %v", err)
	}
	if len(catalog.Models) != 2 {
		t.Fatalf("models = %+v, want 2 deduplicated entries", catalog.Models)
	}
	if catalog.Models[0].ID != "model-b" || catalog.Models[0].Label != "Model B" || catalog.Models[0].Default {
		t.Fatalf("first model = %+v", catalog.Models[0])
	}
	if catalog.Models[1].ID != "model-a" || !catalog.Models[1].Default {
		t.Fatalf("second model = %+v, want default model-a", catalog.Models[1])
	}
	if _, err := ListOpenAICompatibleModels(context.Background(), OpenAICompatibleConfig{
		BaseURL: srv.URL, APIKey: "bad", DefaultModel: "model-a", AllowPrivate: true,
	}); err == nil {
		t.Fatal("expected auth error for a rejected key")
	}
}

func TestOpenAICompatibleSSRFPolicy(t *testing.T) {
	if err := validateOpenAIBaseURL("http://example.com/v1", false); err == nil {
		t.Fatal("http base_url must be rejected")
	}
	if err := validateOpenAIBaseURL("https://169.254.169.254/latest", true); err == nil {
		t.Fatal("metadata IP must be rejected even with allow_private")
	}
	if err := validateOpenAIBaseURL("https://localhost:8443/v1", false); err == nil {
		t.Fatal("loopback without allow_private must be rejected")
	}
	if err := validateOpenAIBaseURL("https://localhost:8443/v1", true); err != nil {
		t.Fatalf("loopback with allow_private should be accepted: %v", err)
	}
	if err := checkOpenAIAllowedIP([]byte{169, 254, 169, 254}, true); err == nil {
		t.Fatal("link-local metadata IP must be rejected")
	}
}

func TestOpenAICompatibleToolLoopAndUsage(t *testing.T) {
	var mu sync.Mutex
	reqNo := 0
	var secondReq map[string]any
	var firstReq map[string]any
	srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reqNo++
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		if r.Header.Get("Authorization") != "Bearer sk-test-secret-123456" {
			t.Errorf("unexpected auth header")
		}
		if reqNo == 1 {
			firstReq = decoded
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			// write_file, edit_file, read_file, shell in one assistant turn
			calls := []map[string]any{
				{"index": 0, "id": "call_w", "type": "function", "function": map[string]any{"name": "write_file", "arguments": `{"path":"note.txt","content":"hello world"}`}},
				{"index": 1, "id": "call_e", "type": "function", "function": map[string]any{"name": "edit_file", "arguments": `{"path":"note.txt","old_string":"world","new_string":"multica"}`}},
				{"index": 2, "id": "call_r", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"path":"note.txt"}`}},
				{"index": 3, "id": "call_s", "type": "function", "function": map[string]any{"name": "shell", "arguments": `{"command":"echo shell-ok"}`}},
			}
			for _, c := range calls {
				sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{"tool_calls": []map[string]any{c}}}}})
			}
			sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "tool_calls"}}})
			sseChunk(w, map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7, "prompt_tokens_details": map[string]any{"cached_tokens": 2}}})
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		secondReq = decoded
		w.Header().Set("Content-Type", "text/event-stream")
		sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": "all done"}}}})
		sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "stop"}}})
		sseChunk(w, map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 5}})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})
	workdir := t.TempDir()
	var usageMu sync.Mutex
	var liveUsage map[string]TokenUsage
	ses, err := newTestOpenAIBackend(srv.URL).Execute(context.Background(), "do the work", ExecOptions{
		Cwd:          workdir,
		SystemPrompt: "SYSTEM BRIEF CANARY",
		OnUsage: func(u map[string]TokenUsage) {
			usageMu.Lock()
			liveUsage = u
			usageMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	msgs, res := collectSession(t, ses)
	if res.Status != "completed" || res.Output != "all done" {
		t.Fatalf("result = %+v, want completed/all done", res)
	}
	if res.SessionID != "" {
		t.Fatalf("stateless P0 must report empty SessionID, got %q", res.SessionID)
	}
	if got, _ := os.ReadFile(filepath.Join(workdir, "note.txt")); string(got) != "hello multica" {
		t.Fatalf("note.txt = %q, want hello multica", string(got))
	}
	var toolUses, toolResults int
	for _, m := range msgs {
		if m.Type == MessageToolUse {
			toolUses++
		}
		if m.Type == MessageToolResult {
			toolResults++
			if m.Tool == "shell" && !strings.Contains(m.Output, "shell-ok") {
				t.Fatalf("shell tool output = %q", m.Output)
			}
			if m.Tool == "read_file" && !strings.Contains(m.Output, "hello multica") {
				t.Fatalf("read_file tool output = %q", m.Output)
			}
		}
	}
	if toolUses != 4 || toolResults != 4 {
		t.Fatalf("tool events = %d/%d, want 4/4", toolUses, toolResults)
	}
	if firstReq == nil || secondReq == nil {
		t.Fatal("expected two chat completion requests")
	}
	if tools, _ := firstReq["tools"].([]any); len(tools) != 4 {
		t.Fatalf("first request tools = %#v, want 4", firstReq["tools"])
	}
	msgsAny, _ := secondReq["messages"].([]any)
	if len(msgsAny) < 6 {
		t.Fatalf("second request messages = %d, want system+user+assistant+4 tool results", len(msgsAny))
	}
	sys, _ := msgsAny[0].(map[string]any)
	if sys["role"] != "system" || !strings.Contains(fmt.Sprint(sys["content"]), "SYSTEM BRIEF CANARY") {
		t.Fatalf("system prompt not inlined: %#v", sys)
	}
	usage := res.Usage["test-model"]
	if usage.InputTokens != 29 || usage.OutputTokens != 12 || usage.CacheReadTokens != 2 {
		t.Fatalf("usage = %+v, want input=29 output=12 cache=2", usage)
	}
	usageMu.Lock()
	if liveUsage["test-model"].OutputTokens != 12 {
		t.Fatalf("live OnUsage = %+v, want cumulative output=12", liveUsage)
	}
	usageMu.Unlock()
}

func TestOpenAICompatibleErrorsClassify(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   taskfailure.Reason
	}{
		{"auth", 401, `{"error":{"message":"invalid api key"}}`, taskfailure.ReasonAgentProviderAuthOrAccess},
		{"quota", 402, `{"error":{"message":"insufficient_quota"}}`, taskfailure.ReasonAgentProviderQuotaLimit},
		{"rate", 429, `{"error":{"message":"rate limit"}}`, taskfailure.ReasonAgentProviderCapacityOrRateLimit},
		{"server", 503, `{"error":{"message":"service unavailable"}}`, taskfailure.ReasonAgentProviderServerError},
		{"context", 400, `{"error":{"message":"context_length_exceeded: maximum context length"}}`, taskfailure.ReasonAgentContextOverflow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyOpenAIHTTPError(tc.status, []byte(tc.body))
			if got := taskfailure.Classify(err.Error()); got != tc.want {
				t.Fatalf("Classify(%q) = %q, want %q", err.Error(), got, tc.want)
			}
		})
	}
	if got := taskfailure.Classify("returned no parseable output: malformed tool_calls"); got != taskfailure.ReasonAgentEmptyOrUnparseableOutput {
		t.Fatalf("malformed tool_calls classified as %q", got)
	}
	if got := taskfailure.Classify("iteration limit: reached max turns (16) without a final answer"); got != taskfailure.ReasonIterationLimit {
		t.Fatalf("iteration limit classified as %q", got)
	}
}

func TestOpenAICompatibleMalformedToolCallsFail(t *testing.T) {
	srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{"tool_calls": []map[string]any{{"index": 0, "id": "x", "type": "function", "function": map[string]any{"name": "shell", "arguments": "{\"command\":"}}}}}}})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})
	ses, err := newTestOpenAIBackend(srv.URL).Execute(context.Background(), "run", ExecOptions{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	_, res := collectSession(t, ses)
	if res.Status != "failed" || !strings.Contains(res.Error, "malformed tool_calls") {
		t.Fatalf("result = %+v, want failed malformed tool_calls", res)
	}
}

func TestOpenAICompatibleEmptyOutputAndIterationLimitFail(t *testing.T) {
	srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "stop"}}})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})
	ses, err := newTestOpenAIBackend(srv.URL).Execute(context.Background(), "run", ExecOptions{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	_, res := collectSession(t, ses)
	if res.Status != "failed" || !strings.Contains(res.Error, "empty output") {
		t.Fatalf("result = %+v, want failed empty output", res)
	}
}

func TestOpenAICompatibleL0HasNoTools(t *testing.T) {
	var gotTools any = "unset"
	srv, _ := withOpenAIRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		gotTools = decoded["tools"]
		w.Header().Set("Content-Type", "text/event-stream")
		sseChunk(w, map[string]any{"choices": []map[string]any{{"delta": map[string]any{"content": "chat only"}, "finish_reason": "stop"}}})
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	})
	be := newTestOpenAIBackend(srv.URL)
	be.cfg.OpenAICompatible.CapabilityLevel = "L0"
	ses, err := be.Execute(context.Background(), "hello", ExecOptions{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	_, res := collectSession(t, ses)
	if res.Status != "completed" || gotTools != nil {
		t.Fatalf("res=%+v tools=%#v, want completed with no tools", res, gotTools)
	}
}
