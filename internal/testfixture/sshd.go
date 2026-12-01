//go:build darwin || linux

// Package testfixture provides isolated integration-test infrastructure.
package testfixture

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

func StartEphemeralSSHD(t *testing.T) (port int, clientKeyPath string, sshConfigPath string, remoteWorkDir string) {
	t.Helper()
	return StartEphemeralSSHDWithEnv(t, nil)
}
func StartEphemeralSSHDWithEnv(t *testing.T, env map[string]string) (port int, clientKeyPath string, sshConfigPath string, remoteWorkDir string) {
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
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var script strings.Builder
		script.WriteString("#!/bin/sh\n")
		for _, k := range keys {
			v := env[k]
			if strings.Trim(k, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" || strings.ContainsAny(v, "\r\n") {
				t.Fatal("invalid fixture env")
			}
			fmt.Fprintf(&script, "export %s='%s'\n", k, strings.ReplaceAll(v, "'", "'\"'\"'"))
		}
		script.WriteString("exec /bin/sh -s\n")
		wrapper := filepath.Join(sshDir, "fixture-shell")
		if e := os.WriteFile(wrapper, []byte(script.String()), 0700); e != nil {
			t.Fatal(e)
		}
		cfgText += "ForceCommand /bin/sh " + wrapper + "\n"
	}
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
