package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagedHTTPSIdentityAndRenewal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "identity")
	m, e := OpenManagedTLS(dir)
	if e != nil {
		t.Fatal(e)
	}
	first, e := m.GetCertificate(nil)
	if e != nil {
		t.Fatal(e)
	}
	m.renew = time.Now().Add(-time.Second)
	next, e := m.GetCertificate(nil)
	if e != nil {
		t.Fatal(e)
	}
	if string(first.Certificate[0]) == string(next.Certificate[0]) {
		t.Fatal("certificate did not renew")
	}
	restarted, e := OpenManagedTLS(dir)
	if e != nil || restarted.Pin() != m.Pin() {
		t.Fatal("identity changed after restart", e)
	}
	hub := NewHub()
	srv := httptest.NewUnstartedServer(hub.HTTPHandler("test"))
	srv.Listener = tls.NewListener(srv.Listener, restarted.Config())
	srv.Start()
	srv.URL = strings.Replace(srv.URL, "http:", "https:", 1)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, v := range []struct {
		addr string
		ok   bool
	}{{srv.URL + "#" + m.Pin(), true}, {srv.URL, false}, {srv.URL + "#pk_" + strings.Repeat("0", 64), false}} {
		c, base, e := HTTPClient(v.addr, time.Second)
		if e != nil {
			t.Fatal(e)
		}
		r, e := c.Get(base + "/healthz")
		if r != nil {
			r.Body.Close()
		}
		if (e == nil) != v.ok {
			t.Fatal("unexpected verification", e, v.ok)
		}
		conn, e := dialUpgradeWithHeaders(ctx, v.addr, "/v2/agent", "magterm-agent", nil)
		if conn != nil {
			conn.Close()
		}
		if (e == nil) != v.ok {
			t.Fatal("unexpected upgraded connection verification", e, v.ok)
		}
	}
	if e = os.Remove(filepath.Join(dir, "seed")); e != nil {
		t.Fatal(e)
	}
	if _, e = OpenManagedTLS(dir); e == nil {
		t.Fatal("missing key silently replaced")
	}
}
func TestRelayAddressSeparation(t *testing.T) {
	for _, v := range []string{"http://192.0.2.1:18444", "https://user@example.com", "https://example.com/a", "https://example.com#bad", "https://example.com?", "http://127.0.0.1#pk_" + strings.Repeat("a", 64)} {
		if _, e := ValidateAddress(v); e == nil {
			t.Fatal("accepted invalid address", v)
		}
	}
	addr := "https://192.0.2.1:18444#pk_" + strings.Repeat("a", 64)
	if got, e := ValidateAddress(addr); e != nil || got != addr {
		t.Fatal(got, e)
	}
	c, base, e := HTTPClient(addr, time.Second)
	if e != nil || base != "https://192.0.2.1:18444" {
		t.Fatal(base, e)
	}
	if !errors.Is(c.CheckRedirect(&http.Request{}, nil), http.ErrUseLastResponse) {
		t.Fatal("redirect accepted")
	}
}
