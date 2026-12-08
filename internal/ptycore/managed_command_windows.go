//go:build windows

package ptycore

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ManagedCommand owns exactly one Windows job object. The child cannot execute
// before job assignment succeeds. Closing the handle kills remaining descendants,
// including when the parent has exited normally.
type ManagedCommand struct {
	mu  sync.Mutex
	job windows.Handle
	pid int
}

var getProcessIDOfThread = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetProcessIdOfThread")

func initialThread(pid uint32) (windows.Handle, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	var id uint32
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		if id != 0 {
			return 0, fmt.Errorf("suspended process %d has more than one thread", pid)
		}
		id = entry.ThreadID
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return 0, err
	}
	if id == 0 {
		return 0, fmt.Errorf("suspended process %d has no initial thread", pid)
	}
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME|windows.THREAD_QUERY_LIMITED_INFORMATION, false, id)
	if err != nil {
		return 0, err
	}
	owner, _, callErr := getProcessIDOfThread.Call(uintptr(thread))
	if uint32(owner) != pid {
		windows.CloseHandle(thread)
		return 0, fmt.Errorf("initial thread owner mismatch: %d != %d (%v)", owner, pid, callErr)
	}
	return thread, nil
}

func StartManagedCommand(cmd *exec.Cmd) (_ *ManagedCommand, err error) {
	SetPgidAttr(cmd)
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create command job object: %w", err)
	}
	tree := &ManagedCommand{job: job}
	started, success := false, false
	defer func() {
		if success {
			return
		}
		err = errors.Join(err, tree.Close())
		if started {
			// Until assignment and resume succeed the root is suspended, or
			// contained by the job. Never resume an unowned process.
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return nil, fmt.Errorf("configure command job object: %w", err)
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	started = true
	tree.pid = cmd.Process.Pid
	var assignErr error
	if err = cmd.Process.WithHandle(func(h uintptr) { assignErr = windows.AssignProcessToJobObject(job, windows.Handle(h)) }); err != nil {
		return nil, fmt.Errorf("obtain suspended process handle: %w", err)
	}
	if assignErr != nil {
		return nil, fmt.Errorf("assign suspended process to command job: %w", assignErr)
	}
	thread, err := initialThread(uint32(tree.pid))
	if err != nil {
		return nil, fmt.Errorf("locate suspended initial thread: %w", err)
	}
	defer windows.CloseHandle(thread)
	count, err := windows.ResumeThread(thread)
	if err != nil {
		return nil, fmt.Errorf("resume managed command: %w", err)
	}
	if count != 1 {
		return nil, fmt.Errorf("unexpected initial suspend count %d", count)
	}
	success = true
	return tree, nil
}

func (m *ManagedCommand) Terminate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job == 0 {
		return nil
	}
	if err := windows.TerminateJobObject(m.job, 1); err != nil {
		// KILL_ON_JOB_CLOSE is also a kernel-enforced cleanup path. Do not
		// pretend the request succeeded if neither operation succeeds.
		if closeErr := windows.CloseHandle(m.job); closeErr != nil {
			return errors.Join(fmt.Errorf("terminate command job object: %w", err), fmt.Errorf("close command job object: %w", closeErr))
		}
		m.job = 0
	}
	return nil
}

func (m *ManagedCommand) Signal(sig string) error {
	switch strings.ToUpper(strings.TrimSpace(sig)) {
	case "TERM", "SIGTERM", "KILL", "SIGKILL", "HUP", "SIGHUP", "QUIT", "SIGQUIT":
		return m.Terminate()
	default:
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.job == 0 {
			return nil
		}
		return SignalProcessGroup(m.pid, sig)
	}
}

func (m *ManagedCommand) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job == 0 {
		return nil
	}
	if err := windows.CloseHandle(m.job); err != nil {
		return fmt.Errorf("close command job object: %w", err)
	}
	m.job = 0
	return nil
}
