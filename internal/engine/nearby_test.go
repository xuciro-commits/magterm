package engine

import (
	"testing"
	"time"
)

func TestNearbyPassSlidingDurable(t *testing.T) {
	dir := t.TempDir()
	s, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	start := time.Now().Truncate(time.Second)
	if e = s.CreateNearbyPass("ticket", start); e != nil {
		t.Fatal(e)
	}
	if !s.TouchNearbyPass("ticket", start.Add(29*24*time.Hour)) {
		t.Fatal("valid pass did not renew")
	}
	s.Close()
	s, e = Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if !s.CheckNearbyPass("ticket", start.Add(31*24*time.Hour)) {
		t.Fatal("renewal not durable")
	}
	if s.CheckNearbyPass("ticket", start.Add(59*24*time.Hour)) || s.TouchNearbyPass("ticket", start.Add(59*24*time.Hour)) {
		t.Fatal("expired pass revived")
	}
	if e = s.CreateNearbyPass("second", start); e != nil {
		t.Fatal(e)
	}
	if e = s.RevokeNearbyPass("second"); e != nil {
		t.Fatal(e)
	}
	if s.TouchNearbyPass("second", start) {
		t.Fatal("revoked pass revived")
	}
}
