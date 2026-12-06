package ptycore

import (
	"errors"
	"path/filepath"
	"strings"
)

// SystemdUnitQuote renders a literal path rather than shell syntax.
func SystemdUnitQuote(s string) (string, error) {
	if !filepath.IsAbs(s) || strings.ContainsAny(s, "\x00\r\n") {
		return "", errors.New("invalid service path")
	}
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	s = strings.ReplaceAll(s, "%", "%%")
	// The first ExecStart token is not environment-expanded; a literal dollar
	// must remain a single dollar. Environment= also uses literal values.
	return "\"" + s + "\"", nil
}
