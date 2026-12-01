package engine

import (
	"time"
)

// The relay is stateless. Retain a private, identity-bound delivery record on
// the controller when the authoritative registration is removed. It is never
// considered a live node or returned as an execution route.
type RelayRevocation struct {
	Device   RelayDevice
	Attempts int
}

func (s *Store) DueRelayRevocations(now time.Time) ([]RelayRevocation, error) {
	rows, e := s.DB.Query("SELECT name,address,controller_seed,endpoint_id,endpoint_pin,attempts FROM relay_revocations WHERE next_attempt<=? ORDER BY next_attempt,created LIMIT 8", now.UnixMilli())
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []RelayRevocation
	for rows.Next() {
		var r RelayRevocation
		v := &r.Device
		if e = rows.Scan(&v.Name, &v.Address, &v.ControllerSeed, &v.EndpointID, &v.EndpointPin, &r.Attempts); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) RecordRelayRevocation(r RelayRevocation, ack bool, now time.Time) error {
	if ack {
		_, e := s.DB.Exec("DELETE FROM relay_revocations WHERE controller_seed=? AND endpoint_id=?", r.Device.ControllerSeed, r.Device.EndpointID)
		return e
	}
	shift := r.Attempts
	if shift > 8 {
		shift = 8
	}
	if shift < 0 {
		shift = 0
	}
	delay := time.Duration(5*(1<<shift)) * time.Second
	_, e := s.DB.Exec("UPDATE relay_revocations SET attempts=attempts+1,next_attempt=? WHERE controller_seed=? AND endpoint_id=? AND attempts=?", now.Add(delay).UnixMilli(), r.Device.ControllerSeed, r.Device.EndpointID, r.Attempts)
	return e
}

// Only this safe projection may be returned to management clients.
type RelayRevocationView struct {
	Name        string `json:"name"`
	Created     int64  `json:"created"`
	NextAttempt int64  `json:"next_attempt"`
	Attempts    int    `json:"attempts"`
}

func (s *Store) RelayRevocationStatus() (int, []RelayRevocationView, error) {
	var total int
	if e := s.DB.QueryRow("SELECT count(*) FROM relay_revocations").Scan(&total); e != nil {
		return 0, nil, e
	}
	rows, e := s.DB.Query("SELECT name,created,next_attempt,attempts FROM relay_revocations ORDER BY created DESC LIMIT 100")
	if e != nil {
		return 0, nil, e
	}
	defer rows.Close()
	out := []RelayRevocationView{}
	for rows.Next() {
		var v RelayRevocationView
		if e = rows.Scan(&v.Name, &v.Created, &v.NextAttempt, &v.Attempts); e != nil {
			return 0, nil, e
		}
		out = append(out, v)
	}
	return total, out, rows.Err()
}
