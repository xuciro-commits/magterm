package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

const (
	label            = "dev.magterm"
	bundleID         = "dev.magterm.app"
	macAppExecutable = "/Applications/Magterm.app/Contents/MacOS/magterm"
)

func servicePath() (string, error) {
	h, e := os.UserHomeDir()
	return filepath.Join(h, "Library", "LaunchAgents", label+".plist"), e
}
func domain() string          { return "gui/" + strconv.Itoa(os.Getuid()) }
func escaped(s string) string { return escapeXML(s) }
func escapeXML(s string) string {
	var out string
	for _, r := range s {
		switch r {
		case '&':
			out += "&amp;"
		case '<':
			out += "&lt;"
		case '>':
			out += "&gt;"
		case '"':
			out += "&quot;"
		case '\'':
			out += "&apos;"
		default:
			out += string(r)
		}
	}
	return out
}

func preferredServiceExecutable() (string, error) {
	if st, err := os.Stat(macAppExecutable); err == nil && !st.IsDir() {
		return macAppExecutable, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func renderServicePlist(exe, home string) string {
	assoc := ""
	if exe == macAppExecutable {
		assoc = fmt.Sprintf("\n<key>AssociatedBundleIdentifiers</key><array><string>%s</string></array>", bundleID)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>%s
<key>ProgramArguments</key><array><string>%s</string><string>serve</string></array>
<key>EnvironmentVariables</key><dict><key>MAGTERM_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>AbandonProcessGroup</key><true/>
<key>Sockets</key><dict><key>Listeners</key><dict><key>SockNodeName</key><string>127.0.0.1</string><key>SockServiceName</key><string>18780</string><key>SockType</key><string>stream</string></dict></dict>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string>
</dict></plist>`, label, assoc, escaped(exe), escaped(home), escaped(filepath.Join(home, "service.log")), escaped(filepath.Join(home, "service.log")))
}

func install() error {
	p, e := servicePath()
	if e != nil {
		return e
	}
	exe, e := preferredServiceExecutable()
	if e != nil {
		return e
	}
	home, e := filepath.Abs(engine.DefaultDir())
	if e != nil {
		return e
	}
	if e = os.MkdirAll(home, 0700); e != nil {
		return e
	}
	if e = os.MkdirAll(filepath.Dir(p), 0700); e != nil {
		return e
	}
	if _, e = os.Stat(p); e == nil {
		return reload()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	raw := renderServicePlist(exe, home)
	if e = os.WriteFile(p, []byte(raw), 0600); e != nil {
		return e
	}
	cmd := exec.Command("launchctl", "bootstrap", domain(), p)
	out, e := cmd.CombinedOutput()
	if e != nil {
		_ = os.Remove(p)
		return fmt.Errorf("launchctl: %s: %w", out, e)
	}
	fmt.Println("installed", label, "->", exe)
	return nil
}

func uninstall() error {
	p, e := servicePath()
	if e != nil {
		return e
	}
	out, e := exec.Command("launchctl", "bootout", domain()+"/"+label).CombinedOutput()
	if e != nil {
		return fmt.Errorf("launchctl: %s: %w", out, e)
	}
	return os.Remove(p)
}

// Reload the installed service without changing its plist, credentials, grants,
// or state directory. The new daemon reconciles managed tunnels by revision.
func reload() error {
	p, err := servicePath()
	if err != nil {
		return err
	}
	if _, err = os.Stat(p); err != nil {
		return fmt.Errorf("服务未安装: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	target := domain() + "/" + label
	if err = exec.CommandContext(ctx, "/bin/launchctl", "print", target).Run(); err != nil {
		if out, e := exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", domain(), p).CombinedOutput(); e != nil {
			return fmt.Errorf("launchctl bootstrap: %s: %w", out, e)
		}
	} else if out, e := exec.CommandContext(ctx, "/bin/launchctl", "kickstart", "-k", target).CombinedOutput(); e != nil {
		return fmt.Errorf("launchctl kickstart: %s: %w", out, e)
	}
	if err = waitGatewayVersion(ctx, defaultURL); err != nil {
		return err
	}
	fmt.Printf("reloaded %s | product %s | Protocol %s | %s\n", label, engine.Version, gateway.ProtocolVersion, gateway.ProtocolCatalogHash(false))
	return nil
}

func waitGatewayVersion(ctx context.Context, base string) error {
	client := &http.Client{Timeout: time.Second}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
		if e != nil {
			return e
		}
		if r, e := client.Do(req); e == nil {
			var h struct {
				Status   string `json:"status"`
				Version  string `json:"version"`
				Protocol string `json:"protocol_version"`
				Catalog  string `json:"catalog_hash"`
			}
			err := json.NewDecoder(r.Body).Decode(&h)
			r.Body.Close()
			if r.StatusCode == http.StatusOK && err == nil && h.Status == "ok" && h.Version == engine.Version && h.Protocol == gateway.ProtocolVersion && h.Catalog == gateway.ProtocolCatalogHash(false) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("网关未确认加载预期版本及协议: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}
