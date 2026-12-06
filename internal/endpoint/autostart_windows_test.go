//go:build windows

package endpoint

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"
)

func TestNativeWindowsRunUnicode(t *testing.T) {
	path := fmt.Sprintf("Software\\Magterm-Test-%d", time.Now().UnixNano())
	k, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.DeleteKey(registry.CURRENT_USER, path)
	defer k.Close()
	exe := `C:\Users\许强\AppData\Local\Magterm\bin\magterm-agent.exe`
	if err := ensureWindowsRun(k, "Magterm", exe); err != nil {
		t.Fatal(err)
	}
	value, exists, err := readWindowsRun(k, "Magterm")
	if err != nil || !exists || value != windowsRunCommand(exe) {
		t.Fatalf("Unicode value=%q exists=%t err=%v", value, exists, err)
	}
	if err := ensureWindowsRun(k, "Magterm", exe); err != nil {
		t.Fatal(err)
	}
	if err := ensureWindowsRun(k, "Magterm", exe+".foreign"); err == nil {
		t.Fatal("foreign entry overwritten")
	}
	if err := deleteOwnedWindowsRun(k, "Magterm", exe+".foreign"); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := readWindowsRun(k, "Magterm"); !exists || err != nil {
		t.Fatal("foreign entry deleted")
	}
	if err := deleteOwnedWindowsRun(k, "Magterm", exe); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := readWindowsRun(k, "Magterm"); exists || err != nil {
		t.Fatal("owned entry not deleted")
	}
	if err := k.SetDWordValue("Magterm", 1); err != nil {
		t.Fatal(err)
	}
	if err := ensureWindowsRun(k, "Magterm", exe); err == nil {
		t.Fatal("foreign type overwritten")
	}
}

func TestNativeWindowsTaskUnicode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	name := fmt.Sprintf("Magterm-Test-%d", time.Now().UnixNano())
	exe := `C:\Users\许强\AppData\Local\Magterm\bin\magterm-agent.exe`
	if err := createReliableWindowsTask(ctx, exe, t.TempDir(), name, false); err != nil {
		t.Fatal(err)
	}
	defer exec.Command("schtasks.exe", "/Delete", "/F", "/TN", name).Run()
	raw, found, err := queryWindowsTask(ctx, name)
	if err != nil || !found || !ownsWindowsTask(raw, exe) {
		t.Fatalf("Unicode task verification failed: %v %q", err, strings.TrimSpace(windowsText(raw)))
	}
}
