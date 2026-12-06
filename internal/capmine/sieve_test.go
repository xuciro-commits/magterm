package capmine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "magterm/internal/sqlite"
)

func createFixtureDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fixture.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE jobs(
			id TEXT PRIMARY KEY,
			workspace TEXT NOT NULL,
			actor TEXT NOT NULL,
			node TEXT NOT NULL,
			spec TEXT NOT NULL,
			state TEXT NOT NULL,
			exit_code INTEGER,
			created INTEGER NOT NULL,
			updated INTEGER NOT NULL
		);
		CREATE TABLE collab_task_bindings(
			task_id TEXT PRIMARY KEY,
			worker_id TEXT NOT NULL
		);
		CREATE TABLE mcp_jobs(
			id TEXT PRIMARY KEY,
			created INTEGER NOT NULL
		);
		CREATE TABLE skill_entries(
			id TEXT PRIMARY KEY,
			uri TEXT NOT NULL,
			enabled INTEGER NOT NULL
		);
		CREATE TABLE capability_bindings(
			capability TEXT NOT NULL,
			node TEXT NOT NULL,
			enabled INTEGER NOT NULL
		);
		CREATE TABLE mcp_servers(
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL
		);
		CREATE TABLE memos(
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT NOT NULL,
			workspace TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			issue_meta TEXT NOT NULL
		);
	`)
	if err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func insertJob(t *testing.T, db *sql.DB, id, ws, actor, node, worker, state string, exit int, created, updated int64, cmd string, argv []string) {
	t.Helper()
	spec := map[string]any{"node": node, "workspace": ws}
	if len(argv) > 0 {
		spec["argv"] = argv
	} else {
		spec["command"] = cmd
	}
	raw, _ := json.Marshal(spec)
	if _, err := db.Exec(`INSERT INTO jobs(id,workspace,actor,node,spec,state,exit_code,created,updated) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, ws, actor, node, string(raw), state, exit, created, updated); err != nil {
		t.Fatal(err)
	}
	if worker != "" {
		if _, err := db.Exec(`INSERT INTO collab_task_bindings(task_id,worker_id) VALUES(?,?)`, id, worker); err != nil {
			t.Fatal(err)
		}
	}
}

// A01 + A04 + A05 + A06 + A07 + A08 + A09 + A15 + A16 comprehensive verification.
func TestCapabilityMiningGatesAndCounterexamples(t *testing.T) {
	dbPath := createFixtureDB(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Counterexample #1 (shared predecessor batch) + Counterexample #3 (basename single-side checksum):
	// c8ce5beb0001 transfers video_a.mp4 and video_b.mp4; two subsequent shasum jobs share c8ce5beb0001.
	insertJob(t, db, "c8ce5beb0001aaaa", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 1000, 2000,
		`scp /secret/private_dir/video_a.mp4 macserver:Movies/video_a.mp4 && scp /secret/private_dir/video_b.mp4 macserver:Movies/video_b.mp4`, nil)
	insertJob(t, db, "9017bdf80002bbbb", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 2500, 2800,
		`shasum -a 256 /secret/private_dir/video_a.mp4`, nil)
	insertJob(t, db, "3a3627650003cccc", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 3000, 3200,
		`shasum -a 256 /secret/private_dir/video_b.mp4`, nil)

	// 2. Counterexample #2 (overlapping time window):
	// 5ededa00 runs [5000..9000], af16f2f0 starts at 6000 (< 9000) -> overlapping!
	insertJob(t, db, "5ededa000004dddd", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 5000, 9000,
		`scp /secret/clip_overlap.mp4 macserver:Movies/clip_overlap.mp4`, nil)
	insertJob(t, db, "af16f2f00005eeee", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 6000, 7000,
		`shasum -a 256 /secret/clip_overlap.mp4`, nil)

	// 3. Scope isolation check (A06): unbound jobs or different workspace must NEVER stitch bursts or objects!
	insertJob(t, db, "unbound000001", "otherws", "gemini", "local", "", "succeeded", 0, 10000, 10100, `gh run list --limit 5`, nil)
	insertJob(t, db, "unbound000002", "otherws", "gemini", "local", "", "succeeded", 0, 10200, 10300, `gh run list --limit 5`, nil)
	insertJob(t, db, "unbound000003", "otherws", "gemini", "local", "", "succeeded", 0, 10400, 10500, `gh run list --limit 5`, nil)

	// Bound polling burst (>= 3 consecutive gh run views in bound worker):
	insertJob(t, db, "pollburst0001", "magterm", "chatgpt", "local", "chatgpt#12", "succeeded", 0, 20000, 20200, `gh run view 123456 --json status`, nil)
	insertJob(t, db, "pollburst0002", "magterm", "chatgpt", "local", "chatgpt#12", "succeeded", 0, 21000, 21200, `gh run view 123456 --json status`, nil)
	insertJob(t, db, "pollburst0003", "magterm", "chatgpt", "local", "chatgpt#12", "succeeded", 0, 22000, 22200, `gh run view 123456 --json status`, nil)
	insertJob(t, db, "repocombo0001", "magterm", "chatgpt", "local", "chatgpt#12", "succeeded", 0, 25000, 25200, `git status -sb && git log -n 5 --oneline`, nil)

	// 4. Counterexample #4 (rg + sed across distinct files -> capped at E1 and L1_discovery):
	insertJob(t, db, "rgseddiff0001", "magterm", "gemini", "local", "gemini#21", "succeeded", 0, 30000, 30100,
		`rg "UpdateIssue" internal/engine/issue.go && sed -n '1,40p' internal/gateway/http.go`, nil)

	// 5. Sample S3 Python heredoc attribution (A15):
	// 5a: Read-only python inspection (must NOT count as patch_write!)
	insertJob(t, db, "pyro000000001", "magterm", "gemini", "local", "gemini#21", "succeeded", 0, 40000, 40200,
		"python3 - <<'PY'\nimport sqlite3\nconn = sqlite3.connect('file:test.db?mode=ro', uri=True)\nprint(conn.execute('select 1').fetchall())\nPY", nil)
	// 5b: Python patch failure (pure edit script failed, exit=1)
	insertJob(t, db, "pypatcherr001", "magterm", "gemini", "local", "gemini#21", "failed", 1, 41000, 41200,
		"python3 - <<'PY'\nfrom pathlib import Path\np = Path('a.go')\ns = p.read_text()\nassert 'nonexistent' in s\np.write_text(s.replace('a','b'))\nPY", nil)
	// 5c: Python patch succeeded, followed by expected TDD red test (exit=1 because go test failed -> downstream_test_red, NOT patch_error!)
	insertJob(t, db, "pyredtest0001", "magterm", "chatgpt", "local", "chatgpt#12", "failed", 1, 42000, 43500,
		"python3 - <<'PY'\nfrom pathlib import Path\nPath('a_test.go').write_text('package main')\nPY\ngo test ./...", nil)
	// 5d: Malformed unbalanced quote command -> honest opaque without panic (A04)
	insertJob(t, db, "opaque0000001", "magterm", "chatgpt", "local", "chatgpt#12", "failed", 2, 44000, 44100,
		"echo 'unclosed single quote", nil)

	db.Close()

	// Record DB file hash before running Mine() to prove A01 zero-mutation.
	rawBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	hashBefore := sha256.Sum256(rawBefore)

	repoRoot := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repoRoot, "scripts"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "scripts", "release.mjs"), []byte("// release"), 0644); err != nil {
		t.Fatal(err)
	}

	rep, err := Mine(context.Background(), ScanOptions{
		DBPath:   dbPath,
		RepoRoot: repoRoot,
		// Counterexample #5: Proposal that drops shasum/mktemp safety checks to "save steps" -> MUST be hard-vetoed!
		Proposals: []ProposedAbstraction{{
			ID:            "fast_blind_scp",
			Title:         "跳过 shasum 直接覆盖目标文件省步方案",
			SourceSteps:   []string{"fs.temp_stage", "file.transfer", "file.checksum", "fs.mv"},
			ProposedSteps: []string{"file.transfer"},
		}},
		KnownAssets: []TrackedAsset{
			{
				ID:               "scripts/unused-helper.mjs",
				Tier:             "L3_script",
				MatchSubstrings:  []string{"unused-helper.mjs"},
				ReplacesFamilies: []string{"file.transfer"},
				RegisteredAtMs:   500,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// A01: Verify zero bytes modified in DB.
	rawAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(rawAfter) != hashBefore {
		t.Fatal("A01 violated: read-only mining mutated database bytes")
	}

	// Snapshot distribution completeness: sums must equal TotalJobs (17).
	if rep.Snapshot.TotalJobs != 17 || rep.Snapshot.BoundJobs != 14 || rep.Snapshot.UnboundJobs != 3 {
		t.Fatalf("unexpected snapshot counts: %+v", rep.Snapshot)
	}
	if rep.Snapshot.ByParseKind["opaque"] != 1 {
		t.Fatalf("expected 1 opaque job, got %+v", rep.Snapshot.ByParseKind)
	}

	// A06 & A05: Unbound jobs must NOT form bursts; only the bound chatgpt#12 polling forms 1 burst!
	if rep.Views.Friction.BurstTotal != 1 || rep.Views.Friction.TopBursts[0].Count != 3 {
		t.Fatalf("expected exactly 1 bound burst of length 3, got %+v", rep.Views.Friction)
	}

	// A15: Python heredoc attribution must separate inspect_ro (1), patch_error (1), ambiguous_with_test (1)!
	pf := rep.Views.Friction.PythonFriction
	if pf.TotalHeredocJobs != 3 || pf.InspectReadOnlyJobs != 1 || pf.PatchWriteJobs != 2 || pf.PatchErrorFailed != 1 || pf.PatchWithTestAmbiguous != 1 {
		t.Fatalf("A15 python attribution mismatch: %+v", pf)
	}

	// A07 Gate #5: Unsafe check removal proposal must be in VetoedCandidates and NOT in Candidates!
	if len(rep.VetoedCandidates) != 1 || !rep.VetoedCandidates[0].Vetoed || !strings.Contains(rep.VetoedCandidates[0].VetoReason, "unsafe_check_removal_veto") {
		t.Fatalf("A07 unsafe check removal not vetoed: %+v", rep.VetoedCandidates)
	}

	// A07 Gate #1, #2, #3 on transfer candidate: must NOT be E2 (capped at E1), and must record all 3 counterexamples!
	var transferCard, searchCard *CandidateCard
	for i := range rep.Candidates {
		c := &rep.Candidates[i]
		if c.Cost.TokenCost != "unknown" {
			t.Fatalf("A09 violated: fabricated token cost %q", c.Cost.TokenCost)
		}
		switch c.BehaviorFamily {
		case "transfer.verified_copy":
			transferCard = c
		case "code_nav.search_and_slice":
			searchCard = c
		}
	}
	if transferCard == nil {
		t.Fatalf("missing transfer candidate in %+v", rep.Candidates)
	}
	if transferCard.EvidenceGrade != "E1" {
		t.Fatalf("A07 violated: unverified/shared-predecessor transfer promoted to %s", transferCard.EvidenceGrade)
	}
	rules := map[string]bool{}
	for _, ce := range transferCard.Counterexamples {
		rules[ce.Rule] = true
	}
	for _, wantRule := range []string{"shared_predecessor_batch", "overlapping_time_window", "same_basename_unverified_hash"} {
		if !rules[wantRule] {
			t.Fatalf("missing counterexample rule %s in %+v", wantRule, transferCard.Counterexamples)
		}
	}

	// A07 Gate #4 & A08: rg + sed across distinct files capped at E0/E1 and L1_discovery!
	if searchCard == nil || searchCard.RecommendedTier != "L1_discovery" || searchCard.EvidenceGrade == "E2" {
		t.Fatalf("A07/A08 search_and_slice violation: %+v", searchCard)
	}

	// Privacy check: raw secret paths must NEVER appear in JSON or Markdown output!
	md := FormatMarkdown(rep)
	rawOut, _ := json.Marshal(rep)
	if strings.Contains(md, "private_dir") || strings.Contains(string(rawOut), "private_dir") || strings.Contains(string(rawOut), "video_a.mp4") {
		t.Fatalf("privacy leak in report output: %s", md)
	}

	// A16: New asset with sparse observations must not be classified as a zombie.
	if len(rep.AssetMetabolism) != 1 || rep.AssetMetabolism[0].Status != "insufficient_observation" || rep.AssetMetabolism[0].ManualBypasses == 0 {
		t.Fatalf("A16 asset metabolism mismatch: %+v", rep.AssetMetabolism)
	}

	// A11 Workspace-scoped suppression check:
	// 1) A rejection in 'otherws' must NOT suppress 'magterm'!
	db2, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	metaJSON := fmt.Sprintf(`{"review_state":"rejected","candidate_fingerprint":%q}`, transferCard.Fingerprint)
	if _, err := db2.Exec(`INSERT INTO memos(id,workspace,status,issue_meta) VALUES('mm_rej_other','otherws','done',?)`, metaJSON); err != nil {
		t.Fatal(err)
	}
	db2.Close()

	repOther, err := Mine(context.Background(), ScanOptions{DBPath: dbPath, RepoRoot: repoRoot, Workspace: "magterm"})
	if err != nil {
		t.Fatal(err)
	}
	if repOther.SuppressedCount != 0 {
		t.Fatalf("otherws rejection leaked into magterm workspace: %d (%v)", repOther.SuppressedCount, repOther.SuppressedFingerprints)
	}

	// 2) A rejection in 'magterm' MUST suppress transferCard!
	db3, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db3.Exec(`INSERT INTO memos(id,workspace,status,issue_meta) VALUES('mm_rej1','magterm','done',?)`, metaJSON); err != nil {
		t.Fatal(err)
	}
	db3.Close()

	rep2, err := Mine(context.Background(), ScanOptions{DBPath: dbPath, RepoRoot: repoRoot, Workspace: "magterm"})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.SuppressedCount != 1 {
		t.Fatalf("expected 1 suppressed fingerprint, got %d (%v)", rep2.SuppressedCount, rep2.SuppressedFingerprints)
	}
	for _, c := range rep2.Candidates {
		if c.Fingerprint == transferCard.Fingerprint {
			t.Fatalf("rejected candidate %s re-surfaced!", c.Fingerprint)
		}
	}
}

func TestUnrelatedTransferChecksumStaysE1(t *testing.T) {
	dbPath := createFixtureDB(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Two non-overlapping intra-job scp + unrelated shasum must NEVER promote to E2!
	insertJob(t, db, "unrel00000001", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 1000, 2000,
		`scp /tmp/a.mp4 macserver:Movies/a.mp4 && shasum -a 256 /tmp/unrelated1.mp4`, nil)
	insertJob(t, db, "unrel00000002", "magterm", "chatgpt", "local", "chatgpt#2", "succeeded", 0, 3000, 4000,
		`scp /tmp/b.mp4 macserver:Movies/b.mp4 && shasum -a 256 /tmp/unrelated2.mp4`, nil)
	db.Close()

	rep, err := Mine(context.Background(), ScanOptions{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Candidates {
		if c.BehaviorFamily == "transfer.verified_copy" {
			if c.EvidenceGrade == "E2" {
				t.Fatalf("unrelated scp+shasum promoted to E2: %+v", c)
			}
			foundRule := false
			for _, ce := range c.Counterexamples {
				if ce.Rule == "unrelated_transfer_checksum" {
					foundRule = true
				}
			}
			if !foundRule {
				t.Fatalf("expected unrelated_transfer_checksum counterexample, got %+v", c.Counterexamples)
			}
			return
		}
	}
	t.Fatalf("expected transfer.verified_copy candidate in %+v", rep.Candidates)
}

func TestProductionReadOnlySnapshotGate(t *testing.T) {
	prodDB := os.Getenv("MAGTERM_PROD_DB")
	if prodDB == "" {
		t.Skip("MAGTERM_PROD_DB not set; skipping local production snapshot gate")
	}
	wd, _ := os.Getwd()
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	rep, err := Mine(context.Background(), ScanOptions{
		DBPath:   prodDB,
		RepoRoot: repoRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ScanElapsedMs > 3000 {
		t.Fatalf("A03 violated: scan took %dms (> 3000ms)", rep.ScanElapsedMs)
	}
	if rep.HeapAllocAfterBytes > 128<<20 {
		t.Fatalf("A03 violated: final heap sample %d bytes (> 128 MiB)", rep.HeapAllocAfterBytes)
	}
	if len(rep.Candidates) == 0 || len(rep.Candidates) > 10 {
		t.Fatalf("A10 violated: expected 1..10 converged candidates, got %d", len(rep.Candidates))
	}
	t.Logf("\n%s", FormatMarkdown(rep))
}

func TestA15PythonHeredocStratifiedAudit(t *testing.T) {
	prodDB := os.Getenv("MAGTERM_PROD_DB")
	if prodDB == "" || os.Getenv("MAGTERM_A15_AUDIT") != "1" {
		t.Skip("MAGTERM_PROD_DB and MAGTERM_A15_AUDIT=1 required")
	}
	db, err := openReadOnlySQLite(prodDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, COALESCE(workspace,''), COALESCE(actor,''), COALESCE(node,'local'), COALESCE(state,'unknown'), exit_code, created, updated, COALESCE(spec,'{}') FROM jobs ORDER BY created ASC, id ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	type sampleRow struct {
		shortID string
		state   string
		exit    int
		class   string
		outcome string
		cmd     string
	}
	buckets := map[string][]sampleRow{}
	key := make([]byte, 32)
	for rows.Next() {
		var id, ws, actor, node, state, specRaw string
		var exitNull sql.NullInt64
		var created, updated int64
		if err := rows.Scan(&id, &ws, &actor, &node, &state, &exitNull, &created, &updated, &specRaw); err != nil {
			t.Fatal(err)
		}
		var exitPtr *int
		exitVal := 0
		if exitNull.Valid {
			v := int(exitNull.Int64)
			exitPtr = &v
			exitVal = v
		}
		nj := NormalizeJob(id, ws, actor, node, state, exitPtr, created, updated, specRaw, "", key)
		if nj.ParseKind != "multiline_heredoc" || (nj.PythonClass != "py.inspect_ro" && nj.PythonClass != "py.patch_write") {
			continue
		}
		var sp struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal([]byte(specRaw), &sp)
		bucket := nj.PythonClass
		if nj.PythonClass == "py.patch_write" {
			bucket += "/" + nj.PythonOutcome
		}
		cmd := strings.ReplaceAll(sp.Command, "\n", " ↵ ")
		if len(cmd) > 260 {
			cmd = cmd[:260] + "..."
		}
		buckets[bucket] = append(buckets[bucket], sampleRow{
			shortID: nj.ShortID,
			state:   state,
			exit:    exitVal,
			class:   nj.PythonClass,
			outcome: nj.PythonOutcome,
			cmd:     cmd,
		})
	}
	// Deterministic stratified 20-sample selection across all 4 buckets: 6 ro, 6 patch/ok, 4 patch/err, 4 patch/ambig
	quotas := []struct {
		name string
		n    int
	}{
		{"py.inspect_ro", 6},
		{"py.patch_write/succeeded", 6},
		{"py.patch_write/patch_error", 4},
		{"py.patch_write/ambiguous_with_test", 4},
	}
	idx := 0
	for _, q := range quotas {
		list := buckets[q.name]
		t.Logf("=== BUCKET %s (total=%d, sample=%d) ===", q.name, len(list), q.n)
		if len(list) == 0 {
			continue
		}
		for i := 0; i < q.n && i < len(list); i++ {
			pos := (i * len(list)) / q.n
			s := list[pos]
			idx++
			t.Logf("[%02d] id=%s state=%s exit=%d class=%s outcome=%s | %s", idx, s.shortID, s.state, s.exit, s.class, s.outcome, s.cmd)
		}
	}
}

func TestAssetMetabolismObservationAndWorkspaceBoundary(t *testing.T) {
	const day = int64(86400000)
	asset := TrackedAsset{Workspace: "ws1", ID: "fixture", RegisteredAtMs: 100, MatchSubstrings: []string{"fixture.mjs"}, ReplacesFamilies: []string{"manual"}}
	job := func(ws string, when int64, target string) NormalizedJob {
		return NormalizedJob{Workspace: ws, CreatedMs: when, State: "succeeded", Atoms: []ActionAtom{{Family: "manual", RawTarget: target}}}
	}
	jobs := []NormalizedJob{job("ws2", 9*day, "fixture.mjs"), job("ws1", day, "other"), job("ws1", 2*day, "other")}
	health := func() AssetHealth { return evaluateAssetMetabolism(jobs, []TrackedAsset{asset})[0] }
	if h := health(); h.Hits != 0 || h.Status != "insufficient_observation" || h.ManualBypasses != 2 {
		t.Fatal(h)
	}
	jobs = append(jobs, job("ws1", 8*day, "other"))
	if h := health(); h.Status != "zombie_zero_hit" || h.ManualBypasses != 3 {
		t.Fatal(h)
	}
	jobs = append(jobs, job("ws1", 9*day, "fixture.mjs"))
	if h := health(); h.Hits != 1 || h.Status != "degraded_high_fallback" {
		t.Fatal(h)
	}
}
