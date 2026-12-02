package gateway

import (
	"bytes"
	"compress/zlib"
	_ "embed"
	"encoding/base64"
	"encoding/json"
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
	pyCmd := `python3 -c 'import base64,zlib;exec(zlib.decompress(base64.b64decode("` + pyB64 + `")))'`

	nodeB64 := zlibBase64(nodePolyAgent)
	cfgB64 := base64.StdEncoding.EncodeToString(cfgRaw)
	nodeCmd := `MT_CFG="$(printf '%s' '` + cfgB64 + `' | base64 -d 2>/dev/null || printf '%s' '` + cfgB64 + `' | base64 -D)" node -e 'eval(require("node:zlib").inflateSync(Buffer.from("` + nodeB64 + `","base64")).toString())'`

	shCmd := `if command -v magterm >/dev/null 2>&1; then magterm join ` + encodedBundle + ` --autostart; elif command -v python3 >/dev/null 2>&1; then ` + pyCmd + `; elif command -v node >/dev/null 2>&1; then ` + nodeCmd + `; else echo "需要 magterm、python3 或 node 任一运行环境" >&2; exit 1; fi`

	return map[string]string{
		"python_cmd": pyCmd,
		"node_cmd":   nodeCmd,
		"sh_cmd":     shCmd,
	}
}
