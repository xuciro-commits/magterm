package capmine

// ScanOptions configures an offline, strictly read-only capability mining run.
type ScanOptions struct {
	DBPath        string         `json:"db_path"`
	RepoRoot      string         `json:"repo_root,omitempty"`
	Workspace     string         `json:"workspace,omitempty"` // Review suppression scope, not a job filter.
	SinceMs       int64          `json:"since_ms,omitempty"`
	UntilMs       int64          `json:"until_ms,omitempty"`
	MaxCandidates int            `json:"max_candidates,omitempty"`
	KnownAssets   []TrackedAsset `json:"known_assets,omitempty"` // Nil uses the registered catalog.
	// Proposals allows offline testing of candidate abstractions (including
	// unsafe ones that drop required safety checks) against the veto gate.
	Proposals []ProposedAbstraction `json:"proposals,omitempty"`
}

// TrackedAsset describes a precipitated script, skill, or guidance entry so
// incremental scans can verify real post-precipitation adoption vs zombie/fallback decay.
type TrackedAsset struct {
	Workspace        string   `json:"workspace,omitempty"`
	ID               string   `json:"id"`
	Tier             string   `json:"tier"`
	MatchSubstrings  []string `json:"match_substrings"`
	ReplacesFamilies []string `json:"replaces_families,omitempty"`
	RegisteredAtMs   int64    `json:"registered_at_ms,omitempty"`
}

// ProposedAbstraction tests whether a proposed encapsulation preserves all
// safety/integrity steps of its source steps (vetoing any check-stripping shortcut).
type ProposedAbstraction struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	SourceSteps   []string `json:"source_steps"`
	ProposedSteps []string `json:"proposed_steps"`
}

type SnapshotMeta struct {
	TotalJobs          int                  `json:"total_jobs"`
	BoundJobs          int                  `json:"bound_jobs"`
	UnboundJobs        int                  `json:"unbound_jobs"`
	RecognizedJobs     int                  `json:"recognized_jobs"`
	MCPJobsCount       *int                 `json:"mcp_jobs_count"`
	RouteMetrics       *RouteMetricsSummary `json:"route_metrics,omitempty"`
	ReviewWorkspace    string               `json:"review_workspace,omitempty"`
	UnavailableSources []string             `json:"unavailable_sources,omitempty"`
	ByState            map[string]int       `json:"by_state"`
	ByActor            map[string]int       `json:"by_actor"`
	ByWorkspace        map[string]int       `json:"by_workspace"`
	ByNode             map[string]int       `json:"by_node"`
	ByParseKind        map[string]int       `json:"by_parse_kind"`
	SinceMs            int64                `json:"since_ms,omitempty"`
	UntilMs            int64                `json:"until_ms,omitempty"`
}

type ActionAtom struct {
	Family      string   `json:"family"`
	Domain      string   `json:"domain"`
	ReadOnly    bool     `json:"read_only"`
	SafetyCheck bool     `json:"safety_check,omitempty"`
	Background  bool     `json:"background_noise,omitempty"`
	SlotSig     string   `json:"slot_sig,omitempty"`
	ObjectRefs  []string `json:"-"`
	RawTarget   string   `json:"-"`
}

type NormalizedJob struct {
	ShortID       string       `json:"short_id"`
	Scope         string       `json:"scope"`
	BoundWorker   string       `json:"bound_worker,omitempty"`
	Actor         string       `json:"actor"`
	Workspace     string       `json:"workspace"`
	Node          string       `json:"node"`
	State         string       `json:"state"`
	ExitCode      int          `json:"exit_code"`
	HasExitCode   bool         `json:"has_exit_code"`
	CreatedMs     int64        `json:"created_ms"`
	UpdatedMs     int64        `json:"updated_ms"`
	DurationMs    int64        `json:"duration_ms"`
	SpecBytes     int          `json:"spec_bytes"`
	ParseKind     string       `json:"parse_kind"`
	Opaque        bool         `json:"opaque,omitempty"`
	PythonClass   string       `json:"python_class,omitempty"`
	PythonOutcome string       `json:"python_outcome,omitempty"`
	Atoms         []ActionAtom `json:"atoms"`
}

type BurstSummary struct {
	Family          string `json:"family"`
	Scope           string `json:"scope"`
	Count           int    `json:"count"`
	TotalDurationMs int64  `json:"total_duration_ms"`
	FirstJobShortID string `json:"first_job_short_id"`
	LastJobShortID  string `json:"last_job_short_id"`
	FailedCount     int    `json:"failed_count,omitempty"`
}

type PythonFrictionSummary struct {
	TotalHeredocJobs       int `json:"total_heredoc_jobs"`
	InspectReadOnlyJobs    int `json:"inspect_readonly_jobs"`
	PatchWriteJobs         int `json:"patch_write_jobs"`
	PatchWriteSucceeded    int `json:"patch_write_succeeded"`
	PatchErrorFailed       int `json:"patch_error_failed"`
	PatchWithTestAmbiguous int `json:"patch_with_test_ambiguous"`
	SedInplaceJobs         int `json:"sed_inplace_jobs"`
	SedInplaceFailed       int `json:"sed_inplace_failed"`
}

type AllView struct {
	ActionJobCounts map[string]int  `json:"action_job_counts"`
	TopSkeletons    []SkeletonCount `json:"top_skeletons"`
}

type SkeletonCount struct {
	Signature string `json:"signature"`
	Jobs      int    `json:"jobs"`
}

type DomainObjectView struct {
	ByDomainJobs     map[string]int   `json:"by_domain_jobs"`
	ByDomainWallMs   map[string]int64 `json:"by_domain_wall_ms"`
	KeyedObjectCount int              `json:"keyed_object_count"`
}

type FrictionView struct {
	BurstTotal     int                   `json:"burst_total"`
	BurstsByFamily map[string]int        `json:"bursts_by_family"`
	TopBursts      []BurstSummary        `json:"top_bursts"`
	PythonFriction PythonFrictionSummary `json:"python_friction"`
}

type Views struct {
	All           AllView          `json:"all"`
	DomainObjects DomainObjectView `json:"domain_objects"`
	Friction      FrictionView     `json:"friction"`
}

// CostVector contains observed job records, not host invocation or execution traces.
type CostVector struct {
	ObservedJobs     int    `json:"observed_jobs"`
	ParsedAtoms      int    `json:"parsed_atoms"`
	JobDurationSumMs int64  `json:"job_duration_sum_ms"`
	SpecBytes        int    `json:"spec_bytes"`
	FailedJobs       int    `json:"failed_jobs"`
	UnresolvedJobs   int    `json:"unresolved_jobs"`
	TokenCost        string `json:"token_cost"`
	HostCalls        string `json:"host_calls"`
	AvoidableCost    string `json:"avoidable_cost"`
}

type ReverseLookupHit struct {
	Layer   string `json:"layer"`
	AssetID string `json:"asset_id"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

type CounterexampleNote struct {
	Rule            string   `json:"rule"`
	Disposition     string   `json:"disposition"`
	Reason          string   `json:"reason"`
	EvidenceShortID []string `json:"evidence_short_ids,omitempty"`
}

type CandidateCard struct {
	Fingerprint         string                 `json:"fingerprint"`
	BehaviorFamily      string                 `json:"behavior_family"`
	Title               string                 `json:"title"`
	Direction           string                 `json:"direction"`
	EvidenceGrade       string                 `json:"evidence_grade"`
	RecommendedTier     string                 `json:"recommended_tier"`
	TierRationale       string                 `json:"tier_rationale"`
	SupportSamples      int                    `json:"support_samples"`
	DistinctScopes      int                    `json:"distinct_scopes"`
	DistinctWorkers     int                    `json:"distinct_workers"`
	RepresentativeSteps []string               `json:"representative_steps"`
	EvidenceShortIDs    []string               `json:"evidence_short_ids"`
	ReverseLookup       []ReverseLookupHit     `json:"reverse_lookup"`
	Cost                CostVector             `json:"cost"`
	RouteMetrics        *CandidateRouteMetrics `json:"route_metrics,omitempty"`
	Counterexamples     []CounterexampleNote   `json:"counterexamples,omitempty"`
	Vetoed              bool                   `json:"vetoed,omitempty"`
	VetoReason          string                 `json:"veto_reason,omitempty"`
}

type AssetHealth struct {
	AssetID        string `json:"asset_id"`
	Tier           string `json:"tier"`
	Hits           int    `json:"hits"`
	Failures       int    `json:"failures"`
	ManualBypasses int    `json:"manual_bypasses"`
	Status         string `json:"status"`
	Advice         string `json:"advice"`
}

type Report struct {
	Snapshot               SnapshotMeta    `json:"snapshot"`
	Views                  Views           `json:"views"`
	Candidates             []CandidateCard `json:"candidates"`
	VetoedCandidates       []CandidateCard `json:"vetoed_candidates,omitempty"`
	SuppressedCount        int             `json:"suppressed_count"`
	SuppressedFingerprints []string        `json:"suppressed_fingerprints,omitempty"`
	AssetMetabolism        []AssetHealth   `json:"asset_metabolism,omitempty"`
	ScanElapsedMs          int64           `json:"scan_elapsed_ms"`
	HeapAllocAfterBytes    uint64          `json:"heap_alloc_after_bytes"`
}
