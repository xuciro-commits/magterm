package gateway

import (
	"context"
	"magterm/internal/engine"
	"magterm/internal/relay"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInvitationEnvelope(t *testing.T) {
	now := time.Now()
	inv := engine.DeviceInvite{Name: "edge", Role: "terminal", Code: strings.Repeat("a", 48), Expires: now.Add(time.Minute).UnixMilli()}
	tok := EncodeInvitation("https://example.test", inv)
	got, e := DecodeInvitation(tok, now)
	if e != nil || got.Name != inv.Name || got.Hub != "https://example.test" || got.Code != inv.Code || got.Role != inv.Role {
		t.Fatal("roundtrip", e)
	}
	if _, e = DecodeInvitation(tok, now.Add(2*time.Minute)); e == nil {
		t.Fatal("expired token accepted")
	}
	for _, h := range []string{"http://example.test", "https://example.test/path", "https://user@example.test", "https://example.test?token=abc"} {
		if _, e = DecodeInvitation(EncodeInvitation(h, inv), now); e == nil {
			t.Fatal("invalid direct ingress accepted")
		}
	}
	if _, e = DecodeInvitation(tok+"!", now); e == nil {
		t.Fatal("malformed token accepted")
	}
	inv.Role = "admin"
	if _, e = DecodeInvitation(EncodeInvitation("https://example.test", inv), now); e == nil {
		t.Fatal("invalid role accepted")
	}
}

func TestRelayInvitationEnvelopeReal(t *testing.T) {
	ctx := context.Background()
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	remote := httptest.NewServer(relay.NewHub().HTTPHandler(engine.Version))
	defer remote.Close()
	inv, bundle, e := (Server{Store: store}).makeRelayInvite(ctx, engine.Admin, "sandbox", "测试设备", "terminal", remote.URL)
	if e != nil {
		t.Fatal(e)
	}
	v, e := DecodeInvitation(EncodeInvitation(bundle, inv), time.Now())
	if e != nil || v.Hub != bundle {
		t.Fatal("relay invitation", e)
	}
	if e = EnrollDeviceLink(ctx, t.TempDir(), v.Hub, v.Name, v.Role, v.Code); e != nil {
		t.Fatal("enroll", e)
	}
	if _, e = DecodeInvitation(EncodeInvitation("mtr_bad", inv), time.Now()); e == nil {
		t.Fatal("invalid relay ticket accepted")
	}
}
