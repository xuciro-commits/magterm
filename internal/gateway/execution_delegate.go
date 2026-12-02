package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"magterm/internal/engine"
)

// Delegation is scoped to the four execution tools and accepted only over
// the existing owner-authenticated transport. It is not an independent token,
// an additional approval system, or a general-purpose administrator API.
const delegatedActorHeader = "X-Magterm-Execution-Actor"
const delegatedPTYHeader = "X-Magterm-Execution-PTY"

func executionDelegate(s *engine.Store, p engine.Principal) (string, error) {
	if p.Admin && !p.Delegated {
		return "", nil
	}
	if p.Delegated {
		return p.Name, nil
	}
	key, e := s.FabricKey()
	if e != nil {
		return "", e
	}
	var created int64
	if e = s.DB.QueryRow("SELECT created FROM clients WHERE name=? AND revoked=0", p.Name).Scan(&created); e != nil {
		return "", engine.ErrDenied
	}
	raw, _ := json.Marshal([]any{key.PubHex, p.Name, created})
	h := sha256.Sum256(raw)
	return "delegate-" + hex.EncodeToString(h[:]), nil
}
func delegatedPrincipal(owner engine.Principal, actor, pty, node string) (engine.Principal, error) {
	if !owner.Admin || owner.Delegated || !strings.HasPrefix(actor, "delegate-") || len(actor) != 73 {
		return engine.Principal{}, engine.ErrDenied
	}
	if _, e := hex.DecodeString(strings.TrimPrefix(actor, "delegate-")); e != nil {
		return engine.Principal{}, engine.ErrDenied
	}
	if pty != "0" && pty != "1" {
		return engine.Principal{}, engine.ErrDenied
	}
	return engine.Principal{Name: actor, Admin: true, Delegated: true, Grants: engine.ClientGrants{AllowedNodes: []string{node}, AllowPTY: pty == "1"}}, nil
}
func delegatedToolAllowed(tool string, raw json.RawMessage) bool {
	switch tool {
	case "exec", "session", "io", "jobs":
	default:
		return false
	}
	var args map[string]json.RawMessage
	return json.Unmarshal(raw, &args) == nil && args != nil && validRoutedArgs(args)
}
