package gateway

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"magterm/internal/version"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPinnedRelayInstallerDoesNotDisableTLS(t *testing.T) {
	relayURL := "https://relay.example.test#pk_example"
	for _, role := range []string{"terminal", "gateway"} {
		sh := buildInstallAndJoinCmdWithRole("bundle", relayURL, role)
		ps := buildWindowsInstallAndJoinPS1WithRole(relayURL, "bundle", role)
		for _, script := range []string{sh, ps} {
			if !strings.Contains(script, "https://github.com/") || strings.Contains(script, "relay.example.test") || strings.Contains(script, "ServerCertificateValidationCallback") || strings.Contains(script, "-fsSLk") {
				t.Fatal("pinned relay binary download must use validated release origin")
			}
		}
	}
}

func TestPolyJoinUnixScriptEntersVerifiedInstallerForExistingNative(t *testing.T) {
	relayURL := "https://relay.example.test"
	termScripts := buildPolyJoinScripts(JoinBundle{Name: "mac-node", NodeID: "n1", Role: "terminal"}, relayURL, "mtjoin1_test", false)
	gwScripts := buildPolyJoinScripts(JoinBundle{Name: "gw-node", NodeID: "n2", Role: "gateway"}, relayURL, "mtjoin1_gw", false)

	if gwScripts["sh_cmd"] != buildInstallAndJoinCmdWithRole("mtjoin1_gw", relayURL, "gateway") {
		t.Fatal("gateway sh_cmd must always use verified native installer")
	}
	if !strings.Contains(termScripts["sh_cmd"], "SHA256SUMS.sig") || !strings.Contains(termScripts["sh_cmd"], "TERMUX_VERSION") {
		t.Fatalf("terminal sh_cmd missing verified installer or Termux guard: %s", termScripts["sh_cmd"])
	}
	if _, err := exec.LookPath("sh"); err == nil {
		for role, cmd := range map[string]string{"terminal": termScripts["sh_cmd"], "gateway": gwScripts["sh_cmd"]} {
			if out, sErr := exec.Command("sh", "-n", "-c", cmd).CombinedOutput(); sErr != nil {
				t.Fatalf("%s sh_cmd syntax error: %v (%s)", role, sErr, out)
			}
		}
	}

	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	for _, tool := range []string{"sh", "openssl", "curl", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("unsupported architecture")
	}

	asset := "magterm-agent-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	var packed bytes.Buffer
	gz := gzip.NewWriter(&packed)
	tw := tar.NewWriter(gz)
	newBin := []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo " + version.AgentVersion + "; exit 0; fi\nmkdir -p \"$HOME/.magterm\"\nprintf '%s' upgraded > \"$HOME/.magterm/joined_marker\"\n")
	_ = tw.WriteHeader(&tar.Header{Name: strings.TrimSuffix(asset, ".tar.gz") + "/magterm-agent", Mode: 0755, Size: int64(len(newBin)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(newBin)
	_ = tw.Close()
	_ = gz.Close()

	sum := sha256.Sum256(packed.Bytes())
	manifest := []byte(fmt.Sprintf("# magterm release v%s\n%x  %s\n", version.AgentRelease, sum, asset))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(manifest)
	sig, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	pub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "SHA256SUMS.txt":
			_, _ = w.Write(manifest)
		case "SHA256SUMS.sig":
			_, _ = w.Write(sig)
		case asset:
			_, _ = w.Write(packed.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Swap embedded public key inside generated sh_cmd for isolated local verification.
	realScripts := buildPolyJoinScripts(JoinBundle{Name: "mac-node", NodeID: "n1", Role: "terminal"}, srv.URL, "mtjoin1_live", false)
	realInstall := buildInstallAndJoinCmdWithRole("mtjoin1_live", srv.URL, "terminal")
	testInstall := strings.NewReplacer(
		"@VERSION@", version.AgentVersion,
		"@RELEASE@", version.AgentRelease,
		"@BIN@", "magterm-agent",
		"@BUNDLE@", "mtjoin1_live",
		"@KEY@", strings.TrimSpace(string(pub)),
		"@DOWNLOAD@", "get_release '"+srv.URL+"'",
	).Replace(strings.TrimSpace(unixInstallTemplate))
	shCmd := strings.ReplaceAll(realScripts["sh_cmd"], realInstall, testInstall)

	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	_ = os.MkdirAll(localBin, 0700)
	oldAgent := filepath.Join(localBin, "magterm-agent")
	// Old 1.2.28 binary fails if invoked directly with join instead of upgraded first.
	_ = os.WriteFile(oldAgent, []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo 1.2.28; exit 0; fi\necho ran-outdated-agent >&2\nexit 42\n"), 0755)

	cmd := exec.Command("sh", "-c", shCmd)
	cmd.Env = append(os.Environ(), "HOME="+home, "MAGTERM_HOME="+filepath.Join(home, ".magterm"), "PATH="+localBin+":"+os.Getenv("PATH"))
	if out, cErr := cmd.CombinedOutput(); cErr != nil {
		t.Fatalf("expected existing 1.2.28 agent to upgrade via verified installer, got err=%v out=%s", cErr, out)
	}
	marker, mErr := os.ReadFile(filepath.Join(home, ".magterm", "joined_marker"))
	if mErr != nil || string(marker) != "upgraded" {
		t.Fatalf("expected upgraded agent execution, got marker=%q err=%v", marker, mErr)
	}
}
