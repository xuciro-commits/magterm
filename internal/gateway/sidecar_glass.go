package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

const glassGuide = "Optional Glass Visual Takeover Sidecar (zero video codecs in kernel): exec(node=NODE, capability=\"glass\", operation=\"status\"|\"request_takeover\", arguments={\"prompt\":\"...\",\"anywhere\":true,\"view_only\":false,\"duration\":\"30m\"}). Mints a one-time bounded Glass browser link delivered privately to the owner's console card and E2EE mobile push (never exposed in model output) and revokes it automatically once the handoff completes, is cancelled/expired, or Stop is triggered."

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
	ID          string   `json:"id,omitempty"`
	JobID       string   `json:"job_id,omitempty"`
	Node        string   `json:"node"`
	URL         string   `json:"url"`
	LinkHash    string   `json:"link_hash,omitempty"`
	PrePassIDs  []string `json:"pre_pass_ids,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Anywhere    bool     `json:"anywhere"`
	ViewOnly    bool     `json:"view_only"`
	CreatedAt   int64    `json:"created_at"`
	LinkExpires int64    `json:"link_expires,omitempty"`
}

var (
	glassMu          sync.Mutex
	glassLeasesByJob = map[string]GlassTakeoverLease{}
	glassActiveNodes = map[string]bool{}
)

func init() {
	engine.RegisterHumanAskTerminatedHook(func(s *engine.Store, ids []string) {
		for _, id := range ids {
			_ = RevokeGlassTakeoverForJob(s, id)
		}
	})
}

func ensureGlassLeasesTable(s *engine.Store) error {
	if s == nil || s.DB == nil {
		return nil
	}
	_, err := s.DB.Exec(`
CREATE TABLE IF NOT EXISTS glass_leases(
	job_id TEXT PRIMARY KEY,
	node TEXT NOT NULL,
	pass_id TEXT NOT NULL DEFAULT '',
	link_hash TEXT NOT NULL DEFAULT '',
	pre_pass_ids TEXT NOT NULL DEFAULT '[]',
	url TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	anywhere INTEGER NOT NULL DEFAULT 1,
	view_only INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	link_expires INTEGER NOT NULL DEFAULT 0
);`)
	return err
}

func persistGlassLease(s *engine.Store, l GlassTakeoverLease) {
	glassMu.Lock()
	glassActiveNodes[l.Node] = true
	if l.JobID != "" {
		glassLeasesByJob[l.JobID] = l
	}
	glassMu.Unlock()
	if s == nil || s.DB == nil || l.JobID == "" {
		return
	}
	_ = ensureGlassLeasesTable(s)
	rawPre, _ := json.Marshal(l.PrePassIDs)
	anyInt, voInt := 0, 0
	if l.Anywhere {
		anyInt = 1
	}
	if l.ViewOnly {
		voInt = 1
	}
	_, _ = s.DB.Exec(`INSERT OR REPLACE INTO glass_leases(job_id,node,pass_id,link_hash,pre_pass_ids,url,summary,anywhere,view_only,created_at,link_expires) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		l.JobID, l.Node, l.ID, l.LinkHash, string(rawPre), l.URL, l.Summary, anyInt, voInt, l.CreatedAt, l.LinkExpires)
}

func loadGlassLease(s *engine.Store, jobID string) (GlassTakeoverLease, bool) {
	if jobID == "" {
		return GlassTakeoverLease{}, false
	}
	if s != nil && s.DB != nil && ensureGlassLeasesTable(s) == nil {
		var l GlassTakeoverLease
		var rawPre string
		var anyInt, voInt int
		err := s.DB.QueryRow(`SELECT job_id,node,pass_id,link_hash,pre_pass_ids,url,summary,anywhere,view_only,created_at,link_expires FROM glass_leases WHERE job_id=?`, jobID).
			Scan(&l.JobID, &l.Node, &l.ID, &l.LinkHash, &rawPre, &l.URL, &l.Summary, &anyInt, &voInt, &l.CreatedAt, &l.LinkExpires)
		if err == nil {
			_ = json.Unmarshal([]byte(rawPre), &l.PrePassIDs)
			l.Anywhere = anyInt != 0
			l.ViewOnly = voInt != 0
			return l, true
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return GlassTakeoverLease{}, false
		}
	}
	glassMu.Lock()
	defer glassMu.Unlock()
	l, ok := glassLeasesByJob[jobID]
	return l, ok
}

func deleteGlassLeaseRecord(s *engine.Store, jobID string) {
	glassMu.Lock()
	delete(glassLeasesByJob, jobID)
	glassMu.Unlock()
	if s != nil && s.DB != nil {
		_ = ensureGlassLeasesTable(s)
		_, _ = s.DB.Exec(`DELETE FROM glass_leases WHERE job_id=?`, jobID)
	}
}

// extractGlassLinkHash extracts the secret code from a real Glass link URL
// (".../#l=<code>" or ".../app/#r=<pub>&l=<code>") and computes SHA-256 hex,
// matching crates/glass-host/src/access.rs::fingerprint(&code) exactly.
func extractGlassLinkHash(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	frag := u.Fragment
	if frag == "" {
		if idx := strings.IndexByte(rawURL, '#'); idx >= 0 {
			frag = rawURL[idx+1:]
		}
	}
	for _, part := range strings.Split(frag, "&") {
		if code, ok := strings.CutPrefix(part, "l="); ok && code != "" {
			sum := sha256.Sum256([]byte(code))
			return hex.EncodeToString(sum[:])
		}
	}
	return ""
}

func resolveGlassAccessFile() string {
	if dir := strings.TrimSpace(os.Getenv("GLASS_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "access.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".config", "glass", "access.json")
	}
	return ""
}

// pruneLocalGlassAccessByLinkHash removes any unopened link matching linkHash in
// Glass's access.json and returns the 8-char short IDs of any passes minted by it.
func pruneLocalGlassAccessByLinkHash(linkHash string) ([]string, bool) {
	if linkHash == "" {
		return nil, false
	}
	accessPath := resolveGlassAccessFile()
	if accessPath == "" {
		return nil, false
	}
	raw, err := os.ReadFile(accessPath)
	if err != nil {
		return nil, false
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, false
	}
	var passIDs []string
	changed := false
	if rawPasses, ok := doc["passes"].([]any); ok {
		for _, item := range rawPasses {
			pm, _ := item.(map[string]any)
			if pm == nil {
				continue
			}
			pLink, _ := pm["link"].(string)
			pHash, _ := pm["hash"].(string)
			if pLink == linkHash && len(pHash) >= 8 {
				passIDs = append(passIDs, pHash[:8])
			}
		}
	}
	if rawLinks, ok := doc["links"].([]any); ok {
		kept := make([]any, 0, len(rawLinks))
		for _, item := range rawLinks {
			lm, _ := item.(map[string]any)
			if lm != nil {
				if h, _ := lm["hash"].(string); h == linkHash {
					changed = true
					continue
				}
			}
			kept = append(kept, item)
		}
		if changed {
			doc["links"] = kept
		}
	}
	if changed {
		if updated, mErr := json.Marshal(doc); mErr == nil {
			tmp := accessPath + ".magterm.tmp"
			if os.WriteFile(tmp, updated, 0600) == nil {
				_ = os.Rename(tmp, accessPath)
			}
		}
	}
	return passIDs, changed || len(passIDs) > 0
}

func listGlassPassIDs(ctx context.Context, s *engine.Store, node string) ([]string, error) {
	out, err := runGlassCLI(ctx, s, node, "link", "--list", "--json")
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Passes []struct {
			ID string `json:"id"`
		} `json:"passes"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(parsed.Passes))
	for _, p := range parsed.Passes {
		if strings.TrimSpace(p.ID) != "" {
			ids = append(ids, strings.TrimSpace(p.ID))
		}
	}
	return ids, nil
}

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
	prePasses, _ := listGlassPassIDs(ctx, s, node)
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
	cleanURL := strings.TrimSpace(parsed.URL)
	lease := GlassTakeoverLease{
		ID:          strings.TrimSpace(parsed.ID),
		JobID:       jobID,
		Node:        node,
		URL:         cleanURL,
		LinkHash:    extractGlassLinkHash(cleanURL),
		PrePassIDs:  prePasses,
		Summary:     parsed.Summary,
		Anywhere:    anywhere,
		ViewOnly:    viewOnly,
		CreatedAt:   time.Now().UnixMilli(),
		LinkExpires: parsed.LinkExpires,
	}
	persistGlassLease(s, lease)
	if s != nil {
		_ = s.Audit("owner", "glass.link_created", node+"/"+jobID)
	}
	return lease, nil
}

func GetGlassLeaseForJob(jobID string, stores ...*engine.Store) (GlassTakeoverLease, bool) {
	var st *engine.Store
	if len(stores) > 0 {
		st = stores[0]
	}
	return loadGlassLease(st, jobID)
}

// RevokeGlassTakeoverForJob revokes ONLY the Glass link/passes belonging to jobID,
// never falling back to global `glass link --revoke` (which would cut off all devices).
func RevokeGlassTakeoverForJob(s *engine.Store, jobID string) error {
	if jobID == "" {
		return nil
	}
	lease, ok := loadGlassLease(s, jobID)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	targetIDs := []string{}
	if lease.ID != "" {
		targetIDs = append(targetIDs, lease.ID)
	}
	prunedLocal := false
	if (lease.Node == "" || lease.Node == "local") && lease.LinkHash != "" {
		ids, touched := pruneLocalGlassAccessByLinkHash(lease.LinkHash)
		prunedLocal = touched
		for _, id := range ids {
			if !slices.Contains(targetIDs, id) {
				targetIDs = append(targetIDs, id)
			}
		}
	}
	if len(targetIDs) == 0 {
		if curPasses, lErr := listGlassPassIDs(ctx, s, lease.Node); lErr == nil {
			var diff []string
			for _, id := range curPasses {
				if !slices.Contains(lease.PrePassIDs, id) {
					diff = append(diff, id)
				}
			}
			// Revoke newly minted pass(es) rather than wiping pre-existing device passes.
			targetIDs = append(targetIDs, diff...)
		}
	}

	var firstErr error
	revokedAny := prunedLocal
	for _, passID := range targetIDs {
		if _, err := runGlassCLI(ctx, s, lease.Node, "link", "--revoke", passID, "--json"); err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			revokedAny = true
		}
	}
	if firstErr != nil {
		if s != nil {
			_ = s.Audit("owner", "glass.link_revoke_failed", lease.Node+"/"+jobID)
		}
		return firstErr
	}
	deleteGlassLeaseRecord(s, jobID)
	if s != nil && (revokedAny || len(targetIDs) == 0) {
		_ = s.Audit("owner", "glass.link_revoked", lease.Node+"/"+jobID)
	}
	return nil
}

func RevokeAllGlassTakeovers(s *engine.Store, node string) error {
	nodeSet := map[string]bool{}
	glassMu.Lock()
	if node != "" {
		nodeSet[node] = true
		delete(glassActiveNodes, node)
	} else {
		for n := range glassActiveNodes {
			nodeSet[n] = true
		}
		glassActiveNodes = map[string]bool{}
	}
	for k, v := range glassLeasesByJob {
		if node == "" || v.Node == node {
			nodeSet[v.Node] = true
			delete(glassLeasesByJob, k)
		}
	}
	glassMu.Unlock()

	if s != nil && s.DB != nil && ensureGlassLeasesTable(s) == nil {
		q := "SELECT DISTINCT node FROM glass_leases"
		var qArgs []any
		if node != "" {
			q += " WHERE node=?"
			qArgs = append(qArgs, node)
		}
		if rows, err := s.DB.Query(q, qArgs...); err == nil {
			for rows.Next() {
				var n string
				if rows.Scan(&n) == nil && n != "" {
					nodeSet[n] = true
				}
			}
			rows.Close()
		}
	}
	if len(nodeSet) == 0 && node != "" {
		nodeSet[node] = true
	}

	var firstErr error
	for n := range nodeSet {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := runGlassCLI(ctx, s, n, "link", "--revoke", "--json")
		cancel()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if s != nil {
				_ = s.Audit("owner", "glass.revoke_all_failed", n)
			}
			continue
		}
		if s != nil && s.DB != nil {
			_, _ = s.DB.Exec("DELETE FROM glass_leases WHERE node=?", n)
			_ = s.Audit("owner", "glass.revoke_all", n)
		}
	}
	return firstErr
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
		reqID, rErr := mergeCapabilityRequestID(v.RequestID, v.Arguments)
		if rErr != nil {
			return ToolReply{}, rErr
		}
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

		started := time.Now()
		j, rec, reused, err := s.StartHumanAsk(p, engine.HumanAskSpec{
			Node:       node,
			Kind:       "handoff",
			Prompt:     prompt,
			Choices:    []string{"已完成视觉接管，继续"},
			AllowInput: true,
			TTLS:       toInt(v.Arguments["ttl_s"]),
			RequestID:  reqID,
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
			_, leaseOK = GetGlassLeaseForJob(j.ID, s)
		}
		wait := 0
		if !v.Background {
			wait = resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
		}
		if waited, wErr := s.WaitMCPJob(ctx, p, j.ID, wait); wErr == nil {
			j = waited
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
		var err error
		if req.JobID != "" {
			err = RevokeGlassTakeoverForJob(s.Store, req.JobID)
		} else {
			err = RevokeAllGlassTakeovers(s.Store, req.Node)
		}
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]bool{"ok": true})
	}))
}
