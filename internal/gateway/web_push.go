package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

const (
	vapidFilename           = "vapid.json"
	webPushStoreFilename    = "web-push.json"
	maxWebPushSubscriptions = 64
	webPushRecordSize       = 4096
)

func init() {
	humanAskHook = func(s *engine.Store, ask engine.HumanAskRecord) {
		_, _ = DispatchHumanAskWebPush(s, ask)
	}
	engine.SetOwnerReminderDispatcher(dispatchOwnerUnhandledReminders)
}

func dispatchOwnerUnhandledReminders(s *engine.Store, items []engine.OwnerReminderItem) {
	if s == nil || len(items) == 0 || strings.TrimSpace(s.Dir) == "" {
		return
	}
	var title, body, jobID string
	if len(items) == 1 {
		it := items[0]
		title = it.Title
		body = it.Body
		if it.Kind == "human_ask" {
			jobID = it.TargetID
		}
	} else {
		title = fmt.Sprintf("Magterm · %d 项待处理事项已满 5 分钟", len(items))
		parts := make([]string, 0, min(len(items), 4))
		for i := 0; i < len(items) && i < 4; i++ {
			parts = append(parts, fmt.Sprintf("[%s] %s", items[i].Actor, items[i].Body))
		}
		if len(items) > 4 {
			parts = append(parts, fmt.Sprintf("…另有 %d 项", len(items)-4))
		}
		body = strings.Join(parts, "；")
	}
	var notice MobileNotice
	if IsMobileRemoteEnabled(s.Dir) {
		notice = RecordMobileNotice(s.Dir, "owner_reminder", title, body, jobID)
	} else {
		notice = MobileNotice{ID: "rem_" + fmt.Sprint(time.Now().UnixNano()), Kind: "owner_reminder", Title: title, Body: body, JobID: jobID, CreatedAt: time.Now().UnixMilli()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	accepted, attempted := dispatchMobileNotice(ctx, s.Dir, notice, "")
	_ = s.Audit("webpush", "webpush.owner_reminder", fmt.Sprintf("items=%d accepted=%d attempted=%d", len(items), accepted, attempted))
}

type vapidKeyFile struct {
	PrivateD string `json:"private_d"`
	Public   string `json:"public"`
}

type WebPushKeys struct {
	P256dh string `json:"p256dh"`
	Auth   string `json:"auth"`
}

type WebPushSubscription struct {
	ID           string      `json:"id"`
	Label        string      `json:"label"`
	Endpoint     string      `json:"endpoint"`
	Keys         WebPushKeys `json:"keys"`
	ActionSecret string      `json:"action_secret,omitempty"`
	CreatedAt    int64       `json:"created_at"`
}

type WebPushSubscriptionView struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Endpoint  string `json:"endpoint"`
	CreatedAt int64  `json:"created_at"`
}

var (
	webPushMu         sync.Mutex
	vapidMu           sync.Mutex
	webPushHTTPClient = &http.Client{Timeout: 8 * time.Second}
)

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

func loadOrCreateVAPID(dir string) (*ecdsa.PrivateKey, string, error) {
	vapidMu.Lock()
	defer vapidMu.Unlock()
	if strings.TrimSpace(dir) == "" {
		return nil, "", errors.New("empty data dir")
	}
	path := filepath.Join(dir, vapidFilename)
	if raw, err := os.ReadFile(path); err == nil {
		var saved vapidKeyFile
		if json.Unmarshal(raw, &saved) == nil && saved.PrivateD != "" && saved.Public != "" {
			dBytes, err1 := base64.RawURLEncoding.DecodeString(saved.PrivateD)
			pubBytes, err2 := base64.RawURLEncoding.DecodeString(saved.Public)
			if err1 == nil && err2 == nil && len(dBytes) == 32 && len(pubBytes) == 65 && pubBytes[0] == 0x04 {
				priv := &ecdsa.PrivateKey{
					PublicKey: ecdsa.PublicKey{
						Curve: elliptic.P256(),
						X:     new(big.Int).SetBytes(pubBytes[1:33]),
						Y:     new(big.Int).SetBytes(pubBytes[33:65]),
					},
					D: new(big.Int).SetBytes(dBytes),
				}
				return priv, saved.Public, nil
			}
		}
	}

	ecdhPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	dBytes := ecdhPriv.Bytes()
	pubBytes := ecdhPriv.PublicKey().Bytes()
	pubB64 := base64.RawURLEncoding.EncodeToString(pubBytes)
	saved := vapidKeyFile{
		PrivateD: base64.RawURLEncoding.EncodeToString(dBytes),
		Public:   pubB64,
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, "", err
	}
	encoded, _ := json.Marshal(saved)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0600); err != nil {
		return nil, "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, "", err
	}
	priv := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(pubBytes[1:33]),
			Y:     new(big.Int).SetBytes(pubBytes[33:65]),
		},
		D: new(big.Int).SetBytes(dBytes),
	}
	return priv, pubB64, nil
}

func buildVAPIDAuthHeader(endpoint string, priv *ecdsa.PrivateKey, pubB64 string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("invalid push endpoint URL")
	}
	aud := u.Scheme + "://" + u.Host
	hdrJSON := `{"typ":"JWT","alg":"ES256"}`
	claimsJSON, _ := json.Marshal(map[string]any{
		"aud": aud,
		"exp": time.Now().Unix() + 12*3600,
		"sub": "mailto:notify@magterm.dev",
	})
	signingInput := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON)) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", err
	}
	var sig [64]byte
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(sig[32-len(rBytes):32], rBytes)
	copy(sig[64-len(sBytes):64], sBytes)
	jwt := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:])
	return fmt.Sprintf("vapid t=%s, k=%s", jwt, pubB64), nil
}

func decodeBase64Any(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "=")); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

func EncryptRFC8291WebPush(uaPubB64, authSecretB64 string, plaintext []byte) ([]byte, error) {
	if len(plaintext) > 3500 {
		return nil, errors.New("web push payload exceeds 3500 bytes")
	}
	uaPubBytes, err := decodeBase64Any(uaPubB64)
	if err != nil || len(uaPubBytes) != 65 || uaPubBytes[0] != 0x04 {
		return nil, errors.New("invalid subscriber p256dh public key")
	}
	uaPubKey, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid subscriber P-256 curve point: %w", err)
	}
	authSecret, err := decodeBase64Any(authSecretB64)
	if err != nil || len(authSecret) < 16 {
		return nil, errors.New("invalid subscriber auth secret")
	}

	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	asPubBytes := asPriv.PublicKey().Bytes()

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}

	sharedSecret, err := asPriv.ECDH(uaPubKey)
	if err != nil {
		return nil, err
	}

	prkKey := hmacSHA256(authSecret, sharedSecret)
	keyInfo := make([]byte, 0, 14+65+65+1)
	keyInfo = append(keyInfo, []byte("WebPush: info\x00")...)
	keyInfo = append(keyInfo, uaPubBytes...)
	keyInfo = append(keyInfo, asPubBytes...)
	keyInfo = append(keyInfo, 0x01)
	ikm := hmacSHA256(prkKey, keyInfo)

	prk := hmacSHA256(salt, ikm)
	cek := hmacSHA256(prk, []byte("Content-Encoding: aes128gcm\x00\x01"))[:16]
	nonce := hmacSHA256(prk, []byte("Content-Encoding: nonce\x00\x01"))[:12]

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	padded := make([]byte, len(plaintext)+1)
	copy(padded, plaintext)
	padded[len(plaintext)] = 0x02
	ciphertext := gcm.Seal(nil, nonce, padded, nil)

	out := make([]byte, 86+len(ciphertext))
	copy(out[0:16], salt)
	binary.BigEndian.PutUint32(out[16:20], webPushRecordSize)
	out[20] = 65
	copy(out[21:86], asPubBytes)
	copy(out[86:], ciphertext)
	return out, nil
}

func loadSubscriptionsLocked(dir string) []WebPushSubscription {
	raw, err := os.ReadFile(filepath.Join(dir, webPushStoreFilename))
	if err != nil {
		return nil
	}
	var list []WebPushSubscription
	_ = json.Unmarshal(raw, &list)
	return list
}

func saveSubscriptionsLocked(dir string, list []WebPushSubscription) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	finalPath := filepath.Join(dir, webPushStoreFilename)
	tmpPath := finalPath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmpPath, finalPath)
}

func validPushEndpoint(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" {
		h := u.Hostname()
		ip := net.ParseIP(h)
		return h == "localhost" || (ip != nil && ip.IsLoopback())
	}
	return false
}

func computePushActionToken(secretHex, jobID string) (string, error) {
	sec, err := hex.DecodeString(secretHex)
	if err != nil || len(sec) < 16 {
		return "", errors.New("invalid subscription secret")
	}
	tag := hmacSHA256(sec, []byte("ask:"+jobID))
	return hex.EncodeToString(tag), nil
}

func UpsertWebPushSubscription(dir, label, endpoint string, keys WebPushKeys) (WebPushSubscriptionView, error) {
	endpoint = strings.TrimSpace(endpoint)
	if !validPushEndpoint(endpoint) {
		return WebPushSubscriptionView{}, engine.WithEffect(errors.New("推送 Endpoint 必须为 HTTPS 地址（或本机回环测试地址）"), engine.EffectNone)
	}
	if _, err := EncryptRFC8291WebPush(keys.P256dh, keys.Auth, []byte("{}")); err != nil {
		return WebPushSubscriptionView{}, engine.WithEffect(err, engine.EffectNone)
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = "移动设备"
	}
	if len([]rune(label)) > 64 {
		r := []rune(label)
		label = string(r[:64])
	}

	webPushMu.Lock()
	defer webPushMu.Unlock()
	list := loadSubscriptionsLocked(dir)
	now := time.Now().UnixMilli()
	for i := range list {
		if list[i].Endpoint == endpoint {
			list[i].Label = label
			list[i].Keys = keys
			if err := saveSubscriptionsLocked(dir, list); err != nil {
				return WebPushSubscriptionView{}, err
			}
			return WebPushSubscriptionView{ID: list[i].ID, Label: list[i].Label, Endpoint: list[i].Endpoint, CreatedAt: list[i].CreatedAt}, nil
		}
	}

	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	secBytes := make([]byte, 32)
	_, _ = rand.Read(secBytes)

	sub := WebPushSubscription{
		ID:           "sub_" + hex.EncodeToString(idBytes),
		Label:        label,
		Endpoint:     endpoint,
		Keys:         keys,
		ActionSecret: hex.EncodeToString(secBytes),
		CreatedAt:    now,
	}
	list = append(list, sub)
	if len(list) > maxWebPushSubscriptions {
		list = list[len(list)-maxWebPushSubscriptions:]
	}
	if err := saveSubscriptionsLocked(dir, list); err != nil {
		return WebPushSubscriptionView{}, err
	}
	return WebPushSubscriptionView{ID: sub.ID, Label: sub.Label, Endpoint: sub.Endpoint, CreatedAt: sub.CreatedAt}, nil
}

func ListWebPushSubscriptions(dir string) []WebPushSubscriptionView {
	webPushMu.Lock()
	defer webPushMu.Unlock()
	list := loadSubscriptionsLocked(dir)
	out := make([]WebPushSubscriptionView, 0, len(list))
	for _, s := range list {
		out = append(out, WebPushSubscriptionView{
			ID:        s.ID,
			Label:     s.Label,
			Endpoint:  s.Endpoint,
			CreatedAt: s.CreatedAt,
		})
	}
	return out
}

func DeleteWebPushSubscription(dir, id string) error {
	webPushMu.Lock()
	defer webPushMu.Unlock()
	list := loadSubscriptionsLocked(dir)
	next := slices.DeleteFunc(list, func(s WebPushSubscription) bool { return s.ID == id })
	return saveSubscriptionsLocked(dir, next)
}

type WebPushDeliveryStatus struct {
	Attempted int    `json:"attempted"`
	Delivered int    `json:"delivered"`
	Truncated bool   `json:"truncated,omitempty"`
	LastError string `json:"last_error,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

var (
	webPushStatusMu    sync.Mutex
	webPushStatusByJob = map[string]WebPushDeliveryStatus{}
)

func GetWebPushDeliveryStatus(jobID string) (WebPushDeliveryStatus, bool) {
	webPushStatusMu.Lock()
	defer webPushStatusMu.Unlock()
	st, ok := webPushStatusByJob[jobID]
	return st, ok
}

func fitWebPushPayload(payload map[string]any, maxBytes int) ([]byte, bool, error) {
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) <= maxBytes {
		return raw, false, err
	}
	suffix := "…（完整内容见控制台）"
	if choices, ok := payload["choices"].([]string); ok && len(choices) > 0 {
		trimmedChoices := make([]string, 0, min(len(choices), 3))
		for _, c := range choices {
			if len(trimmedChoices) >= 3 {
				break
			}
			r := []rune(c)
			if len(r) > 24 {
				c = string(r[:24]) + "…"
			}
			trimmedChoices = append(trimmedChoices, c)
		}
		payload["choices"] = trimmedChoices
	}
	bodyStr, _ := payload["body"].(string)
	runes := []rune(bodyStr)
	lo, hi := 0, len(runes)
	best := suffix
	for lo <= hi {
		mid := (lo + hi) / 2
		cand := string(runes[:mid]) + suffix
		payload["body"] = cand
		payload["truncated"] = true
		b, mErr := json.Marshal(payload)
		if mErr == nil && len(b) <= maxBytes {
			best = cand
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	payload["body"] = best
	payload["truncated"] = true
	raw, err = json.Marshal(payload)
	if err == nil && len(raw) > maxBytes {
		delete(payload, "choices")
		raw, err = json.Marshal(payload)
	}
	return raw, true, err
}

func sendEncryptedPush(ctx context.Context, dir string, sub WebPushSubscription, payload map[string]any) (int, bool, error) {
	priv, pubB64, err := loadOrCreateVAPID(dir)
	if err != nil {
		return 0, false, err
	}
	cp := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		cp[k] = v
	}
	rawJSON, truncated, err := fitWebPushPayload(cp, 3200)
	if err != nil {
		return 0, truncated, err
	}
	body, err := EncryptRFC8291WebPush(sub.Keys.P256dh, sub.Keys.Auth, rawJSON)
	if err != nil {
		return 0, truncated, err
	}
	authHdr, err := buildVAPIDAuthHeader(sub.Endpoint, priv, pubB64)
	if err != nil {
		return 0, truncated, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, truncated, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", "43200")
	req.Header.Set("Urgency", "high")
	req.Header.Set("Authorization", authHdr)

	resp, err := webPushHTTPClient.Do(req)
	if err != nil {
		return 0, truncated, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		_ = DeleteWebPushSubscription(dir, sub.ID)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, truncated, fmt.Errorf("push gateway HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, truncated, nil
}

func dispatchMobileNotice(ctx context.Context, dir string, notice MobileNotice, onlySub string) (accepted, attempted int) {
	webPushMu.Lock()
	subs := append([]WebPushSubscription(nil), loadSubscriptionsLocked(dir)...)
	webPushMu.Unlock()
	for _, sub := range subs {
		if onlySub != "" && sub.ID != onlySub {
			continue
		}
		attempted++
		_, _, err := sendEncryptedPush(ctx, dir, sub, map[string]any{
			"kind": notice.Kind, "tag": notice.ID, "title": notice.Title, "body": notice.Body, "created_at": notice.CreatedAt,
		})
		if err == nil {
			accepted++
		}
	}
	return
}

func completeWorkerTask(s *engine.Store, p engine.Principal, workerID, summary string) (engine.CollabWorker, error) {
	w, changed, err := s.CompleteWorkerTask(p, workerID, summary)
	if err != nil || !changed || !IsMobileRemoteEnabled(s.Dir) {
		return w, err
	}
	label := w.ActorLabel
	if label == "" {
		label = w.Actor
	}
	title := fmt.Sprintf("Magterm · %s #%d 已交班", label, w.Slot)
	n := RecordMobileNotice(s.Dir, "task_done", title, w.DoneSummary, "")
	dir := s.Dir
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		accepted, attempted := dispatchMobileNotice(ctx, dir, n, "")
		_ = s.Audit("webpush", "webpush.task_done", fmt.Sprintf("%s accepted=%d attempted=%d", n.ID, accepted, attempted))
	}()
	return w, nil
}

func DispatchHumanAskWebPush(s *engine.Store, ask engine.HumanAskRecord) (WebPushDeliveryStatus, error) {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return WebPushDeliveryStatus{}, nil
	}
	webPushMu.Lock()
	subs := append([]WebPushSubscription(nil), loadSubscriptionsLocked(s.Dir)...)
	webPushMu.Unlock()
	if IsMobileRemoteEnabled(s.Dir) {
		RecordMobileNotice(s.Dir, "human_ask", fmt.Sprintf("Magterm · 「%s」正在等你确认", ask.Actor), ask.Prompt, ask.JobID)
	}
	if len(subs) == 0 {
		return WebPushDeliveryStatus{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var st WebPushDeliveryStatus
	st.Attempted = len(subs)
	var firstErr error
	for _, sub := range subs {
		actTok, err := computePushActionToken(sub.ActionSecret, ask.JobID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			st.LastError = err.Error()
			continue
		}
		payload := map[string]any{
			"kind":            "human_ask",
			"job_id":          ask.JobID,
			"actor":           ask.Actor,
			"node":            ask.Node,
			"ask_kind":        ask.Kind,
			"title":           fmt.Sprintf("Magterm · 智能体「%s」请求协助", ask.Actor),
			"body":            ask.Prompt,
			"choices":         ask.Choices,
			"allow_input":     ask.AllowInput,
			"subscription_id": sub.ID,
			"action_token":    actTok,
		}
		if lease, ok := GetGlassLeaseForJob(ask.JobID, s); ok && lease.URL != "" {
			payload["takeover_url"] = lease.URL
		}
		code, trunc, sendErr := sendEncryptedPush(ctx, s.Dir, sub, payload)
		if trunc {
			st.Truncated = true
		}
		if sendErr != nil {
			if firstErr == nil {
				firstErr = sendErr
			}
			st.LastError = sendErr.Error()
			_ = s.Audit("webpush", "webpush.delivery_failed", fmt.Sprintf("%s/%s: %v (code=%d)", ask.JobID, sub.ID, sendErr, code))
			continue
		}
		st.Delivered++
	}
	st.UpdatedAt = time.Now().UnixMilli()
	webPushStatusMu.Lock()
	webPushStatusByJob[ask.JobID] = st
	webPushStatusMu.Unlock()
	if st.Delivered == 0 && firstErr != nil {
		return st, firstErr
	}
	return st, nil
}

func (s Server) registerWebPushRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		b, err := assets.ReadFile("web/sw.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Service-Worker-Allowed", "/")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		b, err := assets.ReadFile("web/manifest.webmanifest")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /api/v1/web-push/config", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		_, pubB64, err := loadOrCreateVAPID(s.Store.Dir)
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]any{
			"public_key":    pubB64,
			"subscriptions": ListWebPushSubscriptions(s.Store.Dir),
		})
	}))
	mux.HandleFunc("POST /api/v1/web-push/subscribe", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var req struct {
			Label    string      `json:"label"`
			Endpoint string      `json:"endpoint"`
			Keys     WebPushKeys `json:"keys"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		view, err := UpsertWebPushSubscription(s.Store.Dir, req.Label, req.Endpoint, req.Keys)
		if err != nil {
			fail(w, err)
			return
		}
		_ = s.Store.Audit("admin", "webpush.subscribe", view.ID)
		write(w, 200, map[string]any{"ok": true, "subscription": view})
	}))
	mux.HandleFunc("DELETE /api/v1/web-push/subscriptions/{id}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		id := r.PathValue("id")
		err := DeleteWebPushSubscription(s.Store.Dir, id)
		if err == nil {
			_ = s.Store.Audit("admin", "webpush.delete", id)
		}
		respond(w, map[string]bool{"ok": err == nil}, err)
	}))
	mux.HandleFunc("POST /api/v1/web-push/test", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var req struct {
			SubscriptionID string `json:"subscription_id"`
			DeviceID       string `json:"device_id"`
			Broadcast      bool   `json:"broadcast"`
		}
		rawBody, rErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
		if rErr != nil {
			fail(w, engine.WithEffect(rErr, engine.EffectNone))
			return
		}
		trimmedBody := strings.TrimSpace(string(rawBody))
		hasExplicitBody := trimmedBody != ""
		if hasExplicitBody {
			dec := json.NewDecoder(strings.NewReader(trimmedBody))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				fail(w, engine.WithEffect(err, engine.EffectNone))
				return
			}
		}
		req.SubscriptionID = strings.TrimSpace(req.SubscriptionID)
		req.DeviceID = strings.TrimSpace(req.DeviceID)
		if req.SubscriptionID != "" && req.DeviceID != "" {
			fail(w, engine.WithEffect(errors.New("subscription_id 与 device_id 请只指定其一"), engine.EffectNone))
			return
		}

		webPushMu.Lock()
		subs := append([]WebPushSubscription(nil), loadSubscriptionsLocked(s.Store.Dir)...)
		webPushMu.Unlock()
		devs := listMobileDeviceViews(s.Store.Dir)
		if len(subs) == 0 && len(devs) == 0 {
			fail(w, engine.WithEffect(errors.New("尚未绑定任何手机或浏览器推送订阅"), engine.EffectNone))
			return
		}

		targetSub := ""
		scope := "broadcast_all"
		if req.DeviceID != "" {
			dev, ok := findMobileDeviceByID(s.Store.Dir, req.DeviceID)
			if !ok {
				fail(w, engine.WithEffect(errors.New("未找到指定的已绑定手机设备"), engine.EffectNone))
				return
			}
			if strings.TrimSpace(dev.PushSubID) == "" {
				fail(w, engine.WithEffect(errors.New("该手机设备尚未开启锁屏推送订阅"), engine.EffectNone))
				return
			}
			targetSub = strings.TrimSpace(dev.PushSubID)
			scope = "single"
		} else if req.SubscriptionID != "" {
			targetSub = req.SubscriptionID
			scope = "single"
		} else if hasExplicitBody && !req.Broadcast {
			fail(w, engine.WithEffect(errors.New("禁止空目标意外广播；请指定 subscription_id / device_id，或显式设置 broadcast=true 广播全部设备"), engine.EffectNone))
			return
		}

		if targetSub != "" {
			found := false
			for _, sub := range subs {
				if sub.ID == targetSub {
					found = true
					break
				}
			}
			if !found {
				fail(w, engine.WithEffect(errors.New("未找到指定的真实推送订阅 ID"), engine.EffectNone))
				return
			}
		}

		title := "Magterm · 手机通知测试（单设备）"
		if scope == "broadcast_all" {
			title = "Magterm · 手机通知测试（全部设备）"
		}
		notice := RecordMobileNotice(s.Store.Dir, "test", title, "推送网关已受理测试消息；真机锁屏是否展示取决于系统通知权限与省电策略。", "")
		accepted, attempted := dispatchMobileNotice(r.Context(), s.Store.Dir, notice, targetSub)
		write(w, 200, map[string]any{
			"ok":               accepted > 0 || (scope == "broadcast_all" && len(devs) > 0),
			"scope":            scope,
			"subscription_id":  targetSub,
			"delivered":        accepted,
			"push_accepted":    accepted,
			"push_attempted":   attempted,
			"service_accepted": accepted > 0,
			"display_verified": false,
			"receipt_note":     "推送服务已接收不等于真机锁屏已显示，请在目标设备锁屏界面核实",
			"paired_devices":   len(devs),
			"notice_id":        notice.ID,
		})
	}))
	mux.HandleFunc("POST /api/v1/human-asks/{id}/push-reply", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SubscriptionID string `json:"subscription_id"`
			ActionToken    string `json:"action_token"`
			Approved       bool   `json:"approved"`
			Reply          string `json:"reply"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		id := r.PathValue("id")
		webPushMu.Lock()
		subs := loadSubscriptionsLocked(s.Store.Dir)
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
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		expected, err := computePushActionToken(matched.ActionSecret, id)
		if err != nil || subtle.ConstantTimeCompare([]byte(expected), []byte(strings.TrimSpace(req.ActionToken))) != 1 {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		rec, won, err := ResolveHumanAsk(s.Store, id, req.Approved, req.Reply, "mobile_push:"+matched.ID)
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]any{"ok": true, "won_cas": won, "ask": rec})
	})
}
