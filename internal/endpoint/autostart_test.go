package endpoint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestEndpointServiceOwnership(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "service")
	if err := os.WriteFile(path, []byte("gateway serve"), 0600); err != nil {
		t.Fatal(err)
	}
	if owned, err := ownServiceFile(path, "endpoint agent"); owned || err == nil {
		t.Fatal("foreign service claimed")
	}
	if err := createServiceFile(path, "endpoint agent"); err == nil {
		t.Fatal("foreign service overwritten")
	}
	if b, _ := os.ReadFile(path); string(b) != "gateway serve" {
		t.Fatal("gateway changed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := createServiceFile(path, "endpoint agent"); err != nil {
		t.Fatal(err)
	}
	if owned, err := ownServiceFile(path, "endpoint agent"); !owned || err != nil {
		t.Fatal(owned, err)
	}
	if err := createServiceFile(path, "endpoint agent"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("endpoint agent"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err == nil {
		if owned, err := ownServiceFile(path, "endpoint agent"); owned || err == nil {
			t.Fatal("symlink claimed")
		}
	}
}
func TestEndpointAutostartIdentity(t *testing.T) {
	exe := `C:\Users\测试\Magterm\bin\magterm-agent.exe`
	task := `<?xml version="1.0" encoding="UTF-16"?><Task><Actions><Exec><Command>` + exe + `</Command><Arguments>agent</Arguments></Exec></Actions></Task>`
	raw := []byte{0xff, 0xfe}
	for _, v := range utf16.Encode([]rune(task)) {
		raw = append(raw, byte(v), byte(v>>8))
	}
	if !ownsWindowsTask(raw, exe) {
		t.Fatal("valid UTF-16 endpoint task rejected")
	}
	for _, bad := range []string{strings.Replace(task, "<Arguments>agent", "<Arguments>serve", 1), strings.Replace(task, "</Actions>", "<ComHandler/></Actions>", 1), strings.Replace(task, exe, `C:\other.exe`, 1)} {
		if ownsWindowsTask([]byte(bad), exe) {
			t.Fatal("foreign task claimed")
		}
	}
	if !ownsWindowsRegistry(windowsRunCommand(exe), exe) {
		t.Fatal("endpoint Run value rejected")
	}
	if ownsWindowsRegistry("\""+exe+"\" serve", exe) {
		t.Fatal("gateway Run value claimed")
	}
	if !launchdEndpointMatches([]byte("\tpath = /test/dev.magterm.plist\n\tprogram = /test/magterm-agent\n"), "/test/dev.magterm.plist", "/test/magterm-agent") {
		t.Fatal("owned launchd registration rejected")
	}
	if launchdEndpointMatches([]byte("\tpath = /test/dev.magterm.plist\n\tprogram = /test/magterm\n"), "/test/dev.magterm.plist", "/test/magterm-agent") {
		t.Fatal("gateway launchd registration claimed")
	}
}

func TestDarwinEndpointPlistProcessTypeAndLegacyOwnership(t *testing.T) {
	dir := t.TempDir()
	plist := filepath.Join(dir, "dev.magterm.plist")
	exe := "/Users/fixture/.local/bin/magterm-agent"
	home := "/Users/fixture/.magterm-agent"

	_, cur, err := endpointServiceConfig("darwin", exe, home)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cur, "<key>ProcessType</key><string>Interactive</string>") {
		t.Fatalf("expected ProcessType Interactive in darwin endpoint plist:\n%s", cur)
	}
	legacy := oldDarwinEndpointConfig(exe, home)
	if err := os.WriteFile(plist, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	got, owned, err := ownedEndpointConfig("darwin", plist, cur, exe, home)
	if err != nil || !owned || got != legacy {
		t.Fatalf("legacy darwin plist ownership rejected: owned=%v err=%v", owned, err)
	}
}
