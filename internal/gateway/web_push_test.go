package gateway

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func decryptRFC8291AsUserAgent(t *testing.T, uaPriv *ecdh.PrivateKey, authSecret, body []byte) []byte {
	t.Helper()
	if len(body) < 86+17 {
		t.Fatalf("ciphertext too short: %d", len(body))
	}
	salt := body[0:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	idLen := int(body[20])
	if rs < 18 || idLen != 65 {
		t.Fatalf("unexpected aes128gcm header: rs=%d idLen=%d", rs, idLen)
	}
	asPubBytes := body[21:86]
	ciphertext := body[86:]

	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("invalid server ephemeral key: %v", err)
	}
	shared, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatalf("ECDH failed: %v", err)
	}
	uaPubBytes := uaPriv.PublicKey().Bytes()

	prkKey := hmacSHA256(authSecret, shared)
	info := append([]byte("WebPush: info\x00"), uaPubBytes...)
	info = append(info, asPubBytes...)
	info = append(info, 0x01)
	ikm := hmacSHA256(prkKey, info)

	prk := hmacSHA256(salt, ikm)
	cek := hmacSHA256(prk, []byte("Content-Encoding: aes128gcm\x00\x01"))[:16]
	nonce := hmacSHA256(prk, []byte("Content-Encoding: nonce\x00\x01"))[:12]

	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	padded, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("AES-128-GCM decryption failed: %v", err)
	}
	i := len(padded) - 1
	for i >= 0 && padded[i] == 0x00 {
		i--
	}
	if i < 0 || padded[i] != 0x02 {
		t.Fatalf("missing 0x02 record delimiter in decrypted payload: %x", padded)
	}
	return padded[:i]
}

func verifyVAPIDHeader(t *testing.T, authHdr, expectedPubB64 string) {
	t.Helper()
	if !strings.HasPrefix(authHdr, "vapid ") {
		t.Fatalf("unexpected Authorization header: %s", authHdr)
	}
	var tokenPart, keyPart string
	for _, seg := range strings.Split(strings.TrimPrefix(authHdr, "vapid "), ",") {
		seg = strings.TrimSpace(seg)
		if v, ok := strings.CutPrefix(seg, "t="); ok {
			tokenPart = v
		} else if v, ok := strings.CutPrefix(seg, "k="); ok {
			keyPart = v
		}
	}
	if keyPart != expectedPubB64 {
		t.Fatalf("VAPID k= mismatch: got %q want %q", keyPart, expectedPubB64)
	}
	parts := strings.Split(tokenPart, ".")
	if len(parts) != 3 {
		t.Fatalf("invalid VAPID JWT: %s", tokenPart)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("expected 64-byte IEEE P1363 ES256 signature, got len=%d err=%v", len(sig), err)
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(expectedPubB64)
	if err != nil || len(pubBytes) != 65 || pubBytes[0] != 0x04 {
		t.Fatalf("invalid VAPID pubkey: %v", err)
	}
	ecdsaPub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(pubBytes[1:33]),
		Y:     new(big.Int).SetBytes(pubBytes[33:65]),
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(ecdsaPub, digest[:], r, s) {
		t.Fatal("VAPID ES256 JWT signature verification failed")
	}
}

func TestRFC8291EncryptedWebPushEndToEndLockScreenReplyAndPrune(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	SetOSIdleEnabledForTest(s, false)

	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "claude-web", "ws"); err != nil {
		t.Fatal(err)
	}
	agent := engine.Principal{Name: "claude-web", Workspace: "ws", Grants: engine.ClientGrants{AllowedNodes: []string{"local"}}}

	adminTok, _ := s.AdminToken()
	gw := httptest.NewServer(Server{Store: s, AdminToken: adminTok}.Handler())
	defer gw.Close()

	for _, assetPath := range []string{"/sw.js", "/manifest.webmanifest"} {
		resp, err := http.Get(gw.URL + assetPath)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s failed: %v %v", assetPath, err, resp)
		}
		resp.Body.Close()
	}

	cfgReq, _ := http.NewRequest(http.MethodGet, gw.URL+"/api/v1/web-push/config", nil)
	cfgReq.Header.Set("Authorization", "Bearer "+adminTok)
	cfgResp, err := http.DefaultClient.Do(cfgReq)
	if err != nil || cfgResp.StatusCode != 200 {
		t.Fatalf("GET /api/v1/web-push/config failed: %v %v", err, cfgResp)
	}
	var cfg struct {
		PublicKey string `json:"public_key"`
	}
	_ = json.NewDecoder(cfgResp.Body).Decode(&cfg)
	cfgResp.Body.Close()
	if cfg.PublicKey == "" {
		t.Fatal("expected non-empty VAPID public key")
	}

	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	type capturedPush struct {
		authHdr    string
		contentEnc string
		body       []byte
	}
	pushCh := make(chan capturedPush, 4)
	pushRelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/gone") {
			w.WriteHeader(http.StatusGone)
			return
		}
		b, _ := io.ReadAll(r.Body)
		pushCh <- capturedPush{
			authHdr:    r.Header.Get("Authorization"),
			contentEnc: r.Header.Get("Content-Encoding"),
			body:       b,
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushRelay.Close()

	for _, ep := range []struct{ label, url string }{
		{"iPhone 17 Pro", pushRelay.URL + "/push/iphone"},
		{"Old iPad", pushRelay.URL + "/push/gone"},
	} {
		subBody, _ := json.Marshal(map[string]any{
			"label":    ep.label,
			"endpoint": ep.url,
			"keys": map[string]string{
				"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
				"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
			},
		})
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/api/v1/web-push/subscribe", bytes.NewReader(subBody))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("subscribe %s failed: %v %v", ep.label, err, resp)
		}
		resp.Body.Close()
	}

	ctx := context.Background()
	askRep, err := Local(s, agent)(ctx, "exec", json.RawMessage(`{"capability":"human","operation":"ask","wait_ms":10,"arguments":{"prompt":"请输入网银动态口令","allow_input":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := askRep.Structured["job"].(string)

	var got capturedPush
	select {
	case got = <-pushCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background encrypted Web Push")
	}

	if got.contentEnc != "aes128gcm" {
		t.Fatalf("expected Content-Encoding: aes128gcm, got %q", got.contentEnc)
	}
	verifyVAPIDHeader(t, got.authHdr, cfg.PublicKey)

	plain := decryptRFC8291AsUserAgent(t, uaPriv, authSecret, got.body)
	var pushMsg struct {
		Kind           string `json:"kind"`
		JobID          string `json:"job_id"`
		Body           string `json:"body"`
		SubscriptionID string `json:"subscription_id"`
		ActionToken    string `json:"action_token"`
	}
	if err := json.Unmarshal(plain, &pushMsg); err != nil {
		t.Fatalf("decrypted JSON invalid: %v (%s)", err, string(plain))
	}
	if pushMsg.JobID != jobID || pushMsg.Body != "请输入网银动态口令" || pushMsg.ActionToken == "" {
		t.Fatalf("unexpected decrypted payload: %+v", pushMsg)
	}

	badReply, _ := json.Marshal(map[string]any{
		"subscription_id": pushMsg.SubscriptionID,
		"action_token":    "0000000000000000",
		"approved":        true,
		"reply":           "999999",
	})
	badResp, err := http.Post(gw.URL+"/api/v1/human-asks/"+jobID+"/push-reply", "application/json", bytes.NewReader(badReply))
	if err != nil || badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for forged push action_token, got %v %v", err, badResp)
	}
	badResp.Body.Close()

	goodReply, _ := json.Marshal(map[string]any{
		"subscription_id": pushMsg.SubscriptionID,
		"action_token":    pushMsg.ActionToken,
		"approved":        true,
		"reply":           "741852",
	})
	goodResp, err := http.Post(gw.URL+"/api/v1/human-asks/"+jobID+"/push-reply", "application/json", bytes.NewReader(goodReply))
	if err != nil || goodResp.StatusCode != 200 {
		t.Fatalf("authentic push-reply failed: %v %v", err, goodResp)
	}
	goodResp.Body.Close()

	resumed, err := Local(s, agent)(ctx, "io", json.RawMessage(`{"id":"`+jobID+`","wait_ms":100}`))
	if err != nil || resumed.IsError || !strings.Contains(resumed.Text, "741852") {
		t.Fatalf("expected agent to collect mobile push reply 741852, got %v %+v", err, resumed)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(ListWebPushSubscriptions(s.Dir)) == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if subs := ListWebPushSubscriptions(s.Dir); len(subs) != 1 || subs[0].Label != "iPhone 17 Pro" {
		t.Fatalf("expected 410 Gone subscription pruned leaving only iPhone 17 Pro, got: %+v", subs)
	}
}

func TestTaskCompletionPushAndRetry(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "notify-probe")
	ctx := v2Context("notify-probe")
	d := Local(s, p)
	ua, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	secret := make([]byte, 16)
	if _, err = rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	ch := make(chan []byte, 4)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ch <- b
		w.WriteHeader(http.StatusCreated)
	}))
	defer relay.Close()
	if _, err = UpsertWebPushSubscription(s.Dir, "fixture", relay.URL, WebPushKeys{P256dh: base64.RawURLEncoding.EncodeToString(ua.PublicKey().Bytes()), Auth: base64.RawURLEncoding.EncodeToString(secret)}); err != nil {
		t.Fatal(err)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"task": "验收通知", "command": "printf OK"})
	for i := 0; i < 2; i++ {
		reliabilityCall(t, d, ctx, "exec", map[string]any{"done": "完成验收并发布"})
	}
	select {
	case wire := <-ch:
		var payload map[string]any
		if err = json.Unmarshal(decryptRFC8291AsUserAgent(t, ua, secret, wire), &payload); err != nil {
			t.Fatal(err)
		}
		seq, n := currentMobileNotice(s.Dir)
		if seq != 1 || n == nil || payload["kind"] != "task_done" || payload["tag"] != n.ID || payload["body"] != "完成验收并发布" || !strings.Contains(payload["title"].(string), "#1") {
			t.Fatalf("bad notice seq=%d payload=%v", seq, payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing encrypted completion notification")
	}
	select {
	case <-ch:
		t.Fatal("duplicate push for repeated done")
	case <-time.After(150 * time.Millisecond):
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"task": "第二项", "command": "printf SECOND", "done": "第二项完成"})
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("inline done missing push")
	}
	if seq, _ := currentMobileNotice(s.Dir); seq != 2 {
		t.Fatalf("expected 2 actual completions, got %d", seq)
	}
}

func TestHumanAskNoticeWithoutPushSubscription(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ask := engine.HumanAskRecord{JobID: "mcpjob-test", Actor: "fixture", Prompt: "请选择"}
	st, err := DispatchHumanAskWebPush(s, ask)
	seq, n := currentMobileNotice(s.Dir)
	if err != nil || st.Delivered != 0 || seq != 1 || n == nil || n.JobID != ask.JobID {
		t.Fatalf("foreground fallback missing or falsely delivered: %v %d %+v %v", st, seq, n, err)
	}
}
