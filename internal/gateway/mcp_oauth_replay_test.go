package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestIngressAuthorizationCodeDurableSingleUse(t *testing.T) {
	dir := t.TempDir()
	st, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer func() {
		if st != nil {
			st.Close()
		}
	}()
	if _, e = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	token, e := st.NewClientWithGrants(engine.Admin, "oauth-test", "main", engine.ClientGrants{AllowedNodes: []string{"local"}, AllowRemoteIngress: true})
	if e != nil {
		t.Fatal(e)
	}
	op := newStatelessOAuthProvider(st, nil)
	callback := "https://example.test/callback"
	verifier := "magterm_pkce_test_verifier_0123456789_abcdefghijklmnopqrstuvwxyz"
	// Use the same signed code envelope emitted by consent, without depending on
	// UI markup. Full consent flow is covered by TestPublicRelayStatelessOAuth21Flow.
	p, e := st.Auth(token, "")
	if e != nil {
		t.Fatal(e)
	}
	_, prefix, e := st.ClientPrincipalForOAuth(p.Name, "")
	if e != nil {
		t.Fatal(e)
	}
	key, e := op.signingKey()
	if e != nil {
		t.Fatal(e)
	}
	nonce, e := engine.Random(16)
	if e != nil {
		t.Fatal(e)
	}
	code, e := signOAuthEnvelope(key, "code", oauthCodeClaims{ClientName: p.Name, DigestPrefix: prefix, OAuthClientID: "test-client", RedirectURI: callback, Challenge: sha256B64Test(verifier), Nonce: nonce, Exp: time.Now().Unix() + 90})
	if e != nil {
		t.Fatal(e)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {"mtoacode_" + code}, "client_id": {"test-client"}, "redirect_uri": {callback}, "code_verifier": {verifier}}
	exchange := func(provider *statelessOAuthProvider, v url.Values) int {
		req := httptest.NewRequest(http.MethodPost, "https://gateway.test/oauth/token", strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		provider.ServeToken(w, req)
		return w.Code
	}
	wrong := url.Values{}
	for k, v := range form {
		wrong[k] = append([]string(nil), v...)
	}
	wrong.Set("code_verifier", "wrong")
	if got := exchange(op, wrong); got != 400 {
		t.Fatalf("wrong PKCE %d", got)
	}
	// Concurrent token requests across separate provider instances share the
	// same atomic consumption record.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := exchange(newStatelessOAuthProvider(st, nil), form)
			if got == 200 {
				wins.Add(1)
			} else if got != 400 {
				t.Errorf("unexpected exchange status %d", got)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("successful exchanges=%d", wins.Load())
	}
	st.Close()
	st = nil
	st, e = engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	if got := exchange(newStatelessOAuthProvider(st, nil), form); got != 400 {
		t.Fatalf("replay after reopen status %d", got)
	}
}
