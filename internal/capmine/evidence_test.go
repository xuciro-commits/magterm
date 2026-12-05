package capmine

import (
	"context"
	"database/sql"
	"slices"
	"testing"
)

func TestObservationFactsNotEstimates(t *testing.T) {
	key := []byte("fixture")
	job := func(id, state, worker, command string) NormalizedJob {
		return NormalizeJob(id, "ws", "actor", "local", state, nil, 1000, 2000, `{"command":"`+command+`"}`, worker, key)
	}
	a := job("a", "succeeded", "worker", "git status && git log && gh run list && gh release list")
	c, ok := mineRepoAndCISnapshot([]NormalizedJob{a}, Views{}, dbCatalogSnapshot{})
	if !ok || c.SupportSamples != 1 || c.Cost.ObservedJobs != 1 || c.Cost.HostCalls != "unknown" || c.Cost.AvoidableCost != "unknown" {
		t.Fatalf("%+v", c)
	}
	mixed := job("b", "succeeded", "worker", "gh run list && gh run view 12345 && git status")
	if primaryFamily(mixed) != "" {
		t.Fatal("mixed command folded into polling")
	}
	running := job("c", "running", "worker", "sed -i s/a/b/ file.go")
	e := newEvidence()
	e.add(0, running)
	e.add(0, running)
	if e.cost.ObservedJobs != 1 || e.cost.FailedJobs != 0 || e.cost.UnresolvedJobs != 1 {
		t.Fatal(e.cost)
	}
	first := job("d", "succeeded", "worker", "rg name /one/File.go")
	second := job("e", "succeeded", "worker", "sed -n 1p /two/file.go")
	if sharesAnyRef(first.Atoms[0].ObjectRefs, second.Atoms[0].ObjectRefs) {
		t.Fatal("distinct paths aliased")
	}
	unbound := job("f", "succeeded", "", "scp /one/file.go host:/two/file.go")
	_, idx := buildViewsAndObjectIndex([]NormalizedJob{unbound})
	if len(idx) != 0 {
		t.Fatal("unbound object linkage")
	}
	assets := []TrackedAsset{{ID: "helper", MatchSubstrings: []string{"helper.mjs"}, ReplacesFamilies: []string{"git.status"}, RegisteredAtMs: 1}, {ID: "unknown"}}
	hit := job("g", "running", "worker", "node scripts/helper.mjs && git status")
	h := evaluateAssetMetabolism([]NormalizedJob{hit}, assets)
	if h[0].Hits != 1 || h[0].ManualBypasses != 0 || h[0].Failures != 0 || h[1].Status != "observation_window_unknown" {
		t.Fatal(h)
	}
}

func TestObservationSourceMissingVersusBroken(t *testing.T) {
	path := createFixtureDB(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("DROP TABLE mcp_jobs"); err != nil {
		t.Fatal(err)
	}
	r, err := Mine(context.Background(), ScanOptions{DBPath: path})
	if err != nil || r.Snapshot.MCPJobsCount != nil || !slices.Contains(r.Snapshot.UnavailableSources, "mcp_jobs") {
		t.Fatal(r.Snapshot, err)
	}
	if _, err = db.Exec("CREATE TABLE mcp_jobs (id TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err = Mine(context.Background(), ScanOptions{DBPath: path, SinceMs: 1}); err == nil {
		t.Fatal("broken query treated as zero")
	}
	if _, err = Mine(context.Background(), ScanOptions{DBPath: path, MaxCandidates: 11}); err == nil {
		t.Fatal("invalid limit silently accepted")
	}
}
