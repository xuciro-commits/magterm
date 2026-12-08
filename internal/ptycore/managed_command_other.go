//go:build !windows

package ptycore

import "os/exec"

// Unix preserves the existing process-group execution semantics.
type ManagedCommand struct{ pid int }

func StartManagedCommand(cmd *exec.Cmd) (*ManagedCommand, error) {
	SetPgidAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &ManagedCommand{pid: cmd.Process.Pid}, nil
}
func (m *ManagedCommand) Terminate() error        { KillProcessGroup(m.pid); return nil }
func (m *ManagedCommand) Signal(sig string) error { return SignalProcessGroup(m.pid, sig) }
func (m *ManagedCommand) Close() error            { return nil }
