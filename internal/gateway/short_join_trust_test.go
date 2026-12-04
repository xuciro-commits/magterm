package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"io"
	"magterm/internal/relay"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShortJoinCommandsPinAndFailClosed(t *testing.T) {
	mt, e := relay.OpenManagedTLS(filepath.Join(t.TempDir(), "keys"))
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "printf VERIFIED_BOOTSTRAP") }))
	srv.TLS = mt.Config()
	srv.StartTLS()
	defer srv.Close()
	pin := mt.Pin()
	pub, _ := hex.DecodeString(strings.TrimPrefix(pin, "pk_"))
	der, e := x509.MarshalPKIXPublicKey(ed25519.PublicKey(pub))
	if e != nil {
		t.Fatal(e)
	}
	sum := sha256.Sum256(der)
	want := "sha256//" + base64.StdEncoding.EncodeToString(sum[:])
	_, ps, sh := (Server{}).buildShortJoinEndpoints(context.Background(), srv.URL+"#"+pin, "ABCDEFGH")
	for _, cmd := range []string{ps, sh} {
		if !strings.Contains(cmd, "--pinnedpubkey") || !strings.Contains(cmd, want) || strings.Contains(cmd, "ServerCertificateValidationCallback") || strings.Contains(cmd, " | sh") {
			t.Fatal("pin or fail-closed contract missing", cmd)
		}
	}
	// Even a downloader which leaves a partial script must never execute it on failure.
	fake := t.TempDir()
	if e = os.WriteFile(filepath.Join(fake, "curl"), []byte("#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -o ]; then shift; printf 'printf UNVERIFIED_EXECUTED' > \"$1\"; fi; shift; done\nexit 60\n"), 0700); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command("sh", "-c", sh)
	cmd.Env = append(os.Environ(), "PATH="+fake+":"+os.Getenv("PATH"))
	out, e := cmd.CombinedOutput()
	if e == nil || strings.Contains(string(out), "UNVERIFIED_EXECUTED") {
		t.Fatal("failed download executed", string(out), e)
	}
	// Real system curl: wrong pin must fail; successful support for Ed25519
	// depends on the installed TLS backend (e.g. older SecureTransport/Schannel).
	wrong := "pk_" + strings.Repeat("00", 32)
	_, bad := shortJoinDownloadCommands(srv.URL, wrong)
	if out, e = exec.Command("sh", "-c", bad).CombinedOutput(); e == nil || strings.Contains(string(out), "VERIFIED_BOOTSTRAP") {
		t.Fatal("wrong pin executed", string(out), e)
	}
	_, good := shortJoinDownloadCommands(srv.URL, pin)
	if out, e = exec.Command("sh", "-c", good).CombinedOutput(); e != nil {
		t.Logf("system curl could not complete pinned Ed25519 TLS; fails closed: %v %s", e, out)
	} else if string(out) != "VERIFIED_BOOTSTRAP" {
		t.Fatal(string(out))
	}
}
