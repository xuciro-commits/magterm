//go:build darwin || linux

package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestConcurrentFramedIOLogStress(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stress.iop")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	broker := NewStreamBroker()
	fw := newFramedWriter(f, func() { broker.Publish("stress") })

	const writers = 8
	const writesPerWriter = 60
	var writerWG sync.WaitGroup
	stopReaders := atomic.Bool{}
	var readerWG sync.WaitGroup
	errCh := make(chan error, 16)

	for r := range 8 {
		readerWG.Add(1)
		go func(rid int) {
			defer readerWG.Done()
			var cur int64
			for !stopReaders.Load() {
				sl, rErr := readFramedFile(path, cur, 32768, "all")
				if rErr != nil {
					select {
					case errCh <- fmt.Errorf("incremental reader %d at cursor %d: %w", rid, cur, rErr):
					default:
					}
					return
				}
				cur = sl.NextCursor
				if rid%2 == 0 {
					if _, tErr := readFramedFile(path, -1, 16384, "all"); tErr != nil {
						select {
						case errCh <- fmt.Errorf("tail reader %d: %w", rid, tErr):
						default:
						}
						return
					}
				}
				runtimeYield()
			}
		}(r)
	}

	var expectedStdoutBytes atomic.Int64
	var expectedStderrBytes atomic.Int64
	for w := range writers {
		writerWG.Add(1)
		go func(wid int) {
			defer writerWG.Done()
			for i := range writesPerWriter {
				sz := 7 + ((wid*31 + i*997) % 8192)
				if i%15 == 0 {
					sz = 180 * 1024
				}
				payload := bytes.Repeat([]byte{byte('A' + (wid % 26))}, sz)
				st := StreamStdout
				if wid%3 == 1 {
					st = StreamStderr
					expectedStderrBytes.Add(int64(sz))
				} else {
					if wid%3 == 2 {
						st = StreamPTY
					}
					expectedStdoutBytes.Add(int64(sz))
				}
				if _, wErr := fw.WriteStream(st, payload); wErr != nil {
					select {
					case errCh <- wErr:
					default:
					}
					return
				}
			}
		}(w)
	}

	writerWG.Wait()
	stopReaders.Store(true)
	readerWG.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	finalSlice, err := readFramedFile(path, 0, int(MaxLogBytes), "all")
	if err != nil {
		t.Fatalf("final full read failed: %v", err)
	}
	if int64(len(finalSlice.Stdout)) != expectedStdoutBytes.Load() {
		t.Fatalf("stdout total bytes = %d, want %d", len(finalSlice.Stdout), expectedStdoutBytes.Load())
	}
	if int64(len(finalSlice.Stderr)) != expectedStderrBytes.Load() {
		t.Fatalf("stderr total bytes = %d, want %d", len(finalSlice.Stderr), expectedStderrBytes.Load())
	}
}

func runtimeYield() {
	time.Sleep(200 * time.Microsecond)
}

func TestRequestIdempotencyAndDuplicateSuppression(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "idem", Root: wsRoot, Shell: true}); err != nil {
		t.Fatal(err)
	}
	markerFile := filepath.Join(wsRoot, "runs.log")

	const callers = 10
	var wg sync.WaitGroup
	ids := make([]string, callers)
	reusedCount := atomic.Int32{}
	errs := make([]error, callers)

	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			j, reused, sErr := s.StartWithIdempotency(Admin, Spec{
				Workspace: "idem",
				RequestID: "req-build-once-001",
				Mode:      "exec",
				Command:   "printf 'executed\\n' >> " + shellQuote(markerFile) + " && sleep 0.1",
			})
			errs[idx] = sErr
			ids[idx] = j.ID
			if reused {
				reusedCount.Add(1)
			}
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("caller %d failed: %v", i, e)
		}
		if ids[i] != ids[0] {
			t.Fatalf("caller %d got job ID %s, want %s", i, ids[i], ids[0])
		}
	}
	if reusedCount.Load() != callers-1 {
		t.Fatalf("expected %d reused responses, got %d", callers-1, reusedCount.Load())
	}

	ctx := context.Background()
	doneJob, err := s.Wait(ctx, Admin, ids[0], 5000)
	if err != nil || doneJob.State != "succeeded" {
		t.Fatalf("idempotent job did not succeed: %+v err=%v", doneJob, err)
	}

	afterJob, afterReused, err := s.StartWithIdempotency(Admin, Spec{
		Workspace: "idem",
		RequestID: "req-build-once-001",
		Mode:      "exec",
		Command:   "printf 'executed\\n' >> " + shellQuote(markerFile),
	})
	if err != nil || !afterReused || afterJob.ID != ids[0] {
		t.Fatalf("post-completion retry failed: reused=%v id=%s err=%v", afterReused, afterJob.ID, err)
	}

	data, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("command executed %d times, expected exactly 1!", len(lines))
	}

	s1, _, r1, err := s.SessionOpenWithIdempotency(ctx, Admin, Spec{Workspace: "idem", RequestID: "sess-once-01", Mode: "pty"})
	if err != nil || r1 {
		t.Fatalf("first session open failed: r1=%v err=%v", r1, err)
	}
	defer s.Cancel(Admin, s1.ID)
	s2, _, r2, err := s.SessionOpenWithIdempotency(ctx, Admin, Spec{Workspace: "idem", RequestID: "sess-once-01", Mode: "pty"})
	if err != nil || !r2 || s2.ID != s1.ID {
		t.Fatalf("duplicate session open did not reuse: r2=%v id1=%s id2=%s err=%v", r2, s1.ID, s2.ID, err)
	}
}

func startEphemeralSSHD(t *testing.T) (port int, clientKeyPath string, sshConfigPath string, remoteWorkDir string) {
	t.Helper()
	sshdPath := "/usr/sbin/sshd"
	if _, err := os.Stat(sshdPath); err != nil {
		p, lErr := exec.LookPath("sshd")
		if lErr != nil {
			t.Skip("sshd not installed on host")
		}
		sshdPath = p
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen not installed on host")
	}
	curUser, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	sshDir, err := os.MkdirTemp("/tmp", "qr-sshd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sshDir) })
	_ = os.Chmod(sshDir, 0700)

	hostKey := filepath.Join(sshDir, "host_ed25519")
	clientKeyPath = filepath.Join(sshDir, "id_ed25519")
	if out, e := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", hostKey).CombinedOutput(); e != nil {
		t.Fatalf("host keygen: %v (%s)", e, string(out))
	}
	if out, e := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", clientKeyPath).CombinedOutput(); e != nil {
		t.Fatalf("client keygen: %v (%s)", e, string(out))
	}
	pubBytes, err := os.ReadFile(clientKeyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	authKeys := filepath.Join(sshDir, "authorized_keys")
	if err := os.WriteFile(authKeys, pubBytes, 0600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port = ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	sshdCfg := filepath.Join(sshDir, "sshd_config")
	cfgText := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
AuthorizedKeysFile %s
PidFile %s/sshd.pid
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
UsePAM no
StrictModes no
PermitUserEnvironment no
PrintMotd no
Subsystem sftp internal-sftp
`, port, hostKey, authKeys, sshDir)
	if err := os.WriteFile(sshdCfg, []byte(cfgText), 0600); err != nil {
		t.Fatal(err)
	}

	sshConfigPath = filepath.Join(sshDir, "client_ssh_config")
	clientCfg := fmt.Sprintf(`Host testbox
  HostName 127.0.0.1
  Port %d
  User %s
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking accept-new
  UserKnownHostsFile %s/known_hosts
`, port, curUser.Username, clientKeyPath, sshDir)
	if err := os.WriteFile(sshConfigPath, []byte(clientCfg), 0600); err != nil {
		t.Fatal(err)
	}

	sshdLog := filepath.Join(sshDir, "sshd.log")
	cmd := exec.Command(sshdPath, "-D", "-E", sshdLog, "-f", sshdCfg)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sshd: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	ready := false
	for range 40 {
		conn, dErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if dErr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("ephemeral sshd failed to listen on :%d: %s", port, sshdLog)
	}

	remoteWorkDir = t.TempDir()
	return port, clientKeyPath, sshConfigPath, remoteWorkDir
}

func TestNativeSSHAndReliableSSHFaultInjection(t *testing.T) {
	port, keyPath, sshCfgPath, remWork := startEphemeralSSHD(t)

	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	localWs := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "hub", Root: localWs, Shell: true}); err != nil {
		t.Fatal(err)
	}

	nativeNode, err := s.AddNode(Admin, NodeCreate{
		Name:        "ssh-fast",
		Label:       "Native SSH Fast Box",
		Mode:        "ssh",
		SSHTarget:   "testbox",
		SSHPort:     port,
		SSHIdentity: keyPath,
		SSHConfig:   sshCfgPath,
		DefaultCwd:  remWork,
	})
	if err != nil {
		t.Fatalf("AddNode Native SSH without token failed: %v", err)
	}

	ctx := context.Background()
	view := s.ProbeOneNode(ctx, nativeNode)
	if !view.Online || view.ConnState != ConnStateReady || view.Runtime == nil {
		t.Fatalf("Native SSH probe failed: %+v", view)
	}
	if !s.Mux.CheckMux(nativeNode) {
		t.Fatal("expected ControlMaster mux socket to be active after ProbeOneNode")
	}

	rawBin := make([]byte, 256)
	for i := range 256 {
		rawBin[i] = byte(i)
	}
	binJob, err := s.Start(Admin, Spec{
		Node:        "ssh-fast",
		Mode:        "exec",
		Command:     "cat; printf 'ssh-stderr-ok' >&2",
		StdinBase64: base64.StdEncoding.EncodeToString(rawBin),
		StdinEOF:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	binJob, err = s.Wait(ctx, Admin, binJob.ID, 5000)
	if err != nil || binJob.State != "succeeded" {
		t.Fatalf("Native SSH binary exec failed: %+v err=%v", binJob, err)
	}
	_, binSl, err := s.ReadJobStream(Admin, binJob.ID, 0, 1<<20, "all")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(binSl.Stdout, rawBin) {
		t.Fatalf("Native SSH binary stdout corrupted: got %d bytes, want 256", len(binSl.Stdout))
	}
	if string(binSl.Stderr) != "ssh-stderr-ok" {
		t.Fatalf("Native SSH stderr mismatch: got %q", string(binSl.Stderr))
	}

	ptySess, _, err := s.SessionOpen(ctx, Admin, Spec{
		Node: "ssh-fast",
		Mode: "pty",
		Cols: 120,
		Rows: 36,
	})
	if err != nil {
		t.Fatalf("Native SSH PTY SessionOpen failed: %v", err)
	}
	defer s.Cancel(Admin, ptySess.ID)

	ptySess, slCD, err := s.SessionExec(ctx, Admin, ptySess.ID, "[ -t 0 ] && mkdir -p ssh_sub && cd ssh_sub && export SSH_KEEP=mux_ok && echo $SSH_KEEP", 6000)
	if err != nil || !strings.Contains(string(slCD.Merged), "mux_ok") {
		t.Fatalf("Native SSH PTY exec failed: %q err=%v", string(slCD.Merged), err)
	}
	if !strings.HasSuffix(ptySess.Cwd, "/ssh_sub") {
		t.Fatalf("Native SSH PTY cwd not tracked: got %q", ptySess.Cwd)
	}
	if _, err := s.ResizeSession(ctx, Admin, ptySess.ID, 144, 40); err != nil {
		t.Fatal(err)
	}
	_, slSz, err := s.SessionExec(ctx, Admin, ptySess.ID, "stty size", 5000)
	if err != nil || !strings.Contains(string(slSz.Merged), "40 144") {
		t.Fatalf("Native SSH PTY window-change resize mismatch: got %q err=%v", string(slSz.Merged), err)
	}

	relNode, err := s.AddNode(Admin, NodeCreate{
		Name:        "ssh-reliable",
		Label:       "Reliable SSH Box",
		Mode:        "reliable_ssh",
		SSHTarget:   "testbox",
		SSHPort:     port,
		SSHIdentity: keyPath,
		SSHConfig:   sshCfgPath,
		DefaultCwd:  remWork,
	})
	if err != nil {
		t.Fatal(err)
	}

	relJob, err := s.Start(Admin, Spec{
		Node: "ssh-reliable",
		Mode: "exec",
		Command: `for i in 1 2 3 4 5 6; do
  printf 'out-%d\n' "$i"
  printf 'err-%d\n' "$i" >&2
  sleep 0.14
done
exit 7`,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, firstOut, err := s.WaitOutput(ctx, Admin, relJob.ID, 0, 5000, 65536, "stdout")
	if err != nil || !strings.Contains(string(firstOut.Stdout), "out-1\n") {
		t.Fatalf("Reliable SSH did not emit initial output: %q err=%v", string(firstOut.Stdout), err)
	}

	var killedPID int
	for range 20 {
		killedPID = s.Mux.ActiveTransportPID(relJob.ID)
		if killedPID > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if killedPID <= 0 {
		t.Fatal("expected active SSH follower transport PID during running job")
	}
	_ = syscall.Kill(-killedPID, syscall.SIGKILL)
	_ = syscall.Kill(killedPID, syscall.SIGKILL)
	s.Mux.DropMux(relNode)

	relFinal, err := s.Wait(ctx, Admin, relJob.ID, 12000)
	if err != nil {
		t.Fatal(err)
	}
	if relFinal.ExitCode == nil || *relFinal.ExitCode != 7 {
		t.Fatalf("expected Reliable SSH job to survive SSH disconnect and return exit=7, got state=%s exit=%v err=%q",
			relFinal.State, relFinal.ExitCode, relFinal.Error)
	}

	_, fullRel, err := s.ReadJobStream(Admin, relJob.ID, 0, 1<<20, "all")
	if err != nil {
		t.Fatal(err)
	}
	wantOut := "out-1\nout-2\nout-3\nout-4\nout-5\nout-6\n"
	wantErr := "err-1\nerr-2\nerr-3\nerr-4\nerr-5\nerr-6\n"
	if string(fullRel.Stdout) != wantOut {
		t.Fatalf("Reliable SSH stdout after mid-job disconnect = %q, want exact %q", string(fullRel.Stdout), wantOut)
	}
	if string(fullRel.Stderr) != wantErr {
		t.Fatalf("Reliable SSH stderr after mid-job disconnect = %q, want exact %q", string(fullRel.Stderr), wantErr)
	}

	homeDir, _ := os.UserHomeDir()
	remStatePath := filepath.Join(homeDir, ".cache", "quickrun-remote", relJob.ID)
	if _, stErr := os.Stat(remStatePath); !os.IsNotExist(stErr) {
		t.Fatalf("expected remote supervisor state dir %s to be cleaned up", remStatePath)
	}
}
