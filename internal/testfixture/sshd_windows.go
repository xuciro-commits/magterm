//go:build windows

package testfixture

import "testing"

func StartEphemeralSSHD(t *testing.T) (port int, clientKeyPath string, sshConfigPath string, remoteWorkDir string) {
	t.Helper()
	return StartEphemeralSSHDWithEnv(t, nil)
}

func StartEphemeralSSHDWithEnv(t *testing.T, _ map[string]string) (port int, clientKeyPath string, sshConfigPath string, remoteWorkDir string) {
	t.Helper()
	t.Skip("ephemeral POSIX sshd fixture not supported on Windows")
	return 0, "", "", ""
}
