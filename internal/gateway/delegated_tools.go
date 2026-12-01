package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"magterm/internal/engine"
)

// This internal RPC is only available to the paired gateway's authenticated
// administrator. Its delegated principal can execute on exactly one target
// and read/control only tasks created for that caller. It cannot manage nodes,
// invoke capabilities, or widen the originating client's grant.
type delegatedCall struct {
	Actor    string          `json:"actor"`
	Identity string          `json:"identity,omitempty"`
	AllowPTY bool            `json:"allow_pty"`
	Args     json.RawMessage `json:"args"`
}

func isolatedCaller(s *engine.Store, p engine.Principal, route string) (string, error) {
	token, e := s.AdminToken()
	if e != nil {
		return "", e
	}
	h := sha256.Sum256([]byte("magterm-delegation-v1\x00" + token + "\x00" + p.Name + "\x00" + route))
	return hex.EncodeToString(h[:]), nil
}
func validScopeID(v string) bool {
	b, e := hex.DecodeString(v)
	return e == nil && len(b) == 32 && strings.ToLower(v) == v
}

func scopedRemoteArgs(s *engine.Store, p engine.Principal, tool string, raw json.RawMessage) (json.RawMessage, error) {
	if !p.Delegated {
		w, e := s.Workspace(p, p.Workspace)
		if e != nil || !w.Shell {
			return nil, engine.ErrDenied
		}
	}
	switch tool {
	case "exec", "session", "io", "jobs":
	default:
		return nil, engine.ErrDenied
	}
	var args map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("无效执行参数")
	}
	if args == nil {
		args = map[string]json.RawMessage{}
	}
	if !validRoutedArguments(args) {
		return nil, engine.ErrDenied
	}
	var a struct {
		PTY    bool
		ID     string
		Action string
	}
	if e := json.Unmarshal(rawOrEmpty(raw), &a); e != nil {
		return nil, e
	}
	if (a.PTY || tool == "session") && !p.Grants.AllowPTY {
		return nil, engine.ErrDenied
	}
	if strings.HasPrefix(a.ID, "mcpjob-") {
		return nil, engine.ErrDenied
	}
	return json.Marshal(args)
}
func rawOrEmpty(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return json.RawMessage("{}")
	}
	return v
}

func dispatchDelegated(ctx context.Context, s *engine.Store, p engine.Principal, remote Remote, route, remoteNode, expected, tool string, raw json.RawMessage) (ToolReply, error) {
	args, e := scopedRemoteArgs(s, p, tool, raw)
	if e != nil {
		return ToolReply{}, e
	}
	actor, e := isolatedCaller(s, p, route+"\x00"+expected)
	if e != nil {
		return ToolReply{}, e
	}
	body, e := json.Marshal(delegatedCall{Actor: actor, Identity: expected, AllowPTY: p.Grants.AllowPTY, Args: args})
	if e != nil {
		return ToolReply{}, e
	}
	data, e := remote.Request(ctx, "POST", "/api/v1/delegated-tools/"+url.PathEscape(remoteNode)+"/"+tool, bytes.NewReader(body))
	if e != nil {
		return ToolReply{}, e
	}
	var out ToolReply
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	e = dec.Decode(&out)
	return out, e
}
func (s Server) registerDelegatedTools(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/delegated-tools/{target}/{tool}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin || p.Delegated {
			fail(w, engine.ErrDenied)
			return
		}
		target, tool := r.PathValue("target"), r.PathValue("tool")
		var call delegatedCall
		if e := decode(w, r, &call); e != nil {
			fail(w, e)
			return
		}
		if !validScopeID(call.Actor) {
			fail(w, engine.ErrDenied)
			return
		}
		if target != "local" {
			n, e := s.Store.Node(target)
			if e != nil || !(n.IsNativeSSH() || n.Mode == "callback_terminal") || call.Identity == "" || n.Identity != call.Identity {
				fail(w, engine.ErrDenied)
				return
			}
		} else if call.Identity != "" {
			fail(w, engine.ErrDenied)
			return
		}
		// Prefix cannot be a user-created client name; no user bearer is minted.
		actor := engine.Principal{Name: "delegated:" + call.Actor, Admin: true, Delegated: true, Grants: engine.ClientGrants{AllowedNodes: []string{target}, AllowPTY: call.AllowPTY}}
		raw, e := scopedRemoteArgs(s.Store, actor, tool, call.Args)
		if e != nil {
			fail(w, e)
			return
		}
		var args map[string]json.RawMessage
		_ = json.Unmarshal(raw, &args)
		if (tool == "exec" || tool == "session") && target == "local" {
			// Honor an explicitly chosen remote workspace (its own Shell/PTY policy
			// still applies), otherwise use the existing default remote workspace.
			var name string
			_ = json.Unmarshal(args["workspace"], &name)
			if name == "" {
				if _, e := s.Store.Workspace(engine.Admin, "remote"); e == nil {
					name = "remote"
				} else {
					ws, e := s.Store.Workspaces(engine.Admin)
					if e == nil && len(ws) == 1 {
						name = ws[0].Name
					}
				}
				if name != "" {
					args["workspace"], _ = json.Marshal(name)
				}
			}
		}
		args["node"], _ = json.Marshal(target)
		data, _ := json.Marshal(args)
		ctx := context.WithValue(r.Context(), terminalScopeKey{}, true)
		rep, e := LocalWithBase(s.Store, actor, s.BaseURL)(ctx, tool, data)
		respond(w, rep, e)
	}))
}

func childGrantPin(s *engine.Store, p engine.Principal, route, parentID string) (string, error) {
	if p.Admin && !p.Delegated || slices.Contains(p.Grants.AllowedNodes, "*") {
		return "", nil
	}
	var child string
	e := s.DB.QueryRow("SELECT child_id FROM child_grant_identity WHERE actor=? AND route=? AND parent_id=?", p.Name, route, parentID).Scan(&child)
	if e != nil || child == "" {
		return "", engine.ErrDenied
	}
	return child, nil
}
