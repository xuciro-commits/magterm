//go:build !windows

package endpoint

import (
	"context"
	"errors"
)

func registerWindowsEndpoint(context.Context, string, string) error {
	return errors.New("Windows only")
}
func unregisterWindowsEndpoint(context.Context, string, string) error {
	return errors.New("Windows only")
}
