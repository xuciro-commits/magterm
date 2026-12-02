package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	JoinTicketPrefix       = "mtjoin_"
	CompatJoinTicketPrefix = "mpjoin_"
)

// FabricKey is the persistent Ed25519 root key of a Controller (or an Endpoint).
type FabricKey struct {
	Seed        []byte
	Priv        ed25519.PrivateKey
	Pub         ed25519.PublicKey
	PubHex      string // 64-char hex
	PublicKeyID string // "pk_<64 hex>"
	NodeID      string // "nd_<16 hex>" (used when acting as an Endpoint)
}

func LoadOrCreateFabricKey(path string) (FabricKey, error) {
	if b, err := os.ReadFile(path); err == nil {
		seed, dErr := hex.DecodeString(strings.TrimSpace(string(b)))
		if dErr == nil && len(seed) == ed25519.SeedSize {
			return FabricKeyFromSeed(seed)
		}
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return FabricKey{}, err
	}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return FabricKey{}, err
		}
		if err := os.WriteFile(path, []byte(hex.EncodeToString(seed)+"\n"), 0600); err != nil {
			return FabricKey{}, err
		}
	}
	return FabricKeyFromSeed(seed)
}

func FabricKeyFromSeed(seed []byte) (FabricKey, error) {
	if len(seed) != ed25519.SeedSize {
		return FabricKey{}, fmt.Errorf("invalid seed length %d", len(seed))
	}
	cp := append([]byte(nil), seed...)
	priv := ed25519.NewKeyFromSeed(cp)
	pub := priv.Public().(ed25519.PublicKey)
	pubHex := hex.EncodeToString(pub)
	idHash := sha256.Sum256(pub)
	return FabricKey{
		Seed:        cp,
		Priv:        priv,
		Pub:         pub,
		PubHex:      pubHex,
		PublicKeyID: "pk_" + pubHex,
		NodeID:      "nd_" + hex.EncodeToString(idHash[:8]),
	}, nil
}

func (k FabricKey) TLSIdentity(commonName string) (Identity, error) {
	return GenerateIdentityFromSeed(commonName, k.Seed)
}

// JoinTicket is a stateless Ed25519-signed admission credential issued by a
// Controller for a specific Gateway. Supports both bound mtjoin_ and unbound mpjoin_.
type JoinTicket struct {
	Version     int    `json:"v"`
	Gateway     string `json:"gw"`
	GatewayID   string `json:"gw_id,omitempty"`
	EndpointPub string `json:"ep_pub,omitempty"`
	CtrlPub     string `json:"ctrl_pub"` // 64-char hex Ed25519 public key
	Mode        string `json:"mode"`     // "owned" | "assist" | "enroll"
	TTLSec      int64  `json:"ttl_sec,omitempty"`
	IssuedAt    int64  `json:"iat"`
	ExpiresAt   int64  `json:"exp"`
	Nonce       string `json:"nonce"`
	Sig         string `json:"sig"`
}

func (t JoinTicket) canonicalPayload() []byte {
	if t.EndpointPub == "" {
		return []byte(fmt.Sprintf("mpjoin-v1|%s|%s|%s|%s|%d|%d|%d|%s",
			t.Gateway, t.GatewayID, t.CtrlPub, t.Mode, t.TTLSec, t.IssuedAt, t.ExpiresAt, t.Nonce))
	}
	return []byte(fmt.Sprintf("mtjoin-v1|%s|%s|%s|%s|%s|%d|%d|%d|%s",
		t.Gateway, t.GatewayID, t.CtrlPub, t.EndpointPub, t.Mode, t.TTLSec, t.IssuedAt, t.ExpiresAt, t.Nonce))
}

func SignJoinTicket(ctrlKey FabricKey, gatewayURL, gatewayID, mode, endpointPub string, ttl time.Duration, ticketValid time.Duration) (string, JoinTicket, error) {
	if mode != "owned" && mode != "enroll" {
		mode = "assist"
	}
	if ticketValid <= 0 {
		ticketValid = 24 * time.Hour
	}
	nonce, err := randHex(8)
	if err != nil {
		return "", JoinTicket{}, err
	}
	now := time.Now().Unix()
	t := JoinTicket{
		Version:     1,
		Gateway:     strings.TrimRight(strings.TrimSpace(gatewayURL), "/"),
		GatewayID:   strings.TrimSpace(gatewayID),
		CtrlPub:     ctrlKey.PubHex,
		EndpointPub: strings.TrimSpace(endpointPub),
		Mode:        mode,
		TTLSec:      int64(ttl.Seconds()),
		IssuedAt:    now,
		ExpiresAt:   now + int64(ticketValid.Seconds()),
		Nonce:       nonce,
	}
	sig := ed25519.Sign(ctrlKey.Priv, t.canonicalPayload())
	t.Sig = hex.EncodeToString(sig)
	raw, err := json.Marshal(t)
	if err != nil {
		return "", JoinTicket{}, err
	}
	prefix := JoinTicketPrefix
	if t.EndpointPub == "" {
		prefix = CompatJoinTicketPrefix
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw), t, nil
}

func SignCompatJoinTicket(ctrlKey FabricKey, gatewayURL, gatewayID, mode string, ttl time.Duration, ticketValid time.Duration) (string, JoinTicket, error) {
	return SignJoinTicket(ctrlKey, gatewayURL, gatewayID, mode, "", ttl, ticketValid)
}

func ParseAndVerifyJoinTicket(encoded string, checkExpiry bool) (JoinTicket, error) {
	s := strings.TrimSpace(encoded)
	if s == "" {
		return JoinTicket{}, errors.New("empty join ticket")
	}
	isCompatPrefix := strings.HasPrefix(s, CompatJoinTicketPrefix)
	var raw []byte
	if strings.HasPrefix(s, "{") {
		raw = []byte(s)
	} else {
		trimmed := strings.TrimPrefix(strings.TrimPrefix(s, JoinTicketPrefix), CompatJoinTicketPrefix)
		var err error
		raw, err = base64.RawURLEncoding.DecodeString(trimmed)
		if err != nil {
			raw, err = base64.URLEncoding.DecodeString(trimmed)
			if err != nil {
				return JoinTicket{}, errors.New("invalid join ticket encoding")
			}
		}
	}
	var t JoinTicket
	if err := json.Unmarshal(raw, &t); err != nil {
		return JoinTicket{}, err
	}
	if t.Version != 1 {
		return JoinTicket{}, errors.New("unsupported join ticket version")
	}
	pubBytes, err := hex.DecodeString(t.CtrlPub)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return JoinTicket{}, errors.New("invalid controller public key in ticket")
	}
	sigBytes, err := hex.DecodeString(t.Sig)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return JoinTicket{}, errors.New("invalid signature in ticket")
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), t.canonicalPayload(), sigBytes) {
		return JoinTicket{}, errors.New("join ticket signature verification failed")
	}
	if t.EndpointPub != "" {
		if strings.HasPrefix(t.EndpointPub, "sh_") {
			if h, e := hex.DecodeString(strings.TrimPrefix(t.EndpointPub, "sh_")); e != nil || len(h) != 32 {
				return JoinTicket{}, errors.New("invalid bound endpoint secret hash")
			}
		} else if ep, e := hex.DecodeString(t.EndpointPub); e != nil || len(ep) != ed25519.PublicKeySize {
			return JoinTicket{}, errors.New("invalid bound endpoint identity")
		}
	} else if !isCompatPrefix && !strings.HasPrefix(s, "{") {
		return JoinTicket{}, errors.New("missing bound endpoint identity")
	}
	if (checkExpiry || t.Mode == "enroll" || t.Mode == "assist") && (t.ExpiresAt <= 0 || time.Now().Unix() >= t.ExpiresAt) {
		return JoinTicket{}, errors.New("join ticket expired")
	}
	return t, nil
}

// SignControllerAuth generates mtctrl-v1 signature proving possession of ctrlKey.Priv.
func SignControllerAuth(ctrlKey FabricKey, action string) (pubHex, tsStr, sigHex string) {
	tsStr = strconv.FormatInt(time.Now().Unix(), 10)
	msg := []byte("mtctrl-v1|" + ctrlKey.PubHex + "|" + tsStr + "|" + action)
	sig := ed25519.Sign(ctrlKey.Priv, msg)
	return ctrlKey.PubHex, tsStr, hex.EncodeToString(sig)
}

// DualControllerHeaders builds request headers compatible with both magterm and magpiper relays.
func DualControllerHeaders(ctrlKey FabricKey, action, target, role string) map[string]string {
	tsStr := strconv.FormatInt(time.Now().Unix(), 10)
	mtSig := hex.EncodeToString(ed25519.Sign(ctrlKey.Priv, []byte("mtctrl-v1|"+ctrlKey.PubHex+"|"+tsStr+"|"+action)))
	mpSig := hex.EncodeToString(ed25519.Sign(ctrlKey.Priv, []byte("mpctrl-v1|"+ctrlKey.PubHex+"|"+tsStr+"|"+action)))
	h := map[string]string{
		"X-Magterm-Ctrl-Pub":  ctrlKey.PubHex,
		"X-Magterm-Ts":        tsStr,
		"X-Magterm-Sig":       mtSig,
		"X-Magpiper-Ctrl-Pub": ctrlKey.PubHex,
		"X-Magpiper-Ts":       tsStr,
		"X-Magpiper-Sig":      mpSig,
	}
	if target != "" {
		h["X-Magterm-Target"] = target
		h["X-Magpiper-Target"] = target
	}
	if role != "" {
		h["X-Magterm-Role"] = role
		h["X-Magpiper-Role"] = role
	}
	return h
}

func SetDualControllerHeaders(req *http.Request, ctrlKey FabricKey, action, target string) {
	for k, v := range DualControllerHeaders(ctrlKey, action, target, "") {
		req.Header.Set(k, v)
	}
}

func VerifyControllerAuth(pubHex, tsStr, sigHex, action string) error {
	pubHex = strings.TrimSpace(pubHex)
	tsStr = strings.TrimSpace(tsStr)
	pubBytes, err := hex.DecodeString(pubHex)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return errors.New("invalid controller pubkey")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return errors.New("invalid auth timestamp")
	}
	diff := time.Now().Unix() - ts
	if diff < -300 || diff > 300 {
		return errors.New("controller auth timestamp skewed")
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return errors.New("invalid controller signature")
	}
	pub := ed25519.PublicKey(pubBytes)
	if ed25519.Verify(pub, []byte("mtctrl-v1|"+pubHex+"|"+tsStr+"|"+action), sigBytes) ||
		ed25519.Verify(pub, []byte("mpctrl-v1|"+pubHex+"|"+tsStr+"|"+action), sigBytes) {
		return nil
	}
	return errors.New("controller signature mismatch")
}

func NodeIDFromPublicKey(pub []byte) (string, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", errors.New("invalid key")
	}
	h := sha256.Sum256(pub)
	return "nd_" + hex.EncodeToString(h[:8]), nil
}
