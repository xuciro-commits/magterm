package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
	"magterm/internal/mcp/jsonrpc"
)

const SkillsExtensionID = "io.modelcontextprotocol/skills"
const skillsInstructions = "Workflow skills can be listed and read via the MCP Skills extension (skills/list, skills/get, resources/read), or via nodes(action=skills/list|skills/get|skills/read, uri=...) on older clients. For a packaged skill, resolve sibling references relative to its skill URI; the gateway checks both skills are assigned."

type SkillParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
	URI    string `json:"uri,omitempty"`
}
type SkillListResult struct {
	mcp.ResultBase
	mcp.Cacheable
	ResultType string              `json:"resultType"`
	Skills     []engine.SkillEntry `json:"skills"`
	NextCursor string              `json:"nextCursor,omitempty"`
}
type SkillGetResult struct {
	mcp.ResultBase
	mcp.Cacheable
	ResultType string            `json:"resultType"`
	Skill      engine.SkillEntry `json:"skill"`
}

var privateSkillCache = mcp.Cacheable{TTLMs: 0, CacheScope: "private"}

func skillDispatch(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	switch v.Action {
	case "skills/read":
		f, e := s.ReadSkillFile(p, v.URI)
		if e != nil {
			return ToolReply{}, e
		}
		// Standard resources/read gets exact bytes from structured payload.
		// Text-only fallback gets text when it fits the bounded response.
		rep := ToolReply{Structured: map[string]any{"file": f}}
		if f.IsText() && len(f.Data) <= 512<<10 {
			rep.Text = string(f.Data)
		} else {
			rep.Text = fmt.Sprintf("Skill file %s (%d bytes). Read using resources/read for exact content.", f.URI, len(f.Data))
		}
		return rep, nil
	case "skills/list", "skills/get":
		MaybeSyncHostSkills(s)
		views, e := s.SkillViews(p)
		if e != nil {
			return ToolReply{}, e
		}
		if v.Action == "skills/get" {
			for _, x := range views {
				if x.Entry.URI == v.URI {
					return ToolReply{Text: fmt.Sprint(x.Entry.Frontmatter["description"]) + "\n" + x.Entry.URI, Structured: map[string]any{"skill": x.Entry}}, nil
				}
			}
			return ToolReply{}, engine.ErrNotFound
		}
		list := []engine.SkillEntry{}
		next := ""
		size := 0
		last := ""
		var summaries []string
		for _, x := range views {
			if x.ID <= v.Cursor {
				continue
			}
			b, _ := json.Marshal(x.Entry)
			if len(list) > 0 && (len(list) >= 32 || size+len(b) > 1<<20) {
				next = last
				break
			}
			list = append(list, x.Entry)
			size += len(b)
			last = x.ID
			name := fmt.Sprint(x.Entry.Frontmatter["name"])
			if x.Source.Package != "" {
				name += " [" + x.Source.Package + "]"
			}
			summaries = append(summaries, fmt.Sprintf("%s — %s (%s)", name, x.Entry.Frontmatter["description"], x.Entry.URI))
		}
		text := strings.Join(summaries, "\n")
		if text == "" {
			text = "No assigned skills."
		}
		if next != "" {
			text += "\nNext cursor: " + next
		}
		return ToolReply{Text: text, Structured: map[string]any{"skills": list, "nextCursor": next}}, nil
	}
	return ToolReply{}, errors.New("unknown skill action")
}

func dispatchSkillValue(ctx context.Context, d Dispatch, action string, p *SkillParams, out any) error {
	v := NodesArgs{Action: action}
	if p != nil {
		v.URI = p.URI
		v.Cursor = p.Cursor
	}
	b, _ := json.Marshal(v)
	r, e := d(ctx, "nodes", b)
	if e != nil || r.IsError {
		return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Unknown or unavailable skill resource"}
	}
	raw, e := json.Marshal(r.Structured)
	if e != nil {
		return e
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	return dec.Decode(out)
}

func addSkillsExtension(s *mcp.Server, d Dispatch) {
	// Both modern and older MCP hosts use the same authenticated dispatch;
	// no separate filesystem access or secondary credentials are introduced.
	if e := mcp.AddReceivingCustomMethod(s, "skills/list", func(ctx context.Context, _ *mcp.ServerSession, p *SkillParams) (*SkillListResult, error) {
		v := &SkillListResult{ResultType: "complete", Cacheable: privateSkillCache, Skills: []engine.SkillEntry{}}
		if e := dispatchSkillValue(ctx, d, "skills/list", p, v); e != nil {
			return nil, e
		}
		return v, nil
	}); e != nil {
		panic(e)
	}
	if e := mcp.AddReceivingCustomMethod(s, "skills/get", func(ctx context.Context, _ *mcp.ServerSession, p *SkillParams) (*SkillGetResult, error) {
		v := &SkillGetResult{ResultType: "complete", Cacheable: privateSkillCache}
		if e := dispatchSkillValue(ctx, d, "skills/get", p, v); e != nil {
			return nil, e
		}
		return v, nil
	}); e != nil {
		panic(e)
	}
	s.AddResourceTemplate(&mcp.ResourceTemplate{Name: "Assigned Skill files", URITemplate: "skill://gateway/{+file}"}, func(ctx context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		var v struct {
			File engine.SkillFile `json:"file"`
		}
		if e := dispatchSkillValue(ctx, d, "skills/read", &SkillParams{URI: r.Params.URI}, &v); e != nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Unknown or unavailable skill resource"}
		}
		f := v.File
		c := &mcp.ResourceContents{URI: f.URI, MIMEType: f.MIMEType}
		if f.IsText() {
			c.Text = string(f.Data)
			if len(f.Data) == 0 {
				c.Blob = []byte{}
			}
		} else {
			c.Blob = f.Data
			if c.Blob == nil {
				c.Blob = []byte{}
			}
		}
		return &mcp.ReadResourceResult{Cacheable: privateSkillCache, Contents: []*mcp.ResourceContents{c}}, nil
	})
	// List only assigned skill roots. Supporting files are addressable through
	// their complete manifest; no URI or metadata for another actor is exposed.
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "resources/list" {
				return next(ctx, method, req)
			}
			p, _ := req.GetParams().(*mcp.ListResourcesParams)
			v := &SkillParams{}
			if p != nil {
				v.Cursor = p.Cursor
			}
			list := &SkillListResult{}
			if e := dispatchSkillValue(ctx, d, "skills/list", v, list); e != nil {
				return nil, e
			}
			out := &mcp.ListResourcesResult{Cacheable: privateSkillCache, NextCursor: list.NextCursor, Resources: []*mcp.Resource{}}
			for _, x := range list.Skills {
				out.Resources = append(out.Resources, &mcp.Resource{URI: x.URI, Name: fmt.Sprint(x.Frontmatter["name"]), Description: fmt.Sprint(x.Frontmatter["description"]), MIMEType: "text/markdown"})
			}
			return out, nil
		}
	})
}

func (s Server) registerSkills(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			fn(w, r, p)
		})
	}
	mux.HandleFunc("GET /api/v1/skills", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		MaybeSyncHostSkills(s.Store)
		xs, e := s.Store.SkillViews(p)
		respond(w, xs, e)
	}))
	mux.HandleFunc("PUT /api/v1/skills/package", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Package string `json:"package"`
			Enabled bool   `json:"enabled"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		respond(w, map[string]bool{"ok": true}, s.Store.SetSkillPackageEnabled(p, in.Package, in.Enabled))
	}))
	mux.HandleFunc("PUT /api/v1/skills/package/grant", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Package string `json:"package"`
			Actor   string `json:"actor"`
			Enabled bool   `json:"enabled"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		respond(w, map[string]bool{"ok": true}, s.Store.SetSkillPackageGrant(p, in.Package, in.Actor, in.Enabled))
	}))
	mux.HandleFunc("POST /api/v1/skills/package/remove-missing", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Package string `json:"package"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		n, e := s.Store.RemoveMissingSkillPackage(p, in.Package)
		respond(w, map[string]int64{"removed": n}, e)
	}))
	mux.HandleFunc("POST /api/v1/skills/import", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 24<<20))
		if e != nil {
			fail(w, e)
			return
		}
		var in engine.SkillImport
		if e = decodeBytes(raw, &in); e != nil {
			fail(w, e)
			return
		}
		id, e := s.Store.ImportSkill(p, in)
		respond(w, map[string]string{"id": id}, e)
	}))
	mux.HandleFunc("PUT /api/v1/skills/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Enabled bool `json:"enabled"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetSkillEnabled(p, r.PathValue("id"), in.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("PUT /api/v1/skills/{id}/grant", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var in struct {
			Actor   string `json:"actor"`
			Enabled bool   `json:"enabled"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		e := s.Store.SetSkillGrant(p, r.PathValue("id"), in.Actor, in.Enabled)
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("DELETE /api/v1/skills/{id}", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		e := s.Store.DeleteSkill(p, r.PathValue("id"))
		respond(w, map[string]bool{"ok": true}, e)
	}))
	mux.HandleFunc("GET /api/v1/skills/file", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		f, e := s.Store.ReadSkillFile(p, r.URL.Query().Get("uri"))
		respond(w, f, e)
	}))
}
