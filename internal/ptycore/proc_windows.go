//go:build windows

package ptycore

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const procThreadAttributePseudoConsole = 0x00020016

var procUpdateProcThreadAttr = windows.NewLazySystemDLL("kernel32.dll").NewProc("UpdateProcThreadAttribute")

func BindPseudoConsoleAttr(attrList *windows.ProcThreadAttributeListContainer, hpc windows.Handle) error {
	r1, _, e1 := procUpdateProcThreadAttr.Call(
		uintptr(unsafe.Pointer(attrList.List())),
		0,
		procThreadAttributePseudoConsole,
		uintptr(hpc),
		unsafe.Sizeof(hpc),
		0,
		0,
	)
	if r1 == 0 {
		return e1
	}
	return nil
}

type winConPTY struct {
	mu       sync.Mutex
	hpc      windows.Handle
	inWrite  *os.File
	outRead  *os.File
	procH    windows.Handle
	threadH  windows.Handle
	jobH     windows.Handle
	pid      int
	closed   bool
	attrList *windows.ProcThreadAttributeListContainer
}

// NewConPTY takes ownership of the console, pipes and process handles.
func NewConPTY(hpc windows.Handle, inFile, outFile *os.File, pi windows.ProcessInformation, jobH windows.Handle, attrList *windows.ProcThreadAttributeListContainer) LocalPTY {
	return &winConPTY{hpc: hpc, inWrite: inFile, outRead: outFile, procH: pi.Process, threadH: pi.Thread, jobH: jobH, pid: int(pi.ProcessId), attrList: attrList}
}

func (w *winConPTY) Read(p []byte) (int, error)  { return w.outRead.Read(p) }
func (w *winConPTY) Write(p []byte) (int, error) { return w.inWrite.Write(p) }
func (w *winConPTY) PID() int                    { return w.pid }

func (w *winConPTY) Resize(cols, rows uint16) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.hpc == 0 {
		return nil
	}
	return windows.ResizePseudoConsole(w.hpc, windows.Coord{X: int16(cols), Y: int16(rows)})
}

func (w *winConPTY) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.hpc != 0 {
		windows.ClosePseudoConsole(w.hpc)
		w.hpc = 0
	}
	if w.inWrite != nil {
		_ = w.inWrite.Close()
	}
	if w.outRead != nil {
		_ = w.outRead.Close()
	}
	if w.attrList != nil {
		w.attrList.Delete()
		w.attrList = nil
	}
	if w.threadH != 0 {
		_ = windows.CloseHandle(w.threadH)
		w.threadH = 0
	}
	if w.procH != 0 {
		_ = windows.CloseHandle(w.procH)
		w.procH = 0
	}
	if w.jobH != 0 {
		_ = windows.CloseHandle(w.jobH)
		w.jobH = 0
	}
	return nil
}

func (w *winConPTY) Wait() (*int, string, error) {
	if w.procH == 0 {
		return nil, "", errors.New("process not started")
	}
	_, wErr := windows.WaitForSingleObject(w.procH, windows.INFINITE)
	var ec uint32
	var codePtr *int
	if windows.GetExitCodeProcess(w.procH, &ec) == nil {
		c := int(ec)
		codePtr = &c
	}
	w.mu.Lock()
	if w.hpc != 0 {
		windows.ClosePseudoConsole(w.hpc)
		w.hpc = 0
	}
	w.mu.Unlock()
	if wErr != nil {
		return codePtr, "", wErr
	}
	if codePtr != nil && *codePtr != 0 {
		return codePtr, "", fmt.Errorf("exit status %d", *codePtr)
	}
	return codePtr, "", nil
}

func (w *winConPTY) Signal(sigUpper string, _ bool) error {
	switch strings.ToUpper(strings.TrimSpace(sigUpper)) {
	case "INT", "SIGINT":
		_, _ = w.inWrite.Write([]byte{0x03})
		return nil
	case "TSTP", "SIGTSTP":
		_, _ = w.inWrite.Write([]byte{0x1a})
		return nil
	case "CONT", "SIGCONT":
		return nil
	case "TERM", "SIGTERM", "KILL", "SIGKILL", "HUP", "SIGHUP", "QUIT", "SIGQUIT":
		w.mu.Lock()
		jh := w.jobH
		ph := w.procH
		w.mu.Unlock()
		if jh != 0 {
			_ = windows.TerminateJobObject(jh, 1)
		} else if ph != 0 {
			_ = windows.TerminateProcess(ph, 1)
		}
		return nil
	default:
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
}

func CreateKillOnCloseJob() windows.Handle {
	jh, err := windows.CreateJobObject(nil, nil)
	if err != nil || jh == 0 {
		return 0
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, _ = windows.SetInformationJobObject(
		jh,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	return jh
}

func EncodeWindowsEnvBlock(env []string) (*uint16, []uint16) {
	var buf []uint16
	for _, entry := range env {
		if entry == "" {
			continue
		}
		buf = append(buf, utf16.Encode([]rune(entry))...)
		buf = append(buf, 0)
	}
	buf = append(buf, 0)
	if len(buf) == 1 {
		buf = append(buf, 0)
	}
	return &buf[0], buf
}

func BuildWinCommandLine(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = syscall.EscapeArg(a)
	}
	return strings.Join(parts, " ")
}

func IsPowerShellExe(sh string) bool {
	base := strings.ToLower(filepath.Base(sh))
	return strings.HasPrefix(base, "pwsh") || strings.HasPrefix(base, "powershell")
}

func StartLocalPTY(sp LaunchSpec) (LocalPTY, error) {
	cols, rows := sp.Cols, sp.Rows
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 36
	}
	var ptyInRead, ptyInWrite windows.Handle
	if err := windows.CreatePipe(&ptyInRead, &ptyInWrite, nil, 0); err != nil {
		return nil, err
	}
	var ptyOutRead, ptyOutWrite windows.Handle
	if err := windows.CreatePipe(&ptyOutRead, &ptyOutWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		return nil, err
	}
	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, ptyInRead, ptyOutWrite, 0, &hpc); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		_ = windows.CloseHandle(ptyOutWrite)
		return nil, err
	}
	_ = windows.CloseHandle(ptyInRead)
	_ = windows.CloseHandle(ptyOutWrite)

	inFile := os.NewFile(uintptr(ptyInWrite), "conpty-in")
	outFile := os.NewFile(uintptr(ptyOutRead), "conpty-out")
	cleanup := func(attr *windows.ProcThreadAttributeListContainer) {
		windows.ClosePseudoConsole(hpc)
		_ = inFile.Close()
		_ = outFile.Close()
		if attr != nil {
			attr.Delete()
		}
	}

	const psUTF8 = "[Console]::InputEncoding=[Console]::OutputEncoding=$OutputEncoding=[System.Text.UTF8Encoding]::new($false); $global:LASTEXITCODE=0"
	sh := UserShell()
	var argv []string
	if sp.Persistent {
		if IsPowerShellExe(sh) {
			argv = []string{sh, "-NoLogo", "-NoExit", "-Command", psUTF8}
		} else {
			argv = []string{sh}
		}
	} else if sp.Command != "" {
		if IsPowerShellExe(sh) {
			argv = []string{sh, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", psUTF8 + "\n" + sp.Command}
		} else {
			argv = []string{sh, "/d", "/s", "/c", sp.Command}
		}
	} else {
		argv = sp.Argv
	}

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		cleanup(nil)
		return nil, err
	}
	if err := BindPseudoConsoleAttr(attrList, hpc); err != nil {
		cleanup(attrList)
		return nil, err
	}

	envBase := MergeEnv(sp.Env, map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"})
	envPtr, envKeep := EncodeWindowsEnvBlock(envBase)
	cmdLinePtr, err := windows.UTF16PtrFromString(BuildWinCommandLine(argv))
	if err != nil {
		cleanup(attrList)
		return nil, err
	}
	var cwdPtr *uint16
	if sp.Cwd != "" {
		cwdPtr, _ = windows.UTF16PtrFromString(sp.Cwd)
	}
	var siEx windows.StartupInfoEx
	siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.ProcThreadAttributeList = attrList.List()

	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP)
	if err := windows.CreateProcess(nil, cmdLinePtr, nil, nil, false, flags, envPtr, cwdPtr, &siEx.StartupInfo, &pi); err != nil {
		_ = envKeep
		cleanup(attrList)
		return nil, err
	}
	_ = envKeep
	jobH := CreateKillOnCloseJob()
	if jobH != 0 {
		_ = windows.AssignProcessToJobObject(jobH, pi.Process)
	}
	return NewConPTY(hpc, inFile, outFile, pi, jobH, attrList), nil
}

func BuildShellCommand(sh, command string, persistent bool) *exec.Cmd {
	if IsPowerShellExe(sh) {
		if persistent {
			return exec.Command(sh, "-NoLogo", "-NoProfile", "-NoExit", "-Command", "-")
		}
		utf8Cmd := "[Console]::InputEncoding=[Console]::OutputEncoding=$OutputEncoding=[System.Text.UTF8Encoding]::new($false); $global:LASTEXITCODE=0\n" + command
		return exec.Command(sh, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", utf8Cmd)
	}
	if persistent {
		return exec.Command(sh, "/q")
	}
	return exec.Command(sh, "/d", "/s", "/c", command)
}

func SetPgidAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
}

func SignalProcessGroup(pid int, sigUpper string) error {
	switch strings.ToUpper(strings.TrimSpace(sigUpper)) {
	case "INT", "SIGINT":
		if pid > 0 {
			_ = windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
		}
		return nil
	case "TSTP", "SIGTSTP", "CONT", "SIGCONT":
		return nil
	case "TERM", "SIGTERM", "KILL", "SIGKILL", "HUP", "SIGHUP", "QUIT", "SIGQUIT":
		KillProcessGroup(pid)
		return nil
	default:
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
}

func KillProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
