package engine

import (
	"errors"
	"magterm/internal/ptycore"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultTerminalWaitSeconds = ptycore.MaxInteractionMs / 1000

func (s *Store) TerminalWaitSeconds() int {
	raw, err := os.ReadFile(filepath.Join(s.Dir, "terminal-wait-seconds"))
	if err == nil {
		n, e := strconv.Atoi(strings.TrimSpace(string(raw)))
		if e == nil && n >= 1 && n <= 3600 {
			return min(n, DefaultTerminalWaitSeconds)
		}
	}
	return DefaultTerminalWaitSeconds
}
func (s *Store) SetTerminalWaitSeconds(p Principal, n int) error {
	if !p.Admin {
		return ErrDenied
	}
	if n < 1 || n > DefaultTerminalWaitSeconds {
		return errors.New("等待时间须为 1–60 秒")
	}
	return writePrivateAtomic(filepath.Join(s.Dir, "terminal-wait-seconds"), []byte(strconv.Itoa(n)+"\n"))
}
