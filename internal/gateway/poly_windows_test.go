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
	if !strings.Contains(ps1Install, "magterm-windows-$arch.zip") || !strings.Contains(ps1Install, "/dl/magterm-windows-$arch.zip") {
		t.Fatalf("ps1_install_cmd missing Windows zip download URL: %s", ps1Install)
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
