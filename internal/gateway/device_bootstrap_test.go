package gateway

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestDeviceBootstrapProbe(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "magterm")
	if e := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' "+engine.Version+"\n"), 0700); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command("/bin/sh", "-c", deviceBootstrapProbe())
	cmd.Env = append(os.Environ(), "PATH="+home+":/usr/bin:/bin", "HOME="+home)
	out, e := cmd.Output()
	if e != nil {
		t.Fatal(e)
	}
	plan, e := parseDeviceBootstrapPlan(string(out))
	if e != nil || !plan.existing {
		t.Fatal(plan, e)
	}
	for _, bad := range []string{"MAGTERM_BOOTSTRAP:windows:amd64:yes:yes", "MAGTERM_BOOTSTRAP:existing\nMAGTERM_BOOTSTRAP:linux:amd64:yes:yes", "MAGTERM_BOOTSTRAP:linux:amd64:maybe:yes"} {
		if _, e = parseDeviceBootstrapPlan(bad); e == nil {
			t.Fatal("ambiguous/unsupported probe accepted")
		}
	}
	if e = os.WriteFile(bin, []byte("#!/bin/sh\nexit 126\n"), 0700); e != nil {
		t.Fatal(e)
	}
	cmd = exec.Command("/bin/sh", "-c", deviceBootstrapProbe())
	cmd.Env = append(os.Environ(), "PATH="+home+":/usr/bin:/bin", "HOME="+home)
	if e = cmd.Run(); e == nil {
		t.Fatal("denied native execution treated as compatible fallback")
	}
}

func TestBootstrapExplicitDenialNoInstall(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "magterm")
	if e := os.WriteFile(bin, []byte("#!/bin/sh\nexit 126\n"), 0700); e != nil {
		t.Fatal(e)
	}
	marker := filepath.Join(home, "called")
	if e := os.WriteFile(filepath.Join(home, "curl"), []byte("#!/bin/sh\ntouch "+shellWord(marker)+"\nexit 1\n"), 0700); e != nil {
		t.Fatal(e)
	}
	inv := engine.DeviceInvite{Name: "edge", Role: "terminal", Code: strings.Repeat("a", 48)}
	cmd := exec.Command("/bin/sh", "-c", deviceBootstrap("https://test.example", inv))
	cmd.Env = append(os.Environ(), "PATH="+home+":/usr/bin:/bin", "HOME="+home)
	if e := cmd.Run(); e == nil {
		t.Fatal("denial ignored")
	}
	if _, e := os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("fallback download attempted after denied execution")
	}
}

// This opt-in test verifies a published, signed binary delivered as a stream,
// without a target download, through a real device enrollment and execution.
// Use only when engine.Version is already publicly released.
func TestSignedArtifactBootstrapReal(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_SIGNED_ARTIFACT") != "1" {
		t.Skip("opt-in real published artifact")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	hub, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer hub.Close()
	remote, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer remote.Close()
	tok, e := remote.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	hs := httptest.NewServer(NewScopedMCPHandler(hub, "http://127.0.0.1"))
	defer hs.Close()
	rs := httptest.NewServer(Server{Store: remote, AdminToken: tok}.Handler())
	defer rs.Close()
	c, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); RunDeviceLinks(c, remote, rs.URL, tok) }()
	defer func() { stop(); <-done }()
	a, e := prepareDeviceArtifact(ctx, hub.Dir, runtime.GOOS, runtime.GOARCH, func(string) {})
	if e != nil {
		t.Fatal(e)
	}
	home := t.TempDir()
	if e = os.WriteFile(filepath.Join(home, "magterm"), []byte("#!/bin/sh\nprintf '0.0.0\\n'\n"), 0700); e != nil {
		t.Fatal(e)
	}
	// Any target-side download is a test failure, even if enrollment later succeeds.
	marker := filepath.Join(home, "download-called")
	if e = os.WriteFile(filepath.Join(home, "curl"), []byte("#!/bin/sh\ntouch "+shellWord(marker)+"\nexit 1\n"), 0700); e != nil {
		t.Fatal(e)
	}
	inv, e := hub.CreateDeviceInvite(engine.Admin, "stream-proof", "stream proof", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-s")
	cmd.Stdin = strings.NewReader(deviceBootstrapArtifact(hs.URL, inv, &a))
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+home+":/usr/bin:/bin", "MAGTERM_HOME="+remote.Dir, "MAGTERM_URL="+rs.URL)
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("signed stream install failed: %v (%s)", e, out)
	}
	if _, e = os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("target attempted download")
	}
	installed := filepath.Join(home, ".local", "bin", "magterm")
	if _, e = os.Stat(installed); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 50; i++ {
		if n, e := hub.Node(inv.Name); e == nil && hub.ProbeOneNode(ctx, n).Online {
			d := LocalWithBase(hub, engine.Admin, "http://127.0.0.1")
			v, e := d(ctx, "exec", []byte(`{"node":"stream-proof","argv":["printf","SIGNED_STREAM_OK"]}`))
			if e != nil || !strings.Contains(v.Text, "SIGNED_STREAM_OK") {
				t.Fatal("actual execution", e)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("streamed executable failed to connect")
}
