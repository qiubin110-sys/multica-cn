package vpnconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseProxy(t *testing.T) {
	cases := []struct {
		in         string
		wantScheme string
		wantHost   string
		wantPort   int
		wantURL    string
		wantErr    bool
	}{
		{"http://127.0.0.1:7890", "http", "127.0.0.1", 7890, "http://127.0.0.1:7890", false},
		{"127.0.0.1:7890", "http", "127.0.0.1", 7890, "http://127.0.0.1:7890", false},
		{"socks5://localhost:1080", "socks5", "localhost", 1080, "socks5://localhost:1080", false},
		{"http://localhost", "http", "localhost", 80, "http://localhost:80", false},
		{"http://127.0.0.1:7890/path", "", "", 0, "", true},
		{"ftp://127.0.0.1:21", "", "", 0, "", true},
		{"", "", "", 0, "", true},
	}
	for _, tc := range cases {
		ep, err := ParseProxy(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("ParseProxy(%q) expected error, got %+v", tc.in, ep)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseProxy(%q) unexpected error: %v", tc.in, err)
		}
		if ep.Scheme != tc.wantScheme || ep.Host != tc.wantHost || ep.Port != tc.wantPort || ep.URL != tc.wantURL {
			t.Fatalf("ParseProxy(%q) = %+v, want scheme=%s host=%s port=%d url=%s", tc.in, ep, tc.wantScheme, tc.wantHost, tc.wantPort, tc.wantURL)
		}
	}
}

func TestSaveLoadAndNormalize(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "vpn.json")
	t.Setenv("MULTICA_VPN_CONFIG", cfgPath)

	cfg, exists, err := Load()
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if exists {
		t.Fatal("expected missing config to report exists=false")
	}
	if cfg.Enabled || cfg.DisplayName != "" || cfg.ExecutablePath != "" || cfg.ProxyURL != "" {
		t.Fatalf("unexpected default config: %+v", cfg)
	}

	exe := filepath.Join(dir, "my vpn.exe")
	if err := os.WriteFile(exe, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}
	normalized, err := Normalize(Config{Enabled: true, DisplayName: "  My VPN  ", ExecutablePath: `"` + exe + `"`, ProxyURL: "127.0.0.1:7890"})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if normalized.DisplayName != "My VPN" || normalized.ExecutablePath != exe || normalized.ProxyURL != "http://127.0.0.1:7890" || !normalized.Enabled {
		t.Fatalf("unexpected normalized config: %+v", normalized)
	}
	if err := Save(normalized); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, exists, err := Load()
	if err != nil || !exists {
		t.Fatalf("Load saved: exists=%v err=%v", exists, err)
	}
	if loaded != normalized {
		t.Fatalf("loaded %+v, want %+v", loaded, normalized)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"proxy_url": "http://127.0.0.1:7890"`) {
		t.Fatalf("unexpected saved JSON: %s", raw)
	}
}

func TestNormalizeRejectsMissingOrRelativeExecutable(t *testing.T) {
	if _, err := Normalize(Config{ExecutablePath: "vpn.exe", ProxyURL: "http://127.0.0.1:7890"}); err == nil {
		t.Fatal("expected relative executable path to be rejected")
	}
	if _, err := Normalize(Config{ExecutablePath: filepath.Join(t.TempDir(), "missing.exe"), ProxyURL: "http://127.0.0.1:7890"}); err == nil {
		t.Fatal("expected missing executable path to be rejected")
	}
	if _, err := Normalize(Config{ExecutablePath: t.TempDir(), ProxyURL: "http://127.0.0.1:7890"}); err == nil {
		t.Fatal("expected directory path to be rejected")
	}
}
