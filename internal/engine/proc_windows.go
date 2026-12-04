//go:build windows

package engine

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"magterm/internal/ptycore"
)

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
		if ptycore.IsPowerShellExe(sh) {
			initPS := psUTF8Init + `; function global:prompt { $ec = if ($?) { 0 } else { 1 }; "$([char]27)]133;D;$ec;$($executionContext.SessionState.Path.CurrentLocation.Path)$([char]7)PS $($executionContext.SessionState.Path.CurrentLocation)> " }`
			argv = []string{sh, "-NoLogo", "-NoExit", "-Command", initPS}
		} else {
			argv = []string{sh}
		}
	} else if j.Spec.Command != "" {
		sh := UserShell()
		if ptycore.IsPowerShellExe(sh) {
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
	if err := ptycore.BindPseudoConsoleAttr(attrList, hpc); err != nil {
		cleanupFail(attrList)
		return nil, false, fmt.Errorf("绑定 ConPTY 属性失败：%w", err)
	}

	ok, markErr := beforeStart()
	if markErr != nil || !ok {
		cleanupFail(attrList)
		return nil, false, markErr
	}

	envBase = mergeEnv(envBase, map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"})
	envPtr, envKeep := ptycore.EncodeWindowsEnvBlock(envBase)
	cmdLinePtr, err := windows.UTF16PtrFromString(ptycore.BuildWinCommandLine(argv))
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

	jobH := ptycore.CreateKillOnCloseJob()
	if jobH != 0 {
		_ = windows.AssignProcessToJobObject(jobH, pi.Process)
	}

	return ptycore.NewConPTY(hpc, inFile, outFile, pi, jobH, attrList), true, nil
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

func persistentPipePromptMarker(sh string) string {
	if ptycore.IsPowerShellExe(sh) {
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
	if err := ptycore.BindPseudoConsoleAttr(attrList, hpc); err != nil {
		cleanupFail(attrList)
		return nil, false, err
	}

	ok, markErr := beforeStart()
	if markErr != nil || !ok {
		cleanupFail(attrList)
		return nil, false, markErr
	}

	argv := append([]string{sshBin}, args...)
	envPtr, envKeep := ptycore.EncodeWindowsEnvBlock(env)
	cmdLinePtr, err := windows.UTF16PtrFromString(ptycore.BuildWinCommandLine(argv))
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
	jobH := ptycore.CreateKillOnCloseJob()
	if jobH != 0 {
		_ = windows.AssignProcessToJobObject(jobH, pi.Process)
	}
	return ptycore.NewConPTY(hpc, inFile, outFile, pi, jobH, attrList), true, nil
}
