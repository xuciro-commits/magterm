package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

// MCP calls are RPC jobs, not shell processes. Their result is persisted as
// the original typed wire payload; an interrupted call is never replayed.
type MCPJob struct {
	ID               string
	Actor            string
	Node             string
	Capability       string
	Operation        string
	Revision         int64
	State            string
	Created, Updated int64
	Result           []byte
	Error            string
}

func (j MCPJob) Active() bool { return j.State == "running" || j.State == StateWaitingForHuman }

type MCPJobRuntime struct {
	mu      sync.Mutex
	running map[string]context.CancelFunc
	closed  bool
	wg      sync.WaitGroup
}

const mcpJobCols = "id,actor,node,capability,operation,revision,state,created,updated"

func scanMCPJob(row interface{ Scan(...any) error }, payload bool) (MCPJob, error) {
	var j MCPJob
	fields := []any{&j.ID, &j.Actor, &j.Node, &j.Capability, &j.Operation, &j.Revision, &j.State, &j.Created, &j.Updated}
	if payload {
		fields = append(fields, &j.Result, &j.Error)
	}
	e := row.Scan(fields...)
	if errors.Is(e, sql.ErrNoRows) {
		e = ErrNotFound
	}
	if j.Node == "" {
		j.Node = "local"
	}
	return j, e
}

// Only the daemon holding the data-dir lock calls this on startup.
func (s *Store) RecoverMCPJobs() error {
	_ = s.ExpireStaleHumanAsks()
	_, e := s.DB.Exec("UPDATE mcp_jobs SET state='interrupted',error='gateway restarted; remote outcome unknown',updated=? WHERE state='running'", time.Now().UnixMilli())
	return e
}
func (s *Store) MCPJob(p Principal, id string) (MCPJob, error) {
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return MCPJob{}, e
	}
	j, e := scanMCPJob(s.DB.QueryRow("SELECT "+mcpJobCols+",result,error FROM mcp_jobs WHERE id=?", id), true)
	if e != nil {
		return j, e
	}
	if !fresh.OwnsTask(j.Actor, j.Node) {
		return MCPJob{}, ErrDenied
	}
	return j, nil
}
func (s *Store) MCPJobs(p Principal, node string, active bool, limit int) ([]MCPJob, error) {
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return nil, e
	}
	return s.listRPCTasks(fresh, node, active, "", limit)
}
func (s *Store) listRPCTasks(fresh Principal, node string, active bool, state string, limit int) ([]MCPJob, error) {
	q := "SELECT " + mcpJobCols + " FROM mcp_jobs WHERE 1=1"
	var args []any
	if !fresh.IsOwner() {
		q += " AND actor=?"
		args = append(args, fresh.Name)
	}
	scope, vals := taskNodeScope(fresh, node)
	q += scope
	args = append(args, vals...)
	if e := s.ExpireStaleHumanAsks(); e != nil {
		return nil, e
	}
	if active {
		q += " AND state IN ('running','waiting_for_human')"
	}
	if state != "" {
		q += " AND state=?"
		args = append(args, state)
	}
	q += " ORDER BY (state IN ('running','waiting_for_human')) DESC,created DESC,id DESC LIMIT ?"
	args = append(args, limit)
	rows, e := s.DB.Query(q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []MCPJob
	for rows.Next() {
		j, e := scanMCPJob(rows, false)
		if e != nil {
			return nil, e
		}
		if fresh.AllowsNode(j.Node) {
			out = append(out, j)
		}
	}
	return out, rows.Err()
}
func (s *Store) StartMCPJob(p Principal, cfg MCPServer, operation, requestID, fingerprint string, timeout time.Duration, authorize func() error, run func(context.Context) ([]byte, bool, error)) (MCPJob, bool, error) {
	rt := &s.MCPJobRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed {
		return MCPJob{}, false, errors.New("MCP job runtime closed")
	}
	if e := authorize(); e != nil {
		return MCPJob{}, false, e
	}
	if e := validateRPCRequestID(requestID); e != nil {
		return MCPJob{}, false, WithEffect(e, EffectNone)
	}
	if id, e := lookupRequest(s.DB, rpcRequests, p.Name, requestID, fingerprint); e != nil {
		return MCPJob{}, false, WithEffect(e, EffectNone)
	} else if id != "" {
		j, e := s.MCPJob(p, id)
		return j, true, WithEffect(e, EffectUnknown)
	}
	if len(rt.running) >= MaxActive {
		return MCPJob{}, false, ErrCapacity
	}
	// Bound retained result bytes while keeping request identities as tombstones.
	// Never replay a completed RPC just because its payload has expired.
	if _, e := s.DB.Exec("UPDATE mcp_jobs SET result=NULL,error=CASE WHEN result IS NOT NULL THEN 'retained job metadata; result expired' ELSE error END WHERE capability<>'human' AND state NOT IN ('running','waiting_for_human') AND result IS NOT NULL AND id NOT IN (SELECT id FROM mcp_jobs WHERE capability<>'human' AND state NOT IN ('running','waiting_for_human') ORDER BY updated DESC LIMIT 63)"); e != nil {
		return MCPJob{}, false, e
	}
	id, e := Random(16)
	if e != nil {
		return MCPJob{}, false, e
	}
	j := MCPJob{ID: "mcpjob-" + id, Actor: p.Name, Node: cfg.Node, Capability: cfg.ID, Operation: operation, Revision: cfg.Revision, State: "running", Created: time.Now().UnixMilli()}
	j.Updated = j.Created
	if _, e = s.DB.Exec("INSERT INTO mcp_jobs(id,actor,node,capability,operation,revision,request_id,fingerprint,state,created,updated) VALUES(?,?,?,?,?,?,?,?,'running',?,?)", j.ID, j.Actor, j.Node, j.Capability, j.Operation, j.Revision, requestID, fingerprint, j.Created, j.Updated); e != nil {
		return MCPJob{}, false, e
	}
	ctx, cancel := context.WithCancel(context.Background())
	if timeout > 0 {
		var deadlineCancel context.CancelFunc
		ctx, deadlineCancel = context.WithTimeout(ctx, timeout)
		baseCancel := cancel
		cancel = func() { deadlineCancel(); baseCancel() }
	}
	if rt.running == nil {
		rt.running = map[string]context.CancelFunc{}
	}
	rt.running[j.ID] = cancel
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		defer cancel()
		stop := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					if authorize() != nil {
						cancel()
						return
					}
				}
			}
		}()
		result, failed, err := run(ctx)
		close(stop)
		<-watchDone
		state, msg := "succeeded", ""
		if err != nil {
			state = "failed"
			msg = err.Error()
		}
		if failed {
			state = "failed"
		}
		if ctx.Err() != nil {
			result = nil
			msg = "RPC cancelled locally; downstream side effects may already have occurred"
			state = "cancelled"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				state = "timed_out"
			}
		}
		if e := authorize(); e != nil {
			result = nil
			state = "cancelled"
			msg = "authorization or configuration changed; remote outcome unknown"
		}
		if len(result) > 4<<20 {
			result = nil
			state = "failed"
			msg = "MCP result exceeds transport limit"
		}
		if len(msg) > 1024 {
			msg = msg[:1024]
		}
		// Persist before releasing the active slot. No result is fabricated on error.
		_, _ = s.DB.Exec("UPDATE mcp_jobs SET state=?,result=?,error=?,updated=? WHERE id=? AND state='running'", state, result, msg, time.Now().UnixMilli(), j.ID)
		rt.mu.Lock()
		delete(rt.running, j.ID)
		rt.mu.Unlock()
	}()
	return j, false, nil
}
func (s *Store) CancelMCPJob(p Principal, id string) error {
	j, e := s.MCPJob(p, id)
	if e != nil {
		return e
	}
	if !j.Active() {
		return nil
	}
	if j.State == StateWaitingForHuman {
		res, err := s.DB.Exec("UPDATE mcp_jobs SET state='cancelled',error='cancelled before human response',updated=? WHERE id=? AND state=?", time.Now().UnixMilli(), id, StateWaitingForHuman)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				broadcastHumanAskChange()
				notifyHumanAsksTerminated(s, []string{id})
			}
		}
		return err
	}
	rt := &s.MCPJobRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if cancel := rt.running[id]; cancel != nil {
		cancel()
		return nil
	}
	return fmt.Errorf("MCP job has no active lease; remote outcome unknown")
}
func (s *Store) WaitMCPJob(ctx context.Context, p Principal, id string, waitMs int) (MCPJob, error) {
	j, e := s.MCPJob(p, id)
	if e != nil || !j.Active() || waitMs <= 0 {
		return j, e
	}
	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()
	for {
		askSig := humanAskSignal()
		select {
		case <-ctx.Done():
			return j, ctx.Err()
		case <-timer.C:
			_ = s.ExpireStaleHumanAsks()
			return s.MCPJob(p, id)
		case <-askSig:
			j, e = s.MCPJob(p, id)
			if e != nil || !j.Active() {
				return j, e
			}
		case <-ticker.C:
			_ = s.ExpireStaleHumanAsks()
			j, e = s.MCPJob(p, id)
			if e != nil || !j.Active() {
				return j, e
			}
		}
	}
}
func (r *MCPJobRuntime) Close() {
	r.mu.Lock()
	r.closed = true
	for _, cancel := range r.running {
		cancel()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// Cancel active jobs immediately at explicit grant/revoke/config changes. The
// periodic live authorization check covers workspace and node policy changes.
func (s *Store) CancelMCPJobsFor(actor, capability string) {
	s.CapabilityRuntime.Invalidate(actor, capability)
	selQ := "SELECT id FROM mcp_jobs WHERE state=?"
	selArgs := []any{StateWaitingForHuman}
	if actor != "" {
		selQ += " AND actor=?"
		selArgs = append(selArgs, actor)
	}
	if capability != "" {
		selQ += " AND capability=?"
		selArgs = append(selArgs, capability)
	}
	var waitingIDs []string
	if wRows, wErr := s.DB.Query(selQ, selArgs...); wErr == nil {
		for wRows.Next() {
			var wid string
			if wRows.Scan(&wid) == nil {
				waitingIDs = append(waitingIDs, wid)
			}
		}
		wRows.Close()
	}
	var cancelledWaiting []string
	nowMs := time.Now().UnixMilli()
	for _, wid := range waitingIDs {
		if res, err := s.DB.Exec("UPDATE mcp_jobs SET state='cancelled',error='cancelled by owner or grant change',updated=? WHERE id=? AND state=?", nowMs, wid, StateWaitingForHuman); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				cancelledWaiting = append(cancelledWaiting, wid)
			}
		}
	}
	if len(cancelledWaiting) > 0 {
		broadcastHumanAskChange()
		notifyHumanAsksTerminated(s, cancelledWaiting)
	}
	q := "SELECT id FROM mcp_jobs WHERE state='running'"
	var args []any
	if actor != "" {
		q += " AND actor=?"
		args = append(args, actor)
	}
	if capability != "" {
		q += " AND capability=?"
		args = append(args, capability)
	}
	rows, e := s.DB.Query(q, args...)
	if e != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	rt := &s.MCPJobRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, id := range ids {
		if cancel := rt.running[id]; cancel != nil {
			cancel()
		}
	}
}
