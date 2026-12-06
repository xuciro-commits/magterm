package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const DefaultTerminalWaitSeconds = 300

func (s *Store) TerminalWaitSeconds() int {
	raw, err := os.ReadFile(filepath.Join(s.Dir, "terminal-wait-seconds"))
	if err == nil {
		n, e := strconv.Atoi(strings.TrimSpace(string(raw)))
		if e == nil && n >= 1 && n <= 3600 {
			return n
		}
	}
	return DefaultTerminalWaitSeconds
}
func (s *Store) SetTerminalWaitSeconds(p Principal, n int) error {
	if !p.Admin {
		return ErrDenied
	}
	if n < 1 || n > 3600 {
		return errors.New("等待时间须为 1–3600 秒")
	}
	return writePrivateAtomic(filepath.Join(s.Dir, "terminal-wait-seconds"), []byte(strconv.Itoa(n)+"\n"))
}
