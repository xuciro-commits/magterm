package gateway

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

// Invitation is a transport-independent envelope, not an executable script.
// It is a bearer credential; the issuing gateway still owns claim, expiry,
// role and revocation. Never log or put it in a URL.
const InvitationPrefix = "mti1_"

type Invitation struct {
	engine.AssistancePolicy
	Hub     string `json:"h"`
	Name    string `json:"n"`
	Role    string `json:"r"`
	Code    string `json:"c"`
	Expires int64  `json:"e"`
}

func EncodeInvitation(hub string, v engine.DeviceInvite) string {
	policy := v.AssistancePolicy
	if !policy.Temporary() {
		policy = engine.AssistancePolicy{}
	}
	raw, _ := json.Marshal(Invitation{AssistancePolicy: policy, Hub: hub, Name: v.Name, Role: v.Role, Code: v.Code, Expires: v.Expires})
	return InvitationPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func DecodeInvitation(raw string, now time.Time) (Invitation, error) {
	var v Invitation
	raw = strings.TrimSpace(raw)
	invalid := errors.New("无效 Magterm 邀请")
	if !strings.HasPrefix(raw, InvitationPrefix) || len(raw) > 8192 {
		return v, invalid
	}
	b, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, InvitationPrefix))
	if e != nil || decodeBytes(b, &v) != nil {
		return Invitation{}, invalid
	}
	if _, e = linkPath("", v.Name); e != nil || v.Name == "local" || v.Role != "terminal" && v.Role != "gateway" {
		return Invitation{}, invalid
	}
	if code, e := hex.DecodeString(v.Code); e != nil || len(code) != 24 {
		return Invitation{}, invalid
	}
	policy, e := v.AssistancePolicy.Normalize(v.Role)
	if e != nil {
		return Invitation{}, invalid
	}
	v.AssistancePolicy = policy
	if v.Expires <= now.UnixMilli() {
		return Invitation{}, errors.New("邀请已过期，请重新生成")
	}
	if strings.HasPrefix(v.Hub, relayBundlePrefix) {
		b, t, _, e := parseRelayBundle(v.Hub)
		if e != nil || t.Mode != "enroll" {
			return Invitation{}, invalid
		}
		if _, e = relay.ParseAndVerifyJoinTicket(b.Ticket, true); e != nil {
			return Invitation{}, invalid
		}
	} else {
		h, e := ValidateLinkHub(v.Hub)
		if e != nil || h != v.Hub {
			return Invitation{}, invalid
		}
	}
	return v, nil
}
