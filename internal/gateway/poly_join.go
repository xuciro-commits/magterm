package gateway

import (
	"bytes"
	"compress/zlib"
	_ "embed"
	"encoding/base64"
	"encoding/json"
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

func buildWindowsInstallAndJoinPS1WithRole(relayURL, encodedBundle, role string) string {
	relayBase, hasPin := trimRelayURLPin(relayURL)
	isGw := strings.TrimSpace(role) == "gateway"
	pkgPrefix := "magterm-agent"
	exeName := "magterm-agent.exe"
	preCheck := `if (Get-Command magterm-agent -ErrorAction SilentlyContinue) { magterm-agent join --autostart $mtJoin } elseif (Get-Command magterm -ErrorAction SilentlyContinue) { magterm join --autostart $mtJoin } else `
	if isGw {
		pkgPrefix = "magterm"
		exeName = "magterm.exe"
		preCheck = `if (Get-Command magterm -ErrorAction SilentlyContinue) { magterm join --autostart $mtJoin } else `
	}
	zipAsset := pkgPrefix + `-windows-$arch.zip`
	ghURI := `https://github.com/xuciro-commits/magterm/releases/latest/download/` + zipAsset
	tlsPre := `[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; `
	dlExpr := `Invoke-WebRequest -UseBasicParsing -Uri "` + ghURI + `" -OutFile $zip`
	if relayBase != "" {
		if hasPin {
			tlsPre += `$__prevCb = [Net.ServicePointManager]::ServerCertificateValidationCallback; `
			dlExpr = `try { [Net.ServicePointManager]::ServerCertificateValidationCallback = {$true}; Invoke-WebRequest -UseBasicParsing -TimeoutSec 6 -Uri "` + relayBase + `/dl/` + zipAsset + `" -OutFile $zip } catch { try { Invoke-WebRequest -UseBasicParsing -TimeoutSec 20 -Uri "` + relayBase + `/mcp?dl=` + zipAsset + `" -OutFile $zip } catch { [Net.ServicePointManager]::ServerCertificateValidationCallback = $__prevCb; Invoke-WebRequest -UseBasicParsing -Uri "` + ghURI + `" -OutFile $zip } } finally { [Net.ServicePointManager]::ServerCertificateValidationCallback = $__prevCb }`
		} else {
			dlExpr = `try { Invoke-WebRequest -UseBasicParsing -TimeoutSec 6 -Uri "` + relayBase + `/dl/` + zipAsset + `" -OutFile $zip } catch { try { Invoke-WebRequest -UseBasicParsing -TimeoutSec 20 -Uri "` + relayBase + `/mcp?dl=` + zipAsset + `" -OutFile $zip } catch { Invoke-WebRequest -UseBasicParsing -Uri "` + ghURI + `" -OutFile $zip } }`
		}
	}
	return `$ErrorActionPreference='Stop'; $mtJoin = '` + encodedBundle + `'; ` + tlsPre + preCheck + `{ $arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }; $dir = Join-Path $env:LOCALAPPDATA 'Magterm\bin'; New-Item -ItemType Directory -Force -Path $dir | Out-Null; $zip = Join-Path $env:TEMP ('magterm-' + [guid]::NewGuid().ToString('N') + '.zip'); $ext = Join-Path $env:TEMP ('magterm-' + [guid]::NewGuid().ToString('N')); try { ` + dlExpr + `; Expand-Archive -Force -Path $zip -DestinationPath $ext; $exe = Get-ChildItem -Path $ext -Recurse -Filter '` + exeName + `' | Select-Object -First 1; Copy-Item -Force $exe.FullName (Join-Path $dir '` + exeName + `'); $uPath = [Environment]::GetEnvironmentVariable('Path', 'User'); if (-not ($uPath -split ';' | Where-Object { $_ -eq $dir })) { [Environment]::SetEnvironmentVariable('Path', ($uPath.TrimEnd(';') + ';' + $dir).TrimStart(';'), 'User'); $env:Path += ';' + $dir }; & (Join-Path $dir '` + exeName + `') join --autostart $mtJoin } finally { Remove-Item -Recurse -Force $zip, $ext -ErrorAction SilentlyContinue } }`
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

	shNative := `if command -v magterm-agent >/dev/null 2>&1; then magterm-agent join --autostart ` + encodedBundle + `; elif command -v magterm >/dev/null 2>&1; then magterm join --autostart ` + encodedBundle + `; `
	if jb.IsGatewayRole() {
		shNative = `if command -v magterm >/dev/null 2>&1; then magterm join --autostart ` + encodedBundle + `; `
	}
	shCmd := shNative + `elif command -v python3 >/dev/null 2>&1; then ` + pyCmd + `; elif command -v python >/dev/null 2>&1; then ` + pyCmdFallback + `; elif command -v node >/dev/null 2>&1; then ` + nodeCmd + `; else echo "需要 magterm-agent/magterm、python3/python 或 node 任一运行环境（安卓 Termux 可运行 pkg install -y python）" >&2; exit 1; fi`

	ps1Install := buildWindowsInstallAndJoinPS1WithRole(relayURL, encodedBundle, jb.Role)
	ps1Node := `$env:MT_CFG=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('` + cfgB64 + `')); node -e '` + nodeInline + `'`
	ps1Py := `python -c '` + pyInline + `'`
	ps1PyLauncher := `py -3 -c '` + pyInline + `'`
	ps1Native := `if (Get-Command magterm-agent -ErrorAction SilentlyContinue) { magterm-agent join --autostart ` + encodedBundle + ` } elseif (Get-Command magterm -ErrorAction SilentlyContinue) { magterm join --autostart ` + encodedBundle + ` } `
	if jb.IsGatewayRole() {
		ps1Native = `if (Get-Command magterm -ErrorAction SilentlyContinue) { magterm join --autostart ` + encodedBundle + ` } `
	}
	ps1Cmd := ps1Native + `elseif (Get-Command node -ErrorAction SilentlyContinue) { ` + ps1Node + ` } elseif (Get-Command python -ErrorAction SilentlyContinue) { ` + ps1Py + ` } elseif (Get-Command py -ErrorAction SilentlyContinue) { ` + ps1PyLauncher + ` } else { ` + ps1Install + ` }`

	return map[string]string{
		"python_cmd":      pyCmd,
		"node_cmd":        nodeCmd,
		"sh_cmd":          shCmd,
		"ps1_cmd":         ps1Cmd,
		"ps1_install_cmd": ps1Install,
	}
}
