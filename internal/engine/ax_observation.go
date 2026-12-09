package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	AXObservationHardCap          = 2000
	AXWorkerPerMinuteLimit        = 3
	AXWorkerPerDayLimit           = 20
	AXActorPerMinuteLimit         = 6
	AXActorPerHourLimit           = 40
	AXDismissedRetention          = 30 * 24 * time.Hour
	AXUnclusteredCapturedLifetime = 90 * 24 * time.Hour
)

var ErrAXRateLimited = errors.New("AX 反馈提交过于频繁，请稍后再试")

type AXAgentReport struct {
	TrustLevel  string `json:"trust_level"`
	Kind        string `json:"kind"`
	Body        string `json:"body"`
	Intent      string `json:"intent,omitempty"`
	Workaround  string `json:"workaround,omitempty"`
	Expectation string `json:"expectation,omitempty"`
	Hypothesis  string `json:"hypothesis,omitempty"`
	Redacted    bool   `json:"redacted,omitempty"`
}

type AXGatewayContext struct {
	TrustLevel          string `json:"trust_level"`
	ProductVersion      string `json:"product_version"`
	ProtocolVersion     string `json:"protocol_version"`
	Actor               string `json:"actor"`
	WorkerID            string `json:"worker_id,omitempty"`
	IdentityKind        string `json:"identity_kind"`
	HandleConfirmed     bool   `json:"handle_confirmed,omitempty"`
	Lifecycle           string `json:"lifecycle,omitempty"`
	Node                string `json:"node,omitempty"`
	ExplicitCwdSet      bool   `json:"explicit_cwd_set,omitempty"`
	CatalogState        string `json:"catalog_state"`
	ExpectedCatalogHash string `json:"expected_catalog_hash,omitempty"`
	ObservedCatalogHash string `json:"observed_catalog_hash,omitempty"`
	ToolsListedAt       int64  `json:"tools_listed_at,omitempty"`
}

type AXTraceEntry struct {
	OffsetMs    int64  `json:"offset_ms"`
	Tool        string `json:"tool"`
	Capability  string `json:"capability,omitempty"`
	Operation   string `json:"operation,omitempty"`
	Node        string `json:"node"`
	Phase       string `json:"phase"`
	ReturnState string `json:"return_state,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	ErrClass    string `json:"err_class"`
	WaitedMs    *int64 `json:"waited_ms,omitempty"`
}

type AXTraceWindow struct {
	TrustLevel string         `json:"trust_level"`
	WindowS    int            `json:"window_s"`
	Calls      []AXTraceEntry `json:"calls"`
}

type AXOwnerTriage struct {
	Status           string         `json:"status"`
	SignatureHint    string         `json:"signature_hint,omitempty"`
	ClusterKey       string         `json:"cluster_key,omitempty"`
	LoopLevel        string         `json:"loop_level,omitempty"`
	Scores           map[string]int `json:"scores,omitempty"`
	Notes            string         `json:"notes,omitempty"`
	ResolutionRef    string         `json:"resolution_ref,omitempty"`
	VerifiedRelease  string         `json:"verified_release,omitempty"`
	RegressedFromRef string         `json:"regressed_from_ref,omitempty"`
	RegressionCount  int            `json:"regression_count,omitempty"`
	UpdatedAt        int64          `json:"updated_at"`
}

type AXObservation struct {
	Seq             int64            `json:"seq"`
	ID              string           `json:"id"`
	CreatedAt       int64            `json:"created_at"`
	AgentReport     AXAgentReport    `json:"agent_report"`
	GatewayContext  AXGatewayContext `json:"gateway_context"`
	SanitizedTraces AXTraceWindow    `json:"sanitized_traces"`
	OwnerTriage     AXOwnerTriage    `json:"owner_triage"`
}

type AXSubmitInput struct {
	RequestID           string
	Piggyback           bool
	SessionKey          string
	CallMeta            map[string]any
	ConvHandle          string
	Node                string
	ProtocolVersion     string
	ExpectedCatalogHash string
	CatalogState        string
	ObservedCatalogHash string
	ToolsListedAt       int64
	Kind                string
	Body                string
	Intent              string
	Workaround          string
	Expectation         string
	Hypothesis          string
}

type AXQueryFilter struct {
	Status        string
	SignatureHint string
	ClusterKey    string
	Actor         string
	WorkerID      string
	Limit         int
	BeforeSeq     int64
	IssueState    string
	IssueQuery    string
	ResolutionRef string
	Unlinked      bool
	Brief         bool
}

type AXSignatureSummary struct {
	Key            string `json:"key"`
	Count          int    `json:"count"`
	DistinctActors int    `json:"distinct_client_principals"`
	FirstSeenAt    int64  `json:"first_seen_at"`
	LastSeenAt     int64  `json:"last_seen_at"`
}

type AXObservationList struct {
	Total      int                  `json:"total"`
	Items      []AXObservation      `json:"items"`
	Clusters   []AXSignatureSummary `json:"clusters"`
	NextBefore int64                `json:"next_before,omitempty"`
}

type AXTriagePatch struct {
	Status        *string
	ClusterKey    *string
	LoopLevel     *string
	Scores        map[string]int
	Notes         *string
	ResolutionRef *string
}

func FormatAXObservationID(seq int64) string {
	if seq <= 0 {
		return ""
	}
	return fmt.Sprintf("AX-F%04d", seq)
}

func ParseAXObservationID(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	s = strings.TrimPrefix(s, "AX-F")
	if s == "" {
		return 0, errors.New("invalid AX observation ID")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("invalid AX observation ID")
	}
	return n, nil
}

func (s *Store) ensureAXObservationTable() error {
	_, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS ax_observations (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		send_key TEXT NOT NULL DEFAULT '',
		send_fingerprint TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		actor TEXT NOT NULL,
		worker_id TEXT NOT NULL DEFAULT '',
		identity_kind TEXT NOT NULL DEFAULT 'unresolved',
		product_version TEXT NOT NULL,
		catalog_state TEXT NOT NULL,
		signature_hint TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT 'unspecified',
		body TEXT NOT NULL,
		intent TEXT NOT NULL DEFAULT '',
		workaround TEXT NOT NULL DEFAULT '',
		expectation TEXT NOT NULL DEFAULT '',
		hypothesis TEXT NOT NULL DEFAULT '',
		redacted INTEGER NOT NULL DEFAULT 0,
		context_json TEXT NOT NULL DEFAULT '{}',
		traces_json TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL DEFAULT 'captured',
		cluster_key TEXT NOT NULL DEFAULT '',
		loop_level TEXT NOT NULL DEFAULT '',
		triage_json TEXT NOT NULL DEFAULT '{}',
		updated_at INTEGER NOT NULL
	);
	CREATE UNIQUE INDEX IF NOT EXISTS ax_obs_send_key ON ax_observations(send_key) WHERE send_key <> '';
	CREATE INDEX IF NOT EXISTS ax_obs_status_created ON ax_observations(status, created_at DESC);
	CREATE INDEX IF NOT EXISTS ax_obs_actor_created ON ax_observations(actor, created_at DESC);
	CREATE INDEX IF NOT EXISTS ax_obs_worker_created ON ax_observations(worker_id, created_at DESC);
	CREATE INDEX IF NOT EXISTS ax_obs_sig ON ax_observations(signature_hint, created_at DESC);`)
	return err
}

func normalizeAXKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "discovery", "comprehension", "operation", "failure", "recovery", "noise", "gap", "state", "constraint":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "unspecified"
	}
}

func normalizeAXStatus(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "captured", "clustered", "accepted", "deferred", "dismissed", "verified":
		return strings.ToLower(strings.TrimSpace(raw)), true
	default:
		return "", false
	}
}

func normalizeAXLoopLevel(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "loop1_fix", "loop2_simplify":
		return strings.ToLower(strings.TrimSpace(raw)), true
	default:
		return "", false
	}
}

var axPrivateKeyPattern = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
var axSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bmt_(?:adm|cli|mob)_[A-Za-z0-9_-]{8,}\b`),
	regexp.MustCompile(`\bch_[0-9a-fA-F]{12,64}\b`),
	regexp.MustCompile(`https://chatgpt\.com/c/[0-9a-fA-F-]{16,}`),
	regexp.MustCompile(`sidebar\.conversation\.c_[0-9a-fA-F]{8,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{12,}`),
}

func scrubAXUserText(raw string, maxRunes int) (cleaned string, redacted bool, err error) {
	s := strings.TrimSpace(strings.ToValidUTF8(raw, ""))
	if s == "" {
		return "", false, nil
	}
	if axPrivateKeyPattern.MatchString(s) {
		return "", false, WithEffect(errors.New("反馈文本包含私钥块，已拒绝保存；请移除密钥后重试"), EffectNone)
	}
	for _, re := range axSecretPatterns {
		if re.MatchString(s) {
			s = re.ReplaceAllString(s, "[REDACTED]")
			redacted = true
		}
	}
	if utf8.RuneCountInString(s) > maxRunes {
		r := []rune(s)
		s = string(r[:maxRunes]) + "…"
	}
	return s, redacted, nil
}

func (s *Store) lockAX(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.Collab.mu.Lock()
	if s.Collab.axSem == nil {
		s.Collab.axSem = make(chan struct{}, 1)
	}
	sem := s.Collab.axSem
	s.Collab.mu.Unlock()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, WithEffect(ctx.Err(), EffectNone)
	}
}

func (s *Store) validObservedCapabilityContext(ctx context.Context, capName string) (string, error) {
	c := normalizeAXCapability(capName)
	if strings.HasPrefix(c, "mcp-") {
		if s.DB == nil {
			return "unknown", nil
		}
		srv := strings.TrimPrefix(c, "mcp-")
		var cnt int
		err := s.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM mcp_servers WHERE name=?`, srv).Scan(&cnt)
		if err != nil {
			if ctx.Err() != nil {
				return "", WithEffect(ctx.Err(), EffectNone)
			}
			return "unknown", nil
		}
		if cnt > 0 {
			return c, nil
		}
		return "unknown", nil
	}
	return c, nil
}

func (s *Store) validObservedNodeContext(ctx context.Context, node string) (string, error) {
	n := strings.TrimSpace(node)
	if n == "" || n == "local" {
		return "local", nil
	}
	base, _, _ := strings.Cut(n, "/")
	if !validName.MatchString(base) || s.DB == nil {
		return "(invalid)", nil
	}
	var cnt int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(1) FROM nodes WHERE name=?`, base).Scan(&cnt)
	if err != nil {
		if ctx.Err() != nil {
			return "", WithEffect(ctx.Err(), EffectNone)
		}
		return "(invalid)", nil
	}
	if cnt > 0 {
		return n, nil
	}
	return "(invalid)", nil
}

func (s *Store) extractAXTraceWindowContext(ctx context.Context, actor, workerID, connScope string, confirmed bool, now int64) (AXTraceWindow, error) {
	empty := AXTraceWindow{
		TrustLevel: "worker_metadata_window_not_complete_proof",
		WindowS:    0,
		Calls:      []AXTraceEntry{},
	}
	connScope = sanitizeSessionKey(connScope)
	if workerID == "" || (!confirmed && (connScope == "" || strings.HasPrefix(connScope, "mux_"))) {
		return empty, nil
	}
	windowMs := int64(600 * 1000)
	maxCalls := 5
	if !confirmed {
		windowMs = int64(60 * 1000)
		maxCalls = 3
	}

	rows := s.Routes.Snapshot()
	var matched []RouteCall
	for i := len(rows) - 1; i >= 0 && len(matched) < maxCalls; i-- {
		r := rows[i]
		if r.Actor != actor || r.workerID != workerID {
			continue
		}
		if !r.identityConfirmed && strings.HasPrefix(r.connScope, "mux_") {
			continue
		}
		if !confirmed && r.connScope != connScope {
			continue
		}
		if r.Started > now || now-r.Started > windowMs {
			continue
		}
		matched = append(matched, r)
	}
	calls := make([]AXTraceEntry, 0, len(matched))
	for i := len(matched) - 1; i >= 0; i-- {
		r := matched[i]
		var exitCopy *int
		if r.ExitCode != nil {
			v := *r.ExitCode
			exitCopy = &v
		}
		var waitedCopy *int64
		if r.WaitedMs != nil {
			v := *r.WaitedMs
			waitedCopy = &v
		}
		ec := r.errClass
		if ec == "" {
			switch {
			case r.Phase == "failed":
				ec = "internal"
			case r.ExitCode != nil && *r.ExitCode != 0:
				ec = "exec_nonzero"
			default:
				ec = "ok"
			}
		} else {
			ec = NormalizeAXErrClass(ec)
		}
		var retState string
		switch r.ReturnState {
		case "starting", "running", "waiting_for_human", "succeeded", "failed", "cancelled", "lost", "timed_out":
			retState = r.ReturnState
		}
		phase := "returned"
		switch r.Phase {
		case "received", "routed", "returned", "failed":
			phase = r.Phase
		}
		obsCap, cErr := s.validObservedCapabilityContext(ctx, r.capability)
		if cErr != nil {
			return AXTraceWindow{}, cErr
		}
		obsNode, nErr := s.validObservedNodeContext(ctx, r.Node)
		if nErr != nil {
			return AXTraceWindow{}, nErr
		}
		calls = append(calls, AXTraceEntry{
			OffsetMs:    r.Started - now,
			Tool:        normalizeAXTool(r.Tool),
			Capability:  obsCap,
			Operation:   normalizeAXOperation(r.operation),
			Node:        obsNode,
			Phase:       phase,
			ReturnState: retState,
			ExitCode:    exitCopy,
			ErrClass:    ec,
			WaitedMs:    waitedCopy,
		})
	}
	return AXTraceWindow{
		TrustLevel: "worker_metadata_window_not_complete_proof",
		WindowS:    int(windowMs / 1000),
		Calls:      calls,
	}, nil
}

func computeAXSignatureHint(catalogState string, traces []AXTraceEntry) string {
	cs := strings.TrimSpace(catalogState)
	switch cs {
	case "bridge_match", "bridge_mismatch", "observed", "unobserved":
	default:
		cs = "unobserved"
	}
	for i := len(traces) - 1; i >= 0; i-- {
		c := traces[i]
		if c.ErrClass != "" && c.ErrClass != "ok" {
			capOp := c.Capability
			if c.Operation != "" {
				if capOp != "" {
					capOp += "/" + c.Operation
				} else {
					capOp = c.Operation
				}
			}
			if capOp == "" {
				capOp = "-"
			}
			return fmt.Sprintf("%s:%s:%s:%s", cs, c.Tool, capOp, c.ErrClass)
		}
	}
	return cs + ":manual_report"
}

const axSelectCols = `seq, created_at, actor, worker_id, identity_kind, product_version, catalog_state,
	signature_hint, kind, body, intent, workaround, expectation, hypothesis, redacted,
	context_json, traces_json, status, cluster_key, loop_level, triage_json, updated_at`

func scanAXObservation(row interface{ Scan(...any) error }) (AXObservation, error) {
	var o AXObservation
	var redactedInt int
	var ctxJSON, tracesJSON, triageJSON string
	var actor, workerID, idKind, prodVer, catState string
	err := row.Scan(
		&o.Seq, &o.CreatedAt, &actor, &workerID, &idKind, &prodVer, &catState,
		&o.OwnerTriage.SignatureHint, &o.AgentReport.Kind, &o.AgentReport.Body,
		&o.AgentReport.Intent, &o.AgentReport.Workaround, &o.AgentReport.Expectation, &o.AgentReport.Hypothesis,
		&redactedInt, &ctxJSON, &tracesJSON,
		&o.OwnerTriage.Status, &o.OwnerTriage.ClusterKey, &o.OwnerTriage.LoopLevel, &triageJSON, &o.OwnerTriage.UpdatedAt,
	)
	if err != nil {
		return AXObservation{}, err
	}
	o.ID = FormatAXObservationID(o.Seq)
	o.AgentReport.TrustLevel = "subjective_unverified"
	o.AgentReport.Redacted = redactedInt != 0
	_ = json.Unmarshal([]byte(ctxJSON), &o.GatewayContext)
	o.GatewayContext.TrustLevel = "gateway_observed_partial"
	o.GatewayContext.Actor = actor
	o.GatewayContext.WorkerID = workerID
	o.GatewayContext.IdentityKind = idKind
	o.GatewayContext.ProductVersion = prodVer
	o.GatewayContext.CatalogState = catState

	_ = json.Unmarshal([]byte(tracesJSON), &o.SanitizedTraces)
	o.SanitizedTraces.TrustLevel = "worker_metadata_window_not_complete_proof"
	if o.SanitizedTraces.Calls == nil {
		o.SanitizedTraces.Calls = []AXTraceEntry{}
	}

	var triageExtra struct {
		Scores           map[string]int `json:"scores,omitempty"`
		Notes            string         `json:"notes,omitempty"`
		ResolutionRef    string         `json:"resolution_ref,omitempty"`
		VerifiedRelease  string         `json:"verified_release,omitempty"`
		RegressedFromRef string         `json:"regressed_from_ref,omitempty"`
		RegressionCount  int            `json:"regression_count,omitempty"`
	}
	_ = json.Unmarshal([]byte(triageJSON), &triageExtra)
	o.OwnerTriage.Scores = triageExtra.Scores
	o.OwnerTriage.Notes = triageExtra.Notes
	o.OwnerTriage.ResolutionRef = triageExtra.ResolutionRef
	o.OwnerTriage.VerifiedRelease = triageExtra.VerifiedRelease
	o.OwnerTriage.RegressedFromRef = triageExtra.RegressedFromRef
	o.OwnerTriage.RegressionCount = triageExtra.RegressionCount
	return o, nil
}

func (s *Store) RecordAXObservation(p Principal, in AXSubmitInput) (AXObservation, bool, error) {
	return s.RecordAXObservationContext(context.Background(), p, in)
}

func (s *Store) RecordAXObservationContext(ctx context.Context, p Principal, in AXSubmitInput) (AXObservation, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}
	if s == nil || s.DB == nil || p.Delegated {
		return AXObservation{}, false, WithEffect(ErrDenied, EffectNone)
	}
	fresh, err := s.CurrentPrincipalContext(ctx, p)
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}
	actor := strings.TrimSpace(fresh.Name)
	if fresh.Admin {
		actor = "owner"
	}
	if actor == "" {
		return AXObservation{}, false, WithEffect(ErrDenied, EffectNone)
	}

	reqID, err := normalizeRequestID(in.RequestID)
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}

	body, rBody, err := scrubAXUserText(in.Body, 1000)
	if err != nil {
		return AXObservation{}, false, err
	}
	if body == "" {
		return AXObservation{}, false, WithEffect(errors.New("请提供至少一句话描述实际遇到的体验摩擦（body）"), EffectNone)
	}
	intent, r1, err := scrubAXUserText(in.Intent, 240)
	if err != nil {
		return AXObservation{}, false, err
	}
	workaround, r2, err := scrubAXUserText(in.Workaround, 240)
	if err != nil {
		return AXObservation{}, false, err
	}
	expectation, r3, err := scrubAXUserText(in.Expectation, 240)
	if err != nil {
		return AXObservation{}, false, err
	}
	hypothesis, r4, err := scrubAXUserText(in.Hypothesis, 240)
	if err != nil {
		return AXObservation{}, false, err
	}
	redacted := rBody || r1 || r2 || r3 || r4
	kind := normalizeAXKind(in.Kind)

	var workerID, identityKind, lifecycle string
	var handleConfirmed, explicitCwdSet, confirmed bool
	if fresh.Admin {
		identityKind = "owner"
	} else {
		res, rErr := s.resolveCollabIdentityWithFresh(fresh, CollabReadOnlyIdentityInput{
			SessionKey: in.SessionKey,
			CallMeta:   in.CallMeta,
			ConvHandle: in.ConvHandle,
		})
		if rErr == nil && res.State == "resolved" {
			workerID = res.Worker.ID
			identityKind = res.Worker.IdentityKind
			handleConfirmed = res.Worker.HandleConfirmed
			lifecycle = res.Worker.Lifecycle
			explicitCwdSet = res.Worker.ExplicitCwd
			confirmed = res.Confirmed
		} else {
			identityKind = "unresolved"
		}
	}

	now := time.Now().UnixMilli()
	traces, err := s.extractAXTraceWindowContext(ctx, actor, workerID, in.SessionKey, confirmed, now)
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}
	obsInputNode, err := s.validObservedNodeContext(ctx, in.Node)
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}

	catState := in.CatalogState
	obsHash := in.ObservedCatalogHash
	listedAt := in.ToolsListedAt
	if catState == "" && !fresh.Admin {
		mcpObs := s.MCP.Get(actor)
		obsHash = mcpObs.CatalogHash
		listedAt = mcpObs.ToolsListedAt
		switch {
		case obsHash == "":
			catState = "unobserved"
		case in.ExpectedCatalogHash != "" && obsHash == in.ExpectedCatalogHash:
			catState = "bridge_match"
		case in.ExpectedCatalogHash != "":
			catState = "bridge_mismatch"
		default:
			catState = "observed"
		}
	}
	if catState == "" {
		catState = "unobserved"
	}
	protoVer := strings.TrimSpace(in.ProtocolVersion)
	if protoVer == "" {
		protoVer = "1.0"
	}

	gwCtx := AXGatewayContext{
		TrustLevel:          "gateway_observed_partial",
		ProductVersion:      Version,
		ProtocolVersion:     protoVer,
		Actor:               actor,
		WorkerID:            workerID,
		IdentityKind:        identityKind,
		HandleConfirmed:     handleConfirmed,
		Lifecycle:           lifecycle,
		Node:                obsInputNode,
		ExplicitCwdSet:      explicitCwdSet,
		CatalogState:        catState,
		ExpectedCatalogHash: strings.TrimSpace(in.ExpectedCatalogHash),
		ObservedCatalogHash: strings.TrimSpace(obsHash),
		ToolsListedAt:       listedAt,
	}
	sigHint := computeAXSignatureHint(catState, traces.Calls)
	ctxRaw, _ := json.Marshal(gwCtx)
	tracesRaw, _ := json.Marshal(traces)

	sendKey, fingerprint := "", ""
	if reqID != "" {
		ns := "ax_submit"
		if in.Piggyback {
			ns = "ax_piggyback"
		}
		sendKey = InvocationFingerprint([]string{ns, actor, workerID, reqID})
		fingerprint = InvocationFingerprint([]string{kind, body, intent, workaround, expectation, hypothesis})
	}

	unlock, err := s.lockAX(ctx)
	if err != nil {
		return AXObservation{}, false, err
	}
	defer unlock()

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}
	defer tx.Rollback()

	if sendKey != "" {
		var oldFP string
		var existingSeq int64
		err := tx.QueryRowContext(ctx, `SELECT seq, send_fingerprint FROM ax_observations WHERE send_key=?`, sendKey).Scan(&existingSeq, &oldFP)
		if err == nil {
			if oldFP != fingerprint {
				return AXObservation{}, false, WithEffect(ErrRequestConflict, EffectNone)
			}
			obs, sErr := scanAXObservation(tx.QueryRowContext(ctx, `SELECT `+axSelectCols+` FROM ax_observations WHERE seq=?`, existingSeq))
			if sErr != nil {
				return AXObservation{}, false, WithEffect(sErr, EffectNone)
			}
			return obs, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return AXObservation{}, false, WithEffect(err, EffectNone)
		}
	}

	if !fresh.Admin {
		if workerID != "" {
			var cntMin, cntDay int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations WHERE worker_id=? AND created_at>?`, workerID, now-60*1000).Scan(&cntMin); err != nil {
				return AXObservation{}, false, WithEffect(err, EffectNone)
			}
			if cntMin >= AXWorkerPerMinuteLimit {
				return AXObservation{}, false, WithEffect(ErrAXRateLimited, EffectNone)
			}
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations WHERE worker_id=? AND created_at>?`, workerID, now-(24*time.Hour).Milliseconds()).Scan(&cntDay); err != nil {
				return AXObservation{}, false, WithEffect(err, EffectNone)
			}
			if cntDay >= AXWorkerPerDayLimit {
				return AXObservation{}, false, WithEffect(ErrAXRateLimited, EffectNone)
			}
		}
		var actMin, actHour int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations WHERE actor=? AND created_at>?`, actor, now-60*1000).Scan(&actMin); err != nil {
			return AXObservation{}, false, WithEffect(err, EffectNone)
		}
		if actMin >= AXActorPerMinuteLimit {
			return AXObservation{}, false, WithEffect(ErrAXRateLimited, EffectNone)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations WHERE actor=? AND created_at>?`, actor, now-time.Hour.Milliseconds()).Scan(&actHour); err != nil {
			return AXObservation{}, false, WithEffect(err, EffectNone)
		}
		if actHour >= AXActorPerHourLimit {
			return AXObservation{}, false, WithEffect(ErrAXRateLimited, EffectNone)
		}
	}

	var total int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations`).Scan(&total); err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}
	if total >= AXObservationHardCap {
		need := total - AXObservationHardCap + 1
		if _, err := tx.ExecContext(ctx, `DELETE FROM ax_observations WHERE seq IN (
			SELECT seq FROM ax_observations
			WHERE status IN ('dismissed', 'verified') AND COALESCE(json_extract(triage_json,'$.resolution_ref'),'')='' AND updated_at <= ?
			ORDER BY seq ASC LIMIT ?
		)`, now-AXDismissedRetention.Milliseconds(), need); err != nil {
			return AXObservation{}, false, WithEffect(err, EffectNone)
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations`).Scan(&total); err != nil {
			return AXObservation{}, false, WithEffect(err, EffectNone)
		}
		if total >= AXObservationHardCap {
			need = total - AXObservationHardCap + 1
			if _, err := tx.ExecContext(ctx, `DELETE FROM ax_observations WHERE seq IN (
				SELECT seq FROM ax_observations
				WHERE status = 'captured' AND created_at <= ?
				ORDER BY seq ASC LIMIT ?
			)`, now-AXUnclusteredCapturedLifetime.Milliseconds(), need); err != nil {
				return AXObservation{}, false, WithEffect(err, EffectNone)
			}
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM ax_observations`).Scan(&total); err != nil {
				return AXObservation{}, false, WithEffect(err, EffectNone)
			}
		}
		if total >= AXObservationHardCap {
			return AXObservation{}, false, WithEffect(ErrCapacity, EffectNone)
		}
	}

	redactedInt := 0
	if redacted {
		redactedInt = 1
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO ax_observations(
		send_key, send_fingerprint, created_at, actor, worker_id, identity_kind,
		product_version, catalog_state, signature_hint, kind, body, intent, workaround,
		expectation, hypothesis, redacted, context_json, traces_json, status, updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'captured',?)`,
		sendKey, fingerprint, now, actor, workerID, identityKind,
		Version, catState, sigHint, kind, body, intent, workaround,
		expectation, hypothesis, redactedInt, string(ctxRaw), string(tracesRaw), now,
	)
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectNone)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return AXObservation{}, false, WithEffect(err, EffectUnknown)
	}
	if err := tx.Commit(); err != nil {
		return AXObservation{}, false, WithEffect(err, EffectUnknown)
	}

	return AXObservation{
		Seq:       seq,
		ID:        FormatAXObservationID(seq),
		CreatedAt: now,
		AgentReport: AXAgentReport{
			TrustLevel:  "subjective_unverified",
			Kind:        kind,
			Body:        body,
			Intent:      intent,
			Workaround:  workaround,
			Expectation: expectation,
			Hypothesis:  hypothesis,
			Redacted:    redacted,
		},
		GatewayContext:  gwCtx,
		SanitizedTraces: traces,
		OwnerTriage: AXOwnerTriage{
			Status:        "captured",
			SignatureHint: sigHint,
			UpdatedAt:     now,
		},
	}, false, nil
}

func (s *Store) SweepAXObservations(now int64) {
	if s == nil || s.DB == nil {
		return
	}
	unlock, err := s.lockAX(context.Background())
	if err != nil {
		return
	}
	defer unlock()
	_, _ = s.DB.Exec(`DELETE FROM ax_observations WHERE status IN ('dismissed', 'verified') AND updated_at <= ?`, now-AXDismissedRetention.Milliseconds())
	_, _ = s.DB.Exec(`DELETE FROM ax_observations WHERE status = 'captured' AND created_at <= ?`, now-AXUnclusteredCapturedLifetime.Milliseconds())
}

func buildAXWhere(f AXQueryFilter) (string, []any) {
	var conds []string
	var args []any
	if f.Unlinked {
		conds = append(conds, "COALESCE(json_extract(triage_json,'$.resolution_ref'),'')=''")
	}
	if f.ResolutionRef != "" {
		conds = append(conds, "json_extract(triage_json,'$.resolution_ref')=?")
		args = append(args, f.ResolutionRef)
	}
	switch f.IssueState {
	case "open":
		conds = append(conds, "status NOT IN ('dismissed','verified')")
	case "closed":
		conds = append(conds, "status IN ('dismissed','verified')")
	}
	if f.IssueQuery != "" {
		conds = append(conds, "instr(lower(body||' '||signature_hint||' '||kind||' '||worker_id||' '||actor||' '||identity_kind),lower(?))>0")
		args = append(args, strings.TrimSpace(f.IssueQuery))
	}
	if st := strings.TrimSpace(f.Status); st != "" {
		conds = append(conds, "status = ?")
		args = append(args, st)
	}
	if sig := strings.TrimSpace(f.SignatureHint); sig != "" {
		conds = append(conds, "signature_hint = ?")
		args = append(args, sig)
	}
	if ck := strings.TrimSpace(f.ClusterKey); ck != "" {
		conds = append(conds, "cluster_key = ?")
		args = append(args, ck)
	}
	if ac := strings.TrimSpace(f.Actor); ac != "" {
		conds = append(conds, "actor = ?")
		args = append(args, ac)
	}
	if wid := strings.TrimSpace(f.WorkerID); wid != "" {
		conds = append(conds, "worker_id = ?")
		args = append(args, wid)
	}
	if f.BeforeSeq > 0 {
		conds = append(conds, "seq < ?")
		args = append(args, f.BeforeSeq)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func (s *Store) ListAXObservations(viewer Principal, f AXQueryFilter) (AXObservationList, error) {
	if s == nil || s.DB == nil || !viewer.Admin || viewer.Delegated {
		return AXObservationList{}, WithEffect(ErrDenied, EffectNone)
	}
	limit := f.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	where, args := buildAXWhere(f)

	var total int
	if err := s.DB.QueryRow(`SELECT COUNT(1) FROM ax_observations`+where, args...).Scan(&total); err != nil {
		return AXObservationList{}, err
	}

	qArgs := append(append([]any{}, args...), limit+1)
	rows, err := s.DB.Query(`SELECT `+axSelectCols+` FROM ax_observations`+where+` ORDER BY seq DESC LIMIT ?`, qArgs...)
	if err != nil {
		return AXObservationList{}, err
	}
	items := []AXObservation{}
	for rows.Next() {
		obs, sErr := scanAXObservation(rows)
		if sErr != nil {
			rows.Close()
			return AXObservationList{}, sErr
		}
		if f.Brief {
			obs.AgentReport.Body = truncateCollabLine(obs.AgentReport.Body, 180)
			obs.SanitizedTraces.Calls = nil
		}
		items = append(items, obs)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return AXObservationList{}, rErr
	}
	rows.Close()

	var nextBefore int64
	if len(items) > limit {
		items = items[:limit]
		nextBefore = items[len(items)-1].Seq
	}

	cRows, err := s.DB.Query(`SELECT CASE WHEN cluster_key <> '' THEN cluster_key ELSE signature_hint END AS k,
		COUNT(1), COUNT(DISTINCT actor), MIN(created_at), MAX(created_at)
		FROM ax_observations`+where+` GROUP BY k ORDER BY COUNT(1) DESC, MAX(created_at) DESC LIMIT 25`, args...)
	if err != nil {
		return AXObservationList{}, err
	}
	clusters := []AXSignatureSummary{}
	for cRows.Next() {
		var cs AXSignatureSummary
		if sErr := cRows.Scan(&cs.Key, &cs.Count, &cs.DistinctActors, &cs.FirstSeenAt, &cs.LastSeenAt); sErr != nil {
			cRows.Close()
			return AXObservationList{}, sErr
		}
		clusters = append(clusters, cs)
	}
	cRows.Close()

	return AXObservationList{
		Total:      total,
		Items:      items,
		Clusters:   clusters,
		NextBefore: nextBefore,
	}, nil
}

func (s *Store) UpdateAXObservationTriage(viewer Principal, id string, patch AXTriagePatch) (AXObservation, error) {
	if s == nil || s.DB == nil || !viewer.Admin || viewer.Delegated {
		return AXObservation{}, WithEffect(ErrDenied, EffectNone)
	}
	seq, err := ParseAXObservationID(id)
	if err != nil {
		return AXObservation{}, WithEffect(err, EffectNone)
	}

	unlock, err := s.lockAX(context.Background())
	if err != nil {
		return AXObservation{}, err
	}
	defer unlock()
	return s.updateAXObservationTriageLocked(context.Background(), seq, patch)
}

func (s *Store) updateAXObservationTriageLocked(ctx context.Context, seq int64, patch AXTriagePatch) (AXObservation, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return AXObservation{}, err
	}
	defer tx.Rollback()
	cur, err := scanAXObservation(tx.QueryRowContext(ctx, `SELECT `+axSelectCols+` FROM ax_observations WHERE seq=?`, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return AXObservation{}, ErrNotFound
	}
	if err != nil {
		return AXObservation{}, err
	}

	status := cur.OwnerTriage.Status
	if patch.Status != nil {
		st, ok := normalizeAXStatus(*patch.Status)
		if !ok {
			return AXObservation{}, WithEffect(errors.New("无效的归并状态"), EffectNone)
		}
		status = st
	}
	clusterKey := cur.OwnerTriage.ClusterKey
	if patch.ClusterKey != nil {
		clusterKey = truncateCollabLine(*patch.ClusterKey, 80)
	}
	loopLevel := cur.OwnerTriage.LoopLevel
	if patch.LoopLevel != nil {
		ll, ok := normalizeAXLoopLevel(*patch.LoopLevel)
		if !ok {
			return AXObservation{}, WithEffect(errors.New("无效的循环层级（支持 '' | loop1_fix | loop2_simplify）"), EffectNone)
		}
		loopLevel = ll
	}
	scores := cur.OwnerTriage.Scores
	if patch.Scores != nil {
		cleanScores := make(map[string]int, len(patch.Scores))
		for k, v := range patch.Scores {
			key := strings.ToLower(strings.TrimSpace(k))
			switch key {
			case "frequency", "impact", "generality", "cost", "verifiability":
				if v < 1 || v > 5 {
					return AXObservation{}, WithEffect(errors.New("评估分值须在 1..5 之间"), EffectNone)
				}
				cleanScores[key] = v
			default:
				return AXObservation{}, WithEffect(errors.New("无效的评估维度（支持 frequency|impact|generality|cost|verifiability）"), EffectNone)
			}
		}
		scores = cleanScores
	}
	notes := cur.OwnerTriage.Notes
	if patch.Notes != nil {
		notes = truncateCollabLine(*patch.Notes, 500)
	}
	resRef := cur.OwnerTriage.ResolutionRef
	if patch.ResolutionRef != nil {
		resRef = truncateCollabLine(*patch.ResolutionRef, 120)
	}

	verifiedRelease := cur.OwnerTriage.VerifiedRelease
	if status == "verified" && (cur.OwnerTriage.Status != status || resRef != cur.OwnerTriage.ResolutionRef ||
		notes != cur.OwnerTriage.Notes || (patch.Status != nil && verifiedRelease == "")) {
		verifiedRelease, err = verifyAXRetest(ctx, tx, cur, resRef, notes)
		if err != nil {
			return AXObservation{}, err
		}
	}
	scoreJSON, err := json.Marshal(scores)
	if err != nil {
		return AXObservation{}, err
	}
	out, err := scanAXObservation(tx.QueryRowContext(ctx, `UPDATE ax_observations
		SET status=?, cluster_key=?, loop_level=?, updated_at=?,
			triage_json=json_set(triage_json, '$.scores', json(?), '$.notes', ?, '$.resolution_ref', ?, '$.verified_release', ?)
		WHERE seq=? RETURNING `+axSelectCols, status, clusterKey, loopLevel, time.Now().UnixMilli(),
		string(scoreJSON), notes, resRef, verifiedRelease, seq))
	if err != nil {
		return AXObservation{}, err
	}
	return out, tx.Commit()
}

func verifyAXRetest(ctx context.Context, tx *sql.Tx, cur AXObservation, ref, notes string) (string, error) {
	receipt, result, _ := strings.Cut(notes, " ")
	seq, err := ParseAXObservationID(receipt)
	if err != nil || !strings.HasPrefix(strings.ToUpper(receipt), "AX-F") || seq <= cur.Seq || strings.TrimSpace(result) == "" {
		return "", issueError("请在复验备注中填写新的 AX 回执编号和结论，例如 AX-F0123 同场景复测通过")
	}
	issue, err := scanMemoRow(tx.QueryRowContext(ctx, `SELECT `+memoSelectCols+` FROM memos WHERE id=?`, ref))
	if errors.Is(err, sql.ErrNoRows) {
		return "", issueError("复验需要关联已完成的 Issue")
	}
	if err != nil {
		return "", err
	}
	if issue.ClosedAt <= 0 || issue.Issue.CloseReason == "not_planned" || issue.Issue.CloseReason == "duplicate" {
		return "", issueError("复验需要关联已完成的 Issue")
	}
	release := issue.Issue.ReleaseTag
	if issue.Issue.FixCommit != "" && (!issueVersion.MatchString(release) || !issueSHA.MatchString(issue.Issue.ReleaseCommit)) {
		return "", issueError("代码事项须先记录正式发布")
	}
	proof, err := scanAXObservation(tx.QueryRowContext(ctx, `SELECT `+axSelectCols+` FROM ax_observations WHERE seq=?`, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return "", issueError("找不到对应的现场复验回执")
	}
	if err != nil {
		return "", err
	}
	if proof.GatewayContext.IdentityKind == "auto_andon" || (proof.OwnerTriage.ResolutionRef != "" && proof.OwnerTriage.ResolutionRef != ref) {
		return "", issueError("请选择为当前 Issue 采集的现场复验回执")
	}
	version := "v" + proof.GatewayContext.ProductVersion
	if release != "" && version != release {
		return "", issueError("现场复验回执的网关版本与 Issue 正式发布版本不一致")
	}
	node := issue.Node
	if node == "" {
		node = cur.GatewayContext.Node
	}
	since := max(issue.ClosedAt, cur.OwnerTriage.UpdatedAt)
	for _, call := range proof.SanitizedTraces.Calls {
		if proof.CreatedAt+call.OffsetMs < since || call.Phase != "returned" || call.ErrClass != "ok" ||
			(call.ReturnState != "" && call.ReturnState != "succeeded") ||
			(call.ExitCode != nil && *call.ExitCode != 0) || (node != "" && node != call.Node) {
			continue
		}
		if len(cur.SanitizedTraces.Calls) == 0 || slices.ContainsFunc(cur.SanitizedTraces.Calls, func(original AXTraceEntry) bool {
			return original.Tool == call.Tool && original.Capability == call.Capability && original.Operation == call.Operation
		}) {
			if proof.OwnerTriage.ResolutionRef == "" {
				if _, err := tx.ExecContext(ctx, `UPDATE ax_observations SET status='clustered',
					triage_json=json_set(triage_json, '$.resolution_ref', ?), updated_at=? WHERE seq=?`,
					ref, time.Now().UnixMilli(), seq); err != nil {
					return "", err
				}
			}
			return version, nil
		}
	}
	return "", issueError("回执中没有关单后同场景的成功调用轨迹")
}

// PromoteAXObservation links an owner-reviewed requirement to the existing memo
// store. Raw feedback and traces remain owner-only; only explicit reviewed
// title/body are copied. The stable request key permits recovery after a
// successful memo insert but a failed observation update.
func (s *Store) PromoteAXObservation(ctx context.Context, viewer Principal, id string, in MemoAddInput) (AXObservation, Memo, bool, error) {
	if s == nil || s.DB == nil || !viewer.IsOwner() {
		return AXObservation{}, Memo{}, false, WithEffect(ErrDenied, EffectNone)
	}
	seq, err := ParseAXObservationID(id)
	if err != nil {
		return AXObservation{}, Memo{}, false, WithEffect(err, EffectNone)
	}
	unlock, err := s.lockAX(ctx)
	if err != nil {
		return AXObservation{}, Memo{}, false, err
	}
	defer unlock()
	cur, err := scanAXObservation(s.DB.QueryRowContext(ctx, `SELECT `+axSelectCols+` FROM ax_observations WHERE seq=?`, seq))
	if errors.Is(err, sql.ErrNoRows) {
		return AXObservation{}, Memo{}, false, WithEffect(ErrNotFound, EffectNone)
	}
	if err != nil {
		return AXObservation{}, Memo{}, false, err
	}
	if ref := cur.OwnerTriage.ResolutionRef; ref != "" {
		if !strings.HasPrefix(ref, "mm_") {
			return cur, Memo{}, false, WithEffect(errors.New("observation already has a resolution reference"), EffectNone)
		}
		m, err := s.GetMemoContext(ctx, viewer, ref)
		return cur, m, true, err
	}
	switch cur.OwnerTriage.Status {
	case "dismissed", "verified":
		return cur, Memo{}, false, WithEffect(errors.New("reopen observation before promoting"), EffectNone)
	}
	// Do not carry author identity, raw observation content or device scope
	// into the requirement implicitly. The owner selects its scope.
	m, reused, err := s.AddMemoContext(ctx, viewer, MemoAddInput{
		RequestID: "ax-promote:" + cur.ID,
		Kind:      "followup", Title: in.Title,
		Body:      "AX: " + cur.ID + "\n" + in.Body,
		Workspace: in.Workspace, Node: in.Node, Cwd: in.Cwd,
	})
	if err != nil {
		return cur, Memo{}, false, err
	}
	status, ref := "accepted", m.ID
	updated, err := s.updateAXObservationTriageLocked(ctx, seq, AXTriagePatch{Status: &status, ResolutionRef: &ref})
	if err != nil {
		// A memo may already exist. Retry the same reviewed input; do not
		// assert no effect after a successful insert.
		return cur, m, reused, WithEffect(err, EffectUnknown)
	}
	return updated, m, reused, nil
}

func (s *Store) ExportAXObservationsMarkdown(viewer Principal, f AXQueryFilter) (string, error) {
	list, err := s.ListAXObservations(viewer, f)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("# AX Observation 导出摘要\n\n")
	b.WriteString("> 注意：自动脱敏仅覆盖已知凭证格式，不能保证自由文本零敏感信息；归档进版本库前须经人工审阅。\n\n")
	for _, o := range list.Items {
		fmt.Fprintf(&b, "## %s · [%s] %s\n", o.ID, o.OwnerTriage.Status, o.AgentReport.Kind)
		fmt.Fprintf(&b, "- **网关局部观测** (`%s`): version=`%s` client=`%s` worker=`%s` identity=`%s` catalog=`%s`\n",
			o.GatewayContext.TrustLevel, o.GatewayContext.ProductVersion, o.GatewayContext.Actor,
			o.GatewayContext.WorkerID, o.GatewayContext.IdentityKind, o.GatewayContext.CatalogState)
		fmt.Fprintf(&b, "- **AI 主观陈述** (`%s`): %s\n", o.AgentReport.TrustLevel, o.AgentReport.Body)
		if o.AgentReport.Intent != "" {
			fmt.Fprintf(&b, "- **原始意图**: %s\n", o.AgentReport.Intent)
		}
		if o.AgentReport.Workaround != "" {
			fmt.Fprintf(&b, "- **替代路径**: %s\n", o.AgentReport.Workaround)
		}
		if o.AgentReport.Expectation != "" {
			fmt.Fprintf(&b, "- **期望行为**: %s\n", o.AgentReport.Expectation)
		}
		if o.AgentReport.Hypothesis != "" {
			fmt.Fprintf(&b, "- **原因推测（未验证）**: %s\n", o.AgentReport.Hypothesis)
		}
		fmt.Fprintf(&b, "- **局部轨迹线索** (`%s`, %ds): %d 条调用\n",
			o.SanitizedTraces.TrustLevel, o.SanitizedTraces.WindowS, len(o.SanitizedTraces.Calls))
		if o.OwnerTriage.ClusterKey != "" || o.OwnerTriage.LoopLevel != "" || o.OwnerTriage.Notes != "" {
			fmt.Fprintf(&b, "- **归并结论**: cluster=`%s` loop=`%s` ref=`%s` %s\n",
				o.OwnerTriage.ClusterKey, o.OwnerTriage.LoopLevel, o.OwnerTriage.ResolutionRef, o.OwnerTriage.Notes)
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}
