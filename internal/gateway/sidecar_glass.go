package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

const glassGuide = "Optional Glass Visual Takeover Sidecar (zero video codecs in kernel): exec(node=NODE, capability=\"glass\", operation=\"status\"|\"request_takeover\", arguments={\"prompt\":\"...\",\"anywhere\":true,\"view_only\":false,\"duration\":\"30m\"}). Mints a one-time bounded Glass browser link delivered privately to the owner's console card and E2EE mobile push (never exposed in model output) and revokes it automatically once the handoff completes or Stop is triggered."

type GlassSidecarStatus struct {
	Installed     bool     `json:"installed"`
	Node          string   `json:"node"`
	Binary        string   `json:"binary,omitempty"`
	Running       bool     `json:"running"`
	Capturing     bool     `json:"capturing"`
	Accessibility bool     `json:"accessibility"`
	RemoteReady   bool     `json:"remote_ready"`
	Problems      []string `json:"problems,omitempty"`
}

type GlassTakeoverLease struct {
	ID          string `json:"id"`
	JobID       string `json:"job_id,omitempty"`
	Node        string `json:"node"`
	URL         string `json:"url"`
	Summary     string `json:"summary,omitempty"`
	Anywhere    bool   `json:"anywhere"`
	ViewOnly    bool   `json:"view_only"`
	CreatedAt   int64  `json:"created_at"`
	LinkExpires int64  `json:"link_expires,omitempty"`
}

var (
	glassMu          sync.Mutex
	glassLeasesByJob = map[string]GlassTakeoverLease{}
	glassActiveNodes = map[string]bool{}
)

func resolveGlassBinary() string {
	if env := strings.TrimSpace(os.Getenv("MAGTERM_GLASS_BIN")); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env
		}
		return ""
	}
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".glass", "bin", "glass"),
			filepath.Join(home, ".local", "bin", "glass"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/bin/glass",
		"/usr/local/bin/glass",
		"/Applications/Glass.app/Contents/MacOS/glass",
	)
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode().Perm()&0111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("glass"); err == nil {
		return p
	}
	return ""
}

func runGlassCLI(ctx context.Context, s *engine.Store, node string, args ...string) ([]byte, error) {
	if node == "" || node == "local" {
		bin := resolveGlassBinary()
		if bin == "" {
			return nil, engine.ErrNotFound
		}
		cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, bin, args...)
		cmd.Env = append(engine.LoginEnv(), os.Environ()...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return nil, fmt.Errorf("glass %s failed: %s", strings.Join(args, " "), msg)
		}
		return out, nil
	}

	if _, err := s.Node(node); err != nil {
		return nil, err
	}
	quoted := make([]string, 0, len(args))
	for _, a := range args {
		quoted = append(quoted, shellSingleQuote(a))
	}
	script := `for b in "$HOME/.glass/bin/glass" "$HOME/.local/bin/glass" /opt/homebrew/bin/glass /usr/local/bin/glass "/Applications/Glass.app/Contents/MacOS/glass" "$(command -v glass 2>/dev/null)"; do if [ -n "$b" ] && [ -x "$b" ]; then exec "$b" ` + strings.Join(quoted, " ") + `; fi; done; echo "glass-not-installed" >&2; exit 127`
	waitMs := 8000
	timeoutS := 10
	raw, _ := json.Marshal(ExecArgs{
		Node:     node,
		Command:  script,
		WaitMs:   &waitMs,
		TimeoutS: &timeoutS,
	})
	rep, err := LocalWithBase(s, engine.Admin, "")(ctx, "exec", raw)
	if err != nil {
		return nil, err
	}
	body := extractExecStdout(rep.Text)
	if rep.IsError {
		if strings.Contains(body, "glass-not-installed") {
			return nil, engine.ErrNotFound
		}
		return nil, fmt.Errorf("remote glass failed on %s: %s", node, strings.TrimSpace(body))
	}
	return []byte(body), nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func extractExecStdout(txt string) string {
	_, rest, ok := strings.Cut(txt, "\n")
	if !ok {
		return ""
	}
	if idx := strings.Index(rest, "\n[stderr]\n"); idx >= 0 {
		return strings.TrimSpace(rest[:idx])
	}
	return strings.TrimSpace(rest)
}

func ProbeGlassSidecar(ctx context.Context, s *engine.Store, node string) GlassSidecarStatus {
	if node == "" {
		node = "local"
	}
	st := GlassSidecarStatus{Node: node}
	if node == "local" {
		bin := resolveGlassBinary()
		if bin == "" {
			return st
		}
		st.Installed = true
		st.Binary = bin
	}
	out, err := runGlassCLI(ctx, s, node, "status", "--json")
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			st.Installed = false
		}
		return st
	}
	st.Installed = true
	var parsed struct {
		Running bool `json:"running"`
		Status  struct {
			Capturing     bool `json:"capturing"`
			Accessibility bool `json:"accessibility"`
		} `json:"status"`
		Capturing      bool     `json:"capturing"`
		Accessibility  bool     `json:"accessibility"`
		RemoteReady    bool     `json:"remote_ready"`
		RemoteProblems []string `json:"remote_problems"`
	}
	if json.Unmarshal(out, &parsed) == nil {
		st.Running = parsed.Running
		st.Capturing = parsed.Status.Capturing || parsed.Capturing
		st.Accessibility = parsed.Status.Accessibility || parsed.Accessibility
		st.RemoteReady = parsed.RemoteReady
		st.Problems = parsed.RemoteProblems
	}
	return st
}

func sanitizeGlassDuration(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return "30m"
	}
	allowed := []string{"15m", "30m", "1h", "2h", "4h", "24h"}
	if slices.Contains(allowed, d) {
		return d
	}
	return "30m"
}

// CreateGlassTakeoverLink mints a bounded one-time Glass viewer link for the owner.
func CreateGlassTakeoverLink(ctx context.Context, s *engine.Store, node, jobID, duration string, anywhere, viewOnly bool) (GlassTakeoverLease, error) {
	if node == "" {
		node = "local"
	}
	dur := sanitizeGlassDuration(duration)
	cliArgs := []string{"link", "--no-files", "--for", dur, "--json"}
	if anywhere {
		cliArgs = append(cliArgs, "--anywhere")
	}
	if viewOnly {
		cliArgs = append(cliArgs, "--view-only")
	}
	out, err := runGlassCLI(ctx, s, node, cliArgs...)
	if err != nil {
		return GlassTakeoverLease{}, engine.WithEffect(err, engine.EffectNone)
	}
	var parsed struct {
		ID          string `json:"id"`
		URL         string `json:"url"`
		Summary     string `json:"summary"`
		LinkExpires int64  `json:"link_expires"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil || strings.TrimSpace(parsed.URL) == "" {
		return GlassTakeoverLease{}, engine.WithEffect(errors.New("glass link 未返回有效接管 URL"), engine.EffectNone)
	}
	lease := GlassTakeoverLease{
		ID:          parsed.ID,
		JobID:       jobID,
		Node:        node,
		URL:         strings.TrimSpace(parsed.URL),
		Summary:     parsed.Summary,
		Anywhere:    anywhere,
		ViewOnly:    viewOnly,
		CreatedAt:   time.Now().UnixMilli(),
		LinkExpires: parsed.LinkExpires,
	}
	glassMu.Lock()
	glassActiveNodes[node] = true
	if jobID != "" {
		glassLeasesByJob[jobID] = lease
	}
	glassMu.Unlock()
	if s != nil {
		_ = s.Audit("owner", "glass.link_created", node+"/"+jobID)
	}
	return lease, nil
}

func GetGlassLeaseForJob(jobID string) (GlassTakeoverLease, bool) {
	glassMu.Lock()
	defer glassMu.Unlock()
	l, ok := glassLeasesByJob[jobID]
	return l, ok
}

// RevokeGlassTakeoverForJob revokes a Glass link associated with a completed/cancelled handoff job.
func RevokeGlassTakeoverForJob(s *engine.Store, jobID string) {
	if jobID == "" {
		return
	}
	glassMu.Lock()
	lease, ok := glassLeasesByJob[jobID]
	if ok {
		delete(glassLeasesByJob, jobID)
	}
	glassMu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := []string{"link", "--revoke", "--json"}
	if lease.ID != "" {
		args = []string{"link", "--revoke", lease.ID, "--json"}
	}
	_, _ = runGlassCLI(ctx, s, lease.Node, args...)
	if s != nil {
		_ = s.Audit("owner", "glass.link_revoked", lease.Node+"/"+jobID)
	}
}

func RevokeAllGlassTakeovers(s *engine.Store, node string) {
	glassMu.Lock()
	var nodes []string
	if node != "" {
		nodes = []string{node}
		delete(glassActiveNodes, node)
	} else {
		for n := range glassActiveNodes {
			nodes = append(nodes, n)
		}
		glassActiveNodes = map[string]bool{}
	}
	for k, v := range glassLeasesByJob {
		if node == "" || v.Node == node {
			delete(glassLeasesByJob, k)
		}
	}
	glassMu.Unlock()

	for _, n := range nodes {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = runGlassCLI(ctx, s, n, "link", "--revoke", "--json")
		cancel()
		if s != nil {
			_ = s.Audit("owner", "glass.revoke_all", n)
		}
	}
}

func invokeGlassCapability(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs) (ToolReply, error) {
	if v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Encoding != "" || v.Cwd != "" || len(v.Env) > 0 || v.Stdin != "" || v.StdinBase64 != "" {
		return ToolReply{}, engine.WithEffect(errors.New("glass capability cannot be combined with raw shell or stdin options"), engine.EffectNone)
	}
	if IsHumanGateStopped(s) {
		return ToolReply{}, engine.WithEffect(errors.New("智能体已被主人紧急熔断停止"), engine.EffectNone)
	}
	if !p.AllowsNode(node) || (!p.Admin && !capabilityShell(s, p)) {
		return ToolReply{}, engine.WithEffect(engine.ErrDenied, engine.EffectNone)
	}
	op := strings.ToLower(strings.TrimSpace(v.Operation))
	switch op {
	case "status":
		st := ProbeGlassSidecar(ctx, s, node)
		raw, _ := json.Marshal(st)
		return ToolReply{
			Text:       string(raw),
			Structured: map[string]any{"glass": st},
		}, nil

	case "request_takeover", "handoff":
		prompt, _ := v.Arguments["prompt"].(string)
		if strings.TrimSpace(prompt) == "" {
			prompt = "智能体请求你通过 Glass 浏览器远程桌面临时接管操作"
		}
		anywhere := true
		if b, ok := v.Arguments["anywhere"].(bool); ok {
			anywhere = b
		}
		viewOnly, _ := v.Arguments["view_only"].(bool)
		dur, _ := v.Arguments["duration"].(string)

		// Delegate into waiting_for_human and privately attach a bounded Glass takeover link for the owner!
		started := time.Now()
		j, rec, reused, err := s.StartHumanAsk(p, engine.HumanAskSpec{
			Node:       node,
			Kind:       "handoff",
			Prompt:     prompt,
			Choices:    []string{"已完成视觉接管，继续"},
			AllowInput: true,
			TTLS:       toInt(v.Arguments["ttl_s"]),
			RequestID:  v.RequestID,
		})
		if err != nil {
			return ToolReply{}, err
		}
		leaseOK := false
		if !reused {
			if _, lErr := CreateGlassTakeoverLink(ctx, s, node, j.ID, dur, anywhere, viewOnly); lErr == nil {
				leaseOK = true
			}
			notifyHumanAskCreated(s, rec)
		} else {
			_, leaseOK = GetGlassLeaseForJob(j.ID)
		}
		wait := 0
		if !v.Background {
			wait = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
		}
		j, err = s.WaitMCPJob(ctx, p, j.ID, wait)
		if err != nil {
			return ToolReply{}, err
		}
		rep, err := mcpJobReply(s, p, j, 0)
		if err != nil {
			return ToolReply{}, err
		}
		if rep.Structured != nil {
			rep.Structured["glass_link_delivered_to_owner"] = leaseOK
		}
		if node != "local" {
			rep.Text = attachNodeHeader(rep.Text, node)
		}
		return rep, nil

	default:
		return ToolReply{}, engine.WithEffect(fmt.Errorf("未知 glass 操作 %q，支持 status、request_takeover", v.Operation), engine.EffectNone)
	}
}

func (s Server) registerGlassSidecarRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/glass/status", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		node := strings.TrimSpace(r.URL.Query().Get("node"))
		if node == "" {
			node = "local"
		}
		write(w, 200, ProbeGlassSidecar(r.Context(), s.Store, node))
	}))
	mux.HandleFunc("POST /api/v1/glass/link", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var req struct {
			Node     string `json:"node"`
			JobID    string `json:"job_id"`
			Duration string `json:"duration"`
			Anywhere bool   `json:"anywhere"`
			ViewOnly bool   `json:"view_only"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		lease, err := CreateGlassTakeoverLink(r.Context(), s.Store, req.Node, req.JobID, req.Duration, req.Anywhere, req.ViewOnly)
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, lease)
	}))
	mux.HandleFunc("POST /api/v1/glass/revoke", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var req struct {
			Node  string `json:"node"`
			JobID string `json:"job_id"`
		}
		_ = decode(w, r, &req)
		if req.JobID != "" {
			RevokeGlassTakeoverForJob(s.Store, req.JobID)
		} else {
			RevokeAllGlassTakeovers(s.Store, req.Node)
		}
		write(w, 200, map[string]bool{"ok": true})
	}))
}
