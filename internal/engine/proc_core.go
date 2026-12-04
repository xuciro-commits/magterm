package engine

import (
	"magterm/internal/ptycore"
	"os/exec"
)

type localPTY = ptycore.LocalPTY

func buildLocalShellCommand(sh, command string, persistent bool) *exec.Cmd {
	return ptycore.BuildShellCommand(sh, command, persistent)
}
