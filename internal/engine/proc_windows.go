//go:build windows

package engine

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type localPTY interface {
	io.ReadWriteCloser
	Resize(cols, rows uint16) error
	PID() int
	Wait() (*int, string, error)
	Signal(sigUpper string, persistent bool) error
}

const procThreadAttributePseudoConsole = 0x00020016

var procUpdateProcThreadAttr = windows.NewLazySystemDLL("kernel32.dll").NewProc("UpdateProcThreadAttribute")

func bindPseudoConsoleAttr(attrList *windows.ProcThreadAttributeListContainer, hpc windows.Handle) error {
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
		// Closing HPCON flushes remaining VT bytes and signals EOF on outRead.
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
	canon, ok := normalizeSignalName(sigUpper)
	if !ok {
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
	switch canon {
	case "SIGINT":
		_, _ = w.inWrite.Write([]byte{0x03})
		return nil
	case "SIGTSTP":
		_, _ = w.inWrite.Write([]byte{0x1a})
		return nil
	case "SIGCONT":
		return nil
	default:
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
	}
}

func createKillOnCloseJob() windows.Handle {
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

func encodeWindowsEnvBlock(env []string) (*uint16, []uint16) {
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

func buildWinCommandLine(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = syscall.EscapeArg(a)
	}
	return strings.Join(parts, " ")
}

func isPowerShellExe(sh string) bool {
	base := strings.ToLower(filepath.Base(sh))
	return strings.HasPrefix(base, "pwsh") || strings.HasPrefix(base, "powershell")
}

func startLocalPTY(s *Store, id string, j Job, envBase []string, localCmd string, beforeStart func() (bool, error)) (localPTY, bool, error) {
	cols, rows := j.Spec.Cols, j.Spec.Rows
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 36
	}

	var ptyInRead, ptyInWrite windows.Handle
	if err := windows.CreatePipe(&ptyInRead, &ptyInWrite, nil, 0); err != nil {
		return nil, false, fmt.Errorf("创建 ConPTY 输入管道失败：%w", err)
	}
	var ptyOutRead, ptyOutWrite windows.Handle
	if err := windows.CreatePipe(&ptyOutRead, &ptyOutWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		return nil, false, fmt.Errorf("创建 ConPTY 输出管道失败：%w", err)
	}

	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, ptyInRead, ptyOutWrite, 0, &hpc); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		_ = windows.CloseHandle(ptyOutWrite)
		return nil, false, fmt.Errorf("创建 Windows ConPTY 失败：%w", err)
	}
	_ = windows.CloseHandle(ptyInRead)
	_ = windows.CloseHandle(ptyOutWrite)

	inFile := os.NewFile(uintptr(ptyInWrite), "conpty-in")
	outFile := os.NewFile(uintptr(ptyOutRead), "conpty-out")

	cleanupFail := func(attr *windows.ProcThreadAttributeListContainer) {
		windows.ClosePseudoConsole(hpc)
		_ = inFile.Close()
		_ = outFile.Close()
		if attr != nil {
			attr.Delete()
		}
	}

	const psUTF8Init = "[Console]::InputEncoding=[Console]::OutputEncoding=$OutputEncoding=[System.Text.UTF8Encoding]::new($false); $global:LASTEXITCODE=0"
	var argv []string
	if j.Persistent {
		sh := UserShell()
		if isPowerShellExe(sh) {
			initPS := psUTF8Init + `; function global:prompt { $ec = if ($?) { 0 } else { 1 }; "$([char]27)]133;D;$ec;$($executionContext.SessionState.Path.CurrentLocation.Path)$([char]7)PS $($executionContext.SessionState.Path.CurrentLocation)> " }`
			argv = []string{sh, "-NoLogo", "-NoExit", "-Command", initPS}
		} else {
			argv = []string{sh}
		}
	} else if j.Spec.Command != "" {
		sh := UserShell()
		if isPowerShellExe(sh) {
			argv = []string{sh, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", psUTF8Init + "\n" + localCmd}
		} else {
			argv = []string{sh, "/d", "/s", "/c", localCmd}
		}
	} else {
		prog, e := lookupExecutableInEnv(j.Spec.Argv[0], envBase)
		if e != nil {
			cleanupFail(nil)
			return nil, false, e
		}
		argv = append([]string{prog}, j.Spec.Argv[1:]...)
	}

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		cleanupFail(nil)
		return nil, false, err
	}
	if err := bindPseudoConsoleAttr(attrList, hpc); err != nil {
		cleanupFail(attrList)
		return nil, false, fmt.Errorf("绑定 ConPTY 属性失败：%w", err)
	}

	ok, markErr := beforeStart()
	if markErr != nil || !ok {
		cleanupFail(attrList)
		return nil, false, markErr
	}

	envBase = mergeEnv(envBase, map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"})
	envPtr, envKeep := encodeWindowsEnvBlock(envBase)
	cmdLinePtr, err := windows.UTF16PtrFromString(buildWinCommandLine(argv))
	if err != nil {
		cleanupFail(attrList)
		return nil, true, err
	}
	var cwdPtr *uint16
	if j.Spec.Cwd != "" {
		cwdPtr, _ = windows.UTF16PtrFromString(j.Spec.Cwd)
	}

	var siEx windows.StartupInfoEx
	siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.ProcThreadAttributeList = attrList.List()

	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP)
	if err := windows.CreateProcess(nil, cmdLinePtr, nil, nil, false, flags, envPtr, cwdPtr, &siEx.StartupInfo, &pi); err != nil {
		_ = envKeep
		cleanupFail(attrList)
		return nil, true, err
	}
	_ = envKeep

	jobH := createKillOnCloseJob()
	if jobH != 0 {
		_ = windows.AssignProcessToJobObject(jobH, pi.Process)
	}

	return &winConPTY{
		hpc:      hpc,
		inWrite:  inFile,
		outRead:  outFile,
		procH:    pi.Process,
		threadH:  pi.Thread,
		jobH:     jobH,
		pid:      int(pi.ProcessId),
		attrList: attrList,
	}, true, nil
}

func setDetachedSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
}

func setPgidSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
}

func setSSHPTYSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
	}
}

func killProcessTreeWindows(pid int) {
	if pid <= 0 {
		return
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	tk := filepath.Join(sysRoot, "System32", "taskkill.exe")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, tk, "/T", "/F", "/PID", strconv.Itoa(pid))
	setDetachedSysProcAttr(c)
	if c.Run() != nil {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
}

func killProcessGroup(pid int) {
	killProcessTreeWindows(pid)
}

func terminateProcessGroupTerm(pid int) {
	if pid <= 0 {
		return
	}
	_ = windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
	killProcessTreeWindows(pid)
}

func normalizeSignalName(name string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "INT", "SIGINT":
		return "SIGINT", true
	case "TSTP", "SIGTSTP":
		return "SIGTSTP", true
	case "CONT", "SIGCONT":
		return "SIGCONT", true
	case "TERM", "SIGTERM":
		return "SIGTERM", true
	case "KILL", "SIGKILL":
		return "SIGKILL", true
	case "HUP", "SIGHUP":
		return "SIGHUP", true
	case "QUIT", "SIGQUIT":
		return "SIGQUIT", true
	default:
		return "", false
	}
}

func signalNameFromExitOffset(offset int) string {
	switch offset {
	case 1:
		return "SIGHUP"
	case 2:
		return "SIGINT"
	case 3:
		return "SIGQUIT"
	case 9:
		return "SIGKILL"
	case 15:
		return "SIGTERM"
	default:
		return fmt.Sprintf("SIG(%d)", offset)
	}
}

func signalProcessGroup(pid int, sigUpper string) error {
	canon, ok := normalizeSignalName(sigUpper)
	if !ok {
		return fmt.Errorf("不支持的信号：%s", sigUpper)
	}
	if pid <= 0 {
		return nil
	}
	switch canon {
	case "SIGINT":
		_ = windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
	case "SIGTSTP", "SIGCONT":
		// No-op for pipe processes on Windows
	default:
		killProcessTreeWindows(pid)
	}
	return nil
}

func waitStatusSignal(_ *os.ProcessState) (*int, string, bool) {
	return nil, "", false
}

func buildLocalShellCommand(sh, command string, persistent bool) *exec.Cmd {
	if isPowerShellExe(sh) {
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

func persistentPipePromptMarker(sh string) string {
	if isPowerShellExe(sh) {
		return "$__ec = if ($?) { 0 } else { 1 }; [Console]::Write(\"$([char]27)]133;D;$__ec;$($executionContext.SessionState.Path.CurrentLocation.Path)$([char]7)\")\n"
	}
	return "echo \x1b]133;D;%ERRORLEVEL%;%CD%\x07\r\n"
}

const winCtrlTokenHeader = "X-Magterm-Worker-Ctrl"

func (s *Store) controlSocketPath(id string) (string, error) {
	sum := sha256.Sum256([]byte(s.Dir))
	sockDir := filepath.Join(os.TempDir(), "mt-qr-"+hex.EncodeToString(sum[:4]))
	if err := os.MkdirAll(sockDir, 0700); err != nil {
		return "", err
	}
	shortID := id
	if len(shortID) > 16 {
		shortID = shortID[:16]
	}
	return filepath.Join(sockDir, shortID+".ctrl"), nil
}

func (s *Store) listenWorkerControl(id string) (net.Listener, func(http.Handler) http.Handler, func(), error) {
	ctrlPath, err := s.controlSocketPath(id)
	if err != nil {
		return nil, nil, nil, err
	}
	_ = os.Remove(ctrlPath)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, nil, err
	}
	secret, err := Random(16)
	if err != nil {
		_ = ln.Close()
		return nil, nil, nil, err
	}
	payload := ln.Addr().String() + "|" + secret
	if err := os.WriteFile(ctrlPath, []byte(payload), 0600); err != nil {
		_ = ln.Close()
		return nil, nil, nil, err
	}
	cleanup := func() {
		_ = ln.Close()
		_ = os.Remove(ctrlPath)
	}
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get(winCtrlTokenHeader)
			if subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	return ln, wrap, cleanup, nil
}

type winCtrlRoundTripper struct {
	base   http.RoundTripper
	secret string
}

func (rt winCtrlRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r2 := req.Clone(req.Context())
	r2.Header.Set(winCtrlTokenHeader, rt.secret)
	return rt.base.RoundTrip(r2)
}

func (s *Store) controlClientWithTimeout(id string, timeout time.Duration) (*http.Client, error) {
	ctrlPath, err := s.controlSocketPath(id)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(ctrlPath)
	if err != nil {
		return nil, errors.New("进程控制通道已关闭（任务可能已结束）")
	}
	addr, secret, ok := strings.Cut(strings.TrimSpace(string(raw)), "|")
	if !ok || addr == "" || secret == "" {
		return nil, errors.New("进程控制通道元数据损坏")
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", addr)
		},
	}
	return &http.Client{
		Transport: winCtrlRoundTripper{base: tr, secret: secret},
		Timeout:   timeout,
	}, nil
}

func startSSHPTY(cols, rows uint16, sshBin string, args []string, env []string, beforeStart func() (bool, error)) (localPTY, bool, error) {
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 36
	}
	var ptyInRead, ptyInWrite windows.Handle
	if err := windows.CreatePipe(&ptyInRead, &ptyInWrite, nil, 0); err != nil {
		return nil, false, fmt.Errorf("创建 ConPTY 输入管道失败：%w", err)
	}
	var ptyOutRead, ptyOutWrite windows.Handle
	if err := windows.CreatePipe(&ptyOutRead, &ptyOutWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		return nil, false, fmt.Errorf("创建 ConPTY 输出管道失败：%w", err)
	}
	var hpc windows.Handle
	if err := windows.CreatePseudoConsole(windows.Coord{X: int16(cols), Y: int16(rows)}, ptyInRead, ptyOutWrite, 0, &hpc); err != nil {
		_ = windows.CloseHandle(ptyInRead)
		_ = windows.CloseHandle(ptyInWrite)
		_ = windows.CloseHandle(ptyOutRead)
		_ = windows.CloseHandle(ptyOutWrite)
		return nil, false, fmt.Errorf("创建 Windows ConPTY 失败：%w", err)
	}
	_ = windows.CloseHandle(ptyInRead)
	_ = windows.CloseHandle(ptyOutWrite)
	inFile := os.NewFile(uintptr(ptyInWrite), "conpty-ssh-in")
	outFile := os.NewFile(uintptr(ptyOutRead), "conpty-ssh-out")

	cleanupFail := func(attr *windows.ProcThreadAttributeListContainer) {
		windows.ClosePseudoConsole(hpc)
		_ = inFile.Close()
		_ = outFile.Close()
		if attr != nil {
			attr.Delete()
		}
	}

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		cleanupFail(nil)
		return nil, false, err
	}
	if err := bindPseudoConsoleAttr(attrList, hpc); err != nil {
		cleanupFail(attrList)
		return nil, false, err
	}

	ok, markErr := beforeStart()
	if markErr != nil || !ok {
		cleanupFail(attrList)
		return nil, false, markErr
	}

	argv := append([]string{sshBin}, args...)
	envPtr, envKeep := encodeWindowsEnvBlock(env)
	cmdLinePtr, err := windows.UTF16PtrFromString(buildWinCommandLine(argv))
	if err != nil {
		cleanupFail(attrList)
		return nil, true, err
	}
	var siEx windows.StartupInfoEx
	siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.ProcThreadAttributeList = attrList.List()

	var pi windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP)
	if err := windows.CreateProcess(nil, cmdLinePtr, nil, nil, false, flags, envPtr, nil, &siEx.StartupInfo, &pi); err != nil {
		_ = envKeep
		cleanupFail(attrList)
		return nil, true, err
	}
	_ = envKeep
	jobH := createKillOnCloseJob()
	if jobH != 0 {
		_ = windows.AssignProcessToJobObject(jobH, pi.Process)
	}
	return &winConPTY{
		hpc:      hpc,
		inWrite:  inFile,
		outRead:  outFile,
		procH:    pi.Process,
		threadH:  pi.Thread,
		jobH:     jobH,
		pid:      int(pi.ProcessId),
		attrList: attrList,
	}, true, nil
}
