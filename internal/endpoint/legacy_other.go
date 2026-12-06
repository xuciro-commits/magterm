//go:build !darwin && !linux

package endpoint

import (
	"context"
	"errors"
)

type UnixLegacyMigration struct{}

func PrepareUnixLegacyMigration(string, string) (*UnixLegacyMigration, error) { return nil, nil }
func (*UnixLegacyMigration) Rollback() error                                  { return nil }
func (*UnixLegacyMigration) Commit() error                                    { return nil }

func JoinUnixAutostart(string, string, string) (JoinBundle, error) {
	return JoinBundle{}, errors.New("Unix only")
}
func inspectLinuxUnit(context.Context, string) (bool, bool, error) {
	return false, false, errors.New("Linux only")
}
