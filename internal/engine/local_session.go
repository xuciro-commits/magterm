package engine

import (
	"time"
)

const LocalHeartbeatInterval = 5 * time.Second
const LocalSessionTTL = 18 * time.Second

// A session is a lease, not an authorization. Every heartbeat rechecks the
// named client inside the write transaction; another client cannot renew it.
func (s *Store) LocalHeartbeat(p Principal, id string) error {
	if p.Admin || !validJob.MatchString(id) {
		return ErrDenied
	}
	now := time.Now().UnixMilli()
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec(`INSERT INTO local_sessions(name,id,last_seen,closed_at)
 SELECT l.name,?,?,0 FROM local_clients l JOIN clients c ON c.name=l.name WHERE l.name=? AND c.revoked=0
 ON CONFLICT(name,id) DO UPDATE SET last_seen=excluded.last_seen WHERE local_sessions.closed_at=0`, id, now, p.Name)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n == 0 {
		return ErrDenied
	}
	if _, e = tx.Exec("UPDATE local_clients SET last_seen=? WHERE name=?", now, p.Name); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	s.CollabConnHeartbeat(p.Name, "stdio_"+id[:16])
	return nil
}

func (s *Store) LocalDisconnect(p Principal, id string) error {
	if p.Admin || !validJob.MatchString(id) {
		return ErrDenied
	}
	// Closing an unknown or already closed lease is idempotent. A delayed
	// heartbeat cannot reopen a closed lease.
	_, e := s.DB.Exec(`INSERT INTO local_sessions(name,id,last_seen,closed_at)
 SELECT l.name,?,0,? FROM local_clients l JOIN clients c ON c.name=l.name WHERE l.name=? AND c.revoked=0
 ON CONFLICT(name,id) DO UPDATE SET closed_at=excluded.closed_at WHERE local_sessions.closed_at=0`, id, time.Now().UnixMilli(), p.Name)
	s.CollabConnDisconnect(p.Name, "stdio_"+id[:16])
	return e
}

func (s *Store) pruneLocalSessions(now int64) error {
	_, e := s.DB.Exec("DELETE FROM local_sessions WHERE max(last_seen,closed_at) < ?", now-24*time.Hour.Milliseconds())
	return e
}
