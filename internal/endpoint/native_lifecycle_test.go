package endpoint

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The short and long computation modes remain ordinary managed jobs on all
// platforms. Neither silently creates a persistent process.
func TestNativeLifecycleManagedJobs(t *testing.T) {
	r := NewRunner(t.TempDir())
	defer r.CloseAll()
	marker := filepath.Join(t.TempDir(), "late")
	var short, long []string
	if runtime.GOOS == "windows" {
		short = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 3; [IO.File]::WriteAllText($env:MT_LATE,'bad')"}
		long = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "Write-Output FIRST; Start-Sleep -Milliseconds 300; Write-Output LAST"}
	} else {
		short = []string{"/bin/sh", "-c", "(sleep 3; printf bad > \"$MT_LATE\") & wait"}
		long = []string{"/bin/sh", "-c", "printf FIRST; sleep 0.3; printf LAST"}
	}
	j, e := r.Start(JobSpec{Argv: short, TimeoutS: 1, Env: map[string]string{"MT_LATE": marker}})
	if e != nil {
		t.Fatal(e)
	}
	r.WaitCompletion(context.Background(), j, 5000)
	if j.View().State != "timed_out" {
		t.Fatal(j.View())
	}
	l, e := r.Start(JobSpec{Argv: long, TimeoutS: 10})
	if e != nil {
		t.Fatal(e)
	}
	r.WaitCompletion(context.Background(), l, 10)
	r.WaitCompletion(context.Background(), l, 5000)
	if l.View().State != "succeeded" {
		t.Fatal(l.View())
	}
	_, b, _, _, _, e := r.WaitOutput(context.Background(), "owner", l.ID, 0, 0, 8192)
	if e != nil || !strings.Contains(string(b), "FIRST") || !strings.Contains(string(b), "LAST") {
		t.Fatalf("output %q: %v", b, e)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, e = os.Stat(marker); !os.IsNotExist(e) {
		t.Fatalf("short job descendant survived: %v", e)
	}
}

// Explicit opt-in: real OS broker, current user only, random fixture identity,
// bounded lifetime, no startup registration, and cleanup even on failure.
func TestNativeLifecycleSystemBroker(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_NATIVE_BROKER") != "1" {
		t.Skip("requires real logged-in user/service manager, opt in")
	}
	d := t.TempDir()
	marker := filepath.Join(d, "ready")
	label := fmt.Sprintf("magterm.fixture.%d.%d", os.Getpid(), time.Now().UnixNano())
	r := NewRunner(t.TempDir())
	defer r.CloseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	run := func(args ...string) (string, error) {
		b, e := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
		return string(b), e
	}
	var start, query, stop, cleanup []string
	var alive func(string) bool
	switch runtime.GOOS {
	case "darwin":
		uid, err := run("/usr/bin/id", "-u")
		if err != nil {
			t.Fatal(err)
		}
		domain := "gui/" + strings.TrimSpace(uid)
		if b, e := run("/bin/launchctl", "print", domain); e != nil {
			t.Skipf("no GUI domain: %s", b)
		}
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(marker))
		plist := filepath.Join(d, "fixture.plist")
		body := `<?xml version="1.0"?><plist version="1.0"><dict><key>Label</key><string>` + label + `</string><key>ProgramArguments</key><array><string>/bin/sh</string><string>-c</string><string>sleep 1; printf ready &gt; "$1"; sleep 15</string><string>fixture</string><string>` + escaped.String() + `</string></array><key>RunAtLoad</key><true/><key>KeepAlive</key><false/></dict></plist>`
		if e := os.WriteFile(plist, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
		start = []string{"/bin/launchctl", "bootstrap", domain, plist}
		query = []string{"/bin/launchctl", "print", domain + "/" + label}
		stop = []string{"/bin/launchctl", "bootout", domain + "/" + label}
		cleanup = stop
		alive = func(b string) bool { return strings.Contains(b, "state = running") && strings.Contains(b, "pid = ") }
	case "linux":
		if b, e := run("systemctl", "--user", "show-environment"); e != nil {
			t.Skipf("no user service manager: %s", b)
		}
		start = []string{"systemd-run", "--user", "--unit=" + label, "--property=RuntimeMaxSec=20", "--collect", "--", "/bin/sh", "-c", "sleep 1; printf ready > \"$1\"; sleep 15", "fixture", marker}
		query = []string{"systemctl", "--user", "show", label + ".service", "-p", "ActiveState", "-p", "MainPID"}
		stop = []string{"systemctl", "--user", "stop", label + ".service"}
		cleanup = stop
		alive = func(b string) bool {
			return strings.Contains(b, "ActiveState=active") && !strings.Contains(b, "MainPID=0")
		}
	case "windows":
		ps := func(s string) []string {
			return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", s}
		}
		quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
		// No trigger, no elevated principal, finite execution limit, explicit removal.
		action := "Start-Sleep -Seconds 1; [IO.File]::WriteAllText(" + quote(marker) + ",'ready'); Start-Sleep -Seconds 15"
		script := "$ErrorActionPreference='Stop'; $a=New-ScheduledTaskAction -Execute 'powershell.exe' -Argument " + quote("-NoProfile -NonInteractive -Command \""+action+"\"") + "; $p=New-ScheduledTaskPrincipal -UserId ([Security.Principal.WindowsIdentity]::GetCurrent().Name) -LogonType Interactive -RunLevel Limited; $s=New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Seconds 20); Register-ScheduledTask -TaskName " + quote(label) + " -Action $a -Principal $p -Settings $s | Out-Null"
		if b, e := run(ps(script)...); e != nil {
			t.Skipf("current user task registration unavailable: %s", b)
		}
		start = ps("$ErrorActionPreference='Stop'; Start-ScheduledTask -TaskName " + quote(label))
		query = ps("$ErrorActionPreference='Stop'; (Get-ScheduledTask -TaskName " + quote(label) + ").State")
		stop = ps("$ErrorActionPreference='Stop'; Stop-ScheduledTask -TaskName " + quote(label))
		cleanup = ps("Unregister-ScheduledTask -TaskName " + quote(label) + " -Confirm:$false")
		alive = func(b string) bool { return strings.TrimSpace(b) == "Running" }
	default:
		t.Skip("no native broker")
	}
	// Use an independent cleanup context even if the test deadline expires.
	defer func() {
		c, cn := context.WithTimeout(context.Background(), 5*time.Second)
		defer cn()
		_ = exec.CommandContext(c, stop[0], stop[1:]...).Run()
		_ = exec.CommandContext(c, cleanup[0], cleanup[1:]...).Run()
	}()
	j, e := r.Start(JobSpec{Argv: start, TimeoutS: 8})
	if e != nil {
		t.Fatal(e)
	}
	r.WaitCompletion(ctx, j, 10000)
	if j.View().State != "succeeded" {
		t.Fatalf("launch not accepted: %+v", j.View())
	}
	t.Log("accepted: managed launcher exited successfully")
	end := time.Now().Add(7 * time.Second)
	for {
		b, e := run(query...)
		if e == nil && alive(b) {
			if m, e := os.ReadFile(marker); e == nil && string(m) == "ready" {
				t.Log("alive: broker reports running; ready: application marker verified")
				break
			}
		}
		if time.Now().After(end) {
			t.Fatalf("broker never ready: %s %v", b, e)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Closing the managed runner cannot stop a separately accepted OS service.
	r.CloseAll()
	if b, e := run(query...); e != nil || !alive(b) {
		t.Fatalf("service did not survive launcher teardown: %s %v", b, e)
	}
	if b, e := run(stop...); e != nil {
		t.Fatalf("explicit stop: %s %v", b, e)
	}
	if runtime.GOOS == "windows" {
		if b, e := run(cleanup...); e != nil {
			t.Fatal(b, e)
		}
	}
	end = time.Now().Add(3 * time.Second)
	for {
		b, e := run(query...)
		if e != nil || !alive(b) {
			t.Log("stopped: exact fixture no longer running")
			break
		}
		if time.Now().After(end) {
			t.Fatal("fixture still running", b)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
