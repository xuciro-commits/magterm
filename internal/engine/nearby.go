package engine

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

func (s *Store) NearbyEnabled() bool {
	b, e := os.ReadFile(filepath.Join(s.Dir, "nearby.enabled"))
	return e == nil && string(b) == "1\n"
}
func (s *Store) SetNearbyEnabled(enabled bool) error {
	defer s.relayConnections.invalidate("")
	defer s.invalidateNodeObservations("")
	path := filepath.Join(s.Dir, "nearby.enabled")
	if enabled {
		return writePrivateAtomic(path, []byte("1\n"))
	}
	if e := os.Remove(path); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	return nil
}

// A paired owner has one rolling lease, not an operation permission system.
const NearbyPassTTL = 30 * 24 * time.Hour

func (s *Store) CreateNearbyPass(ticket string, now time.Time) error {
	_, e := s.DB.Exec("INSERT INTO nearby_passes(ticket_hash,expires) VALUES(?,?)", digest(ticket), now.Add(NearbyPassTTL).Unix())
	return e
}
func (s *Store) NearbyPassExpiry(ticket string) int64 {
	var expires int64
	if s.DB.QueryRow("SELECT expires FROM nearby_passes WHERE ticket_hash=?", digest(ticket)).Scan(&expires) != nil {
		return 0
	}
	return expires
}
func (s *Store) CheckNearbyPass(ticket string, now time.Time) bool {
	return s.NearbyPassExpiry(ticket) > now.Unix()
}
func (s *Store) TouchNearbyPass(ticket string, now time.Time) bool {
	// Renew only a still-valid lease; never recreate a missing/revoked record.
	// Reduce writes on ordinary repeated probes (at most once an hour).
	var expires int64
	if e := s.DB.QueryRow("SELECT expires FROM nearby_passes WHERE ticket_hash=?", digest(ticket)).Scan(&expires); e != nil || expires <= now.Unix() {
		return false
	}
	if expires >= now.Add(NearbyPassTTL-time.Hour).Unix() {
		return true
	}
	r, e := s.DB.Exec("UPDATE nearby_passes SET expires=? WHERE ticket_hash=? AND expires>? ", now.Add(NearbyPassTTL).Unix(), digest(ticket), now.Unix())
	if e != nil {
		return false
	}
	n, e := r.RowsAffected()
	return e == nil && n == 1
}
func (s *Store) RevokeNearbyPass(ticket string) error {
	_, e := s.DB.Exec("DELETE FROM nearby_passes WHERE ticket_hash=?", digest(ticket))
	return e
}
