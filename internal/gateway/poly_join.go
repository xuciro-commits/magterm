package gateway

import (
	"bytes"
	"compress/zlib"
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"magterm/internal/version"
	"magterm/scripts/signing"
	"math/big"
	"strings"
)

//go:embed poly_agent.py
var pythonPolyAgent string

//go:embed poly_agent.js
var nodePolyAgent string

func zlibBase64(src string) string {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	_, _ = w.Write([]byte(src))
	_ = w.Close()
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func buildWindowsInstallAndJoinPS1(relayURL, encodedBundle string) string {
	return buildWindowsInstallAndJoinPS1WithRole(relayURL, encodedBundle, "terminal")
}

//go:embed unix_install.sh
var unixInstallTemplate string

//go:embed windows_install.ps1
var windowsInstallTemplate string

func buildWindowsInstallAndJoinPS1WithRole(relayURL, encodedBundle, role string) string {
	relayBase, hasPin := trimRelayURLPin(relayURL)
	isGw := strings.TrimSpace(role) == "gateway"
	prefix, exe, gw := "magterm-agent", "magterm-agent.exe", "$false"
	if isGw {
		prefix, exe, gw = "magterm", "magterm.exe", "$true"
	}
	pub, err := signing.PublicKeyPEM()
	if err != nil {
		return "throw 'Invalid embedded release verification key'"
	}
	block, _ := pem.Decode([]byte(pub))
	if block == nil {
		return "throw 'Invalid embedded release verification key'"
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	key, ok := parsed.(*rsa.PublicKey)
	if err != nil || !ok {
		return "throw 'Invalid embedded release verification key'"
	}
	xml := "<RSAKeyValue><Modulus>" + base64.StdEncoding.EncodeToString(key.N.Bytes()) + "</Modulus><Exponent>" + base64.StdEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()) + "</Exponent></RSAKeyValue>"
	release, component := version.AgentRelease, version.AgentVersion
	if isGw {
		release, component = version.Version, version.Version
	}
	gh := "https://github.com/xuciro-commits/magterm/releases/download/v" + release
	dl := "Get-MagtermRelease '" + gh + "'"
	if relayBase != "" && !hasPin {
		mirror := strings.ReplaceAll(relayBase, "'", "''") + "/dl"
		dl = "try { Get-MagtermRelease '" + mirror + "/v" + release + "' } catch { try { Get-MagtermRelease '" + mirror + "' } catch { " + dl + " } }"
	}
	script := strings.NewReplacer("@BUNDLE@", strings.ReplaceAll(encodedBundle, "'", "''"), "@VERSION@", component, "@RELEASE@", release, "@PREFIX@", prefix, "@EXE@", exe, "@GATEWAY@", gw, "@KEY@", xml, "@DOWNLOAD@", dl).Replace(windowsInstallTemplate)
	// The short-code response is a native PowerShell script, not a huge
	// polyglot payload. Drop comments/indentation; preserve line boundaries.
	var lines []string
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func buildPolyJoinScripts(jb JoinBundle, relayURL, encodedBundle string, nearby bool) map[string]string {
	sig := jb.ProofSig
	if sig == "" {
		sig = jb.Token
	}
	nearbyFlag := "0"
	if nearby {
		nearbyFlag = "1"
	}
	cfgRaw, _ := json.Marshal(map[string]string{
		"gw":     relayURL,
		"n":      jb.Name,
		"id":     jb.NodeID,
		"ep":     jb.EPPub,
		"t":      jb.Ticket,
		"k":      sig,
		"cp":     jb.CtrlPEM,
		"cf":     jb.CtrlFP,
		"ec":     jb.CertPEM,
		"ek":     jb.KeyPEM,
		"nearby": nearbyFlag,
	})
	pyFull := "CFG_JSON=" + strconvQuote(string(cfgRaw)) + "\n" + pythonPolyAgent
	pyB64 := zlibBase64(pyFull)
	pyInline := `import base64,zlib;exec(zlib.decompress(base64.b64decode("` + pyB64 + `")))`
	pyCmd := `python3 -c '` + pyInline + `'`
	pyCmdFallback := `python -c '` + pyInline + `'`

	nodeB64 := zlibBase64(nodePolyAgent)
	cfgB64 := base64.StdEncoding.EncodeToString(cfgRaw)
	nodeInline := `eval(require("node:zlib").inflateSync(Buffer.from("` + nodeB64 + `","base64")).toString())`
	nodeCmd := `MT_CFG="$(printf '%s' '` + cfgB64 + `' | base64 -d 2>/dev/null || printf '%s' '` + cfgB64 + `' | base64 -D)" node -e '` + nodeInline + `'`

	shInstall := strings.TrimSpace(buildInstallAndJoinCmdWithRole(encodedBundle, relayURL, jb.Role))
	isNotAndroid := `[ -z "${TERMUX_VERSION:-}" ] && [ "$(uname -o 2>/dev/null || true)" != "Android" ]`
	hasNativeUnix := `(command -v magterm-agent >/dev/null 2>&1 || [ -x "$HOME/.local/bin/magterm-agent" ] || command -v magterm >/dev/null 2>&1 || [ -x "$HOME/.local/bin/magterm" ])`
	// Existing native installations on macOS/Linux enter the verified installer for upgrade and legacy migration.
	shCmd := `if ` + isNotAndroid + ` && ` + hasNativeUnix + `; then ` + shInstall + `; elif command -v magterm-agent >/dev/null 2>&1; then magterm-agent join --autostart ` + encodedBundle + `; elif command -v python3 >/dev/null 2>&1; then ` + pyCmd + `; elif command -v python >/dev/null 2>&1; then ` + pyCmdFallback + `; elif command -v node >/dev/null 2>&1; then ` + nodeCmd + `; elif ` + isNotAndroid + `; then ` + shInstall + `; else echo "需要 magterm-agent/magterm、python3/python 或 node 任一运行环境（安卓 Termux 可运行 pkg install -y python）" >&2; exit 1; fi`
	if jb.IsGatewayRole() {
		shCmd = shInstall
	}

	ps1Install := buildWindowsInstallAndJoinPS1WithRole(relayURL, encodedBundle, jb.Role)
	ps1Node := `$env:MT_CFG=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('` + cfgB64 + `')); node -e '` + nodeInline + `'`
	ps1Py := `python -c '` + pyInline + `'`
	ps1PyLauncher := `py -3 -c '` + pyInline + `'`
	// Existing native installations always enter the verified installer.
	ps1Native := `if ((Get-Command magterm-agent -ErrorAction SilentlyContinue) -or (Get-Command magterm -ErrorAction SilentlyContinue)) { ` + ps1Install + ` } `
	ps1Cmd := ps1Native + `elseif (Get-Command node -ErrorAction SilentlyContinue) { ` + ps1Node + ` } elseif (Get-Command python -ErrorAction SilentlyContinue) { ` + ps1Py + ` } elseif (Get-Command py -ErrorAction SilentlyContinue) { ` + ps1PyLauncher + ` } else { ` + ps1Install + ` }`
	if jb.IsGatewayRole() {
		ps1Cmd = ps1Install
	}

	return map[string]string{
		"python_cmd":      pyCmd,
		"node_cmd":        nodeCmd,
		"sh_cmd":          shCmd,
		"ps1_cmd":         ps1Cmd,
		"ps1_install_cmd": ps1Install,
	}
}
