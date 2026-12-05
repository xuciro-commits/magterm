package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// Task accounting is a derived projection of RouteTrace.Finish, never a second
// execution log. Pending increments are bounded, flushed in small transactions
// and never written synchronously by a tool call. An unclean epoch or capacity
// drop is explicitly partial coverage; old pre-checkpoint calls are unknown.
type routeTaskKey struct{ actor, node, handle string }
type routeCheckpoint struct {
	db                 *sql.DB
	epoch              string
	mu                 sync.Mutex
	pending            map[routeTaskKey]RouteMetrics
	dropped            uint64
	closed             bool
	flushMu            sync.Mutex
	notify, stop, done chan struct{}
}

const routeCheckpointPendingLimit = 1024
const routeCheckpointRetainedLimit = 8192
const routeCheckpointBatch = 64

type RouteCheckpointCoverage struct {
	StartedAt     int64  `json:"started_at"`
	UncleanEpochs uint64 `json:"unclean_epochs"`
	DroppedCalls  uint64 `json:"dropped_calls"`
	EvictedTasks  uint64 `json:"evicted_tasks"`
	PendingCalls  uint64 `json:"pending_calls"`
	DurableCalls  uint64 `json:"durable_calls"`
	State         string `json:"state"`
}

func newRouteCheckpoint(db *sql.DB) (*routeCheckpoint, error) {
	if _, e := db.Exec(`CREATE TABLE IF NOT EXISTS route_task_metrics(
 actor TEXT NOT NULL,node TEXT NOT NULL,handle TEXT NOT NULL,metrics TEXT NOT NULL,updated_at INTEGER NOT NULL,
 PRIMARY KEY(actor,node,handle));
 CREATE INDEX IF NOT EXISTS route_task_metrics_updated ON route_task_metrics(updated_at,actor,node,handle);
 CREATE TABLE IF NOT EXISTS route_metric_checkpoint(id INTEGER PRIMARY KEY CHECK(id=1),started_at INTEGER NOT NULL,
 open_epoch TEXT NOT NULL,unclean_epochs INTEGER NOT NULL DEFAULT 0,dropped_calls INTEGER NOT NULL DEFAULT 0,evicted_tasks INTEGER NOT NULL DEFAULT 0);`); e != nil {
		return nil, e
	}
	epoch, e := Random(16)
	if e != nil {
		return nil, e
	}
	tx, e := db.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("INSERT OR IGNORE INTO route_metric_checkpoint(id,started_at,open_epoch) VALUES(1,?,'')", time.Now().UnixMilli()); e != nil {
		return nil, e
	}
	if _, e = tx.Exec("UPDATE route_metric_checkpoint SET unclean_epochs=unclean_epochs+CASE WHEN open_epoch<>'' THEN 1 ELSE 0 END,open_epoch=? WHERE id=1", epoch); e != nil {
		return nil, e
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	j := &routeCheckpoint{db: db, epoch: epoch, pending: make(map[routeTaskKey]RouteMetrics), notify: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	go j.run()
	return j, nil
}
func (j *routeCheckpoint) signal() {
	select {
	case j.notify <- struct{}{}:
	default:
	}
}
func (j *routeCheckpoint) add(r RouteCall) {
	// Only bounded, gateway-attributed task handles enter this projection.
	key := routeTaskKey{r.Actor, r.Node, r.Handle}
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return
	}
	if r.Actor == "" || len(r.Actor) > 256 || r.Node == "" || len(r.Node) > 256 || r.Handle == "" || len(r.Handle) > 128 {
		j.dropped++
		j.mu.Unlock()
		j.signal()
		return
	}
	m, ok := j.pending[key]
	if !ok && len(j.pending) >= routeCheckpointPendingLimit {
		j.dropped++
		j.mu.Unlock()
		j.signal()
		return
	}
	m.add(r)
	j.pending[key] = m
	j.mu.Unlock()
	j.signal()
}
func (j *routeCheckpoint) run() {
	defer close(j.done)
	for {
		select {
		case <-j.stop:
			return
		case <-j.notify:
		}
		// Event-triggered coalescing, no timer or sampling while idle.
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-j.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		select {
		case <-j.notify:
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		e := j.flush(ctx)
		cancel()
		if e != nil {
			continue
		} // failed batch is retained; next real event or close retries
		j.mu.Lock()
		more := len(j.pending) > 0 || j.dropped > 0
		j.mu.Unlock()
		if more {
			j.signal()
		}
	}
}
func (j *routeCheckpoint) flush(ctx context.Context) error {
	j.flushMu.Lock()
	defer j.flushMu.Unlock()
	// Each transaction has a fixed maximum number of task keys.
	for i := 0; i < routeCheckpointPendingLimit/routeCheckpointBatch+1; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		j.mu.Lock()
		n := min(len(j.pending), routeCheckpointBatch)
		if n == 0 && j.dropped == 0 {
			j.mu.Unlock()
			return nil
		}
		batch := make(map[routeTaskKey]RouteMetrics, n)
		for k, v := range j.pending {
			if len(batch) == n {
				break
			}
			batch[k] = v
			delete(j.pending, k)
		}
		dropped := j.dropped
		j.dropped = 0
		j.mu.Unlock()
		if e := j.persist(ctx, batch, dropped); e != nil {
			j.mu.Lock()
			j.dropped += dropped
			for k, v := range batch {
				m, ok := j.pending[k]
				if !ok && len(j.pending) >= routeCheckpointPendingLimit {
					j.dropped += v.Calls
					continue
				}
				m.merge(v)
				j.pending[k] = m
			}
			j.mu.Unlock()
			return e
		}
	}
	return nil
}
func (j *routeCheckpoint) persist(ctx context.Context, batch map[routeTaskKey]RouteMetrics, dropped uint64) error {
	tx, e := j.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	for k, v := range batch {
		m, e := readRouteMetrics(ctx, tx, k)
		if e != nil {
			return e
		}
		m.merge(v)
		raw, e := json.Marshal(m)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO route_task_metrics(actor,node,handle,metrics,updated_at) VALUES(?,?,?,?,?)
 ON CONFLICT(actor,node,handle) DO UPDATE SET metrics=excluded.metrics,updated_at=excluded.updated_at`, k.actor, k.node, k.handle, string(raw), now); e != nil {
			return e
		}
	}
	var n int
	if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM route_task_metrics").Scan(&n); e != nil {
		return e
	}
	evicted := max(0, n-routeCheckpointRetainedLimit)
	if evicted > 0 {
		if _, e = tx.ExecContext(ctx, `DELETE FROM route_task_metrics WHERE rowid IN
 (SELECT rowid FROM route_task_metrics ORDER BY updated_at,actor,node,handle LIMIT ?)`, evicted); e != nil {
			return e
		}
	}
	if dropped > 0 || evicted > 0 {
		if _, e = tx.ExecContext(ctx, "UPDATE route_metric_checkpoint SET dropped_calls=dropped_calls+?,evicted_tasks=evicted_tasks+? WHERE id=1", dropped, evicted); e != nil {
			return e
		}
	}
	return tx.Commit()
}

type routeMetricReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readRouteMetrics(ctx context.Context, db routeMetricReader, k routeTaskKey) (RouteMetrics, error) {
	var m RouteMetrics
	var raw string
	e := db.QueryRowContext(ctx, "SELECT metrics FROM route_task_metrics WHERE actor=? AND node=? AND handle=?", k.actor, k.node, k.handle).Scan(&raw)
	if errors.Is(e, sql.ErrNoRows) {
		return m, nil
	}
	if e != nil {
		return m, e
	}
	e = json.Unmarshal([]byte(raw), &m)
	return m, e
}
func (j *routeCheckpoint) query(k routeTaskKey) (RouteMetrics, RouteCheckpointCoverage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	j.flushMu.Lock()
	defer j.flushMu.Unlock()
	m, e := readRouteMetrics(ctx, j.db, k)
	cov := RouteCheckpointCoverage{State: "unknown"}
	if e != nil {
		return m, cov, e
	}
	cov.DurableCalls = m.Calls
	e = j.db.QueryRowContext(ctx, "SELECT started_at,unclean_epochs,dropped_calls,evicted_tasks FROM route_metric_checkpoint WHERE id=1").
		Scan(&cov.StartedAt, &cov.UncleanEpochs, &cov.DroppedCalls, &cov.EvictedTasks)
	if e != nil {
		return m, cov, e
	}
	j.mu.Lock()
	pending := j.pending[k]
	cov.DroppedCalls += j.dropped
	j.mu.Unlock()
	cov.PendingCalls = pending.Calls
	m.merge(pending)
	cov.State = "since_checkpoint_start"
	if cov.UncleanEpochs != 0 || cov.DroppedCalls != 0 || cov.EvictedTasks != 0 {
		cov.State = "partial"
	}
	return m, cov, nil
}
func (j *routeCheckpoint) close(clean bool) {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return
	}
	j.closed = true
	j.mu.Unlock()
	close(j.stop)
	<-j.done
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	e := j.flush(ctx)
	j.mu.Lock()
	empty := len(j.pending) == 0 && j.dropped == 0
	j.mu.Unlock()
	// Never mark an epoch clean if active invocations or undurable increments
	// remain, or if another store opened this DB after this epoch.
	if clean && e == nil && empty {
		_, _ = j.db.ExecContext(ctx, "UPDATE route_metric_checkpoint SET open_epoch='' WHERE id=1 AND open_epoch=?", j.epoch)
	}
}
func (t *RouteTrace) attachTaskCheckpoint(db *sql.DB) error {
	j, e := newRouteCheckpoint(db)
	if e != nil {
		return e
	}
	t.mu.Lock()
	t.checkpoint = j
	t.mu.Unlock()
	return nil
}
func (t *RouteTrace) closeTaskCheckpoint() {
	t.mu.Lock()
	j := t.checkpoint
	t.checkpoint = nil
	clean := len(t.active) == 0
	t.mu.Unlock()
	if j != nil {
		j.close(clean)
	}
}
