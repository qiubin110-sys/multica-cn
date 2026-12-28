package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestParseDshModelCatalogFrame(t *testing.T) {
	cases := []struct {
		name      string
		output    string
		wantOK    bool
		wantCount int
	}{
		{
			name:   "empty catalog",
			output: "[1227/055919.343:ERROR:crashpad] noise\n{\"v\":1,\"type\":\"models\",\"models\":[]}\n",
			wantOK: true, wantCount: 0,
		},
		{
			name:   "two models",
			output: "noise\n{\"v\":1,\"type\":\"models\",\"models\":[{\"id\":\"deepseek-official/deepseek-v4-pro\"},{\"id\":\"deepseek-official/deepseek-flash\"}]}\n",
			wantOK: true, wantCount: 2,
		},
		{
			name:   "probe frame is not a models frame",
			output: "{\"v\":1,\"type\":\"probe\",\"runtime\":\"dsh\",\"plugin_version\":\"test\",\"protocol_version\":1}\n",
			wantOK: false,
		},
		{
			name:   "no json at all",
			output: "0.1.2-rc.1\n",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frame, ok := parseDshModelCatalogFrame(tc.output)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && len(frame.Models) != tc.wantCount {
				t.Fatalf("models = %d, want %d", len(frame.Models), tc.wantCount)
			}
		})
	}
}

func TestProbeDshModelCatalog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "dsh")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Run("empty catalog means no credential", func(t *testing.T) {
		path := write(t, `printf '%s\n' '{"v":1,"type":"models","models":[]}'`)
		got := probeDshModelCatalog(context.Background(), path)
		if got.verdict != dshCatalogEmpty {
			t.Fatalf("verdict = %v, want dshCatalogEmpty (%+v)", got.verdict, got)
		}
	})
	t.Run("models listed", func(t *testing.T) {
		path := write(t, `printf '%s\n' '{"v":1,"type":"models","models":[{"id":"a/b"}]}'`)
		got := probeDshModelCatalog(context.Background(), path)
		if got.verdict != dshCatalogOK || got.models != 1 {
			t.Fatalf("got %+v, want OK with 1 model", got)
		}
	})
	t.Run("no frame is transient", func(t *testing.T) {
		path := write(t, `echo boom >&2; exit 3`)
		got := probeDshModelCatalog(context.Background(), path)
		if got.verdict != dshCatalogUnavailable {
			t.Fatalf("got %+v, want dshCatalogUnavailable", got)
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := probeDshModelCatalog(ctx, "/nonexistent/dsh")
		if got.verdict != dshCatalogUnavailable {
			t.Fatalf("got %+v, want dshCatalogUnavailable", got)
		}
	})
}

func TestVpnGateAnyBlocked(t *testing.T) {
	var g vpnGateState
	if g.anyBlocked() {
		t.Fatal("zero-value gate must not report blocked")
	}
	none := map[string]bool{"codex": false, "grok": false}
	g.blockedSnapshot.Store(&none)
	if g.anyBlocked() {
		t.Fatal("all-unblocked snapshot must not report blocked")
	}
	one := map[string]bool{"codex": true, "grok": false}
	g.blockedSnapshot.Store(&one)
	if !g.anyBlocked() {
		t.Fatal("snapshot with a blocked provider must report blocked")
	}
}

func TestStartupMayProceedWithoutRuntimes_LocalGates(t *testing.T) {
	d := &Daemon{}
	wrapped := fmt.Errorf("failed to register runtimes for any of the 1 workspace(s): %w", errNoWorkspaceRuntimesRegistered)

	if d.startupMayProceedWithoutRuntimes(errors.New("some other error")) {
		t.Fatal("unrelated error must not be forgiven")
	}
	if d.startupMayProceedWithoutRuntimes(wrapped) {
		t.Fatal("empty machine must still fail startup")
	}

	d.dshNoCredential.Store(true)
	if !d.startupMayProceedWithoutRuntimes(wrapped) {
		t.Fatal("dsh without credential must let startup continue")
	}
	d.dshNoCredential.Store(false)
	if d.startupMayProceedWithoutRuntimes(wrapped) {
		t.Fatal("cleared dsh credential flag must not forgive")
	}

	snap := map[string]bool{"codex": true}
	d.vpnGate.blockedSnapshot.Store(&snap)
	if !d.startupMayProceedWithoutRuntimes(wrapped) {
		t.Fatal("VPN-gated providers must let startup continue")
	}
	unblocked := map[string]bool{"codex": false}
	d.vpnGate.blockedSnapshot.Store(&unblocked)
	if d.startupMayProceedWithoutRuntimes(wrapped) {
		t.Fatal("gate with nothing blocked must not forgive")
	}
}