package engine

import (
	"errors"
	"os"
	"path/filepath"
)

func (s *Store) NearbyEnabled() bool {
	b, e := os.ReadFile(filepath.Join(s.Dir, "nearby.enabled"))
	return e == nil && string(b) == "1\n"
}
func (s *Store) SetNearbyEnabled(enabled bool) error {
	path := filepath.Join(s.Dir, "nearby.enabled")
	if enabled {
		return writePrivateAtomic(path, []byte("1\n"))
	}
	if e := os.Remove(path); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	return nil
}
