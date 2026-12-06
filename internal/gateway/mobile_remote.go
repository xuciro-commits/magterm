package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

type MobileDevice struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	TokenDigests []string `json:"token_digests"`
	CreatedAt    int64    `json:"created_at"`
	LastSeenAt   int64    `json:"last_seen_at"`
	PushSubID    string   `json:"push_sub_id,omitempty"`
	Model        string   `json:"model,omitempty"`
	Platform     string   `json:"platform,omitempty"`
}

type MobileDeviceView struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	CreatedAt      int64  `json:"created_at"`
	LastSeenAt     int64  `json:"last_seen_at"`
	PushSubscribed bool   `json:"push_subscribed"`
	PushChannel    string `json:"push_channel,omitempty"`
	Model          string `json:"model,omitempty"`
	Platform       string `json:"platform,omitempty"`
}

type mobileRemoteStateFile struct {
	Enabled *bool          `json:"enabled,omitempty"`
	Devices []MobileDevice `json:"devices,omitempty"`
}

type mobilePairWindow struct {
	Secret    string
	PinCode   string
	ExpiresAt int64
	Failures  int
}

type mobileBootTicket struct {
	DeviceID  string
	Dir       string
	ExpiresAt int64
}

var (
	mobileMu          sync.Mutex
	mobilePairByDir   = map[string]*mobilePairWindow{}
	mobileBootTickets = map[string]mobileBootTicket{}
	mobileEventCh     = make(chan struct{})
	mobileNoticeSeq   = map[string]uint64{}
	mobileLastNotice  = map[string]MobileNotice{}
	mobileNoticeWake  = map[string]chan struct{}{}
)

type MobileNotice struct {
	Seq       uint64 `json:"seq"`
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	JobID     string `json:"job_id,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

func RecordMobileNotice(dir, kind, title, body, jobID string) MobileNotice {
	dir = strings.TrimSpace(dir)
	mobileMu.Lock()
	seq := mobileNoticeSeq[dir] + 1
	mobileNoticeSeq[dir] = seq
	id := jobID
	if id == "" {
		id = "mn_" + mobileRandHex(6)
	}
	n := MobileNotice{
		Seq:       seq,
		ID:        id,
		Kind:      kind,
		Title:     title,
		Body:      body,
		JobID:     jobID,
		CreatedAt: time.Now().UnixMilli(),
	}
	mobileLastNotice[dir] = n
	if ch, ok := mobileNoticeWake[dir]; ok {
		close(ch)
		delete(mobileNoticeWake, dir)
	}
	mobileMu.Unlock()
	return n
}

func currentMobileNotice(dir string) (uint64, *MobileNotice) {
	mobileMu.Lock()
	defer mobileMu.Unlock()
	seq := mobileNoticeSeq[dir]
	if seq == 0 {
		return 0, nil
	}
	n := mobileLastNotice[dir]
	return seq, &n
}

func waitMobileNotice(ctx context.Context, dir string, sinceSeq uint64, maxWait time.Duration) (uint64, *MobileNotice) {
	mobileMu.Lock()
	if cur := mobileNoticeSeq[dir]; cur > sinceSeq {
		n := mobileLastNotice[dir]
		mobileMu.Unlock()
		return cur, &n
	}
	ch, ok := mobileNoticeWake[dir]
	if !ok {
		ch = make(chan struct{})
		mobileNoticeWake[dir] = ch
	}
	mobileMu.Unlock()

	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	case <-ctx.Done():
	}
	return currentMobileNotice(dir)
}

func classifyPushEndpoint(ep string) string {
	ep = strings.ToLower(strings.TrimSpace(ep))
	switch {
	case ep == "":
		return ""
	case strings.Contains(ep, "apple.com"):
		return "apns"
	case strings.Contains(ep, "googleapis.com"), strings.Contains(ep, "google.com"):
		return "fcm"
	default:
		return "webpush"
	}
}

func mobileWatch() <-chan struct{} {
	mobileMu.Lock()
	defer mobileMu.Unlock()
	return mobileEventCh
}

func notifyMobileChangeLocked() {
	close(mobileEventCh)
	mobileEventCh = make(chan struct{})
}

func MobileSnapshotStamp(dir string) string {
	if dir == "" {
		return ""
	}
	devs := listMobileDeviceViews(dir)
	if len(devs) == 0 {
		return ""
	}
	b, _ := json.Marshal(devs)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func mobileStatePath(dir string) string {
	return filepath.Join(dir, "mobile_remote.json")
}

func loadMobileStateLocked(dir string) mobileRemoteStateFile {
	var st mobileRemoteStateFile
	if b, err := os.ReadFile(mobileStatePath(dir)); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func saveMobileStateLocked(dir string, st mobileRemoteStateFile) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := mobileStatePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	err = os.Rename(tmp, mobileStatePath(dir))
	if err == nil {
		notifyMobileChangeLocked()
	}
	return err
}

func IsMobileRemoteEnabled(dir string) bool {
	if dir == "" {
		return false
	}
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	if st.Enabled == nil {
		return true
	}
	return *st.Enabled
}

func ShouldKeepMobileIngressTunnel(dir string) bool {
	if dir == "" {
		return false
	}
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	if st.Enabled != nil {
		return *st.Enabled
	}
	return len(st.Devices) > 0
}

func activateMobileRemoteDefaultIfUnset(dir string) {
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	if st.Enabled == nil {
		v := true
		st.Enabled = &v
		_ = saveMobileStateLocked(dir, st)
	}
}

func SetMobileRemoteEnabled(dir string, enabled bool) error {
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	v := enabled
	st.Enabled = &v
	if !enabled {
		delete(mobilePairByDir, dir)
	}
	return saveMobileStateLocked(dir, st)
}

func mobileRandHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func mobileTokenDigest(tok string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	return hex.EncodeToString(sum[:])
}

func ensureMobilePairWindowLocked(dir string, forceNew bool) *mobilePairWindow {
	now := time.Now().UnixMilli()
	cur := mobilePairByDir[dir]
	if !forceNew && cur != nil && cur.ExpiresAt > now+15_000 && cur.Failures < 5 {
		return cur
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(900000))
	pin := fmt.Sprintf("%06d", 100000+n.Int64())
	w := &mobilePairWindow{
		Secret:    "mp_" + mobileRandHex(10),
		PinCode:   pin,
		ExpiresAt: now + 5*60*1000,
	}
	mobilePairByDir[dir] = w
	return w
}

func inferMobileDeviceLabel(ua, custom string) string {
	custom = strings.TrimSpace(custom)
	if custom != "" && len(custom) <= 64 {
		return custom
	}
	low := strings.ToLower(ua)
	switch {
	case strings.Contains(low, "ipad"):
		return "iPad"
	case strings.Contains(low, "iphone"):
		return "iPhone"
	case strings.Contains(low, "openharmony"), strings.Contains(low, "harmonyos"):
		return "鸿蒙手机"
	case strings.Contains(low, "android"):
		return "Android 手机"
	case strings.Contains(low, "macintosh"):
		return "Mac 浏览器"
	default:
		return "移动设备"
	}
}

func redeemMobilePairCode(dir, code, ua, customLabel string) (rawToken string, dev MobileDevice, bootTicket string, err error) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if code == "" {
		return "", MobileDevice{}, "", errors.New("请输入配对码或重新扫描二维码")
	}
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	if st.Enabled != nil && !*st.Enabled {
		return "", MobileDevice{}, "", errors.New("电脑端已关闭手机远程控制")
	}
	now := time.Now().UnixMilli()
	win := mobilePairByDir[dir]
	if win == nil || win.ExpiresAt <= now {
		delete(mobilePairByDir, dir)
		return "", MobileDevice{}, "", errors.New("二维码或配对码已过期，请在电脑端点击「刷新二维码」重试")
	}
	matchedSecret := strings.HasPrefix(code, "mp_") && subtle.ConstantTimeCompare([]byte(win.Secret), []byte(code)) == 1
	matchedPIN := len(code) == 6 && subtle.ConstantTimeCompare([]byte(win.PinCode), []byte(code)) == 1
	if !matchedSecret && !matchedPIN {
		win.Failures++
		if win.Failures >= 5 {
			delete(mobilePairByDir, dir)
			return "", MobileDevice{}, "", errors.New("连续输入错误次数过多，配对码已自动作废，请在电脑上刷新")
		}
		return "", MobileDevice{}, "", errors.New("配对码不正确，请核对电脑屏幕上的 6 位数字")
	}
	delete(mobilePairByDir, dir)

	rawToken = "mdev_" + mobileRandHex(24)
	dev = MobileDevice{
		ID:           "md_" + mobileRandHex(6),
		Label:        inferMobileDeviceLabel(ua, customLabel),
		TokenDigests: []string{mobileTokenDigest(rawToken)},
		CreatedAt:    now,
		LastSeenAt:   now,
	}
	st.Devices = append(st.Devices, dev)
	if err := saveMobileStateLocked(dir, st); err != nil {
		return "", MobileDevice{}, "", err
	}
	bootTicket = mintBootTicketLocked(dir, dev.ID)
	return rawToken, dev, bootTicket, nil
}

func mintBootTicketLocked(dir, deviceID string) string {
	now := time.Now().UnixMilli()
	var reusable string
	for k, v := range mobileBootTickets {
		if v.ExpiresAt <= now {
			delete(mobileBootTickets, k)
		} else if v.Dir == dir && v.DeviceID == deviceID && v.ExpiresAt > now+10*60*1000 {
			reusable = k
		}
	}
	if reusable != "" {
		return reusable
	}
	tk := "mboot_" + mobileRandHex(16)
	mobileBootTickets[tk] = mobileBootTicket{
		DeviceID:  deviceID,
		Dir:       dir,
		ExpiresAt: now + 30*60*1000,
	}
	return tk
}

func redeemMobileBootTicket(dir, boot string) (rawToken string, dev MobileDevice, err error) {
	boot = strings.TrimSpace(boot)
	mobileMu.Lock()
	defer mobileMu.Unlock()
	item, ok := mobileBootTickets[boot]
	now := time.Now().UnixMilli()
	if !ok || item.Dir != dir || item.ExpiresAt <= now {
		delete(mobileBootTickets, boot)
		return "", MobileDevice{}, errors.New("主屏幕引导票据已过期，请用配对码重新登录一次")
	}
	delete(mobileBootTickets, boot)
	st := loadMobileStateLocked(dir)
	if st.Enabled != nil && !*st.Enabled {
		return "", MobileDevice{}, errors.New("电脑端已关闭手机远程控制")
	}
	for i := range st.Devices {
		if st.Devices[i].ID == item.DeviceID {
			rawToken = "mdev_" + mobileRandHex(24)
			digs := append(st.Devices[i].TokenDigests, mobileTokenDigest(rawToken))
			if len(digs) > 4 {
				digs = digs[len(digs)-4:]
			}
			st.Devices[i].TokenDigests = digs
			st.Devices[i].LastSeenAt = now
			if err := saveMobileStateLocked(dir, st); err != nil {
				return "", MobileDevice{}, err
			}
			return rawToken, st.Devices[i], nil
		}
	}
	return "", MobileDevice{}, errors.New("该手机绑定已被电脑端移除")
}

func authenticateMobileRequest(dir string, r *http.Request) (MobileDevice, bool) {
	if !IsMobileRemoteEnabled(dir) {
		return MobileDevice{}, false
	}
	var tok string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		tok = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if tok == "" {
		if c, err := r.Cookie("magterm_mdev"); err == nil {
			tok = strings.TrimSpace(c.Value)
		}
	}
	if !strings.HasPrefix(tok, "mdev_") {
		return MobileDevice{}, false
	}
	dig := mobileTokenDigest(tok)
	now := time.Now().UnixMilli()

	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	if st.Enabled != nil && !*st.Enabled {
		return MobileDevice{}, false
	}
	for i := range st.Devices {
		for _, d := range st.Devices[i].TokenDigests {
			if subtle.ConstantTimeCompare([]byte(d), []byte(dig)) == 1 {
				if now-st.Devices[i].LastSeenAt > 15_000 {
					st.Devices[i].LastSeenAt = now
					_ = saveMobileStateLocked(dir, st)
				}
				return st.Devices[i], true
			}
		}
	}
	return MobileDevice{}, false
}

// Device profile is browser-reported display metadata, not identity or authorization.
func cleanMobileProfileValue(v string) string {
	v = strings.TrimSpace(v)
	if !utf8.ValidString(v) || len(v) > 128 {
		return ""
	}
	for _, r := range v {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ""
		}
	}
	return v
}

func updateMobileDeviceProfile(dir, deviceID, model, platform string) error {
	model = cleanMobileProfileValue(model)
	platform = cleanMobileProfileValue(platform)
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	if st.Enabled != nil && !*st.Enabled {
		return engine.ErrDenied
	}
	for i := range st.Devices {
		d := &st.Devices[i]
		if d.ID != deviceID {
			continue
		}
		changed := false
		if model != "" && model != d.Model {
			d.Model = model
			changed = true
		}
		if platform != "" && platform != d.Platform {
			d.Platform = platform
			changed = true
		}
		if !changed {
			return nil
		}
		return saveMobileStateLocked(dir, st)
	}
	return engine.ErrNotFound
}

func linkMobileDevicePushSub(dir, deviceID, subID string) {
	mobileMu.Lock()
	defer mobileMu.Unlock()
	st := loadMobileStateLocked(dir)
	for i := range st.Devices {
		if st.Devices[i].ID == deviceID {
			st.Devices[i].PushSubID = subID
			_ = saveMobileStateLocked(dir, st)
			return
		}
	}
}

func revokeMobileDevice(dir, deviceID string) error {
	mobileMu.Lock()
	st := loadMobileStateLocked(dir)
	var pushSubID string
	out := make([]MobileDevice, 0, len(st.Devices))
	found := false
	for _, d := range st.Devices {
		if d.ID == deviceID {
			found = true
			pushSubID = d.PushSubID
			continue
		}
		out = append(out, d)
	}
	st.Devices = out
	err := saveMobileStateLocked(dir, st)
	mobileMu.Unlock()
	if !found {
		return engine.ErrNotFound
	}
	if pushSubID != "" {
		_ = DeleteWebPushSubscription(dir, pushSubID)
	}
	return err
}

func listMobileDeviceViews(dir string) []MobileDeviceView {
	subs := ListWebPushSubscriptions(dir)
	subMap := map[string]string{}
	for _, s := range subs {
		subMap[s.ID] = classifyPushEndpoint(s.Endpoint)
	}
	mobileMu.Lock()
	st := loadMobileStateLocked(dir)
	mobileMu.Unlock()
	views := make([]MobileDeviceView, 0, len(st.Devices))
	for _, d := range st.Devices {
		views = append(views, MobileDeviceView{
			ID:             d.ID,
			Label:          d.Label,
			CreatedAt:      d.CreatedAt,
			LastSeenAt:     d.LastSeenAt,
			PushSubscribed: d.PushSubID != "" && subMap[d.PushSubID] != "",
			PushChannel:    subMap[d.PushSubID],
			Model:          d.Model,
			Platform:       d.Platform,
		})
	}
	return views
}

func setMobileSessionCookie(w http.ResponseWriter, r *http.Request, tok string) {
	prefix := strings.TrimSpace(r.Header.Get("X-Magterm-Ingress-Prefix"))
	path := "/m/"
	if strings.HasPrefix(prefix, "/m/") {
		path = strings.TrimRight(prefix, "/") + "/"
	}
	secure := strings.HasPrefix(strings.ToLower(r.Header.Get("X-Magterm-Public-Origin")), "https://") || r.TLS != nil
	http.SetCookie(w, &http.Cookie{
		Name:     "magterm_mdev",
		Value:    tok,
		Path:     path,
		MaxAge:   90 * 86400,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s Server) buildMobileRemoteAdminStatus(forceNewPair bool) map[string]any {
	dir := s.Store.Dir
	enabled := IsMobileRemoteEnabled(dir)
	relayAddr := strings.TrimSpace(s.Store.RelayAddress())
	if enabled && relayAddr != "" {
		activateMobileRemoteDefaultIfUnset(dir)
	}

	var ingressID string
	var online bool
	var lastErr string
	if s.MCPIngress != nil {
		s.MCPIngress.Reconcile()
		st := s.MCPIngress.Status()
		ingressID = st.IngressID
		for _, b := range st.Bridges {
			if b.Kind == "relay" {
				online = b.Online
				if !b.Online {
					lastErr = b.Message
				}
			}
		}
	}
	if ingressID == "" {
		if fk, err := s.Store.FabricKey(); err == nil {
			ingressID = relay.MCPIngressID(fk.PubHex)
		}
	}

	baseURL := ""
	channelKind := "none"
	msg := ""
	if relayAddr != "" && ingressID != "" {
		baseURL = relay.PublicMCPBase(relayAddr) + "/m/" + ingressID + "/"
		channelKind = "relay"
		if !enabled {
			msg = "已关闭手机远程控制"
		} else if online {
			msg = "外网与 Wi-Fi 加密通道已就绪（直接扫码即可）"
		} else if lastErr != "" {
			msg = lastErr
		} else {
			msg = "正在连接中转服务器…"
		}
	} else if s.EmbeddedRelay != nil && s.EmbeddedRelay.Status().Enabled && s.EmbeddedRelay.Status().URL != "" {
		baseURL = relay.PublicMCPBase(s.EmbeddedRelay.Status().URL) + "/m/"
		channelKind = "embedded"
		online = enabled
		msg = "已通过本机直连端口就绪"
	} else {
		msg = "请先在下方填入一台公网中转服务器（如 https://mcp.msru.cn）以生成手机 HTTPS 扫码地址"
	}

	var pairURL, pinCode, qrSVG string
	var expiresAt int64
	if enabled && baseURL != "" {
		mobileMu.Lock()
		win := ensureMobilePairWindowLocked(dir, forceNewPair)
		sec := win.Secret
		pinCode = win.PinCode
		expiresAt = win.ExpiresAt
		mobileMu.Unlock()
		pairURL = baseURL + "?p=" + sec
		qrSVG, _ = EncodeQRSVG(pairURL)
	}

	return map[string]any{
		"enabled":          enabled,
		"online":           online,
		"channel":          channelKind,
		"relay_configured": relayAddr != "",
		"relay_url":        relayAddr,
		"base_url":         baseURL,
		"pair_url":         pairURL,
		"pin_code":         pinCode,
		"qr_svg":           qrSVG,
		"expires_at":       expiresAt,
		"message":          msg,
		"devices":          listMobileDeviceViews(dir),
	}
}

func (s Server) registerMobileRemoteAdminRoutes(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin || p.Delegated {
				fail(w, engine.ErrDenied)
				return
			}
			fn(w, r)
		})
	}
	mux.HandleFunc("GET /api/v1/mobile-remote", admin(func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, s.buildMobileRemoteAdminStatus(false))
	}))
	mux.HandleFunc("PUT /api/v1/mobile-remote", admin(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decode(w, r, &req); err != nil || req.Enabled == nil {
			fail(w, errors.New("invalid request"))
			return
		}
		if err := SetMobileRemoteEnabled(s.Store.Dir, *req.Enabled); err != nil {
			fail(w, err)
			return
		}
		if s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		write(w, 200, s.buildMobileRemoteAdminStatus(false))
	}))
	mux.HandleFunc("POST /api/v1/mobile-remote/pair", admin(func(w http.ResponseWriter, r *http.Request) {
		write(w, 200, s.buildMobileRemoteAdminStatus(true))
	}))
	mux.HandleFunc("DELETE /api/v1/mobile-remote/devices/{id}", admin(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := revokeMobileDevice(s.Store.Dir, id); err != nil {
			fail(w, err)
			return
		}
		_ = s.Store.Audit("admin", "mobile.revoke", id)
		write(w, 200, s.buildMobileRemoteAdminStatus(false))
	}))
}

func mountMobileCompanionRoutes(mux *http.ServeMux, store *engine.Store, baseURL string) {
	srv := Server{Store: store, BaseURL: baseURL}
	const mobileCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

	requireEnabled := func(w http.ResponseWriter) bool {
		if !IsMobileRemoteEnabled(store.Dir) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("电脑端已关闭手机远程控制"))
			return false
		}
		return true
	}

	mux.HandleFunc("GET /m", func(w http.ResponseWriter, r *http.Request) {
		dst := "/m/"
		if pfx := strings.TrimSpace(r.Header.Get("X-Magterm-Ingress-Prefix")); strings.HasPrefix(pfx, "/m/") {
			dst = strings.TrimRight(pfx, "/") + "/"
		}
		if r.URL.RawQuery != "" {
			dst += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, dst, http.StatusFound)
	})

	mux.HandleFunc("GET /m/{$}", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/mobile.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/mobile.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/mobile.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/modules/collab-state.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/collab-state.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /m/modules/issue-panel.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/issue-panel.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /m/modules/issue-mining.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/issue-mining.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /m/modules/owner-inbox.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/owner-inbox.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /m/modules/dom.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/dom.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/modules/status.css", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/status.css")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /m/modules/memo-panel.css", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/memo-panel.css")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/modules/issue-panel.css", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/modules/issue-panel.css")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/sw.js", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		b, err := assets.ReadFile("web/sw.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Service-Worker-Allowed", "./")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/icon-192.png", func(w http.ResponseWriter, r *http.Request) {
		b := MobileTouchIconPNG()
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/icons/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(strings.TrimSpace(r.PathValue("name")))
		if name == "" || name == "." || name == "/" || strings.Contains(name, "..") {
			http.NotFound(w, r)
			return
		}
		ext := strings.ToLower(filepath.Ext(name))
		var ct string
		switch ext {
		case ".svg":
			ct = "image/svg+xml"
		case ".jpg", ".jpeg":
			ct = "image/jpeg"
		case ".png":
			ct = "image/png"
		case ".webp":
			ct = "image/webp"
		default:
			http.NotFound(w, r)
			return
		}
		b, err := assets.ReadFile("web/icons/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", mobileCSP)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		b, err := assets.ReadFile("web/favicon.svg")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	mux.HandleFunc("GET /m/manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		if !requireEnabled(w) {
			return
		}
		startURL := "./"
		if dev, ok := authenticateMobileRequest(store.Dir, r); ok {
			mobileMu.Lock()
			bt := mintBootTicketLocked(store.Dir, dev.ID)
			mobileMu.Unlock()
			startURL = "./?b=" + bt
		} else if bParam := strings.TrimSpace(r.URL.Query().Get("b")); strings.HasPrefix(bParam, "mboot_") {
			startURL = "./?b=" + bParam
		}
		manifest := map[string]any{
			"name":             "Magterm 随身遥控",
			"short_name":       "Magterm",
			"start_url":        startURL,
			"scope":            "./",
			"display":          "standalone",
			"background_color": "#0b0d12",
			"theme_color":      "#0b0d12",
			"icons": []map[string]any{
				{"src": "./icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "any"},
				{"src": "./favicon.svg", "sizes": "any", "type": "image/svg+xml", "purpose": "any"},
			},
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(manifest)
	})

	mux.HandleFunc("POST /m/api/pair", func(w http.ResponseWriter, r *http.Request) {
		if !IsMobileRemoteEnabled(store.Dir) {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Code     string `json:"code"`
			Label    string `json:"label"`
			Platform string `json:"platform"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		uaCombined := r.UserAgent() + " " + req.Platform
		tok, dev, boot, err := redeemMobilePairCode(store.Dir, req.Code, uaCombined, req.Label)
		if err != nil {
			write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		setMobileSessionCookie(w, r, tok)
		_ = store.Audit("mobile:"+dev.ID, "mobile.pair", dev.Label)
		write(w, 200, map[string]any{
			"token":       tok,
			"device_id":   dev.ID,
			"label":       dev.Label,
			"boot_ticket": boot,
		})
	})

	mux.HandleFunc("POST /m/api/boot", func(w http.ResponseWriter, r *http.Request) {
		if !IsMobileRemoteEnabled(store.Dir) {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Boot string `json:"boot"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		tok, dev, err := redeemMobileBootTicket(store.Dir, req.Boot)
		if err != nil {
			write(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
			return
		}
		setMobileSessionCookie(w, r, tok)
		write(w, 200, map[string]any{
			"token":     tok,
			"device_id": dev.ID,
			"label":     dev.Label,
		})
	})

	withMobileAuth := func(fn func(http.ResponseWriter, *http.Request, MobileDevice)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !IsMobileRemoteEnabled(store.Dir) {
				write(w, http.StatusForbidden, map[string]string{"error": "电脑端已关闭手机远程控制"})
				return
			}
			dev, ok := authenticateMobileRequest(store.Dir, r)
			if !ok {
				write(w, http.StatusUnauthorized, map[string]string{"error": "登录已失效或设备已解绑，请重新扫码"})
				return
			}
			fn(w, r, dev)
		}
	}

	mux.HandleFunc("POST /m/api/device-profile", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		var req struct {
			Model    string `json:"model"`
			Platform string `json:"platform"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		respond(w, map[string]bool{"ok": true}, updateMobileDeviceProfile(store.Dir, dev.ID, req.Model, req.Platform))
	}))

	ownerInbox := withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		ownerInboxHTTP(store, w, r, engine.Admin)
	})
	mux.HandleFunc("GET /m/api/collab/owner-inbox", ownerInbox)
	mux.HandleFunc("POST /m/api/collab/owner-inbox/{action}", ownerInbox)
	memoHandler := withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		memoHTTP(store, w, r, engine.Admin, "mobile:"+dev.ID)
	})
	for _, pattern := range []string{"GET /m/api/memos", "POST /m/api/memos", "GET /m/api/memos/{id}", "PATCH /m/api/memos/{id}"} {
		mux.HandleFunc(pattern, memoHandler)
	}

	issueHandler := withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		issueHTTP(store, w, r, engine.Admin, "mobile:"+dev.ID)
	})
	for _, pattern := range issueRoutePatterns("/m/api") {
		mux.HandleFunc(pattern, issueHandler)
	}
	mux.HandleFunc("GET /m/api/status", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		asks, _ := srv.humanAskViews("")
		if asks == nil {
			asks = []map[string]any{}
		}
		_, pubKey, _ := loadOrCreateVAPID(store.Dir)
		subs := ListWebPushSubscriptions(store.Dir)
		pushActive := false
		pushChannel := ""
		for _, sub := range subs {
			if sub.ID == dev.PushSubID {
				pushActive = true
				pushChannel = classifyPushEndpoint(sub.Endpoint)
				break
			}
		}
		nSeq, latestNotice := currentMobileNotice(store.Dir)
		lite := r.URL.Query().Get("lite") == "1"
		skipNodes := r.URL.Query().Get("nodes") == "0"
		var boot string
		if !lite {
			mobileMu.Lock()
			boot = mintBootTicketLocked(store.Dir, dev.ID)
			mobileMu.Unlock()
		}

		var nodes []engine.NodeView
		var telMap map[string]engine.NodeTelemetry
		if !skipNodes {
			obsCtx, obsCancel := context.WithTimeout(r.Context(), 4500*time.Millisecond)
			var obsWG sync.WaitGroup
			obsWG.Add(1)
			go func() {
				defer obsWG.Done()
				nodes, _ = store.FleetViews(obsCtx, engine.Admin, srv.BaseURL)
			}()
			if !lite {
				obsWG.Add(1)
				go func() {
					defer obsWG.Done()
					telMap = store.SampleAllTelemetry(obsCtx, engine.Admin)
				}()
			}
			obsWG.Wait()
			obsCancel()
		}

		nodeCards := make([]map[string]any, 0, len(nodes))
		for _, n := range nodes {
			if n.IsGateway() {
				continue
			}
			item := map[string]any{
				"name":       n.Name,
				"label":      n.Label,
				"is_local":   n.IsLocal,
				"online":     n.Online,
				"latency_ms": n.LatencyMs,
			}
			if n.Online && telMap != nil {
				telKey := n.Name
				if n.IsLocal || telKey == "" {
					telKey = "local"
				}
				if tel, ok := telMap[telKey]; ok && tel.Error == "" {
					item["telemetry"] = map[string]any{
						"cpu_percent":   tel.CPUPercent,
						"cpu_cores":     tel.CPUCores,
						"mem_used_mb":   tel.MemUsedMB,
						"mem_total_mb":  tel.MemTotalMB,
						"mem_percent":   tel.MemPercent,
						"disk_used_gb":  tel.DiskUsedGB,
						"disk_total_gb": tel.DiskTotalGB,
						"disk_percent":  tel.DiskPercent,
					}
				}
			}
			nodeCards = append(nodeCards, item)
		}

		activeTasks := 0
		if tasks, err := store.Tasks(engine.Admin, engine.TaskQuery{Active: true, Limit: 50}); err == nil {
			activeTasks = len(tasks)
		}
		collabBoard, _ := store.CollabBoard(engine.Admin, true, 40)
		ownerCounts, ownerCountsErr := store.OwnerInboxCountsContext(r.Context(), engine.Admin)
		var ownerCountsView *engine.OwnerInboxCounts
		if ownerCountsErr == nil {
			ownerCountsView = &ownerCounts
		}
		if collabBoard.Workers == nil {
			collabBoard.Workers = []engine.CollabWorker{}
		}

		devPayload := map[string]any{
			"id":              dev.ID,
			"label":           dev.Label,
			"push_subscribed": pushActive,
			"push_channel":    pushChannel,
		}
		if boot != "" {
			devPayload["boot_ticket"] = boot
		}
		payload := map[string]any{
			"device":             devPayload,
			"notice_seq":         nSeq,
			"latest_notice":      latestNotice,
			"gate":               InspectHumanGate(store),
			"asks":               asks,
			"workers":            collabBoard.Workers,
			"collab_messages":    collabBoard.Messages,
			"owner_inbox_counts": ownerCountsView,
			"active_tasks":       activeTasks,
			"push_public_key":    pubKey,
			"version":            engine.Version,
		}
		if !skipNodes {
			payload["nodes"] = nodeCards
		}
		write(w, 200, payload)
	}))

	mux.HandleFunc("POST /m/api/collab/send", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		var req struct {
			To        string          `json:"to"`
			ToWorkers json.RawMessage `json:"to_workers"`
			RequestID string          `json:"request_id"`
			ReplyTo   string          `json:"reply_to"`
			Kind      string          `json:"kind"`
			Body      string          `json:"body"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		if req.ToWorkers != nil {
			var targets []string
			if json.Unmarshal(req.ToWorkers, &targets) != nil || len(targets) == 0 || len(targets) > 64 {
				fail(w, engine.WithEffect(errors.New("to_workers 必须是非空具体工牌 ID 数组"), engine.EffectNone))
				return
			}
			res, err := store.SendCollabMessages(engine.Admin, "mobile:"+dev.Label, engine.CollabSendSpec{To: req.To, ToWorkers: targets, RequestID: req.RequestID, ReplyTo: req.ReplyTo, Kind: req.Kind, Body: req.Body})
			if err != nil {
				fail(w, err)
				return
			}
			_ = store.Audit("mobile:"+dev.ID, "mobile.collab.send", fmt.Sprintf("recipients=%d thread=%s", len(res.Recipients), res.ThreadID))
			write(w, 200, collabMultiHTTP(res))
			return
		}
		msg, dState, err := store.SendCollabMessage(engine.Admin, "mobile:"+dev.Label, engine.CollabSendSpec{
			RequestID: req.RequestID,
			To:        req.To,
			ReplyTo:   req.ReplyTo,
			Kind:      req.Kind,
			Body:      req.Body,
		})
		if err != nil {
			fail(w, err)
			return
		}
		_ = store.Audit("mobile:"+dev.ID, "mobile.collab.send", msg.ID+"->"+firstNonEmpty(msg.ToWorker, msg.ToActor))
		write(w, 200, map[string]any{
			"ok":             true,
			"message":        msg,
			"delivery_state": dState,
		})
	}))

	mux.HandleFunc("POST /m/api/gate", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		var req struct {
			Op string `json:"op"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		view, err := ControlHumanGate(store, req.Op)
		if err != nil {
			fail(w, err)
			return
		}
		_ = store.Audit("mobile:"+dev.ID, "mobile.gate."+req.Op, dev.Label)
		write(w, 200, view)
	}))

	mux.HandleFunc("POST /m/api/asks/{id}/answer", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		var req struct {
			Approved bool   `json:"approved"`
			Reply    string `json:"reply"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		rec, won, err := ResolveHumanAsk(store, r.PathValue("id"), req.Approved, req.Reply, "mobile:"+dev.ID)
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]any{"won_cas": won, "state": rec.State})
	}))

	mux.HandleFunc("POST /m/api/push/subscribe", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		var req struct {
			Endpoint string      `json:"endpoint"`
			Keys     WebPushKeys `json:"keys"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		view, err := UpsertWebPushSubscription(store.Dir, dev.Label, req.Endpoint, req.Keys)
		if err != nil {
			fail(w, err)
			return
		}
		linkMobileDevicePushSub(store.Dir, dev.ID, view.ID)
		_ = store.Audit("mobile:"+dev.ID, "mobile.push.subscribe", view.ID)
		write(w, 200, map[string]any{"ok": true, "subscription": view})
	}))

	mux.HandleFunc("GET /m/api/notice-wait", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		var since uint64
		if raw := strings.TrimSpace(r.URL.Query().Get("seq")); raw != "" {
			_, _ = fmt.Sscanf(raw, "%d", &since)
		}
		seq, notice := waitMobileNotice(r.Context(), store.Dir, since, 18*time.Second)
		write(w, 200, map[string]any{"seq": seq, "notice": notice})
	}))

	mux.HandleFunc("POST /m/api/push/test", withMobileAuth(func(w http.ResponseWriter, r *http.Request, dev MobileDevice) {
		notice := RecordMobileNotice(store.Dir, "test", "Magterm · 手机通知测试", "AI 完工、请求协助时将发出系统通知；实际锁屏展示由手机系统决定。", "")
		accepted, attempted := 0, 0
		if dev.PushSubID != "" {
			accepted, attempted = dispatchMobileNotice(r.Context(), store.Dir, notice, dev.PushSubID)
		}
		write(w, 200, map[string]any{"ok": true, "delivered": accepted, "push_accepted": accepted, "push_attempted": attempted, "notice": notice})
	}))

	mux.HandleFunc("POST /m/api/push-reply", func(w http.ResponseWriter, r *http.Request) {
		if !IsMobileRemoteEnabled(store.Dir) {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			JobID          string `json:"job_id"`
			SubscriptionID string `json:"subscription_id"`
			ActionToken    string `json:"action_token"`
			Approved       bool   `json:"approved"`
			Reply          string `json:"reply"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		webPushMu.Lock()
		subs := loadSubscriptionsLocked(store.Dir)
		var matched *WebPushSubscription
		for i := range subs {
			if subs[i].ID == req.SubscriptionID {
				cp := subs[i]
				matched = &cp
				break
			}
		}
		webPushMu.Unlock()
		if matched == nil {
			fail(w, engine.ErrDenied)
			return
		}
		expected, err := computePushActionToken(matched.ActionSecret, req.JobID)
		if err != nil || subtle.ConstantTimeCompare([]byte(expected), []byte(strings.TrimSpace(req.ActionToken))) != 1 {
			fail(w, engine.ErrDenied)
			return
		}
		rec, won, err := ResolveHumanAsk(store, req.JobID, req.Approved, req.Reply, "mobile_push:"+matched.ID)
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]any{"won_cas": won, "state": rec.State})
	})
}
