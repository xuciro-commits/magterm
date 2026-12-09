package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// AndonSignal is emitted by a deterministic domain detector when an observed
// sequence of normalized RouteFinishEvents exhibits a real friction/recovery pattern.
type AndonSignal struct {
	Domain        string
	SignatureHint string
	Kind          string
	Summary       string
	CostBytes     int64
	DurationUs    int64
	HighImpact    bool
	Traces        []AXTraceEntry
}

// AndonDetector evaluates the latest completed call against the bounded
// per-scope history window starting after the last consumed event sequence for
// this domain (preventing overlapping-window double counting).
type AndonDetector func(ev RouteFinishEvent, unconsumed []RouteFinishEvent) *AndonSignal

// AutoAndonConfig tunes bounded memory, batching, and surfacing thresholds.
type AutoAndonConfig struct {
	MaxScopes         int
	MaxEventsPerScope int
	MaxBuckets        int
	MaxPendingFlush   int
	BatchSize         int
	MaxFlushRetries   int
	SurfaceThreshold  int
	Cooldown          time.Duration
	Now               func() time.Time
}

func defaultAutoAndonConfig(cfg AutoAndonConfig) AutoAndonConfig {
	if cfg.MaxScopes <= 0 {
		cfg.MaxScopes = 256
	}
	if cfg.MaxEventsPerScope <= 0 {
		cfg.MaxEventsPerScope = 16
	}
	if cfg.MaxBuckets <= 0 {
		cfg.MaxBuckets = 256
	}
	if cfg.MaxPendingFlush <= 0 {
		cfg.MaxPendingFlush = 64
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 8
	}
	if cfg.MaxFlushRetries <= 0 {
		cfg.MaxFlushRetries = 2
	}
	if cfg.SurfaceThreshold <= 0 {
		cfg.SurfaceThreshold = 2
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

// AutoAndonStats exposes operational counters for telemetry and regression tests.
type AutoAndonStats struct {
	ObservedEvents        uint64 `json:"observed_events"`
	SignalsDetected       uint64 `json:"signals_detected"`
	BucketsActive         int    `json:"buckets_active"`
	PendingFlush          int    `json:"pending_flush"`
	FlushSucceeded        uint64 `json:"flush_succeeded"`
	FlushFailed           uint64 `json:"flush_failed"`
	FlushRequeued         uint64 `json:"flush_requeued"`
	FlushDropped          uint64 `json:"flush_dropped"`
	DroppedBackpressure   uint64 `json:"dropped_backpressure"`
	DroppedBucketCapacity uint64 `json:"dropped_bucket_capacity"`
	EvictedUnsentDelta    uint64 `json:"evicted_unsent_delta"`
	DroppedRevoked        uint64 `json:"dropped_revoked"`
	CoverageGapUnknown    uint64 `json:"coverage_gap_unknown"`
}

type andonScopeKey struct {
	actor     string
	workerID  string
	connScope string
	node      string
}

type andonEventEntry struct {
	seq uint64
	ev  RouteFinishEvent
}

type andonScopeWindow struct {
	events          []andonEventEntry
	lastConsumedSeq map[string]uint64
	lastSeen        int64
}

type andonBucket struct {
	key            string // actor + "|" + node + "|" + domain + ":" + signature_hint
	sendKey        string // auto_andon:<actor>:<node>:<domain>:<signature_hint>
	domain         string
	signatureHint  string
	kind           string
	summary        string
	actor          string
	workerID       string
	node           string
	totalCount     int
	deltaCount     int
	deltaCostBytes int64
	deltaDurUs     int64
	highImpact     bool
	firstSeenAt    int64
	lastSeenAt     int64
	lastSurfacedAt int64
	observedDays   []int64
	traces         []AXTraceEntry
	queued         bool
	inFlight       bool
}

type andonFlushItem struct {
	bucketKey      string
	sendKey        string
	domain         string
	signatureHint  string
	kind           string
	summary        string
	actor          string
	workerID       string
	node           string
	deltaCount     int
	deltaCostBytes int64
	deltaDurUs     int64
	firstSeenAt    int64
	lastSeenAt     int64
	observedDays   []int64
	traces         []AXTraceEntry
	retries        int
}

type namedDetector struct {
	domain string
	fn     AndonDetector
}

// AutoAndon detects recurring agent-experience friction from normalized
// RouteFinishEvents using deterministic rules and bounded in-memory state,
// flushing surfaced per-(actor,node) deltas in fixed small batches into
// ax_observations. Zero idle sampling; zero per-call synchronous DB writes.
type AutoAndon struct {
	store *Store
	cfg   AutoAndonConfig

	mu        sync.Mutex
	nextSeq   uint64
	detectors []namedDetector
	scopes    map[andonScopeKey]*andonScopeWindow
	buckets   map[string]*andonBucket
	pending   []andonFlushItem
	closed    bool

	notifyCh chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}
	started  atomic.Bool

	observedEvents        atomic.Uint64
	signalsDetected       atomic.Uint64
	flushSucceeded        atomic.Uint64
	flushFailed           atomic.Uint64
	flushRequeued         atomic.Uint64
	flushDropped          atomic.Uint64
	droppedBackpressure   atomic.Uint64
	droppedBucketCapacity atomic.Uint64
	evictedUnsentDelta    atomic.Uint64
	droppedRevoked        atomic.Uint64
	coverageGapUnknown    atomic.Uint64
}

// NewAutoAndon constructs an AutoAndon instance with the 5 built-in detectors.
// Call Start() to enable event-driven async persistence, or FlushNow() in tests.
func NewAutoAndon(store *Store, cfg AutoAndonConfig) *AutoAndon {
	cfg = defaultAutoAndonConfig(cfg)
	a := &AutoAndon{
		store:    store,
		cfg:      cfg,
		scopes:   make(map[andonScopeKey]*andonScopeWindow, 32),
		buckets:  make(map[string]*andonBucket, 32),
		pending:  make([]andonFlushItem, 0, cfg.BatchSize),
		notifyCh: make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	a.RegisterDetector("tool_edit", detectToolEditFriction)
	a.RegisterDetector("long_poll", detectLongPollFriction)
	a.RegisterDetector("discovery", detectDiscoveryFriction)
	a.RegisterDetector("collab_flow", detectCollabFlowFriction)
	a.RegisterDetector("exec_chain", detectExecChainFriction)
	return a
}

// RegisterDetector registers a lightweight domain rule function.
// If the domain already exists, its detector function is replaced.
func (a *AutoAndon) RegisterDetector(domain string, fn AndonDetector) {
	domain = strings.TrimSpace(domain)
	if a == nil || domain == "" || fn == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.detectors {
		if a.detectors[i].domain == domain {
			a.detectors[i].fn = fn
			return
		}
	}
	a.detectors = append(a.detectors, namedDetector{domain: domain, fn: fn})
}

// Start launches the event-driven background flusher (zero idle wakeups)
// and reloads open auto_andon fingerprints from ax_observations for crash recovery.
func (a *AutoAndon) Start() {
	if a == nil || !a.started.CompareAndSwap(false, true) {
		return
	}
	a.reloadOpenBuckets()
	go a.flushLoop()
}

// Close stops the background flusher and synchronously drains pending items
// within a bounded timeout.
func (a *AutoAndon) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	a.mu.Unlock()

	if a.started.Load() {
		close(a.stopCh)
		<-a.doneCh
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	a.FlushNow(ctx)
}

// Stats returns a point-in-time snapshot of AutoAndon counters.
func (a *AutoAndon) Stats() AutoAndonStats {
	if a == nil {
		return AutoAndonStats{}
	}
	a.mu.Lock()
	bucketsActive := len(a.buckets)
	pendingFlush := len(a.pending)
	a.mu.Unlock()
	return AutoAndonStats{
		ObservedEvents:        a.observedEvents.Load(),
		SignalsDetected:       a.signalsDetected.Load(),
		BucketsActive:         bucketsActive,
		PendingFlush:          pendingFlush,
		FlushSucceeded:        a.flushSucceeded.Load(),
		FlushFailed:           a.flushFailed.Load(),
		FlushRequeued:         a.flushRequeued.Load(),
		FlushDropped:          a.flushDropped.Load(),
		DroppedBackpressure:   a.droppedBackpressure.Load(),
		DroppedBucketCapacity: a.droppedBucketCapacity.Load(),
		EvictedUnsentDelta:    a.evictedUnsentDelta.Load(),
		DroppedRevoked:        a.droppedRevoked.Load(),
		CoverageGapUnknown:    a.coverageGapUnknown.Load(),
	}
}

func (a *AutoAndon) flushLoop() {
	defer close(a.doneCh)
	for {
		select {
		case <-a.stopCh:
			return
		case <-a.notifyCh:
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			a.FlushNow(ctx)
			cancel()
		}
	}
}

func (a *AutoAndon) signalFlush() {
	select {
	case a.notifyCh <- struct{}{}:
	default:
	}
}

// Observe ingests one completed RouteFinishEvent on the hot path.
// It performs only bounded in-memory work and never touches SQLite.
func (a *AutoAndon) Observe(ev RouteFinishEvent) {
	if a == nil {
		return
	}
	a.observedEvents.Add(1)

	actor := strings.TrimSpace(ev.Actor)
	if actor == "" {
		a.coverageGapUnknown.Add(1)
		return
	}
	// Shared mux_ bridge without confirmed identity cannot be attributed safely
	// to a specific session; record coverage gap as unknown instead of guessing.
	connScope := sanitizeSessionKey(ev.ConnScope)
	workerID := strings.TrimSpace(ev.WorkerID)
	if workerID == "" && !ev.Confirmed && (connScope == "" || strings.HasPrefix(connScope, "mux_")) {
		a.coverageGapUnknown.Add(1)
		return
	}

	ev.Actor = actor
	ev.WorkerID = workerID
	ev.ConnScope = connScope
	ev.Tool = normalizeAXTool(ev.Tool)
	ev.Capability = normalizeAXCapability(ev.Capability)
	ev.Operation = normalizeAXOperation(ev.Operation)
	ev.ErrClass = normalizeEventErrClass(ev)
	if ev.Node == "" {
		ev.Node = "local"
	}
	nowMs := ev.Ended
	if nowMs <= 0 {
		nowMs = a.cfg.Now().UnixMilli()
		ev.Ended = nowMs
	}
	if ev.Started <= 0 {
		ev.Started = nowMs
	}

	scopeKey := andonScopeKey{
		actor:     actor,
		workerID:  workerID,
		connScope: connScope,
		node:      ev.Node,
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.nextSeq++
	seq := a.nextSeq

	win := a.scopes[scopeKey]
	if win == nil {
		if len(a.scopes) >= a.cfg.MaxScopes {
			a.evictOldestScopeLocked()
		}
		win = &andonScopeWindow{
			events:          make([]andonEventEntry, 0, a.cfg.MaxEventsPerScope),
			lastConsumedSeq: make(map[string]uint64, 6),
		}
		a.scopes[scopeKey] = win
	}
	entry := andonEventEntry{seq: seq, ev: ev}
	if len(win.events) >= a.cfg.MaxEventsPerScope {
		copy(win.events, win.events[1:])
		win.events[len(win.events)-1] = entry
	} else {
		win.events = append(win.events, entry)
	}
	win.lastSeen = nowMs

	// Reusable stack buffer for unconsumed events (zero heap alloc on hot path).
	var unconsumedBuf [16]RouteFinishEvent
	needNotify := false
	for _, d := range a.detectors {
		cutoff := win.lastConsumedSeq[d.domain]
		var slice []RouteFinishEvent
		if len(win.events) <= len(unconsumedBuf) {
			slice = unconsumedBuf[:0]
		} else {
			slice = make([]RouteFinishEvent, 0, len(win.events))
		}
		for _, e := range win.events {
			if e.seq > cutoff {
				slice = append(slice, e.ev)
			}
		}
		if len(slice) == 0 {
			continue
		}
		sig := d.fn(ev, slice)
		if sig == nil {
			continue
		}
		// Mark all events up to current seq as consumed for this domain so
		// overlapping windows never double-count the same underlying failure.
		win.lastConsumedSeq[d.domain] = seq
		if sig.Domain == "" {
			sig.Domain = d.domain
		}
		a.signalsDetected.Add(1)
		if a.recordSignalLocked(ev, sig, nowMs) {
			needNotify = true
		}
	}
	a.mu.Unlock()

	if needNotify {
		a.signalFlush()
	}
}

func (a *AutoAndon) evictOldestScopeLocked() {
	var oldestKey andonScopeKey
	var oldestTS int64
	first := true
	for k, w := range a.scopes {
		if first || w.lastSeen < oldestTS {
			oldestKey = k
			oldestTS = w.lastSeen
			first = false
		}
	}
	if !first {
		delete(a.scopes, oldestKey)
	}
}

func (a *AutoAndon) evictOldestBucketLocked() bool {
	var oldestKey string
	var oldestTS int64
	first := true
	for k, b := range a.buckets {
		if b.queued || b.inFlight {
			continue
		}
		if first || b.lastSeenAt < oldestTS {
			oldestKey = k
			oldestTS = b.lastSeenAt
			first = false
		}
	}
	if first {
		return false
	}
	if victim := a.buckets[oldestKey]; victim != nil && victim.deltaCount > 0 {
		a.evictedUnsentDelta.Add(uint64(victim.deltaCount))
	}
	delete(a.buckets, oldestKey)
	return true
}

func autoAndonKeys(actor, node, domain, sigHint string) (bucketKey, sendKey string) {
	bucketKey = actor + "|" + node + "|" + domain + ":" + sigHint
	sendKey = "auto_andon:" + actor + ":" + node + ":" + domain + ":" + sigHint
	return bucketKey, sendKey
}

func (a *AutoAndon) recordSignalLocked(ev RouteFinishEvent, sig *AndonSignal, nowMs int64) bool {
	domain := strings.TrimSpace(sig.Domain)
	sigHint := strings.TrimSpace(sig.SignatureHint)
	if domain == "" || sigHint == "" {
		return false
	}
	key, sendKey := autoAndonKeys(ev.Actor, ev.Node, domain, sigHint)
	b := a.buckets[key]
	if b == nil {
		if len(a.buckets) >= a.cfg.MaxBuckets {
			if !a.evictOldestBucketLocked() {
				// All buckets are queued or in-flight; strictly enforce MaxBuckets hard cap.
				a.droppedBucketCapacity.Add(1)
				return false
			}
		}
		b = &andonBucket{
			key:           key,
			sendKey:       sendKey,
			domain:        domain,
			signatureHint: sigHint,
			kind:          normalizeAXKind(sig.Kind),
			summary:       sig.Summary,
			actor:         ev.Actor,
			workerID:      ev.WorkerID,
			node:          ev.Node,
			firstSeenAt:   nowMs,
		}
		a.buckets[key] = b
	}
	// Always count exact occurrences honestly; never fabricate count for HighImpact.
	b.totalCount++
	b.deltaCount++
	b.deltaCostBytes += max(0, sig.CostBytes)
	b.deltaDurUs += max(0, sig.DurationUs)
	if sig.HighImpact {
		b.highImpact = true
	}
	b.lastSeenAt = nowMs
	b.observedDays = recordAndonDay(b.observedDays, nowMs)
	if ev.WorkerID != "" {
		b.workerID = ev.WorkerID
	}
	if sig.Summary != "" {
		b.summary = sig.Summary
	}
	if len(sig.Traces) > 0 {
		if len(sig.Traces) > 5 {
			b.traces = append([]AXTraceEntry(nil), sig.Traces[len(sig.Traces)-5:]...)
		} else {
			b.traces = append([]AXTraceEntry(nil), sig.Traces...)
		}
	}

	if b.totalCount < a.cfg.SurfaceThreshold && !b.highImpact {
		return false
	}
	cooldownMs := a.cfg.Cooldown.Milliseconds()
	if b.lastSurfacedAt > 0 && nowMs-b.lastSurfacedAt < cooldownMs {
		return false
	}
	if b.queued || b.inFlight || b.deltaCount <= 0 {
		return false
	}
	if len(a.pending) >= a.cfg.MaxPendingFlush {
		a.droppedBackpressure.Add(1)
		return false
	}
	item := andonFlushItem{
		bucketKey:      b.key,
		sendKey:        b.sendKey,
		domain:         b.domain,
		signatureHint:  b.signatureHint,
		kind:           b.kind,
		summary:        b.summary,
		actor:          b.actor,
		workerID:       b.workerID,
		node:           b.node,
		deltaCount:     b.deltaCount,
		deltaCostBytes: b.deltaCostBytes,
		deltaDurUs:     b.deltaDurUs,
		firstSeenAt:    b.firstSeenAt,
		lastSeenAt:     b.lastSeenAt,
		observedDays:   slices.Clone(b.observedDays),
		traces:         append([]AXTraceEntry(nil), b.traces...),
	}
	// Reset deltas once handed to the flush queue; restored if flush fails.
	b.deltaCount = 0
	b.deltaCostBytes = 0
	b.deltaDurUs = 0
	b.lastSurfacedAt = nowMs
	b.queued = true
	a.pending = append(a.pending, item)
	return true
}

func (a *AutoAndon) requeueItemsLocked(items []andonFlushItem) {
	for _, it := range items {
		if it.retries > a.cfg.MaxFlushRetries {
			a.flushDropped.Add(1)
			continue
		}
		if len(a.pending) >= a.cfg.MaxPendingFlush {
			a.droppedBackpressure.Add(1)
			continue
		}
		a.pending = append(a.pending, it)
		if b := a.buckets[it.bucketKey]; b != nil {
			b.queued = true
		}
		a.flushRequeued.Add(1)
	}
}

// FlushNow drains queued surfaced buckets in fixed small batches into
// ax_observations. On timeout or write failure, remaining items are boundedly
// requeued (never silently lost) and FlushNow returns without spinning.
func (a *AutoAndon) FlushNow(ctx context.Context) int {
	if a == nil || a.store == nil || a.store.DB == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	flushed := 0
	for {
		a.mu.Lock()
		if len(a.pending) == 0 {
			a.mu.Unlock()
			return flushed
		}
		n := a.cfg.BatchSize
		if n > len(a.pending) {
			n = len(a.pending)
		}
		batch := make([]andonFlushItem, n)
		copy(batch, a.pending[:n])
		a.pending = a.pending[n:]
		for _, item := range batch {
			if b := a.buckets[item.bucketKey]; b != nil {
				b.queued = false
				b.inFlight = true
			}
		}
		a.mu.Unlock()

		var retryList []andonFlushItem
		aborted := false
		for i, item := range batch {
			if ctx.Err() != nil {
				a.flushFailed.Add(1)
				for j := i; j < len(batch); j++ {
					rem := batch[j]
					rem.retries++
					retryList = append(retryList, rem)
				}
				aborted = true
				break
			}
			persisted, err := a.persistItem(ctx, item)
			if err != nil {
				a.flushFailed.Add(1)
				item.retries++
				retryList = append(retryList, item)
				if ctx.Err() != nil {
					for j := i + 1; j < len(batch); j++ {
						rem := batch[j]
						rem.retries++
						retryList = append(retryList, rem)
					}
					aborted = true
					break
				}
			} else if persisted {
				a.flushSucceeded.Add(1)
				flushed++
			}
		}
		a.mu.Lock()
		for _, item := range batch {
			if b := a.buckets[item.bucketKey]; b != nil {
				b.inFlight = false
			}
		}
		if len(retryList) > 0 {
			a.requeueItemsLocked(retryList)
			a.mu.Unlock()
			// Stop draining immediately on failure/timeout to avoid spin loops.
			return flushed
		}
		a.mu.Unlock()
		if aborted {
			return flushed
		}
	}
}

// checkActorAuthorizedForNodeTx verifies live principal revocation, workspace
// existence, and current node grant inside the same SQLite write transaction
// to close revocation TOCTOU windows and distinguish transient SQL errors from
// real revocation.
func checkActorAuthorizedForNodeTx(ctx context.Context, tx *sql.Tx, actor, node string) (bool, error) {
	if actor == "" {
		return false, nil
	}
	if actor == "owner" || actor == "local-admin" {
		return true, nil
	}
	var workspace, rawNodes string
	var allowPTY, allowRemote, disallowCollab bool
	err := tx.QueryRowContext(ctx, `SELECT c.workspace,
		COALESCE(g.allow_pty, 1),
		COALESCE(g.allowed_nodes, '["local"]'),
		COALESCE(g.allow_remote_ingress, 0),
		COALESCE(g.disallow_collab, 0)
		FROM clients c
		JOIN workspaces w ON w.name = c.workspace
		LEFT JOIN client_grants g ON g.name = c.name
		WHERE c.name=? AND c.revoked=0`, actor).Scan(
		&workspace, &allowPTY, &rawNodes, &allowRemote, &disallowCollab,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var allowedNodes []string
	_ = json.Unmarshal([]byte(rawNodes), &allowedNodes)
	p := Principal{
		Name:      actor,
		Workspace: workspace,
		Grants: normalizeGrants(ClientGrants{
			AllowPTY:           allowPTY,
			AllowedNodes:       allowedNodes,
			AllowRemoteIngress: allowRemote,
			DisallowCollab:     disallowCollab,
		}),
	}
	return p.AllowsNode(node), nil
}

type andonPersistedStats struct {
	Domain         string  `json:"domain"`
	Node           string  `json:"node"`
	Count          int     `json:"count"`
	TotalCostBytes int64   `json:"total_cost_bytes"`
	TotalDurUs     int64   `json:"total_dur_us"`
	FirstSeenAt    int64   `json:"first_seen_at"`
	LastSeenAt     int64   `json:"last_seen_at"`
	ObservedDays   []int64 `json:"observed_days,omitempty"`
}

// Keep the latest actual observation for each UTC day in the reporting window.
func recordAndonDay(days []int64, at int64) []int64 {
	if at <= 0 {
		return days
	}
	const day = int64(24 * time.Hour / time.Millisecond)
	i := sort.Search(len(days), func(i int) bool { return days[i]/day >= at/day })
	if i < len(days) && days[i]/day == at/day {
		days[i] = max(days[i], at)
		return days
	}
	days = slices.Insert(days, i, at)
	for days[0]/day < days[len(days)-1]/day-30 {
		days = days[1:]
	}
	return days
}

func validObservedNodeTx(ctx context.Context, tx *sql.Tx, node string) (string, error) {
	n := strings.TrimSpace(node)
	if n == "" || n == "local" {
		return "local", nil
	}
	base, _, _ := strings.Cut(n, "/")
	if !validName.MatchString(base) {
		return "(invalid)", nil
	}
	var cnt int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM nodes WHERE name=?`, base).Scan(&cnt)
	if err != nil {
		return "", err
	}
	if cnt > 0 {
		return n, nil
	}
	return "(invalid)", nil
}

func (a *AutoAndon) persistItem(ctx context.Context, item andonFlushItem) (bool, error) {
	unlock, err := a.store.lockAX(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()

	tx, err := a.store.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	authorized, err := checkActorAuthorizedForNodeTx(ctx, tx, item.actor, item.node)
	if err != nil {
		// Transient SQL/context error: return error for bounded requeue, NEVER count as revoked.
		return false, err
	}
	if !authorized {
		a.droppedRevoked.Add(1)
		return false, nil
	}

	now := a.cfg.Now().UnixMilli()
	sigKey := item.domain + ":" + item.signatureHint
	obsNode, err := validObservedNodeTx(ctx, tx, item.node)
	if err != nil {
		return false, err
	}
	gwCtx := AXGatewayContext{
		TrustLevel:      "gateway_observed_partial",
		ProductVersion:  Version,
		ProtocolVersion: "1.0",
		Actor:           item.actor,
		WorkerID:        item.workerID,
		IdentityKind:    "auto_andon",
		Node:            obsNode,
		CatalogState:    "observed",
	}
	traces := AXTraceWindow{
		TrustLevel: "worker_metadata_window_not_complete_proof",
		WindowS:    120,
		Calls:      item.traces,
	}
	if traces.Calls == nil {
		traces.Calls = []AXTraceEntry{}
	}
	ctxRaw, _ := json.Marshal(gwCtx)
	tracesRaw, _ := json.Marshal(traces)

	var existingSeq int64
	var existingStatus, existingTriage string
	err = tx.QueryRowContext(ctx, `SELECT seq, status, triage_json FROM ax_observations WHERE send_key=?`, item.sendKey).
		Scan(&existingSeq, &existingStatus, &existingTriage)
	if err == nil {
		triageMap := map[string]any{}
		_ = json.Unmarshal([]byte(existingTriage), &triageMap)
		var prev struct {
			AndonStats andonPersistedStats `json:"andon_stats"`
		}
		_ = json.Unmarshal([]byte(existingTriage), &prev)

		merged := andonPersistedStats{
			Domain:         item.domain,
			Node:           obsNode,
			Count:          prev.AndonStats.Count + item.deltaCount,
			TotalCostBytes: prev.AndonStats.TotalCostBytes + item.deltaCostBytes,
			TotalDurUs:     prev.AndonStats.TotalDurUs + item.deltaDurUs,
			FirstSeenAt:    prev.AndonStats.FirstSeenAt,
			LastSeenAt:     max(prev.AndonStats.LastSeenAt, item.lastSeenAt),
			ObservedDays:   prev.AndonStats.ObservedDays,
		}
		if len(merged.ObservedDays) == 0 {
			merged.ObservedDays = recordAndonDay(merged.ObservedDays, prev.AndonStats.FirstSeenAt)
			merged.ObservedDays = recordAndonDay(merged.ObservedDays, prev.AndonStats.LastSeenAt)
		}
		for _, seen := range item.observedDays {
			merged.ObservedDays = recordAndonDay(merged.ObservedDays, seen)
		}
		if merged.FirstSeenAt <= 0 || (item.firstSeenAt > 0 && item.firstSeenAt < merged.FirstSeenAt) {
			merged.FirstSeenAt = item.firstSeenAt
		}
		triageMap["andon_stats"] = merged
		nextStatus := existingStatus
		regressed := false
		if existingStatus == "verified" {
			nextStatus = "captured"
			regressed = true
			if prevRef, _ := triageMap["resolution_ref"].(string); strings.TrimSpace(prevRef) != "" {
				triageMap["regressed_from_ref"] = prevRef
			}
			triageMap["resolution_ref"] = ""
			prevReg := 0
			if v, ok := triageMap["regression_count"].(float64); ok {
				prevReg = int(v)
			}
			triageMap["regression_count"] = prevReg + 1
			triageMap["regressed_at"] = now
		}
		triageRaw, _ := json.Marshal(triageMap)

		prefix := "[自动安灯/" + item.domain + "]"
		if regressed {
			prefix = "[自动安灯/复发/" + item.domain + "]"
		}
		bodyRaw := fmt.Sprintf("%s %s（累计触发 %d 次，节点 %s，累计流量 %d B，耗时 %d ms；仅元数据轨迹，未含原始命令/文件/密文）",
			prefix, item.summary, merged.Count, obsNode, merged.TotalCostBytes, merged.TotalDurUs/1000)
		body, _, sErr := scrubAXUserText(bodyRaw, 1000)
		if sErr != nil {
			return false, sErr
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ax_observations
			SET body=?, context_json=?, traces_json=?, triage_json=?, status=?, updated_at=?
			WHERE seq=?`,
			body, string(ctxRaw), string(tracesRaw), string(triageRaw), nextStatus, now, existingSeq); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	if err := makeAXObservationRoom(ctx, tx, now); err != nil {
		return false, err
	}

	stats := andonPersistedStats{
		Domain:         item.domain,
		Node:           obsNode,
		Count:          item.deltaCount,
		TotalCostBytes: item.deltaCostBytes,
		TotalDurUs:     item.deltaDurUs,
		FirstSeenAt:    item.firstSeenAt,
		LastSeenAt:     item.lastSeenAt,
		ObservedDays:   item.observedDays,
	}
	triageRaw, _ := json.Marshal(map[string]any{"andon_stats": stats})
	bodyRaw := fmt.Sprintf("[自动安灯/%s] %s（累计触发 %d 次，节点 %s，累计流量 %d B，耗时 %d ms；仅元数据轨迹，未含原始命令/文件/密文）",
		item.domain, item.summary, stats.Count, obsNode, stats.TotalCostBytes, stats.TotalDurUs/1000)
	body, redacted, err := scrubAXUserText(bodyRaw, 1000)
	if err != nil {
		return false, err
	}
	redactedInt := 0
	if redacted {
		redactedInt = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ax_observations(
		send_key, send_fingerprint, created_at, actor, worker_id, identity_kind,
		product_version, catalog_state, signature_hint, kind, body, intent, workaround,
		expectation, hypothesis, redacted, context_json, traces_json, status, cluster_key, triage_json, updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'captured',?,?,?)`,
		item.sendKey, sigKey, now, item.actor, item.workerID, "auto_andon",
		Version, "observed", sigKey, item.kind, body, "", "", "", "", redactedInt,
		string(ctxRaw), string(tracesRaw), sigKey, string(triageRaw), now,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// reloadOpenBuckets restores bounded auto_andon aggregate metadata (including
// real node and persisted totals) on restart so recurring friction keeps
// accumulating incrementally without duplicating or clobbering prior counts.
func (a *AutoAndon) reloadOpenBuckets() {
	if a == nil || a.store == nil || a.store.DB == nil {
		return
	}
	rows, err := a.store.DB.Query(`SELECT send_key, actor, worker_id, signature_hint, kind, context_json, triage_json, created_at, updated_at
		FROM ax_observations
		WHERE send_key LIKE 'auto_andon:%' AND status IN ('captured', 'clustered', 'accepted', 'deferred')
		ORDER BY updated_at DESC LIMIT ?`, a.cfg.MaxBuckets)
	if err != nil {
		return
	}
	defer rows.Close()

	a.mu.Lock()
	defer a.mu.Unlock()
	for rows.Next() {
		var sendKey, actor, workerID, sigHint, kind, ctxJSON, triageJSON string
		var createdAt, updatedAt int64
		if rows.Scan(&sendKey, &actor, &workerID, &sigHint, &kind, &ctxJSON, &triageJSON, &createdAt, &updatedAt) != nil {
			continue
		}
		domain, sig, ok := strings.Cut(sigHint, ":")
		if !ok || domain == "" || sig == "" {
			continue
		}
		var gwCtx AXGatewayContext
		_ = json.Unmarshal([]byte(ctxJSON), &gwCtx)
		var extra struct {
			AndonStats andonPersistedStats `json:"andon_stats"`
		}
		_ = json.Unmarshal([]byte(triageJSON), &extra)
		node := strings.TrimSpace(extra.AndonStats.Node)
		if node == "" {
			node = strings.TrimSpace(gwCtx.Node)
		}
		if node == "" {
			node = "local"
		}
		cnt := extra.AndonStats.Count
		if cnt <= 0 {
			cnt = 1
		}
		firstSeen := extra.AndonStats.FirstSeenAt
		if firstSeen <= 0 {
			firstSeen = createdAt
		}
		lastSeen := extra.AndonStats.LastSeenAt
		if lastSeen <= 0 {
			lastSeen = updatedAt
		}
		bKey, canonicalSendKey := autoAndonKeys(actor, node, domain, sig)
		if sendKey != "" {
			canonicalSendKey = sendKey
		}
		a.buckets[bKey] = &andonBucket{
			key:            bKey,
			sendKey:        canonicalSendKey,
			domain:         domain,
			signatureHint:  sig,
			kind:           normalizeAXKind(kind),
			actor:          actor,
			workerID:       workerID,
			node:           node,
			totalCount:     cnt,
			firstSeenAt:    firstSeen,
			lastSeenAt:     lastSeen,
			lastSurfacedAt: updatedAt,
		}
	}
}

func normalizeEventErrClass(ev RouteFinishEvent) string {
	if ev.ErrClass != "" {
		return NormalizeAXErrClass(ev.ErrClass)
	}
	if ev.State == "timed_out" {
		return "timeout"
	}
	if ev.Failed {
		return "internal"
	}
	return "ok"
}

func toTraceEntries(events []RouteFinishEvent, nowMs int64) []AXTraceEntry {
	if len(events) > 5 {
		events = events[len(events)-5:]
	}
	out := make([]AXTraceEntry, 0, len(events))
	for _, r := range events {
		var waitedCopy *int64
		if r.WaitedMs > 0 {
			v := r.WaitedMs
			waitedCopy = &v
		}
		phase := "returned"
		if r.Failed {
			phase = "failed"
		}
		out = append(out, AXTraceEntry{
			OffsetMs:    r.Started - nowMs,
			Tool:        r.Tool,
			Capability:  r.Capability,
			Operation:   r.Operation,
			Node:        r.Node,
			Phase:       phase,
			ReturnState: r.State,
			ErrClass:    r.ErrClass,
			WaitedMs:    waitedCopy,
		})
	}
	return out
}

// --- Built-in Deterministic Domain Detectors (5 Domains) ---

// 1. tool_edit: repeated heavy-payload execute failure/recovery loops or contract errors.
// Positive:
//   - >= 2 invalid_arg/conflict execute errors followed by ok recovery (or >= 3 such errors) within 90s; OR
//   - >= 2 heavy-payload (ArgumentBytes >= 256, typical of inline edit scripts/heredocs) exec_nonzero calls
//     followed by an ok recovery (or >= 3 heavy-payload exec_nonzero calls) within 45s.
//
// Negative: repeated short grep/test/build exec_nonzero commands (ArgumentBytes < 256), single expected
// non-zero exit, or normal multi-step ok workflow.
func detectToolEditFriction(ev RouteFinishEvent, history []RouteFinishEvent) *AndonSignal {
	if ev.Kind != "execute" || (ev.Tool != "exec" && ev.Tool != "session") {
		return nil
	}
	const heavyArgThreshold = 256
	const heavyWindowMs = 45_000
	const contractWindowMs = 90_000

	recentCount := 0
	heavyFailCount := 0
	contractFailCount := 0
	prevMatchedFail := false
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		age := ev.Ended - h.Ended
		if age > contractWindowMs {
			break
		}
		if h.Kind != "execute" || (h.Tool != "exec" && h.Tool != "session") {
			continue
		}
		recentCount++
		isContractErr := h.ErrClass == "invalid_arg" || h.ErrClass == "conflict"
		isHeavyFail := h.ErrClass == "exec_nonzero" && h.ArgumentBytes >= heavyArgThreshold && age <= heavyWindowMs
		if recentCount == 2 && (isContractErr || isHeavyFail) {
			prevMatchedFail = true
		}
		if isContractErr {
			contractFailCount++
		}
		if isHeavyFail {
			heavyFailCount++
		}
	}
	if recentCount < 3 {
		return nil
	}
	failCount := heavyFailCount + contractFailCount
	isRecoveryTrajectory := ev.ErrClass == "ok" && failCount >= 2 && prevMatchedFail
	isRepeatedLoop := ev.ErrClass != "ok" && failCount >= 3
	if !isRecoveryTrajectory && !isRepeatedLoop {
		return nil
	}

	recent := make([]RouteFinishEvent, 0, recentCount)
	var costBytes, durUs int64
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > contractWindowMs {
			break
		}
		if h.Kind != "execute" || (h.Tool != "exec" && h.Tool != "session") {
			continue
		}
		recent = append(recent, h)
		costBytes += int64(max(0, h.ArgumentBytes) + max(0, h.TextBytes))
		durUs += max(0, h.DurationUs)
	}
	sort.Slice(recent, func(i, j int) bool { return recent[i].Started < recent[j].Started })

	sig := fmt.Sprintf("%s:%s:retry_recovery", ev.Tool, ev.Node)
	return &AndonSignal{
		Domain:        "tool_edit",
		SignatureHint: sig,
		Kind:          "recovery",
		Summary:       fmt.Sprintf("[候选/启发式] 同会话在节点 %s 出现连续重载荷执行失败与补偿重试轨迹（窗口内失败 %d 次，需人工确认是否为编辑摩擦）", ev.Node, failCount),
		CostBytes:     costBytes,
		DurationUs:    durUs,
		Traces:        toTraceEntries(recent, ev.Ended),
	}
}

// 2. long_poll: heuristic candidate for hot polling inflation on the same running job handle.
// Real Magterm io/jobs status headers are ~160-280B even with zero new output,
// whereas real paginated output chunks are >= 512B.
// Positive: >= 4 rapid io/jobs calls on same Handle within 30s with running/starting state,
// low wait (<500ms), and small response size (<=320B).
// Negative: normal pagination (output >320B, including short incremental pages), proper blocking wait (>=500ms), or <=3 checks.
func detectLongPollFriction(ev RouteFinishEvent, history []RouteFinishEvent) *AndonSignal {
	if (ev.Tool != "io" && ev.Tool != "jobs") || ev.Handle == "" {
		return nil
	}
	if ev.State != "running" && ev.State != "starting" {
		return nil
	}
	const maxHeaderOnlyBytes = 320
	if ev.WaitedMs >= 500 || ev.TextBytes > maxHeaderOnlyBytes {
		return nil
	}
	const windowMs = 30_000
	matchCount := 0
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > windowMs {
			break
		}
		if (h.Tool != "io" && h.Tool != "jobs") || h.Handle != ev.Handle {
			continue
		}
		if h.State != "running" && h.State != "starting" {
			continue
		}
		if h.WaitedMs >= 500 || h.TextBytes > maxHeaderOnlyBytes {
			continue
		}
		matchCount++
	}
	if matchCount < 4 {
		return nil
	}
	matched := make([]RouteFinishEvent, 0, matchCount)
	var costBytes, durUs int64
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > windowMs {
			break
		}
		if (h.Tool != "io" && h.Tool != "jobs") || h.Handle != ev.Handle {
			continue
		}
		if h.State != "running" && h.State != "starting" {
			continue
		}
		if h.WaitedMs >= 500 || h.TextBytes > maxHeaderOnlyBytes {
			continue
		}
		matched = append(matched, h)
		costBytes += int64(max(0, h.ArgumentBytes) + max(0, h.TextBytes))
		durUs += max(0, h.DurationUs)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Started < matched[j].Started })
	return &AndonSignal{
		Domain:        "long_poll",
		SignatureHint: fmt.Sprintf("%s:hot_poll", ev.Tool),
		Kind:          "noise",
		Summary:       fmt.Sprintf("[候选/启发式] 同一任务在 30s 内触发 %d 次低等待小响应轮询（<=320B，需核对是否存在增量短页或空转）", len(matched)),
		CostBytes:     costBytes,
		DurationUs:    durUs,
		Traces:        toTraceEntries(matched, ev.Ended),
	}
}

// 3. discovery: repeated schema/contract errors during capability discovery or control calls.
// Positive: >= 2 invalid_arg / not_found errors on discover/inspect/control calls within 120s.
// Negative: normal proactive discover/inspect (ok), single typo, authorization denied.
func detectDiscoveryFriction(ev RouteFinishEvent, history []RouteFinishEvent) *AndonSignal {
	if ev.ErrClass != "invalid_arg" && ev.ErrClass != "not_found" {
		return nil
	}
	if ev.Kind != "discover" && ev.Kind != "inspect" && ev.Kind != "control" && ev.Tool != "nodes" {
		return nil
	}
	const windowMs = 120_000
	matchCount := 0
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > windowMs {
			break
		}
		if (h.ErrClass == "invalid_arg" || h.ErrClass == "not_found") &&
			(h.Kind == "discover" || h.Kind == "inspect" || h.Kind == "control" || h.Tool == "nodes") {
			matchCount++
		}
	}
	if matchCount < 2 {
		return nil
	}
	matched := make([]RouteFinishEvent, 0, matchCount)
	var costBytes, durUs int64
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > windowMs {
			break
		}
		if (h.ErrClass == "invalid_arg" || h.ErrClass == "not_found") &&
			(h.Kind == "discover" || h.Kind == "inspect" || h.Kind == "control" || h.Tool == "nodes") {
			matched = append(matched, h)
			costBytes += int64(max(0, h.ArgumentBytes) + max(0, h.TextBytes))
			durUs += max(0, h.DurationUs)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Started < matched[j].Started })
	capOp := ev.Capability
	if ev.Operation != "" {
		if capOp != "" {
			capOp += "/" + ev.Operation
		} else {
			capOp = ev.Operation
		}
	}
	if capOp == "" {
		capOp = ev.Tool
	}
	return &AndonSignal{
		Domain:        "discovery",
		SignatureHint: fmt.Sprintf("%s:%s", capOp, ev.ErrClass),
		Kind:          "discovery",
		Summary:       fmt.Sprintf("能力发现或参数契约在 120s 内连续报错 %d 次（%s / %s）", len(matched), capOp, ev.ErrClass),
		CostBytes:     costBytes,
		DurationUs:    durUs,
		Traces:        toTraceEntries(matched, ev.Ended),
	}
}

// 4. collab_flow: repeated collaboration failures or stalled wake/inbox loops.
// Positive: >= 2 collab errors (invalid_arg/conflict/not_found/timeout) within 120s,
// OR >= 4 rapid collab/inbox or collab/wake calls within 60s with header-only payload (<=256B).
// Negative: normal collab/inbox -> reply -> ack (ok), single not_found lookup.
func detectCollabFlowFriction(ev RouteFinishEvent, history []RouteFinishEvent) *AndonSignal {
	if ev.Capability != "collab" {
		return nil
	}
	const errWindowMs = 120_000
	const stallWindowMs = 60_000

	if ev.ErrClass == "invalid_arg" || ev.ErrClass == "conflict" || ev.ErrClass == "not_found" || ev.ErrClass == "timeout" {
		matchCount := 0
		for i := len(history) - 1; i >= 0; i-- {
			h := history[i]
			if ev.Ended-h.Ended > errWindowMs {
				break
			}
			if h.Capability == "collab" && (h.ErrClass == "invalid_arg" || h.ErrClass == "conflict" || h.ErrClass == "not_found" || h.ErrClass == "timeout") {
				matchCount++
			}
		}
		if matchCount >= 2 {
			matched := make([]RouteFinishEvent, 0, matchCount)
			var costBytes, durUs int64
			for i := len(history) - 1; i >= 0; i-- {
				h := history[i]
				if ev.Ended-h.Ended > errWindowMs {
					break
				}
				if h.Capability == "collab" && (h.ErrClass == "invalid_arg" || h.ErrClass == "conflict" || h.ErrClass == "not_found" || h.ErrClass == "timeout") {
					matched = append(matched, h)
					costBytes += int64(max(0, h.ArgumentBytes) + max(0, h.TextBytes))
					durUs += max(0, h.DurationUs)
				}
			}
			sort.Slice(matched, func(i, j int) bool { return matched[i].Started < matched[j].Started })
			return &AndonSignal{
				Domain:        "collab_flow",
				SignatureHint: fmt.Sprintf("collab/%s:%s", ev.Operation, ev.ErrClass),
				Kind:          "operation",
				Summary:       fmt.Sprintf("协作流程 collab/%s 在 120s 内连续异常 %d 次（%s）", ev.Operation, len(matched), ev.ErrClass),
				CostBytes:     costBytes,
				DurationUs:    durUs,
				Traces:        toTraceEntries(matched, ev.Ended),
			}
		}
		return nil
	}

	if (ev.Operation == "inbox" || ev.Operation == "wake") && ev.TextBytes <= 256 {
		matchCount := 0
		for i := len(history) - 1; i >= 0; i-- {
			h := history[i]
			if ev.Ended-h.Ended > stallWindowMs {
				break
			}
			if h.Capability == "collab" && h.Operation == ev.Operation && h.TextBytes <= 256 {
				matchCount++
			}
		}
		if matchCount >= 4 {
			matched := make([]RouteFinishEvent, 0, matchCount)
			var costBytes, durUs int64
			for i := len(history) - 1; i >= 0; i-- {
				h := history[i]
				if ev.Ended-h.Ended > stallWindowMs {
					break
				}
				if h.Capability == "collab" && h.Operation == ev.Operation && h.TextBytes <= 256 {
					matched = append(matched, h)
					costBytes += int64(max(0, h.ArgumentBytes) + max(0, h.TextBytes))
					durUs += max(0, h.DurationUs)
				}
			}
			sort.Slice(matched, func(i, j int) bool { return matched[i].Started < matched[j].Started })
			return &AndonSignal{
				Domain:        "collab_flow",
				SignatureHint: fmt.Sprintf("collab/%s:stall_loop", ev.Operation),
				Kind:          "state",
				Summary:       fmt.Sprintf("协作通道 collab/%s 在 60s 内连续空转 %d 次，疑似唤醒或确认停滞", ev.Operation, len(matched)),
				CostBytes:     costBytes,
				DurationUs:    durUs,
				Traces:        toTraceEntries(matched, ev.Ended),
			}
		}
	}
	return nil
}

// 5. exec_chain: timeout, remote disconnect (lost), or capacity failures.
// Positive: State=="lost" (high-impact disconnect, surfaces honestly with count=1)
// OR >= 2 timeout/capacity/timed_out events within 5 minutes.
// Negative: normal ok command, user-cancelled job, single normal exec_nonzero.
func detectExecChainFriction(ev RouteFinishEvent, history []RouteFinishEvent) *AndonSignal {
	if ev.State == "cancelled" {
		return nil
	}
	isLost := ev.State == "lost"
	isChainErr := isLost || ev.ErrClass == "timeout" || ev.ErrClass == "capacity" || ev.State == "timed_out"
	if !isChainErr {
		return nil
	}
	if isLost {
		return &AndonSignal{
			Domain:        "exec_chain",
			SignatureHint: fmt.Sprintf("%s:lost", ev.Node),
			Kind:          "failure",
			Summary:       fmt.Sprintf("节点 %s 发生执行链路断连（lost）", ev.Node),
			CostBytes:     int64(max(0, ev.ArgumentBytes) + max(0, ev.TextBytes)),
			DurationUs:    max(0, ev.DurationUs),
			HighImpact:    true,
			Traces:        toTraceEntries([]RouteFinishEvent{ev}, ev.Ended),
		}
	}
	const windowMs = 5 * 60 * 1000
	matchCount := 0
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > windowMs {
			break
		}
		if h.ErrClass == "timeout" || h.ErrClass == "capacity" || h.State == "timed_out" {
			matchCount++
		}
	}
	if matchCount < 2 {
		return nil
	}
	matched := make([]RouteFinishEvent, 0, matchCount)
	var costBytes, durUs int64
	for i := len(history) - 1; i >= 0; i-- {
		h := history[i]
		if ev.Ended-h.Ended > windowMs {
			break
		}
		if h.ErrClass == "timeout" || h.ErrClass == "capacity" || h.State == "timed_out" {
			matched = append(matched, h)
			costBytes += int64(max(0, h.ArgumentBytes) + max(0, h.TextBytes))
			durUs += max(0, h.DurationUs)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Started < matched[j].Started })
	reason := ev.ErrClass
	if ev.State == "timed_out" {
		reason = "timed_out"
	}
	return &AndonSignal{
		Domain:        "exec_chain",
		SignatureHint: fmt.Sprintf("%s:%s", ev.Node, reason),
		Kind:          "failure",
		Summary:       fmt.Sprintf("节点 %s 在 5 分钟内连续出现 %d 次链路异常（%s）", ev.Node, len(matched), reason),
		CostBytes:     costBytes,
		DurationUs:    durUs,
		Traces:        toTraceEntries(matched, ev.Ended),
	}
}
