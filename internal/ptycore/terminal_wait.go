package ptycore

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The waiting command runs inside the existing shell. Its result is a line
// in the PTY stream; expiration never kills the persistent shell.
func TerminalWaitCommand(exe, prompt, id string, seconds int) (string, error) {
	if seconds < 1 || seconds > 3600 || len(prompt) > 16384 || !utf8.ValidString(prompt) || strings.TrimSpace(prompt) == "" {
		return "", errors.New("invalid terminal wait prompt or timeout")
	}
	for _, r := range prompt {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return "", errors.New("terminal prompt contains control characters")
		}
	}
	return "& '" + strings.ReplaceAll(exe, "'", "''") + "' _terminal-wait '" + base64.StdEncoding.EncodeToString([]byte(prompt)) + "' " + strconv.Itoa(seconds) + " '" + id + "'", nil
}
func TerminalWaitResult(id, state, answer string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(answer))
	if encoded == "" {
		encoded = "-"
	}
	return fmt.Sprintf("MAGTERM_INPUT_RESULT %s %s %s", id, state, encoded)
}
