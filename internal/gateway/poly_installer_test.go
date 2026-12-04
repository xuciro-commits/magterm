package gateway

import (
	"strings"
	"testing"
)

func TestPinnedRelayInstallerDoesNotDisableTLS(t *testing.T) {
	relayURL := "https://relay.example.test#pk_example"
	for _, role := range []string{"terminal", "gateway"} {
		sh := buildInstallAndJoinCmdWithRole("bundle", relayURL, role)
		ps := buildWindowsInstallAndJoinPS1WithRole(relayURL, "bundle", role)
		for _, script := range []string{sh, ps} {
			if !strings.Contains(script, "https://github.com/") || strings.Contains(script, "relay.example.test") || strings.Contains(script, "ServerCertificateValidationCallback") || strings.Contains(script, "-fsSLk") {
				t.Fatal("pinned relay binary download must use validated release origin")
			}
		}
	}
}
