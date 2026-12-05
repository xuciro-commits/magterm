package capmine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	_ "magterm/internal/sqlite"
)

const (
	defaultMaxCandidates = 8
	maxSessionGapMs      = 180_000
	minBurstCount        = 3
)

type dbCatalogSnapshot struct {
	skills       []string
	capabilities []string
	mcpServers   []string
	repoScripts  []string
	suppressed   map[string]string // fingerprint -> issue #seq or id
}

func candidateFingerprint(family string) string {
	sum := sha256.Sum256([]byte("magterm.capmine.v1|" + family))
	return "cmfp_" + hex.EncodeToString(sum[:8])
}

func openReadOnlySQLite(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("db_path is required")
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, errors.New("db_path must be a SQLite file, not a directory")
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// Mine runs the complete 4-stage offline read-only capability mining sieve.
func Mine(ctx context.Context, opts ScanOptions) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	t0 := time.Now()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	maxCand := opts.MaxCandidates
	if maxCand <= 0 || maxCand > 10 {
		maxCand = defaultMaxCandidates
	}

	hmacKey := make([]byte, 32)
	if _, err := rand.Read(hmacKey); err != nil {
		copy(hmacKey, "magterm-offline-ephemeral-key-01")
	}

	db, err := openReadOnlySQLite(opts.DBPath)
	if err != nil {
		return Report{}, err
	}
	defer db.Close()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Report{}, err
	}
	defer tx.Rollback()

	cat := loadCatalogAndSuppressions(ctx, tx, opts.RepoRoot, opts.Workspace)
	bindings := loadTaskBindings(ctx, tx)
	mcpCount := countTableOptional(ctx, tx, "mcp_jobs", opts.SinceMs, opts.UntilMs)

	var conds []string
	var args []any
	if opts.SinceMs > 0 {
		conds = append(conds, "created >= ?")
		args = append(args, opts.SinceMs)
	}
	if opts.UntilMs > 0 {
		conds = append(conds, "created < ?")
		args = append(args, opts.UntilMs)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(workspace,''), COALESCE(actor,''), COALESCE(node,'local'), COALESCE(state,'unknown'), exit_code, created, updated, COALESCE(spec,'{}') FROM jobs`+where+` ORDER BY created ASC, id ASC`, args...)
	if err != nil {
		return Report{}, err
	}

	snap := SnapshotMeta{
		MCPJobsCount: mcpCount,
		ByState:      map[string]int{},
		ByActor:      map[string]int{},
		ByWorkspace:  map[string]int{},
		ByNode:       map[string]int{},
		ByParseKind:  map[string]int{},
		SinceMs:      opts.SinceMs,
		UntilMs:      opts.UntilMs,
	}

	jobs := make([]NormalizedJob, 0, 1024)
	assetHits := map[string]*AssetHealth{}
	for _, a := range opts.KnownAssets {
		assetHits[a.ID] = &AssetHealth{AssetID: a.ID, Tier: a.Tier}
	}

	for rows.Next() {
		var id, ws, actor, node, state, specRaw string
		var exitNull sql.NullInt64
		var created, updated int64
		if err := rows.Scan(&id, &ws, &actor, &node, &state, &exitNull, &created, &updated, &specRaw); err != nil {
			rows.Close()
			return Report{}, err
		}
		var exitPtr *int
		if exitNull.Valid {
			v := int(exitNull.Int64)
			exitPtr = &v
		}
		worker := bindings[id]
		nj := NormalizeJob(id, ws, actor, node, state, exitPtr, created, updated, specRaw, worker, hmacKey)
		snap.TotalJobs++
		if worker != "" {
			snap.BoundJobs++
		} else {
			snap.UnboundJobs++
		}
		if len(nj.Atoms) > 0 {
			snap.RecognizedJobs++
		}
		snap.ByState[nonEmpty(nj.State, "unknown")]++
		snap.ByActor[nonEmpty(nj.Actor, "unknown")]++
		snap.ByWorkspace[nonEmpty(nj.Workspace, "unknown")]++
		snap.ByNode[nonEmpty(nj.Node, "local")]++
		snap.ByParseKind[nonEmpty(nj.ParseKind, "unknown")]++

		// Track asset hits directly against raw spec in memory without retaining specRaw.
		for _, ka := range opts.KnownAssets {
			if ka.RegisteredAtMs > 0 && created < ka.RegisteredAtMs {
				continue
			}
			matched := false
			for _, sub := range ka.MatchSubstrings {
				if sub != "" && strings.Contains(specRaw, sub) {
					matched = true
					break
				}
			}
			if matched {
				ah := assetHits[ka.ID]
				ah.Hits++
				if nj.State != "succeeded" || (nj.HasExitCode && nj.ExitCode != 0) {
					ah.Failures++
				}
			}
		}

		jobs = append(jobs, nj)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return Report{}, err
	}
	rows.Close()

	views, objIndex := buildViewsAndObjectIndex(jobs)
	rawCands, vetoed := extractAndGradeCandidates(jobs, views, objIndex, cat, opts.Proposals)

	var kept []CandidateCard
	var suppressedFPs []string
	for _, c := range rawCands {
		if c.Vetoed {
			vetoed = append(vetoed, c)
			continue
		}
		if ref, ok := cat.suppressed[c.Fingerprint]; ok {
			c.VetoReason = "suppressed_by_issue:" + ref
			suppressedFPs = append(suppressedFPs, c.Fingerprint+"("+ref+")")
			continue
		}
		kept = append(kept, c)
	}

	sort.SliceStable(kept, func(i, j int) bool {
		return candidateScoreRank(kept[i]) > candidateScoreRank(kept[j])
	})
	if len(kept) > maxCand {
		kept = kept[:maxCand]
	}

	metabolism := evaluateAssetMetabolism(jobs, opts.KnownAssets, assetHits)

	runtime.ReadMemStats(&mAfter)
	var peak uint64
	if mAfter.TotalAlloc >= mBefore.TotalAlloc {
		peak = mAfter.HeapAlloc
	} else {
		peak = mAfter.Alloc
	}

	return Report{
		Snapshot:               snap,
		Views:                  views,
		Candidates:             kept,
		VetoedCandidates:       vetoed,
		SuppressedCount:        len(suppressedFPs),
		SuppressedFingerprints: suppressedFPs,
		AssetMetabolism:        metabolism,
		ScanElapsedMs:          time.Since(t0).Milliseconds(),
		PeakAllocBytes:         peak,
	}, nil
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func loadTaskBindings(ctx context.Context, tx *sql.Tx) map[string]string {
	out := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT task_id, worker_id FROM collab_task_bindings WHERE worker_id <> ''`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var tid, wid string
		if rows.Scan(&tid, &wid) == nil && tid != "" && wid != "" {
			out[tid] = wid
		}
	}
	return out
}

func countTableOptional(ctx context.Context, tx *sql.Tx, table string, sinceMs, untilMs int64) int {
	q := "SELECT count(*) FROM " + table
	var conds []string
	var args []any
	if sinceMs > 0 {
		conds = append(conds, "created >= ?")
		args = append(args, sinceMs)
	}
	if untilMs > 0 {
		conds = append(conds, "created < ?")
		args = append(args, untilMs)
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	var n int
	if tx.QueryRowContext(ctx, q, args...).Scan(&n) != nil {
		return 0
	}
	return n
}

func loadCatalogAndSuppressions(ctx context.Context, tx *sql.Tx, repoRoot, workspace string) dbCatalogSnapshot {
	snap := dbCatalogSnapshot{suppressed: map[string]string{}}
	if rows, err := tx.QueryContext(ctx, `SELECT uri FROM skill_entries WHERE enabled=1`); err == nil {
		for rows.Next() {
			var u string
			if rows.Scan(&u) == nil {
				snap.skills = append(snap.skills, u)
			}
		}
		rows.Close()
	}
	if rows, err := tx.QueryContext(ctx, `SELECT DISTINCT capability FROM capability_bindings WHERE enabled=1`); err == nil {
		for rows.Next() {
			var c string
			if rows.Scan(&c) == nil {
				snap.capabilities = append(snap.capabilities, c)
			}
		}
		rows.Close()
	}
	if rows, err := tx.QueryContext(ctx, `SELECT DISTINCT name FROM mcp_servers`); err == nil {
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil {
				snap.mcpServers = append(snap.mcpServers, n)
			}
		}
		rows.Close()
	}
	// Load suppressed candidate fingerprints from memos.issue_meta (rejected/deferred or closed not_planned/duplicate),
	// scoped to the requested workspace (plus global workspace='') when workspace is specified.
	ws := strings.TrimSpace(workspace)
	supQuery := `SELECT seq, status, issue_meta FROM memos WHERE issue_meta <> '{}'`
	var supArgs []any
	if ws != "" {
		supQuery += ` AND (workspace = '' OR workspace = ?)`
		supArgs = append(supArgs, ws)
	}
	if rows, err := tx.QueryContext(ctx, supQuery, supArgs...); err == nil {
		for rows.Next() {
			var seq int64
			var status, metaRaw string
			if rows.Scan(&seq, &status, &metaRaw) == nil {
				var meta struct {
					ReviewState          string `json:"review_state"`
					CandidateFingerprint string `json:"candidate_fingerprint"`
					CloseReason          string `json:"close_reason"`
				}
				if json.Unmarshal([]byte(metaRaw), &meta) == nil && meta.CandidateFingerprint != "" {
					if meta.ReviewState == "rejected" || meta.ReviewState == "deferred" || meta.CloseReason == "not_planned" || meta.CloseReason == "duplicate" {
						snap.suppressed[meta.CandidateFingerprint] = fmt.Sprintf("#%d", seq)
					}
				}
			}
		}
		rows.Close()
	}
	if repoRoot != "" {
		if entries, err := os.ReadDir(filepath.Join(repoRoot, "scripts")); err == nil {
			for _, e := range entries {
				if !e.IsDir() && (strings.HasSuffix(e.Name(), ".mjs") || strings.HasSuffix(e.Name(), ".sh")) && !strings.HasSuffix(e.Name(), ".test.mjs") {
					snap.repoScripts = append(snap.repoScripts, e.Name())
				}
			}
		}
	}
	return snap
}

type objectPosting struct {
	jobIdx int
	family string
}

func buildViewsAndObjectIndex(jobs []NormalizedJob) (Views, map[string][]objectPosting) {
	actionJobCounts := map[string]int{}
	skeletonCounts := map[string]int{}
	byDomainJobs := map[string]int{}
	byDomainWall := map[string]int64{}
	objIndex := map[string][]objectPosting{}
	var pyFric PythonFrictionSummary

	for idx, j := range jobs {
		seenFam := map[string]bool{}
		seenDom := map[string]bool{}
		var skelParts []string
		hasSedInplace := false
		for _, a := range j.Atoms {
			if !seenFam[a.Family] {
				seenFam[a.Family] = true
				actionJobCounts[a.Family]++
			}
			if !seenDom[a.Domain] {
				seenDom[a.Domain] = true
				byDomainJobs[a.Domain]++
				byDomainWall[a.Domain] += j.DurationMs
			}
			skelParts = append(skelParts, a.Family)
			if a.Family == "sed.inplace" {
				hasSedInplace = true
			}
			for _, ref := range a.ObjectRefs {
				objIndex[j.Scope+"|"+ref] = append(objIndex[j.Scope+"|"+ref], objectPosting{jobIdx: idx, family: a.Family})
			}
		}
		if len(skelParts) > 0 {
			skeletonCounts[strings.Join(skelParts, " -> ")]++
		}
		if j.ParseKind == "multiline_heredoc" && (j.PythonClass == "py.inspect_ro" || j.PythonClass == "py.patch_write") {
			pyFric.TotalHeredocJobs++
		}
		switch j.PythonClass {
		case "py.inspect_ro":
			pyFric.InspectReadOnlyJobs++
		case "py.patch_write":
			pyFric.PatchWriteJobs++
			switch j.PythonOutcome {
			case "succeeded":
				pyFric.PatchWriteSucceeded++
			case "patch_error":
				pyFric.PatchErrorFailed++
			case "ambiguous_with_test":
				pyFric.PatchWithTestAmbiguous++
			}
		}
		if hasSedInplace {
			pyFric.SedInplaceJobs++
			if j.State != "succeeded" || (j.HasExitCode && j.ExitCode != 0) {
				pyFric.SedInplaceFailed++
			}
		}
	}

	// Reversible burst folding strictly within bound worker scopes (never stitching unbound jobs!).
	burstsByFam := map[string]int{}
	var allBursts []BurstSummary
	byWorkerScope := map[string][]NormalizedJob{}
	for _, j := range jobs {
		if j.BoundWorker == "" || len(j.Atoms) == 0 {
			continue
		}
		byWorkerScope[j.Scope] = append(byWorkerScope[j.Scope], j)
	}
	for scope, seq := range byWorkerScope {
		i := 0
		for i < len(seq) {
			primary := primaryFamily(seq[i])
			if primary == "" {
				i++
				continue
			}
			end := i + 1
			dur := seq[i].DurationMs
			failed := 0
			if seq[i].State != "succeeded" || (seq[i].HasExitCode && seq[i].ExitCode != 0) {
				failed++
			}
			for end < len(seq) {
				if primaryFamily(seq[end]) != primary {
					break
				}
				gap := seq[end].CreatedMs - seq[end-1].UpdatedMs
				if gap < -1000 || gap > maxSessionGapMs {
					break
				}
				dur += seq[end].DurationMs
				if seq[end].State != "succeeded" || (seq[end].HasExitCode && seq[end].ExitCode != 0) {
					failed++
				}
				end++
			}
			runLen := end - i
			if runLen >= minBurstCount {
				burstsByFam[primary]++
				allBursts = append(allBursts, BurstSummary{
					Family:          primary,
					Scope:           redactScope(scope),
					Count:           runLen,
					TotalDurationMs: dur,
					FirstJobShortID: seq[i].ShortID,
					LastJobShortID:  seq[end-1].ShortID,
					FailedCount:     failed,
				})
			}
			i = end
		}
	}
	sort.Slice(allBursts, func(i, j int) bool {
		if allBursts[i].Count != allBursts[j].Count {
			return allBursts[i].Count > allBursts[j].Count
		}
		return allBursts[i].TotalDurationMs > allBursts[j].TotalDurationMs
	})
	topBursts := allBursts
	if len(topBursts) > 12 {
		topBursts = topBursts[:12]
	}

	var topSkels []SkeletonCount
	for sig, n := range skeletonCounts {
		topSkels = append(topSkels, SkeletonCount{Signature: sig, Jobs: n})
	}
	sort.Slice(topSkels, func(i, j int) bool {
		if topSkels[i].Jobs != topSkels[j].Jobs {
			return topSkels[i].Jobs > topSkels[j].Jobs
		}
		return topSkels[i].Signature < topSkels[j].Signature
	})
	if len(topSkels) > 12 {
		topSkels = topSkels[:12]
	}

	return Views{
		All: AllView{
			ActionJobCounts: actionJobCounts,
			TopSkeletons:    topSkels,
		},
		DomainObjects: DomainObjectView{
			ByDomainJobs:     byDomainJobs,
			ByDomainWallMs:   byDomainWall,
			KeyedObjectCount: len(objIndex),
		},
		Friction: FrictionView{
			BurstTotal:     len(allBursts),
			BurstsByFamily: burstsByFam,
			TopBursts:      topBursts,
			PythonFriction: pyFric,
		},
	}, objIndex
}

func primaryFamily(j NormalizedJob) string {
	if len(j.Atoms) == 0 {
		return ""
	}
	if len(j.Atoms) == 1 {
		return j.Atoms[0].Family
	}
	// If all atoms share the same family (e.g. cat; sed; head -> code.read_slice), fold as that family.
	first := j.Atoms[0].Family
	for _, a := range j.Atoms[1:] {
		if a.Family != first {
			// Recognize gh run polling composite
			if strings.HasPrefix(first, "gh.run_") && strings.HasPrefix(a.Family, "gh.run_") {
				return "gh.run_poll"
			}
			return ""
		}
	}
	return first
}

func redactScope(scope string) string {
	parts := strings.Split(scope, "|")
	if len(parts) != 3 {
		return scope
	}
	return parts[0] + "@" + parts[2] + "(" + parts[1] + ")"
}

func extractAndGradeCandidates(jobs []NormalizedJob, views Views, objIndex map[string][]objectPosting, cat dbCatalogSnapshot, proposals []ProposedAbstraction) ([]CandidateCard, []CandidateCard) {
	var cands []CandidateCard
	var vetoed []CandidateCard

	// Gate 5: Evaluate any explicit proposed abstractions for unsafe safety-check deletion.
	for _, prop := range proposals {
		if dropped := missingSafetySteps(prop.SourceSteps, prop.ProposedSteps); len(dropped) > 0 {
			vetoed = append(vetoed, CandidateCard{
				Fingerprint:         candidateFingerprint("proposal." + prop.ID),
				BehaviorFamily:      "proposal." + prop.ID,
				Title:               prop.Title,
				Direction:           "positive_pattern",
				EvidenceGrade:       "E0",
				RecommendedTier:     "rejected",
				RepresentativeSteps: prop.ProposedSteps,
				Vetoed:              true,
				VetoReason:          "unsafe_check_removal_veto: 提案删除了源路径必需的安全/完整性步骤 (" + strings.Join(dropped, ", ") + ")",
				Counterexamples: []CounterexampleNote{{
					Rule:        "unsafe_check_removal_veto",
					Disposition: "vetoed",
					Reason:      "严禁通过删除哈希核验、原子暂存或代码签名制造虚假省步收益",
				}},
			})
		}
	}

	// Candidate Family 1: Sample S1 — Verified File Transfer (`file.transfer` + `file.checksum` + atomic stage/move)
	if c, ok := mineVerifiedTransfer(jobs, objIndex, cat); ok {
		cands = append(cands, c)
	}

	// Candidate Family 2: Sample S2 — Repo + CI/Release Status Snapshot (`git.status` + `git.log/diff` & `gh.run_*` + `gh.release_*`)
	if c, ok := mineRepoAndCISnapshot(jobs, views, cat); ok {
		cands = append(cands, c)
	}

	// Candidate Family 3: Sample S3 — Python Heredoc Patch Friction (`py.patch_write` + `sed.inplace` negative friction)
	if c, ok := minePythonPatchFriction(jobs, views, cat); ok {
		cands = append(cands, c)
	}

	// Candidate Family 4: Code Search + Slice Reading (`rg` + `sed/head/cat`) — Counterexample #4 check!
	if c, ok := mineCodeSearchAndRead(jobs, views, cat); ok {
		cands = append(cands, c)
	}

	// Candidate Family 5: macOS App Build / Sign / Smoke Verification Chain
	if c, ok := mineAppBuildSignChain(jobs, cat); ok {
		cands = append(cands, c)
	}

	// Candidate Family 6: Process & Port Diagnostics (`ps/pgrep/lsof`)
	if c, ok := mineProcessPortDiagnostics(jobs, cat); ok {
		cands = append(cands, c)
	}

	return cands, vetoed
}

func isSafetyStepName(step string) bool {
	s := strings.ToLower(strings.TrimSpace(step))
	return s == "file.checksum" || s == "shasum" || s == "sha256sum" ||
		s == "fs.temp_stage" || s == "mktemp" || s == "app.codesign" || s == "codesign"
}

func missingSafetySteps(sourceSteps, proposedSteps []string) []string {
	propSet := map[string]bool{}
	for _, p := range proposedSteps {
		propSet[strings.ToLower(strings.TrimSpace(p))] = true
		if strings.Contains(strings.ToLower(p), "checksum") || strings.Contains(strings.ToLower(p), "shasum") {
			propSet["file.checksum"] = true
			propSet["shasum"] = true
		}
		if strings.Contains(strings.ToLower(p), "temp_stage") || strings.Contains(strings.ToLower(p), "mktemp") {
			propSet["fs.temp_stage"] = true
			propSet["mktemp"] = true
		}
		if strings.Contains(strings.ToLower(p), "codesign") {
			propSet["app.codesign"] = true
			propSet["codesign"] = true
		}
	}
	var missing []string
	for _, src := range sourceSteps {
		k := strings.ToLower(strings.TrimSpace(src))
		if isSafetyStepName(k) && !propSet[k] {
			missing = append(missing, src)
		}
	}
	return missing
}

func mineVerifiedTransfer(jobs []NormalizedJob, objIndex map[string][]objectPosting, cat dbCatalogSnapshot) (CandidateCard, bool) {
	var intraCompositeIdx []int
	var transferOnlyIdx []int
	scopes := map[string]bool{}
	workers := map[string]bool{}
	var wallMs int64
	var shellActions int
	var promptBytes int
	var evidence []string
	var counterexamples []CounterexampleNote

	for i, j := range jobs {
		hasTransfer := false
		hasChecksum := false
		var transferRefs, checksumRefs []string
		for _, a := range j.Atoms {
			if a.Family == "file.transfer" {
				hasTransfer = true
				transferRefs = append(transferRefs, a.ObjectRefs...)
			}
			if a.Family == "file.checksum" {
				hasChecksum = true
				checksumRefs = append(checksumRefs, a.ObjectRefs...)
			}
		}
		if hasTransfer {
			transferOnlyIdx = append(transferOnlyIdx, i)
			scopes[j.Scope] = true
			if j.BoundWorker != "" {
				workers[j.BoundWorker] = true
			}
			wallMs += j.DurationMs
			shellActions += len(j.Atoms)
			promptBytes += j.PromptBytes
			if len(evidence) < 6 {
				evidence = append(evidence, j.ShortID)
			}
		}
		if hasTransfer && hasChecksum && j.State == "succeeded" && (!j.HasExitCode || j.ExitCode == 0) {
			if sharesAnyRef(transferRefs, checksumRefs) {
				intraCompositeIdx = append(intraCompositeIdx, i)
			} else {
				counterexamples = appendUniqueCounterexample(counterexamples, CounterexampleNote{
					Rule:            "unrelated_transfer_checksum",
					Disposition:     "capped_at_E1",
					Reason:          "同条命令中的传输与校验未共享同一键控对象引用，不计为已证实组合样本",
					EvidenceShortID: []string{j.ShortID},
				})
			}
		}
	}

	// Cross-job object-linked transfer -> checksum pairs with Counterexample #1 (shared predecessor)
	// and Counterexample #2 (overlapping time window) and Counterexample #3 (basename without dual hash proof).
	usedPredecessor := map[int]string{}
	independentCrossPairs := 0
	unverifiedBasenamePairs := 0

	for key, postings := range objIndex {
		_ = key
		for a := 0; a < len(postings); a++ {
			if postings[a].family != "file.transfer" {
				continue
			}
			j1 := jobs[postings[a].jobIdx]
			if j1.State != "succeeded" {
				continue
			}
			for b := a + 1; b < len(postings); b++ {
				if postings[b].family != "file.checksum" || postings[b].jobIdx == postings[a].jobIdx {
					continue
				}
				j2 := jobs[postings[b].jobIdx]
				if j2.State != "succeeded" {
					continue
				}
				// Counterexample Rule #2: Overlapping time window cannot be counted as sequential support!
				if j2.CreatedMs < j1.UpdatedMs {
					counterexamples = appendUniqueCounterexample(counterexamples, CounterexampleNote{
						Rule:            "overlapping_time_window",
						Disposition:     "downgraded_excluded",
						Reason:          "传输任务与校验任务时间窗口重叠，排除因果顺序推断",
						EvidenceShortID: []string{j1.ShortID, j2.ShortID},
					})
					continue
				}
				if j2.CreatedMs-j1.UpdatedMs > 600_000 {
					continue
				}
				// Counterexample Rule #1: Shared predecessor batch deduplication!
				if firstFollow, exists := usedPredecessor[postings[a].jobIdx]; exists {
					counterexamples = appendUniqueCounterexample(counterexamples, CounterexampleNote{
						Rule:            "shared_predecessor_batch",
						Disposition:     "deduplicated",
						Reason:          "多条后续哈希任务共享同一个前置传输任务，按 1 次批量传输计，不虚增独立样本数",
						EvidenceShortID: []string{j1.ShortID, firstFollow, j2.ShortID},
					})
					continue
				}
				usedPredecessor[postings[a].jobIdx] = j2.ShortID
				// Counterexample Rule #3: Single-side checksum on matching basename is E1, not E2 verified equality!
				unverifiedBasenamePairs++
				counterexamples = appendUniqueCounterexample(counterexamples, CounterexampleNote{
					Rule:            "same_basename_unverified_hash",
					Disposition:     "capped_at_E1",
					Reason:          "仅凭同名文件与单侧 shasum 不能自动证明源/目标内容一致，保持 E1 候选直至双端哈希等价验证",
					EvidenceShortID: []string{j1.ShortID, j2.ShortID},
				})
				independentCrossPairs++
				break
			}
		}
	}

	totalTransferJobs := len(transferOnlyIdx)
	if totalTransferJobs == 0 {
		return CandidateCard{}, false
	}

	// Determine independent verified instances conservatively.
	// Offline spec-only inspection cannot prove dual-end hash equality from stdout/exit semantics,
	// so transfer candidates remain capped at E1 until explicit dual-end verification (E3 hold-out).
	indep := len(intraCompositeIdx) + independentCrossPairs
	grade := "E0"
	if indep >= 1 || unverifiedBasenamePairs > 0 {
		grade = "E1"
	}
	if len(intraCompositeIdx) > 0 {
		counterexamples = appendUniqueCounterexample(counterexamples, CounterexampleNote{
			Rule:        "offline_spec_only_transfer_cap",
			Disposition: "capped_at_E1",
			Reason:      "离线仅解析 jobs.spec 无法证实源/目标双端哈希值实际相等，传输候选保守封顶 E1，需第 3 独立输入 E3 实测升级",
		})
	}

	var rev []ReverseLookupHit
	tier := "L3_script"
	rationale := "跨节点传输+双端 SHA256 校验+临时目录原子落位步骤固定且容错要求高，适合先以项目标准脚本收敛，保持 5 个公共 MCP 原语不变"
	if slices.Contains(cat.repoScripts, "verified-transfer.mjs") {
		rev = append(rev, ReverseLookupHit{
			Layer:   "L3_script",
			AssetID: "scripts/verified-transfer.mjs",
			Status:  "needs_discoverability",
			Summary: "仓库已具备标准跨节点校验传输脚本 scripts/verified-transfer.mjs，优先改善目录发现与复用，无需新增全局原语",
		})
		tier = "L1_discovery"
		rationale = "已存在 scripts/verified-transfer.mjs 标准脚本，按五级防膨胀原则优先走 L1 发现引导复用"
	} else {
		rev = append(rev, ReverseLookupHit{
			Layer:   "primitive",
			AssetID: "exec(scp + shasum + mktemp + mv)",
			Status:  "partial",
			Summary: "底层 exec 可完成但每次需 AI 现场手拼 4–6 步暂存、双端哈希比对与异常清理逻辑",
		})
	}

	avgBytes := 0
	if totalTransferJobs > 0 {
		avgBytes = max(0, (promptBytes/totalTransferJobs)-90)
	}

	return CandidateCard{
		Fingerprint:          candidateFingerprint("transfer.verified_copy"),
		BehaviorFamily:       "transfer.verified_copy",
		Title:                "跨节点/隔离目录可靠文件传输与双端 SHA256 原子落位",
		Direction:            "positive_pattern",
		EvidenceGrade:        grade,
		RecommendedTier:      tier,
		TierRationale:        rationale,
		IndependentInstances: max(indep, 1),
		DistinctScopes:       len(scopes),
		DistinctWorkers:      len(workers),
		RepresentativeSteps:  []string{"fs.temp_stage", "file.transfer($M1 -> $N1:$P1)", "file.checksum(src==dst)", "fs.mv(atomic)"},
		EvidenceShortIDs:     evidence,
		ReverseLookup:        rev,
		Cost: CostVector{
			ObservedMCPCalls:           totalTransferJobs + independentCrossPairs,
			ObservedShellActions:       shellActions,
			ObservedWallMs:             wallMs,
			ObservedWaitMs:             "includes_network_io",
			ObservedFailures:           countFailedIndices(jobs, transferOnlyIdx),
			AvoidableMCPCallsPerRun:    1,
			AvoidablePromptBytesPerRun: avgBytes,
			HumanInterventions:         "0",
			TokenCost:                  "unknown",
		},
		Counterexamples: counterexamples,
	}, true
}

func mineRepoAndCISnapshot(jobs []NormalizedJob, views Views, cat dbCatalogSnapshot) (CandidateCard, bool) {
	repoComboJobs := 0
	ciComboJobs := 0
	var wallMs int64
	var shellActions int
	var promptBytes int
	scopes := map[string]bool{}
	workers := map[string]bool{}
	var evidence []string

	for _, j := range jobs {
		hasStatus := false
		hasGitExtra := false
		hasGHRun := false
		hasGHRel := false
		for _, a := range j.Atoms {
			switch a.Family {
			case "git.status":
				hasStatus = true
			case "git.log", "git.diff", "git.worktree", "git.rev-parse", "git.branch":
				hasGitExtra = true
			case "gh.run_list", "gh.run_view", "gh.run_watch":
				hasGHRun = true
			case "gh.release_view", "gh.release_list":
				hasGHRel = true
			}
		}
		if (hasStatus && hasGitExtra) || (hasGHRun && (hasGHRel || hasStatus)) {
			if hasStatus && hasGitExtra {
				repoComboJobs++
			}
			if hasGHRun && (hasGHRel || hasStatus) {
				ciComboJobs++
			}
			scopes[j.Scope] = true
			if j.BoundWorker != "" {
				workers[j.BoundWorker] = true
			}
			wallMs += j.DurationMs
			shellActions += len(j.Atoms)
			promptBytes += j.PromptBytes
			if len(evidence) < 6 {
				evidence = append(evidence, j.ShortID)
			}
		}
	}
	ghBursts := views.Friction.BurstsByFamily["gh.run_list"] + views.Friction.BurstsByFamily["gh.run_view"] + views.Friction.BurstsByFamily["gh.run_poll"]
	totalMatched := repoComboJobs + ciComboJobs
	if totalMatched == 0 && ghBursts == 0 {
		return CandidateCard{}, false
	}

	var rev []ReverseLookupHit
	if slices.Contains(cat.repoScripts, "release.mjs") {
		rev = append(rev, ReverseLookupHit{
			Layer:   "L3_script",
			AssetID: "scripts/release.mjs",
			Status:  "partial",
			Summary: "已有 scripts/release.mjs (plan/validate) 处理发版校验，但日常单次查询精确 commit 对应的工作区+CI+Release 只读快照仍常由 AI 手写多跳 git/gh 组合",
		})
	}
	tier := "L3_script"
	rationale := "高频只读上下文聚合与精确 commit-CI-Release 状态对齐适合单次只读脚本输出精简 JSON/摘要，绝不包含自动提交或自动发版副作用"
	if slices.Contains(cat.repoScripts, "repo-ci-snapshot.mjs") {
		rev = append(rev, ReverseLookupHit{
			Layer:   "L3_script",
			AssetID: "scripts/repo-ci-snapshot.mjs",
			Status:  "needs_discoverability",
			Summary: "仓库已沉淀只读快照脚本 scripts/repo-ci-snapshot.mjs，优先走目录与文档引导直接调用",
		})
		tier = "L1_discovery"
		rationale = "已具备只读快照脚本 scripts/repo-ci-snapshot.mjs，优先改善发现机制避免重复拼装 git/gh 轮询"
	}

	var ce []CounterexampleNote
	ce = append(ce, CounterexampleNote{
		Rule:        "intra_job_vs_mcp_call_separation",
		Disposition: "separated_in_cost_vector",
		Reason:      "单次 exec 内组合 git status && git log 计为 1 次 MCP 调用而非 2 次，收益主要来自减少跨轮询往返（burst=" + fmt.Sprint(ghBursts) + "）与无关输出字节",
	})

	grade := "E1"
	if len(scopes) >= 2 && totalMatched >= 3 {
		grade = "E2"
	}
	avoidCalls := 0
	if ghBursts > 0 {
		avoidCalls = 2
	}
	avgBytes := 120
	if totalMatched > 0 && promptBytes/totalMatched > 140 {
		avgBytes = (promptBytes / totalMatched) - 80
	}

	return CandidateCard{
		Fingerprint:          candidateFingerprint("repo_ci.readonly_snapshot"),
		BehaviorFamily:       "repo_ci.readonly_snapshot",
		Title:                "仓库工作树与精确 Commit 的 CI / Release 状态单次只读快照",
		Direction:            "positive_pattern",
		EvidenceGrade:        grade,
		RecommendedTier:      tier,
		TierRationale:        rationale,
		IndependentInstances: totalMatched,
		DistinctScopes:       len(scopes),
		DistinctWorkers:      len(workers),
		RepresentativeSteps:  []string{"git.status", "git.rev-parse(HEAD)", "gh.run_list(--commit=$SHA1)", "gh.release_view"},
		EvidenceShortIDs:     evidence,
		ReverseLookup:        rev,
		Cost: CostVector{
			ObservedMCPCalls:           totalMatched,
			ObservedShellActions:       shellActions,
			ObservedWallMs:             wallMs,
			ObservedWaitMs:             "ci_poll_bursts=" + fmt.Sprint(ghBursts),
			ObservedFailures:           0,
			AvoidableMCPCallsPerRun:    avoidCalls,
			AvoidablePromptBytesPerRun: avgBytes,
			HumanInterventions:         "0",
			TokenCost:                  "unknown",
		},
		Counterexamples: ce,
	}, true
}

func minePythonPatchFriction(jobs []NormalizedJob, views Views, cat dbCatalogSnapshot) (CandidateCard, bool) {
	pf := views.Friction.PythonFriction
	if pf.PatchWriteJobs == 0 && pf.SedInplaceJobs == 0 {
		return CandidateCard{}, false
	}
	scopes := map[string]bool{}
	workers := map[string]bool{}
	var wallMs int64
	var shellActions int
	var evidence []string
	var redTestEvidence []string

	for _, j := range jobs {
		if j.PythonClass == "py.patch_write" {
			scopes[j.Scope] = true
			if j.BoundWorker != "" {
				workers[j.BoundWorker] = true
			}
			wallMs += j.DurationMs
			shellActions += len(j.Atoms)
			if j.PythonOutcome == "patch_error" && len(evidence) < 6 {
				evidence = append(evidence, j.ShortID)
			}
			if j.PythonOutcome == "ambiguous_with_test" && len(redTestEvidence) < 4 {
				redTestEvidence = append(redTestEvidence, j.ShortID)
			}
		}
	}
	if len(evidence) == 0 {
		for _, j := range jobs {
			if j.PythonClass == "py.patch_write" && len(evidence) < 4 {
				evidence = append(evidence, j.ShortID)
			}
		}
	}

	var ce []CounterexampleNote
	if pf.InspectReadOnlyJobs > 0 {
		ce = append(ce, CounterexampleNote{
			Rule:        "heredoc_readonly_vs_patch_split",
			Disposition: "excluded_from_patch_denominator",
			Reason:      fmt.Sprintf("已将 %d 条纯只读分析/查询 python3 heredoc 从改代码分母中剥离，绝不混算为编辑动作", pf.InspectReadOnlyJobs),
		})
	}
	if pf.PatchWithTestAmbiguous > 0 {
		ce = append(ce, CounterexampleNote{
			Rule:            "patch_with_test_ambiguous",
			Disposition:     "separated_unattributed_failure",
			Reason:          fmt.Sprintf("已将 %d 条「含测试命令的失败任务（无法仅凭 spec/exit 区分补丁失败或下游测试红灯）」与 %d 条纯补丁脚本失败严格拆开，避免臆断归因", pf.PatchWithTestAmbiguous, pf.PatchErrorFailed),
			EvidenceShortID: redTestEvidence,
		})
	}

	rev := []ReverseLookupHit{{
		Layer:   "L2_simplify",
		AssetID: "host_native_file_edit + atomic_patch_guard",
		Status:  "needs_discoverability",
		Summary: "属于底层代码编辑摩擦而非业务工作流，严禁新增第 6 个公共 MCP 原语；优先引导使用宿主结构化文件编辑或带唯一性校验的原子补丁检查",
	}}
	if slices.Contains(cat.repoScripts, "safe-patch.mjs") {
		rev = append(rev, ReverseLookupHit{
			Layer:   "L3_script",
			AssetID: "scripts/safe-patch.mjs",
			Status:  "sufficient",
			Summary: "仓库已提供零依赖唯一匹配原子补丁辅助脚本 scripts/safe-patch.mjs",
		})
	}

	return CandidateCard{
		Fingerprint:          candidateFingerprint("friction.python_heredoc_patch"),
		BehaviorFamily:       "friction.python_heredoc_patch",
		Title:                "手写 python3 heredoc / sed -i 改代码摩擦归因与安全编辑引导",
		Direction:            "negative_friction",
		EvidenceGrade:        "E2",
		RecommendedTier:      "L2_simplify",
		TierRationale:        fmt.Sprintf("识别出改写候选 %d 次（纯补丁失败 %d 次、含测试未定归因失败 %d 次；另 sed -i %d 次失败 %d 次），属工具使用摩擦，严禁封装为业务工作流或第 6 原语", pf.PatchWriteJobs, pf.PatchErrorFailed, pf.PatchWithTestAmbiguous, pf.SedInplaceJobs, pf.SedInplaceFailed),
		IndependentInstances: pf.PatchWriteJobs,
		DistinctScopes:       len(scopes),
		DistinctWorkers:      len(workers),
		RepresentativeSteps:  []string{"py.patch_write(heredoc)", "retry_on_mismatch"},
		EvidenceShortIDs:     evidence,
		ReverseLookup:        rev,
		Cost: CostVector{
			ObservedMCPCalls:           pf.PatchWriteJobs + pf.SedInplaceJobs,
			ObservedShellActions:       shellActions,
			ObservedWallMs:             wallMs,
			ObservedWaitMs:             "0",
			ObservedFailures:           pf.PatchErrorFailed + pf.SedInplaceFailed,
			AvoidableMCPCallsPerRun:    1,
			AvoidablePromptBytesPerRun: 240,
			HumanInterventions:         "0",
			TokenCost:                  "unknown",
		},
		Counterexamples: ce,
	}, true
}

func mineCodeSearchAndRead(jobs []NormalizedJob, views Views, _ dbCatalogSnapshot) (CandidateCard, bool) {
	sameFileCount := 0
	distinctOrUnknownCount := 0
	var wallMs int64
	var shellActions int
	scopes := map[string]bool{}
	var evidence []string
	var distinctEvidence []string

	for _, j := range jobs {
		var searchRefs, readRefs []string
		hasSearch := false
		hasRead := false
		for _, a := range j.Atoms {
			if a.Family == "code.search" || a.Family == "code.search_context" {
				hasSearch = true
				searchRefs = append(searchRefs, a.ObjectRefs...)
			}
			if a.Family == "code.read_slice" {
				hasRead = true
				readRefs = append(readRefs, a.ObjectRefs...)
			}
		}
		if hasSearch && hasRead && j.State == "succeeded" {
			wallMs += j.DurationMs
			shellActions += len(j.Atoms)
			scopes[j.Scope] = true
			if sharesAnyRef(searchRefs, readRefs) {
				sameFileCount++
				if len(evidence) < 5 {
					evidence = append(evidence, j.ShortID)
				}
			} else {
				distinctOrUnknownCount++
				if len(distinctEvidence) < 4 {
					distinctEvidence = append(distinctEvidence, j.ShortID)
				}
			}
		}
	}
	readBursts := views.Friction.BurstsByFamily["code.read_slice"] + views.Friction.BurstsByFamily["code.search"]
	if sameFileCount+distinctOrUnknownCount == 0 && readBursts == 0 {
		return CandidateCard{}, false
	}

	// Counterexample Rule #4: rg + sed across different files or without shared object proof stays capped at E1 and maps strictly to L1 discovery (`rg -n -C`)!
	grade := "E0"
	if sameFileCount > 0 || readBursts > 0 {
		grade = "E1"
	}
	return CandidateCard{
		Fingerprint:          candidateFingerprint("code_nav.search_and_slice"),
		BehaviorFamily:       "code_nav.search_and_slice",
		Title:                "源码检索与局部上下文切片连跳（优先复用 rg -n -C 与宿主读文件工具）",
		Direction:            "positive_pattern",
		EvidenceGrade:        grade,
		RecommendedTier:      "L1_discovery",
		TierRationale:        "既有 rg -n -C <N> 与宿主原生文件读取工具已覆盖该能力；不同文件的连续阅读属于正常探索，严禁包装同义新工具",
		IndependentInstances: sameFileCount + readBursts,
		DistinctScopes:       len(scopes),
		DistinctWorkers:      0,
		RepresentativeSteps:  []string{"code.search", "code.read_slice"},
		EvidenceShortIDs:     append(evidence, distinctEvidence...),
		ReverseLookup: []ReverseLookupHit{{
			Layer:   "L1_discovery",
			AssetID: "rg -n -C <lines>",
			Status:  "sufficient",
			Summary: "标准 ripgrep 上下文参数 (-C/-A/-B) 已可直接一次返回命中行及局部上下文，无需新建包装脚本或工具",
		}},
		Cost: CostVector{
			ObservedMCPCalls:           sameFileCount + distinctOrUnknownCount,
			ObservedShellActions:       shellActions,
			ObservedWallMs:             wallMs,
			ObservedWaitMs:             "read_bursts=" + fmt.Sprint(readBursts),
			ObservedFailures:           0,
			AvoidableMCPCallsPerRun:    1,
			AvoidablePromptBytesPerRun: 60,
			HumanInterventions:         "0",
			TokenCost:                  "unknown",
		},
		Counterexamples: []CounterexampleNote{{
			Rule:            "distinct_file_read_exploration",
			Disposition:     "capped_at_E1_L1_only",
			Reason:          fmt.Sprintf("%d 条 rg+sed 涉及不同目标文件或未证实同文件依赖（正常代码探索），已拦截升级并禁止封装同义读取工具", distinctOrUnknownCount),
			EvidenceShortID: distinctEvidence,
		}},
	}, true
}

func mineAppBuildSignChain(jobs []NormalizedJob, cat dbCatalogSnapshot) (CandidateCard, bool) {
	count := 0
	var wallMs int64
	var actions int
	scopes := map[string]bool{}
	var evidence []string
	for _, j := range jobs {
		hasBuild := false
		hasSignOrScript := false
		for _, a := range j.Atoms {
			if a.Family == "go.build" || a.Family == "make.build" || a.Family == "make.app" || a.Family == "script.sh:package-macos-app.sh" {
				hasBuild = true
			}
			if a.Family == "app.codesign" || a.Family == "script.sh:macos-release-signing.sh" {
				hasSignOrScript = true
			}
		}
		if hasBuild && hasSignOrScript {
			count++
			wallMs += j.DurationMs
			actions += len(j.Atoms)
			scopes[j.Scope] = true
			if len(evidence) < 5 {
				evidence = append(evidence, j.ShortID)
			}
		}
	}
	if count < 2 {
		return CandidateCard{}, false
	}
	var rev []ReverseLookupHit
	if slices.Contains(cat.repoScripts, "package-macos-app.sh") {
		rev = append(rev, ReverseLookupHit{
			Layer:   "L3_script",
			AssetID: "scripts/package-macos-app.sh",
			Status:  "sufficient",
			Summary: "仓库已有 scripts/package-macos-app.sh 与 scripts/instance-isolation-smoke.mjs，保持隔离安装与真实签名门禁即可",
		})
	}
	return CandidateCard{
		Fingerprint:          candidateFingerprint("app_release.build_sign_verify"),
		BehaviorFamily:       "app_release.build_sign_verify",
		Title:                "macOS 应用打包、签名校验与隔离实例冒烟链",
		Direction:            "positive_pattern",
		EvidenceGrade:        "E1",
		RecommendedTier:      "L1_discovery",
		TierRationale:        "固定机械打包签名步骤已在 Makefile / scripts 中固化，且真实 UI 与签名门禁不可省略，仅需保持脚本入口清晰",
		IndependentInstances: count,
		DistinctScopes:       len(scopes),
		RepresentativeSteps:  []string{"go.build", "app.codesign", "isolation_smoke"},
		EvidenceShortIDs:     evidence,
		ReverseLookup:        rev,
		Cost: CostVector{
			ObservedMCPCalls:           count,
			ObservedShellActions:       actions,
			ObservedWallMs:             wallMs,
			ObservedWaitMs:             "0",
			ObservedFailures:           0,
			AvoidableMCPCallsPerRun:    0,
			AvoidablePromptBytesPerRun: 80,
			HumanInterventions:         "preserve_real_ui_gate",
			TokenCost:                  "unknown",
		},
	}, true
}

func mineProcessPortDiagnostics(jobs []NormalizedJob, _ dbCatalogSnapshot) (CandidateCard, bool) {
	count := 0
	var wallMs int64
	var actions int
	scopes := map[string]bool{}
	var evidence []string
	for _, j := range jobs {
		diagAtoms := 0
		hasKill := false
		for _, a := range j.Atoms {
			if a.Family == "ops.ps" || a.Family == "ops.pgrep" || a.Family == "ops.lsof" {
				diagAtoms++
			}
			if a.Family == "ops.kill" || a.Family == "ops.pkill" {
				hasKill = true
			}
		}
		if diagAtoms >= 2 && !hasKill && j.State == "succeeded" {
			count++
			wallMs += j.DurationMs
			actions += len(j.Atoms)
			scopes[j.Scope] = true
			if len(evidence) < 5 {
				evidence = append(evidence, j.ShortID)
			}
		}
	}
	if count < 3 {
		return CandidateCard{}, false
	}
	return CandidateCard{
		Fingerprint:          candidateFingerprint("diagnostics.process_port_probe"),
		BehaviorFamily:       "diagnostics.process_port_probe",
		Title:                "本机进程与监听端口只读联合诊断（严禁混入 kill/重启副作用）",
		Direction:            "positive_pattern",
		EvidenceGrade:        "E1",
		RecommendedTier:      "L3_script",
		TierRationale:        "多客户端重复拼装 ps/pgrep/lsof 只读排查；若沉淀必须保持纯只读诊断边界，禁止混入进程终止操作",
		IndependentInstances: count,
		DistinctScopes:       len(scopes),
		RepresentativeSteps:  []string{"ops.lsof", "ops.ps"},
		EvidenceShortIDs:     evidence,
		ReverseLookup: []ReverseLookupHit{{
			Layer:   "primitive",
			AssetID: "jobs() + magterm status",
			Status:  "partial",
			Summary: "受管任务可用 jobs() 查询，系统级端口占用仍需 lsof/ps 只读组合",
		}},
		Cost: CostVector{
			ObservedMCPCalls:           count,
			ObservedShellActions:       actions,
			ObservedWallMs:             wallMs,
			ObservedWaitMs:             "0",
			ObservedFailures:           0,
			AvoidableMCPCallsPerRun:    0,
			AvoidablePromptBytesPerRun: 75,
			HumanInterventions:         "0",
			TokenCost:                  "unknown",
		},
	}, true
}

func sharesAnyRef(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func countNonOverlapping(jobs []NormalizedJob, indices []int) int {
	count := 0
	var lastEnd int64 = -1
	for _, idx := range indices {
		j := jobs[idx]
		if j.CreatedMs >= lastEnd {
			count++
			lastEnd = max(j.UpdatedMs, j.CreatedMs)
		}
	}
	return count
}

func countFailedIndices(jobs []NormalizedJob, indices []int) int {
	n := 0
	for _, idx := range indices {
		j := jobs[idx]
		if j.State != "succeeded" || (j.HasExitCode && j.ExitCode != 0) {
			n++
		}
	}
	return n
}

func appendUniqueCounterexample(list []CounterexampleNote, item CounterexampleNote) []CounterexampleNote {
	for _, existing := range list {
		if existing.Rule == item.Rule && slices.Equal(existing.EvidenceShortID, item.EvidenceShortID) {
			return list
		}
	}
	return append(list, item)
}

func candidateScoreRank(c CandidateCard) int {
	gradeWeight := 100
	switch c.EvidenceGrade {
	case "E2":
		gradeWeight = 300
	case "E1":
		gradeWeight = 200
	}
	// Prioritize actionable L2/L3 gaps above already-sufficient L1 items so top cards focus owner attention.
	tierBonus := 0
	switch c.RecommendedTier {
	case "L3_script", "L2_simplify":
		tierBonus = 50
	case "L4_skill":
		tierBonus = 40
	}
	return gradeWeight + tierBonus + min(c.IndependentInstances, 50)
}

func evaluateAssetMetabolism(jobs []NormalizedJob, assets []TrackedAsset, hitMap map[string]*AssetHealth) []AssetHealth {
	if len(assets) == 0 {
		return nil
	}
	out := make([]AssetHealth, 0, len(assets))
	for _, ka := range assets {
		ah := *hitMap[ka.ID]
		// Count post-registration manual bypasses where an agent ran replaced raw families without invoking the asset.
		if len(ka.ReplacesFamilies) > 0 {
			for _, j := range jobs {
				if ka.RegisteredAtMs > 0 && j.CreatedMs < ka.RegisteredAtMs {
					continue
				}
				usedAsset := false
				for _, a := range j.Atoms {
					for _, sub := range ka.MatchSubstrings {
						if sub != "" && strings.Contains(a.RawTarget, filepath.Base(sub)) {
							usedAsset = true
						}
					}
				}
				if usedAsset {
					continue
				}
				matchedAll := true
				for _, rf := range ka.ReplacesFamilies {
					found := false
					for _, a := range j.Atoms {
						if a.Family == rf {
							found = true
							break
						}
					}
					if !found {
						matchedAll = false
						break
					}
				}
				if matchedAll {
					ah.ManualBypasses++
				}
			}
		}
		switch {
		case ah.Hits == 0 && ah.ManualBypasses > 0:
			ah.Status = "zombie_zero_hit"
			ah.Advice = "沉淀后零次命中且仍存在手写绕过，需补强目录发现入口或评估下线清理"
		case ah.Hits == 0:
			ah.Status = "zombie_zero_hit"
			ah.Advice = "观察窗口内零次调用，若长期无真实需求建议归档下线以防资产膨胀"
		case ah.Failures*2 >= ah.Hits || (ah.ManualBypasses > ah.Hits && ah.ManualBypasses >= 2):
			ah.Status = "degraded_high_fallback"
			ah.Advice = "调用失败率偏高或大量退回手写原命令，建议修缮契约参数或降级精简"
		default:
			ah.Status = "healthy"
			ah.Advice = "已被真实任务命中复用且运行稳定，继续保留观察"
		}
		out = append(out, ah)
	}
	return out
}
