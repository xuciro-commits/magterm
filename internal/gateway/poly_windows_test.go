package gateway

import (
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestWindowsPolyJoinMintAndScriptSyntax(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("test"))
	defer relaySrv.Close()

	st, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tok, _ := st.AdminToken()
	_ = st.SetRelayAddress(relaySrv.URL)
	gw := Server{Store: st, AdminToken: tok}

	minted, err := gw.MintRelayJoin(engine.Admin, "win-box", "Windows 工作站", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"ps1_cmd", "ps1_install_cmd", "sh_cmd", "python_cmd", "node_cmd"} {
		v, _ := minted[key].(string)
		if strings.TrimSpace(v) == "" {
			t.Fatalf("missing %s in MintRelayJoin response", key)
		}
	}
	ps1Cmd := minted["ps1_cmd"].(string)
	if !strings.Contains(ps1Cmd, "FromBase64String") || !strings.Contains(ps1Cmd, "Get-Command node") || !strings.Contains(ps1Cmd, "Get-Command python") {
		t.Fatalf("ps1_cmd missing multi-runtime detection: %s", ps1Cmd)
	}
	ps1Install := minted["ps1_install_cmd"].(string)
	if !strings.Contains(ps1Install, "magterm-agent-windows-$arch.zip") || !strings.Contains(ps1Install, "/dl/magterm-agent-windows-$arch.zip") || !strings.Contains(ps1Install, "magterm-agent.exe") {
		t.Fatalf("terminal ps1_install_cmd must bind pure magterm-agent Windows zip: %s", ps1Install)
	}
	unixInstall := minted["install_cmd"].(string)
	if !strings.Contains(unixInstall, "magterm-agent-${OS}-${ARCH}.tar.gz") || !strings.Contains(unixInstall, "/dl/magterm-agent-${OS}-${ARCH}.tar.gz") {
		t.Fatalf("terminal install_cmd must bind pure magterm-agent tarball: %s", unixInstall)
	}
	// Gateway role must continue binding the full magterm controller binary.
	mintedGw, err := gw.MintRelayJoinWithRole(engine.Admin, "gw-peer", "二级网关", "gateway", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mintedGw["ps1_install_cmd"].(string), "magterm-windows-$arch.zip") || !strings.Contains(mintedGw["install_cmd"].(string), "magterm-${OS}-${ARCH}.tar.gz") {
		t.Fatalf("gateway role must bind full magterm archive: ps1=%s sh=%s", mintedGw["ps1_install_cmd"], mintedGw["install_cmd"])
	}

	// Verify embedded poly_agent.py compiles cleanly even when fcntl/pty/termios are absent (simulated Windows Python)
	if py, err := exec.LookPath("python3"); err == nil {
		out, cErr := exec.Command(py, "-c", "import ast; ast.parse(open('poly_agent.py').read())").CombinedOutput()
		if cErr != nil {
			t.Fatalf("poly_agent.py syntax error: %s (%v)", out, cErr)
		}
	}
	if node, err := exec.LookPath("node"); err == nil {
		out, cErr := exec.Command(node, "--check", "poly_agent.js").CombinedOutput()
		if cErr != nil {
			t.Fatalf("poly_agent.js syntax error: %s (%v)", out, cErr)
		}
	}
}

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
