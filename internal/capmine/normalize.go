package capmine

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

type rawSpec struct {
	Node           string   `json:"node"`
	Workspace      string   `json:"workspace"`
	Mode           string   `json:"mode"`
	Cwd            string   `json:"cwd"`
	Command        string   `json:"command"`
	InitialCommand string   `json:"initial_command"`
	Argv           []string `json:"argv"`
}

var (
	sha40Re     = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	numIDRe     = regexp.MustCompile(`^[0-9]{5,20}$`)
	mediaExtMap = map[string]bool{
		".mp4": true, ".mov": true, ".mkv": true, ".webm": true, ".avi": true, ".m4v": true,
		".wav": true, ".mp3": true, ".flac": true, ".png": true, ".jpg": true, ".jpeg": true,
	}
	archiveExtMap = map[string]bool{
		".zip": true, ".gz": true, ".tgz": true, ".tar": true, ".dmg": true, ".pkg": true,
	}
	codeExtMap = map[string]bool{
		".go": true, ".js": true, ".mjs": true, ".ts": true, ".tsx": true, ".py": true,
		".sh": true, ".md": true, ".json": true, ".sql": true, ".css": true, ".html": true,
	}
	pyWriteSignals = []string{
		".write_text(", ".write_bytes(", "os.replace(", "shutil.move(", "shutil.copy",
		"os.remove(", "os.unlink(", ".unlink(", "sqlite3.connect(",
	}
	pyOpenWriteRe = regexp.MustCompile(`open\([^)]*,\s*['"][wa+][^'"]*['"]`)
)

func shortJobID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func keyedObjectRef(key []byte, scope, kind, raw string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(scope))
	mac.Write([]byte("|"))
	mac.Write([]byte(kind))
	mac.Write([]byte("|"))
	mac.Write([]byte(raw))
	sum := mac.Sum(nil)
	return kind + ":" + hex.EncodeToString(sum[:8])
}

type slotTable struct {
	seen   map[string]string
	counts map[string]int
}

func newSlotTable() *slotTable {
	return &slotTable{seen: map[string]string{}, counts: map[string]int{}}
}

func (st *slotTable) bind(prefix, canonical string) string {
	k := prefix + "|" + canonical
	if v, ok := st.seen[k]; ok {
		return v
	}
	st.counts[prefix]++
	v := fmt.Sprintf("$%s%d", prefix, st.counts[prefix])
	st.seen[k] = v
	return v
}

// ClassifyPythonSnippet inspects an inline Python snippet or heredoc body
// without executing anything, separating read-only inspection from file writes.
func ClassifyPythonSnippet(body string) string {
	lower := strings.ToLower(body)
	if pyOpenWriteRe.MatchString(body) {
		return "py.patch_write"
	}
	for _, sig := range pyWriteSignals {
		if sig == "sqlite3.connect(" {
			// Read-only SQLite URI mode=ro or query_only is inspection, not mutation.
			if strings.Contains(lower, "sqlite3.connect(") && !strings.Contains(lower, "mode=ro") &&
				(strings.Contains(lower, "insert ") || strings.Contains(lower, "update ") || strings.Contains(lower, "delete ") || strings.Contains(lower, "alter ")) {
				return "py.patch_write"
			}
			continue
		}
		if strings.Contains(body, sig) {
			return "py.patch_write"
		}
	}
	return "py.inspect_ro"
}

func isTestAtom(family string) bool {
	switch family {
	case "go.test", "go.vet", "go.build", "node.test", "node.check", "make.verify", "make.check", "py.test":
		return true
	default:
		return false
	}
}

// NormalizeJob parses one historical job conservatively using Go stdlib only.
// Raw command strings are never copied into NormalizedJob.
func NormalizeJob(id, workspace, actor, node, state string, exitCode *int, createdMs, updatedMs int64, specJSON, boundWorker string, hmacKey []byte) NormalizedJob {
	if workspace == "" {
		workspace = "unknown"
	}
	if actor == "" {
		actor = "unknown"
	}
	if node == "" {
		node = "local"
	}
	scope := workspace + "|" + actor + "|" + node
	if boundWorker != "" {
		scope = workspace + "|" + boundWorker + "|" + node
	}
	nj := NormalizedJob{
		ShortID:     shortJobID(id),
		Scope:       scope,
		BoundWorker: boundWorker,
		Actor:       actor,
		Workspace:   workspace,
		Node:        node,
		State:       state,
		CreatedMs:   createdMs,
		UpdatedMs:   updatedMs,
		SpecBytes:   len(specJSON),
	}
	if updatedMs >= createdMs && createdMs > 0 {
		nj.DurationMs = updatedMs - createdMs
	}
	if exitCode != nil {
		nj.ExitCode = *exitCode
		nj.HasExitCode = true
	}

	var sp rawSpec
	if err := json.Unmarshal([]byte(specJSON), &sp); err != nil {
		nj.ParseKind = "opaque"
		nj.Opaque = true
		return nj
	}
	slots := newSlotTable()
	objectScope := scope + "|" + sp.Cwd
	if boundWorker == "" {
		objectScope += "|" + id
	}
	if len(sp.Argv) > 0 {
		nj.ParseKind = "argv"
		if atom, ok := classifyTokens(sp.Argv, "", slots, hmacKey, objectScope); ok {
			nj.Atoms = append(nj.Atoms, atom)
		} else {
			nj.Opaque = true
		}
		finalizePythonAttribution(&nj)
		return nj
	}
	cmd := strings.TrimSpace(sp.Command)
	if cmd == "" {
		cmd = strings.TrimSpace(sp.InitialCommand)
	}
	if cmd == "" {
		nj.ParseKind = "empty"
		return nj
	}
	segments, heredocBodies, parseKind, opaque := splitShellTopLevel(cmd)
	nj.ParseKind = parseKind
	nj.Opaque = opaque
	heredocIdx := 0
	for _, seg := range segments {
		toks, hasHeredoc, segOpaque := tokenizeSegment(seg)
		if segOpaque {
			nj.Opaque = true
			continue
		}
		if len(toks) == 0 {
			continue
		}
		hBody := ""
		if hasHeredoc && heredocIdx < len(heredocBodies) {
			hBody = heredocBodies[heredocIdx]
			heredocIdx++
		}
		atom, ok := classifyTokens(toks, hBody, slots, hmacKey, objectScope)
		if !ok {
			if atom.Family == "skip.aux" {
				continue
			}
			nj.Opaque = true
			continue
		}
		nj.Atoms = append(nj.Atoms, atom)
	}
	finalizePythonAttribution(&nj)
	return nj
}

func finalizePythonAttribution(nj *NormalizedJob) {
	hasPyInspect := false
	hasPyWrite := false
	hasTest := false
	for _, a := range nj.Atoms {
		switch a.Family {
		case "py.inspect_ro":
			hasPyInspect = true
		case "py.patch_write":
			hasPyWrite = true
		}
		if isTestAtom(a.Family) {
			hasTest = true
		}
	}
	if hasPyWrite {
		nj.PythonClass = "py.patch_write"
		if !nj.terminal() {
			nj.PythonOutcome = "unknown"
		} else if !nj.failed() {
			nj.PythonOutcome = "succeeded"
		} else if hasTest {
			// Offline spec alone cannot prove whether python3 failed before test ran (e.g. set -e) or test failed after patch.
			nj.PythonOutcome = "ambiguous_with_test"
		} else {
			nj.PythonOutcome = "patch_error"
		}
	} else if hasPyInspect {
		nj.PythonClass = "py.inspect_ro"
		if !nj.terminal() {
			nj.PythonOutcome = "unknown"
		} else if !nj.failed() {
			nj.PythonOutcome = "succeeded"
		} else {
			nj.PythonOutcome = "inspect_error"
		}
	}
}

var heredocMarkerRe = regexp.MustCompile(`<<-?\s*(['"]?)([A-Za-z0-9_]+)['"]?`)

// splitShellTopLevel splits a shell command into top-level command segments
// while extracting heredoc bodies without executing or over-claiming dynamic syntax.
func splitShellTopLevel(cmd string) (segments []string, heredocBodies []string, parseKind string, opaque bool) {
	lines := strings.Split(cmd, "\n")
	parseKind = "single_line"
	if len(lines) > 1 {
		parseKind = "multiline"
	}
	var cleanedLines []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if m := heredocMarkerRe.FindStringSubmatch(line); len(m) == 3 {
			parseKind = "multiline_heredoc"
			delim := m[2]
			var body []string
			foundEnd := false
			for j := i + 1; j < len(lines); j++ {
				if strings.TrimSpace(lines[j]) == delim {
					foundEnd = true
					i = j
					break
				}
				body = append(body, lines[j])
			}
			if !foundEnd {
				return nil, nil, "opaque", true
			}
			heredocBodies = append(heredocBodies, strings.Join(body, "\n"))
		}
		cleanedLines = append(cleanedLines, line)
	}
	joined := strings.Join(cleanedLines, "\n")
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	parenDepth := 0
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if s != "" {
			segments = append(segments, s)
		}
	}
	for i := 0; i < len(joined); i++ {
		ch := joined[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(ch)
			continue
		}
		if inSingle || inDouble {
			cur.WriteByte(ch)
			continue
		}
		if ch == '`' {
			opaque = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '$' && i+1 < len(joined) && joined[i+1] == '(' {
			parenDepth++
			cur.WriteByte(ch)
			continue
		}
		if ch == '(' {
			parenDepth++
			cur.WriteByte(ch)
			continue
		}
		if ch == ')' && parenDepth > 0 {
			parenDepth--
			cur.WriteByte(ch)
			continue
		}
		if parenDepth == 0 {
			if ch == '\n' || ch == ';' {
				flush()
				continue
			}
			if (ch == '&' || ch == '|') && i+1 < len(joined) && joined[i+1] == ch {
				flush()
				i++
				continue
			}
			if ch == '|' {
				flush()
				continue
			}
		}
		cur.WriteByte(ch)
	}
	if inSingle || inDouble || escaped || parenDepth != 0 {
		return nil, nil, "opaque", true
	}
	flush()
	return segments, heredocBodies, parseKind, opaque
}

func tokenizeSegment(seg string) (tokens []string, hasHeredoc bool, opaque bool) {
	if heredocMarkerRe.MatchString(seg) {
		hasHeredoc = true
		seg = heredocMarkerRe.ReplaceAllString(seg, "")
	}
	// Recognize safe `var=$(mktemp ...)` assignment idiom explicitly without marking opaque.
	trimmed := strings.TrimSpace(seg)
	if eq := strings.IndexByte(trimmed, '='); eq > 0 && !strings.ContainsAny(trimmed[:eq], " \t'\"") {
		rhs := strings.TrimSpace(trimmed[eq+1:])
		if strings.HasPrefix(rhs, "$(mktemp") || strings.HasPrefix(rhs, "\"$(mktemp") {
			return []string{"mktemp", "-d"}, hasHeredoc, false
		}
		if !strings.ContainsAny(rhs, " \t") {
			return nil, hasHeredoc, false
		}
	}
	if strings.Contains(trimmed, "$(") {
		// Unmodeled command substitution stays conservative.
		if !strings.Contains(trimmed, "$(git ") && !strings.Contains(trimmed, "$(date") && !strings.Contains(trimmed, "$(uname") {
			return nil, hasHeredoc, true
		}
	}
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(seg); i++ {
		ch := seg[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t' || ch == '\r') {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	if inSingle || inDouble {
		return nil, hasHeredoc, true
	}
	flush()
	// Strip leading env assignments (e.g. CGO_ENABLED=0 go build) and benign wrappers.
	for len(tokens) > 0 {
		t := tokens[0]
		if t == "env" || t == "time" || t == "nohup" {
			tokens = tokens[1:]
			continue
		}
		if eq := strings.IndexByte(t, '='); eq > 0 && !strings.HasPrefix(t, "-") {
			tokens = tokens[1:]
			continue
		}
		break
	}
	// Strip trailing redirection tokens like 2>&1, >/dev/null.
	clean := tokens[:0]
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		if t == "2>&1" || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "2>") || strings.HasPrefix(t, "<") {
			continue
		}
		clean = append(clean, t)
	}
	return clean, hasHeredoc, false
}

func extractFileSlot(arg string, slots *slotTable, hmacKey []byte, scope string) (slot string, objRef string, ok bool) {
	a := strings.TrimSpace(arg)
	if a == "" || strings.HasPrefix(a, "-") {
		return "", "", false
	}
	remotePrefix := ""
	pathPart := a
	if colon := strings.IndexByte(a, ':'); colon > 0 && !strings.Contains(a[:colon], "/") && !strings.HasPrefix(a, "http") && !strings.HasPrefix(a, "file:") {
		remotePrefix = slots.bind("N", a[:colon]) + ":"
		pathPart = a[colon+1:]
	}
	base := a // Preserve the exact path spelling, directory, and remote authority.
	ext := strings.ToLower(filepath.Ext(pathPart))
	if mediaExtMap[ext] {
		s := slots.bind("M", base)
		return remotePrefix + s, keyedObjectRef(hmacKey, scope, "media", base), true
	}
	if archiveExtMap[ext] {
		s := slots.bind("A", base)
		return remotePrefix + s, keyedObjectRef(hmacKey, scope, "archive", base), true
	}
	if codeExtMap[ext] {
		s := slots.bind("C", base)
		return remotePrefix + s, keyedObjectRef(hmacKey, scope, "code", base), true
	}
	if remotePrefix != "" {
		s := slots.bind("P", base)
		return remotePrefix + s, keyedObjectRef(hmacKey, scope, "path", base), true
	}
	return "", "", false
}

func classifyTokens(tokens []string, heredocBody string, slots *slotTable, hmacKey []byte, scope string) (ActionAtom, bool) {
	if len(tokens) == 0 {
		return ActionAtom{Family: "skip.aux"}, false
	}
	cmd := filepath.Base(tokens[0])
	args := tokens[1:]

	// Handle sh -c / bash -c wrapper conservatively if single inner command.
	if (cmd == "sh" || cmd == "bash" || cmd == "zsh") && len(args) >= 2 && args[0] == "-c" {
		segs, hBodies, _, opq := splitShellTopLevel(args[1])
		if opq || len(segs) == 0 {
			return ActionAtom{}, false
		}
		toks, hasH, tOpq := tokenizeSegment(segs[0])
		if tOpq || len(toks) == 0 {
			return ActionAtom{}, false
		}
		hb := ""
		if hasH && len(hBodies) > 0 {
			hb = hBodies[0]
		}
		return classifyTokens(toks, hb, slots, hmacKey, scope)
	}

	// Skip pure shell navigation / decoration noise without losing real commands.
	switch cmd {
	case "cd", "pwd", "echo", "printf", "true", "set", "export", "sleep", "date", "uname", "which", "command", "test", "[":
		return ActionAtom{Family: "skip.aux"}, false
	case "eval":
		return ActionAtom{}, false
	}

	collectRefs := func() ([]string, []string) {
		var sigs, refs []string
		for _, a := range args {
			if sl, ref, ok := extractFileSlot(a, slots, hmacKey, scope); ok {
				sigs = append(sigs, sl)
				refs = append(refs, ref)
			} else if sha40Re.MatchString(a) {
				sigs = append(sigs, slots.bind("SHA", a))
			} else if numIDRe.MatchString(a) {
				sigs = append(sigs, slots.bind("ID", a))
			}
		}
		return sigs, refs
	}

	switch cmd {
	case "git":
		sub := firstNonFlag(args)
		sigs, refs := collectRefs()
		switch sub {
		case "status", "log", "diff", "show", "rev-parse", "branch", "worktree", "describe", "ls-remote", "merge-base":
			return ActionAtom{Family: "git." + sub, Domain: "repo", ReadOnly: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		case "add", "commit", "push", "tag", "checkout", "switch", "merge", "rebase", "reset", "clean", "fetch", "pull", "stash":
			return ActionAtom{Family: "git." + sub, Domain: "repo", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		default:
			return ActionAtom{}, false
		}

	case "gh":
		sub1, sub2 := firstTwoNonFlags(args)
		sigs, refs := collectRefs()
		switch sub1 + "." + sub2 {
		case "run.list", "run.view", "run.watch", "release.view", "release.list", "api.":
			return ActionAtom{Family: "gh." + strings.TrimSuffix(sub1+"_"+sub2, "_"), Domain: "ci_release", ReadOnly: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		case "release.create", "release.upload", "run.rerun":
			return ActionAtom{Family: "gh." + sub1 + "_" + sub2, Domain: "ci_release", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		default:
			if sub1 != "" {
				return ActionAtom{Family: "gh." + sub1, Domain: "ci_release", ReadOnly: true}, true
			}
			return ActionAtom{}, false
		}

	case "rg", "grep", "ripgrep":
		sigs, refs := collectRefs()
		hasContext := hasAnyFlag(args, "-C", "-A", "-B", "--context")
		fam := "code.search"
		if hasContext {
			fam = "code.search_context"
		}
		return ActionAtom{Family: fam, Domain: "code_nav", ReadOnly: true, Background: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "sed":
		sigs, refs := collectRefs()
		if hasAnyFlag(args, "-i") {
			return ActionAtom{Family: "sed.inplace", Domain: "code_edit", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		}
		return ActionAtom{Family: "code.read_slice", Domain: "code_nav", ReadOnly: true, Background: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "cat", "head", "tail", "wc", "ls", "find", "stat":
		sigs, refs := collectRefs()
		return ActionAtom{Family: "code.read_slice", Domain: "code_nav", ReadOnly: true, Background: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "python3", "python":
		sigs, refs := collectRefs()
		inline := heredocBody
		for i := 0; i < len(args); i++ {
			if args[i] == "-c" && i+1 < len(args) {
				inline += "\n" + args[i+1]
			}
		}
		if inline != "" {
			cls := ClassifyPythonSnippet(inline)
			ro := cls == "py.inspect_ro"
			dom := "code_edit"
			if ro {
				dom = "diagnostics"
			}
			return ActionAtom{Family: cls, Domain: dom, ReadOnly: ro, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		}
		if len(args) > 0 && strings.HasSuffix(args[0], ".py") {
			return ActionAtom{Family: "py.script", Domain: "script", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true
		}
		return ActionAtom{Family: "py.inspect_ro", Domain: "diagnostics", ReadOnly: true}, true

	case "scp", "rsync":
		sigs, refs := collectRefs()
		return ActionAtom{Family: "file.transfer", Domain: "transfer", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "shasum", "sha256sum", "md5", "md5sum", "cksum":
		sigs, refs := collectRefs()
		return ActionAtom{Family: "file.checksum", Domain: "transfer", ReadOnly: true, SafetyCheck: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "mktemp":
		return ActionAtom{Family: "fs.temp_stage", Domain: "transfer", ReadOnly: false, SafetyCheck: true}, true

	case "mv", "cp", "mkdir", "rm", "chmod":
		sigs, refs := collectRefs()
		safety := cmd == "mv" && len(refs) > 0
		return ActionAtom{Family: "fs." + cmd, Domain: "transfer", ReadOnly: false, SafetyCheck: safety, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "ffprobe", "mediainfo":
		sigs, refs := collectRefs()
		return ActionAtom{Family: "media.probe", Domain: "media", ReadOnly: true, SafetyCheck: true, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "ffmpeg":
		sigs, refs := collectRefs()
		return ActionAtom{Family: "media.transcode", Domain: "media", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "captae":
		sigs, refs := collectRefs()
		return ActionAtom{Family: "media.enhance", Domain: "media", ReadOnly: false, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "go":
		sub := firstNonFlag(args)
		switch sub {
		case "test", "vet", "build":
			return ActionAtom{Family: "go." + sub, Domain: "build_verify", ReadOnly: sub != "build", SafetyCheck: sub == "test" || sub == "vet"}, true
		default:
			return ActionAtom{Family: "go.other", Domain: "build_verify", ReadOnly: true}, true
		}

	case "node":
		if hasAnyFlag(args, "--check", "-c") {
			return ActionAtom{Family: "node.check", Domain: "build_verify", ReadOnly: true, SafetyCheck: true}, true
		}
		if hasAnyFlag(args, "--test") {
			return ActionAtom{Family: "node.test", Domain: "build_verify", ReadOnly: true, SafetyCheck: true}, true
		}
		for _, a := range args {
			if strings.HasSuffix(a, ".mjs") || strings.HasSuffix(a, ".js") {
				base := filepath.Base(a)
				return ActionAtom{Family: "script.node:" + base, Domain: "script", ReadOnly: strings.Contains(base, "snapshot") || strings.Contains(base, "check"), RawTarget: base}, true
			}
		}
		return ActionAtom{Family: "node.eval", Domain: "diagnostics", ReadOnly: true}, true

	case "make":
		sub := firstNonFlag(args)
		if sub == "" {
			sub = "default"
		}
		return ActionAtom{Family: "make." + sub, Domain: "build_verify", ReadOnly: sub == "check" || sub == "test" || sub == "verify", SafetyCheck: sub == "check" || sub == "verify"}, true

	case "codesign", "spctl", "xcrun":
		return ActionAtom{Family: "app.codesign", Domain: "app_release", ReadOnly: false, SafetyCheck: true}, true

	case "open", "launchctl", "pkill", "kill", "ps", "pgrep", "lsof", "curl", "sqlite3", "ssh", "tar", "unzip", "zip", "gofmt":
		ro := cmd == "ps" || cmd == "pgrep" || cmd == "lsof" || cmd == "sqlite3"
		dom := "ops"
		if cmd == "ps" || cmd == "pgrep" || cmd == "lsof" {
			dom = "diagnostics"
		}
		sigs, refs := collectRefs()
		return ActionAtom{Family: "ops." + cmd, Domain: dom, ReadOnly: ro, SlotSig: strings.Join(sigs, ","), ObjectRefs: refs}, true

	case "magterm":
		sub := firstNonFlag(args)
		if sub == "" {
			sub = "cli"
		}
		return ActionAtom{Family: "magterm." + sub, Domain: "ops", ReadOnly: sub == "status" || sub == "nodes" || sub == "jobs" || sub == "update-diagnostics" || sub == "capability-mine"}, true
	}

	if strings.HasSuffix(cmd, ".sh") {
		return ActionAtom{Family: "script.sh:" + cmd, Domain: "script", ReadOnly: false, RawTarget: cmd}, true
	}
	return ActionAtom{}, false
}

func firstNonFlag(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

func firstTwoNonFlags(args []string) (string, string) {
	var first, second string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if first == "" {
			first = a
		} else {
			second = a
			break
		}
	}
	return first, second
}

func hasAnyFlag(args []string, flags ...string) bool {
	for _, a := range args {
		for _, f := range flags {
			if a == f || (len(f) == 2 && strings.HasPrefix(a, f)) {
				return true
			}
		}
	}
	return false
}
