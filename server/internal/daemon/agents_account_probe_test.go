package daemon

import "testing"

func TestParseCodexLoginStatus(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		stderr string
		want   accountProbeVerdict
	}{
		{"logged in via chatgpt", "Logged in using ChatGPT\n", "", accountProbeOK},
		{"not logged in", "Not logged in\n", "", accountProbeNotLoggedIn},
		{"empty output is inconclusive", "", "", accountProbeUnavailable},
		{"unrelated noise is inconclusive", "", "error reading auth file", accountProbeUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseCodexLoginStatus(tc.stdout, tc.stderr); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseGrokModelsOutput(t *testing.T) {
	authed := "Default model: grok-4.6\n\nAvailable models:\n  * grok-4.6 (default)\n  - grok-4.5\n"
	unauthEN := "You are not authenticated.\n\nDefault model: grok-4.6\n\nAvailable models:\n  * grok-4.6 (default)\n  - grok-4.5\n"
	unauthZH := "尚未完成身份验证。\n\n默认模型：grok-4.6\n\n可用模型：\n  * grok-4.6 （默认）\n  - grok-4.5\n"

	if v, n := parseGrokModelsOutput(authed, ""); v != accountProbeOK || n != 2 {
		t.Fatalf("authed: got verdict=%v models=%d, want OK/2", v, n)
	}
	if v, _ := parseGrokModelsOutput(unauthEN, ""); v != accountProbeNotLoggedIn {
		t.Fatalf("unauthEN: got %v, want not-logged-in", v)
	}
	if v, _ := parseGrokModelsOutput(unauthZH, ""); v != accountProbeNotLoggedIn {
		t.Fatalf("unauthZH: got %v, want not-logged-in", v)
	}
	if v, _ := parseGrokModelsOutput("something unexpected", ""); v != accountProbeUnavailable {
		t.Fatalf("garbage: got %v, want unavailable", v)
	}
}

func TestParseAntigravityModelsOutput(t *testing.T) {
	current := "gemini-helium-high\tGemini Helium (High)\n" +
		"gemini-helium-xhigh\tGemini Helium (XHigh)\n" +
		"gemini-helium-medium\tGemini Helium (Medium)\n" +
		"gemini-helium-low\tGemini Helium (Low)\n" +
		"gemini-4-hydrogen-high\tGemini Hydrogen (High)\n" +
		"gemini-4-hydrogen-xhigh\tGemini Hydrogen (XHigh)\n" +
		"gemini-4-hydrogen-medium\tGemini Hydrogen (Medium)\n" +
		"gemini-4-hydrogen-low\tGemini Hydrogen (Low)\n"
	if got := parseAntigravityModelsOutput(current); got != 8 {
		t.Fatalf("current format: got %d, want 8", got)
	}
	legacy := "gemini-3-pro\ngemini-3-flash\n"
	if got := parseAntigravityModelsOutput(legacy); got != 2 {
		t.Fatalf("legacy format: got %d, want 2", got)
	}
	banner := "Fetching available models...\nAvailable models:\n"
	if got := parseAntigravityModelsOutput(banner); got != 0 {
		t.Fatalf("banners only: got %d, want 0", got)
	}
	if got := parseAntigravityModelsOutput(""); got != 0 {
		t.Fatalf("empty: got %d, want 0", got)
	}
}

func TestParseMuseUsageOutput(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		stderr string
		want   accountProbeVerdict
	}{
		{"usage json", `{"plan":"meta","windows":[]}`, "", accountProbeOK},
		{"logged out", "", "muse usage: not logged in: run `muse login` first\n", accountProbeNotLoggedIn},
		{"logged out in stdout", "not logged in\n", "", accountProbeNotLoggedIn},
		{"empty", "", "", accountProbeUnavailable},
		{"garbage", "something unexpected", "", accountProbeUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseMuseUsageOutput(tc.stdout, tc.stderr); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOutputMentionsAuthFailure(t *testing.T) {
	for _, out := range []string{
		"You are not authenticated.",
		"尚未完成身份验证。",
		"Error: login required",
		"Please log in to continue",
	} {
		if !outputMentionsAuthFailure(out) {
			t.Fatalf("%q should be detected as auth failure", out)
		}
	}
	if outputMentionsAuthFailure("Available models:\n  * grok-4.6") {
		t.Fatal("normal model list must not look like an auth failure")
	}
}

func TestDoubaoProbeConflict(t *testing.T) {
	for _, out := range []string{
		"stderr: conflict: 登录会话正被其他 CLI 进程使用。请等待该进程退出，或在其终端按 Ctrl+C 后重试。",
		"conflict: 登录会话正被其他CLI进程使用",
		"error: exit status 7",
	} {
		if !doubaoProbeConflict(out, nil) {
			t.Fatalf("%q should be recognized as a transient Doubao session conflict", out)
		}
	}
	if doubaoProbeConflict("登录成功，账号已通过验证", nil) {
		t.Fatal("normal signed-in output must not look like a conflict")
	}
	if doubaoProbeConflict("尚未完成身份验证。", nil) {
		t.Fatal("a logged-out response must not be retried as a session conflict")
	}
}
