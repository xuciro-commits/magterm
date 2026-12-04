package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"magterm/internal/relay"
	"magterm/internal/update"
)

const (
	ShortJoinTTL              = 5 * time.Minute
	ShortJoinMaxWrongAttempts = 3
	shortJoinIPWindow         = time.Minute
	shortJoinIPMaxFailures    = 12
	shortJoinSharedMaxFails   = 24
	shortJoinTemplateTTL      = 6 * time.Hour
)

type shortJoinEntry struct {
	FullCode       string
	Formatted      string
	Slot           string
	Secret         string
	NodeName       string
	Label          string
	Role           string
	RelayURL       string
	Commands       map[string]string
	ExpiresAt      int64
	Failures       int
	Consumed       bool
	ConsumedReason string // "used" | "locked" | "expired"
}

type shortJoinTemplate struct {
	NodeName  string
	Label     string
	Role      string
	RelayURL  string
	Commands  map[string]string
	UpdatedAt int64
}

type shortJoinBucket struct {
	bySlot     map[string]*shortJoinEntry
	slotByNode map[string]string
	templates  map[string]shortJoinTemplate
	ipFails    map[string][]int64
	hooks      []func()
}

var (
	shortJoinMu      sync.Mutex
	shortJoinBuckets = map[string]*shortJoinBucket{}
)

func normShortJoinDir(dir string) string {
	d := strings.TrimSpace(dir)
	if d == "" {
		return "_default_"
	}
	return filepath.Clean(d)
}

func getShortJoinBucketLocked(dir string) *shortJoinBucket {
	key := normShortJoinDir(dir)
	b, ok := shortJoinBuckets[key]
	if !ok {
		b = &shortJoinBucket{
			bySlot:     make(map[string]*shortJoinEntry),
			slotByNode: make(map[string]string),
			templates:  make(map[string]shortJoinTemplate),
			ipFails:    make(map[string][]int64),
		}
		shortJoinBuckets[key] = b
	}
	return b
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func gcShortJoinBucketLocked(b *shortJoinBucket, now int64) {
	grace := int64(2 * 60 * 1000)
	for slot, e := range b.bySlot {
		if now > e.ExpiresAt+grace {
			delete(b.bySlot, slot)
			if b.slotByNode[e.NodeName] == slot {
				delete(b.slotByNode, e.NodeName)
			}
		}
	}
	tExp := shortJoinTemplateTTL.Milliseconds()
	for node, tpl := range b.templates {
		if now-tpl.UpdatedAt > tExp {
			delete(b.templates, node)
		}
	}
	win := shortJoinIPWindow.Milliseconds()
	for ip, tsList := range b.ipFails {
		kept := tsList[:0]
		for _, ts := range tsList {
			if now-ts < win {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(b.ipFails, ip)
		} else {
			b.ipFails[ip] = kept
		}
	}
}

func randomShortJoinCodeLocked(b *shortJoinBucket) (full, slot, secret string) {
	const alpha = relay.ShortJoinAlphabet
	const alphaLen = byte(len(alpha))
	const maxAccept = byte(248 - 1)

	pickChar := func() byte {
		var buf [1]byte
		for {
			_, _ = rand.Read(buf[:])
			if buf[0] <= maxAccept {
				return alpha[buf[0]%alphaLen]
			}
		}
	}
	for attempt := 0; attempt < 64; attempt++ {
		var raw [8]byte
		for i := range raw {
			raw[i] = pickChar()
		}
		f := string(raw[:])
		sl := f[:4]
		if existing, exists := b.bySlot[sl]; !exists || existing.Consumed {
			return f, sl, f[4:]
		}
	}
	var raw [8]byte
	for i := range raw {
		raw[i] = pickChar()
	}
	f := string(raw[:])
	return f, f[:4], f[4:]
}

func RegisterShortJoinHook(dir string, fn func()) {
	if fn == nil {
		return
	}
	shortJoinMu.Lock()
	b := getShortJoinBucketLocked(dir)
	b.hooks = append(b.hooks, fn)
	shortJoinMu.Unlock()
}

func fireShortJoinHooks(hooks []func()) {
	for _, fn := range hooks {
		if fn != nil {
			fn()
		}
	}
}

func MintShortJoin(dir, nodeName, label, role, relayURL string, commands map[string]string) (formatted string, rawCode string, expiresAt int64) {
	now := time.Now().UnixMilli()
	exp := now + ShortJoinTTL.Milliseconds()
	cmds := cloneStringMap(commands)

	shortJoinMu.Lock()
	b := getShortJoinBucketLocked(dir)
	gcShortJoinBucketLocked(b, now)

	if nodeName != "" {
		for sl, ex := range b.bySlot {
			if ex.NodeName == nodeName {
				delete(b.bySlot, sl)
			}
		}
		delete(b.slotByNode, nodeName)
	}
	full, slot, secret := randomShortJoinCodeLocked(b)
	formatted = relay.FormatShortJoinCode(full)
	entry := &shortJoinEntry{
		FullCode:  full,
		Formatted: formatted,
		Slot:      slot,
		Secret:    secret,
		NodeName:  nodeName,
		Label:     label,
		Role:      strings.TrimSpace(role),
		RelayURL:  strings.TrimSpace(relayURL),
		Commands:  cmds,
		ExpiresAt: exp,
	}
	b.bySlot[slot] = entry
	if nodeName != "" {
		b.slotByNode[nodeName] = slot
		b.templates[nodeName] = shortJoinTemplate{
			NodeName:  nodeName,
			Label:     label,
			Role:      strings.TrimSpace(role),
			RelayURL:  strings.TrimSpace(relayURL),
			Commands:  cmds,
			UpdatedAt: now,
		}
	}
	hooks := append(([]func())(nil), b.hooks...)
	shortJoinMu.Unlock()

	fireShortJoinHooks(hooks)
	time.AfterFunc(ShortJoinTTL+750*time.Millisecond, func() {
		shortJoinMu.Lock()
		b2 := getShortJoinBucketLocked(dir)
		hk := append(([]func())(nil), b2.hooks...)
		shortJoinMu.Unlock()
		fireShortJoinHooks(hk)
	})
	return formatted, full, exp
}

func RefreshShortJoin(dir, nodeName string) (formatted string, rawCode string, expiresAt int64, relayURL string, err error) {
	nodeName = strings.TrimSpace(nodeName)
	if nodeName == "" {
		return "", "", 0, "", errors.New("缺少设备名称")
	}
	shortJoinMu.Lock()
	b := getShortJoinBucketLocked(dir)
	tpl, ok := b.templates[nodeName]
	shortJoinMu.Unlock()
	if !ok || len(tpl.Commands) == 0 {
		return "", "", 0, "", errors.New("当前邀请会话已失效，请关闭后重新生成邀请")
	}
	fmtCode, full, exp := MintShortJoin(dir, tpl.NodeName, tpl.Label, tpl.Role, tpl.RelayURL, tpl.Commands)
	return fmtCode, full, exp, tpl.RelayURL, nil
}

func RevokeShortJoinForNode(dir, nodeName string) {
	nodeName = strings.TrimSpace(nodeName)
	if nodeName == "" {
		return
	}
	shortJoinMu.Lock()
	b := getShortJoinBucketLocked(dir)
	for sl, ex := range b.bySlot {
		if ex.NodeName == nodeName {
			delete(b.bySlot, sl)
		}
	}
	delete(b.slotByNode, nodeName)
	delete(b.templates, nodeName)
	hooks := append(([]func())(nil), b.hooks...)
	shortJoinMu.Unlock()
	fireShortJoinHooks(hooks)
}

func HasActiveShortJoinClaim(dir string) bool {
	now := time.Now().UnixMilli()
	shortJoinMu.Lock()
	defer shortJoinMu.Unlock()
	b := getShortJoinBucketLocked(dir)
	for _, e := range b.bySlot {
		if e.ExpiresAt > now {
			return true
		}
	}
	return false
}

func ActiveShortJoinRelay(dir string) string {
	now := time.Now().UnixMilli()
	shortJoinMu.Lock()
	defer shortJoinMu.Unlock()
	b := getShortJoinBucketLocked(dir)
	for _, e := range b.bySlot {
		if e.ExpiresAt > now && e.RelayURL != "" {
			return e.RelayURL
		}
	}
	return ""
}

func ActiveShortJoinSlots(dir string) []relay.JoinSlotAnnouncement {
	now := time.Now().UnixMilli()
	shortJoinMu.Lock()
	defer shortJoinMu.Unlock()
	b := getShortJoinBucketLocked(dir)
	gcShortJoinBucketLocked(b, now)
	var out []relay.JoinSlotAnnouncement
	for _, e := range b.bySlot {
		if e.ExpiresAt <= now {
			continue
		}
		remS := int((e.ExpiresAt-now)/1000) + 5
		if remS < 5 {
			remS = 5
		}
		out = append(out, relay.JoinSlotAnnouncement{
			SlotHash: relay.JoinSlotHash(e.Slot),
			TTLS:     remS,
		})
	}
	return out
}

func shortJoinClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr)); err == nil && host != "" {
		return host
	}
	if raw := strings.TrimSpace(r.RemoteAddr); raw != "" {
		return raw
	}
	return "_relay_shared_"
}

func ipRateLimitedLocked(b *shortJoinBucket, ip string, now int64) bool {
	if ip == "" {
		ip = "_relay_shared_"
	}
	limit := shortJoinIPMaxFailures
	if ip == "_relay_shared_" {
		limit = shortJoinSharedMaxFails
	}
	win := shortJoinIPWindow.Milliseconds()
	tsList := b.ipFails[ip]
	kept := tsList[:0]
	for _, ts := range tsList {
		if now-ts < win {
			kept = append(kept, ts)
		}
	}
	b.ipFails[ip] = kept
	return len(kept) >= limit
}

func recordIPFailureLocked(b *shortJoinBucket, ip string, now int64) {
	if ip == "" {
		ip = "_relay_shared_"
	}
	b.ipFails[ip] = append(b.ipFails[ip], now)
}

func claimShortJoinCore(dir, rawCode, clientIP string) (status int, entryCopy shortJoinEntry, errMsg string) {
	st, ent, _, _, msg := claimShortJoinAtomic(dir, rawCode, clientIP, false)
	return st, ent, msg
}

// claimShortJoinAtomic validates and consumes rawCode—and optionally mints a single-use
// 8-char execution token—within ONE shortJoinMu critical section so concurrent Refresh/Revoke
// can never race between human PIN verification and execution token creation.
func claimShortJoinAtomic(dir, rawCode, clientIP string, mintExec bool) (status int, entryCopy shortJoinEntry, execCode string, slotHash string, errMsg string) {
	full, slot, ok := relay.NormalizeShortJoinCode(rawCode)
	if !ok {
		return http.StatusBadRequest, shortJoinEntry{}, "", "", "请输入完整的 8 位有效验证码（不含 0/O/1/I/L）"
	}
	secret := full[4:]
	now := time.Now().UnixMilli()

	var hooks []func()
	shortJoinMu.Lock()
	b := getShortJoinBucketLocked(dir)
	gcShortJoinBucketLocked(b, now)

	if ipRateLimitedLocked(b, clientIP, now) {
		shortJoinMu.Unlock()
		return http.StatusTooManyRequests, shortJoinEntry{}, "", "", "验证尝试过于频繁，请 1 分钟后再试"
	}

	e, exists := b.bySlot[slot]
	if !exists {
		recordIPFailureLocked(b, clientIP, now)
		shortJoinMu.Unlock()
		return http.StatusNotFound, shortJoinEntry{}, "", "", "验证码无效或已过期，请在主控端核对或点击「换一个码」"
	}
	if now >= e.ExpiresAt {
		e.Consumed = true
		e.ConsumedReason = "expired"
		recordIPFailureLocked(b, clientIP, now)
		shortJoinMu.Unlock()
		return http.StatusGone, shortJoinEntry{}, "", "", "验证码已超过 5 分钟有效期，请在主控端点击「换一个码」"
	}
	if e.Consumed {
		recordIPFailureLocked(b, clientIP, now)
		reason := e.ConsumedReason
		shortJoinMu.Unlock()
		if reason == "locked" {
			return http.StatusGone, shortJoinEntry{}, "", "", "验证码连续输错满 3 次已熔断销毁，请在主控端点击「换一个码」"
		}
		return http.StatusGone, shortJoinEntry{}, "", "", "该一次性验证码已被提取并自动销毁，如需再次获取请点「换一个码」"
	}

	if subtle.ConstantTimeCompare([]byte(e.Secret), []byte(secret)) != 1 {
		e.Failures++
		recordIPFailureLocked(b, clientIP, now)
		if e.Failures >= ShortJoinMaxWrongAttempts {
			e.Consumed = true
			e.ConsumedReason = "locked"
			hooks = append(([]func())(nil), b.hooks...)
			shortJoinMu.Unlock()
			fireShortJoinHooks(hooks)
			return http.StatusGone, shortJoinEntry{}, "", "", "连续输入错误满 3 次，验证码已自动熔断销毁，请在主控端点击「换一个码」"
		}
		rem := ShortJoinMaxWrongAttempts - e.Failures
		shortJoinMu.Unlock()
		return http.StatusUnauthorized, shortJoinEntry{}, "", "", fmt.Sprintf("验证码不正确（还可重试 %d 次，满 3 次自动销毁）", rem)
	}

	e.Consumed = true
	e.ConsumedReason = "used"
	entryCopy = *e
	entryCopy.Commands = cloneStringMap(e.Commands)

	if mintExec {
		exp := now + ShortJoinTTL.Milliseconds()
		exFull, exSlot, exSecret := randomShortJoinCodeLocked(b)
		b.bySlot[exSlot] = &shortJoinEntry{
			FullCode:  exFull,
			Formatted: relay.FormatShortJoinCode(exFull),
			Slot:      exSlot,
			Secret:    exSecret,
			NodeName:  entryCopy.NodeName,
			Label:     entryCopy.Label,
			Role:      entryCopy.Role,
			RelayURL:  entryCopy.RelayURL,
			Commands:  cloneStringMap(entryCopy.Commands),
			ExpiresAt: exp,
		}
		execCode = exFull
		slotHash = relay.JoinSlotHash(exSlot)
		time.AfterFunc(ShortJoinTTL+750*time.Millisecond, func() {
			shortJoinMu.Lock()
			b2 := getShortJoinBucketLocked(dir)
			hk := append(([]func())(nil), b2.hooks...)
			shortJoinMu.Unlock()
			fireShortJoinHooks(hk)
		})
	}

	hooks = append(([]func())(nil), b.hooks...)
	shortJoinMu.Unlock()

	fireShortJoinHooks(hooks)
	return http.StatusOK, entryCopy, execCode, slotHash, ""
}

func isPowerShellClient(ua string) bool {
	low := strings.ToLower(ua)
	return strings.Contains(low, "powershell")
}

func handleShortJoinClaimHTTP(w http.ResponseWriter, r *http.Request, dir string) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		writeShortJoinResp(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式无效"})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(raw, &req) != nil {
		writeShortJoinResp(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式无效"})
		return
	}
	status, entry, execCode, slotHash, errMsg := claimShortJoinAtomic(dir, req.Code, shortJoinClientIP(r), true)
	if status != http.StatusOK {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "60")
		}
		writeShortJoinResp(w, status, map[string]any{"ok": false, "error": errMsg})
		return
	}
	if slotHash != "" {
		w.Header().Set("X-Magterm-Join-Slot", slotHash)
	}
	writeShortJoinResp(w, http.StatusOK, map[string]any{
		"ok":         true,
		"node":       entry.NodeName,
		"label":      entry.Label,
		"role":       entry.Role,
		"exec_token": execCode,
		"commands":   entry.Commands,
	})
}

func handleShortJoinScriptHTTP(w http.ResponseWriter, r *http.Request, dir, rawCode string) {
	q := r.URL.Query()
	forcePS1 := q.Has("ps1") || strings.EqualFold(q.Get("os"), "windows") || strings.EqualFold(q.Get("shell"), "ps1")
	forceSH := q.Has("sh") || strings.EqualFold(q.Get("shell"), "sh")
	wantPS1 := forcePS1 || (!forceSH && isPowerShellClient(r.UserAgent()))

	status, entry, errMsg := claimShortJoinCore(dir, rawCode, shortJoinClientIP(r))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if status != http.StatusOK {
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "60")
		}
		w.WriteHeader(status)
		safeMsg := strings.NewReplacer("'", "", "\"", "", "`", "", "$", "").Replace(errMsg)
		if wantPS1 {
			_, _ = io.WriteString(w, "Write-Error \"Magterm: "+safeMsg+"\"; break\n")
		} else {
			_, _ = io.WriteString(w, "echo 'Magterm: "+safeMsg+"' >&2; exit 1\n")
		}
		return
	}

	var script string
	if wantPS1 {
		script = entry.Commands["ps1_install_cmd"]
		if script == "" {
			script = entry.Commands["ps1_cmd"]
		}
	} else if entry.Role == "gateway" {
		script = entry.Commands["install_cmd"]
	} else {
		inst := entry.Commands["install_cmd"]
		sh := entry.Commands["sh_cmd"]
		if inst != "" && sh != "" {
			script = `if [ -n "${TERMUX_VERSION:-}" ] || [ "$(uname -o 2>/dev/null || true)" = "Android" ]; then ` + sh + `; else ` + inst + `; fi`
		} else if inst != "" {
			script = inst
		} else {
			script = sh
		}
	}
	if script == "" {
		script = entry.Commands["sh_cmd"]
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, script+"\n")
}

func writeShortJoinResp(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func mountShortJoinHTTPRoutes(mux *http.ServeMux, dir string, prefixes ...string) {
	if len(prefixes) == 0 {
		prefixes = []string{""}
	}
	for _, pfx := range prefixes {
		base := strings.TrimRight(pfx, "/") + "/j"
		mux.HandleFunc("GET "+base, func(w http.ResponseWriter, r *http.Request) {
			relay.ServeShortJoinLandingHTML(w)
		})
		mux.HandleFunc("GET "+base+"/{$}", func(w http.ResponseWriter, r *http.Request) {
			relay.ServeShortJoinLandingHTML(w)
		})
		mux.HandleFunc("POST "+base+"/claim", func(w http.ResponseWriter, r *http.Request) {
			handleShortJoinClaimHTTP(w, r, dir)
		})
		mux.HandleFunc("GET "+base+"/dl/{file}", func(w http.ResponseWriter, r *http.Request) {
			serveAllowedBootstrapArtifact(w, r, dir, r.PathValue("file"))
		})
		mux.HandleFunc("GET "+base+"/{code}", func(w http.ResponseWriter, r *http.Request) {
			code := strings.TrimSpace(r.PathValue("code"))
			if code == "" || code == "claim" {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleShortJoinScriptHTTP(w, r, dir, code)
		})
	}
}

func serveAllowedBootstrapArtifact(w http.ResponseWriter, r *http.Request, dir, name string) {
	name = strings.TrimSpace(name)
	switch name {
	case "magterm-windows-amd64.zip", "magterm-windows-arm64.zip",
		"magterm-linux-amd64.tar.gz", "magterm-linux-arm64.tar.gz",
		"magterm-darwin-amd64.tar.gz", "magterm-darwin-arm64.tar.gz",
		"magterm-agent-windows-amd64.zip", "magterm-agent-windows-arm64.zip",
		"magterm-agent-linux-amd64.tar.gz", "magterm-agent-linux-arm64.tar.gz",
		"magterm-agent-darwin-amd64.tar.gz", "magterm-agent-darwin-arm64.tar.gz",
		"magterm-relay-linux-amd64.tar.gz", "magterm-relay-linux-arm64.tar.gz":
	default:
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(normShortJoinDir(dir), "dl", name)
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=300")
	http.ServeFile(w, r, p)
}

func serveShortJoinOverMCPQuery(w http.ResponseWriter, r *http.Request, dir string) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if dlName := strings.TrimSpace(r.URL.Query().Get("dl")); dlName != "" && r.Method == http.MethodGet {
		serveAllowedBootstrapArtifact(w, r, dir, dlName)
		return
	}
	jVal := strings.TrimSpace(r.URL.Query().Get("j"))
	if r.Method == http.MethodPost && (jVal == "" || strings.EqualFold(jVal, "claim")) {
		handleShortJoinClaimHTTP(w, r, dir)
		return
	}
	if r.Method == http.MethodGet {
		if jVal == "" {
			relay.ServeShortJoinLandingHTML(w)
			return
		}
		handleShortJoinScriptHTTP(w, r, dir, jVal)
		return
	}
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func (s Server) buildShortJoinEndpoints(ctx context.Context, normRelay, rawCode string) (claimURL, irmCmd, curlCmd string) {
	u, pin, err := relay.ParseAddress(normRelay)
	if err != nil {
		return "", "", ""
	}
	pubBase := u.String()

	isLocalEmbedded := false
	if s.EmbeddedRelay != nil {
		est := s.EmbeddedRelay.Status()
		if est.Enabled && est.URL != "" && relay.PublicMCPBase(est.URL) == pubBase {
			isLocalEmbedded = true
		}
	}

	useNativeRootJ := true
	useLegacyMCPQuery := false
	var ingressID string

	if !isLocalEmbedded && s.Store != nil {
		pctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		hv := s.Store.ObserveRelayHealth(pctx, normRelay)
		cancel()
		if hv.Online && hv.Version != "" && !update.Newer(hv.Version, "1.2.7") {
			useNativeRootJ = false
			if hv.MCPIngresses <= 1 {
				useLegacyMCPQuery = true
			} else if fk, err := s.Store.FabricKey(); err == nil {
				ingressID = relay.MCPIngressID(fk.PubHex)
			}
		}
	}

	var scriptURL string
	switch {
	case useNativeRootJ:
		claimURL = pubBase + "/j"
		scriptURL = claimURL + "/" + rawCode
	case useLegacyMCPQuery:
		claimURL = pubBase + "/mcp?j"
		scriptURL = claimURL + "=" + rawCode
	default:
		claimURL = pubBase + "/m/" + ingressID + "/j"
		scriptURL = claimURL + "/" + rawCode
	}
	irmCmd, curlCmd = shortJoinDownloadCommands(scriptURL, pin)
	return
}

// The pin comes from the owner's authenticated console, not the webpage.
// curl's SPKI pin is the SHA-256 of the DER SubjectPublicKeyInfo. Replace
// platform PKI only with this explicit key check; unsupported curl backends
// must fail rather than silently execute an unverified bootstrap.
func shortJoinDownloadCommands(scriptURL, pin string) (ps, sh string) {
	shellQuote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'" }
	psQuote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
	winURL := scriptURL
	if strings.Contains(winURL, "?") {
		winURL += "&os=windows"
	} else {
		winURL += "?os=windows"
	}
	flags := "-fsS"
	if pin != "" {
		pub, e := hex.DecodeString(strings.TrimPrefix(pin, "pk_"))
		if e != nil || len(pub) != ed25519.PublicKeySize || !strings.HasPrefix(pin, "pk_") {
			return "", ""
		}
		der, e := x509.MarshalPKIXPublicKey(ed25519.PublicKey(pub))
		if e != nil {
			return "", ""
		}
		sum := sha256.Sum256(der)
		flags += " --proto '=https' --tlsv1.3 --insecure --pinnedpubkey 'sha256//" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	sh = `(set -eu; f=$(mktemp); trap 'rm -f "$f"' EXIT; curl ` + flags + ` -o "$f" ` + shellQuote(scriptURL) + ` && sh "$f")`
	if pin == "" {
		ps = "& ([scriptblock]::Create((Invoke-RestMethod -ErrorAction Stop -MaximumRedirection 0 " + psQuote(winURL) + ")))"
	} else {
		ps = "& { $f=[IO.Path]::GetTempFileName(); try { curl.exe " + flags + " -o $f " + psQuote(winURL) + "; if ($LASTEXITCODE -ne 0) { throw 'Pinned download failed; use the trusted console offline installer' }; & ([scriptblock]::Create([IO.File]::ReadAllText($f))) } finally { Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue } }"
	}
	return
}
