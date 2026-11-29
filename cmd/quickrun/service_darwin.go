package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"quickrun/internal/engine"
	"strconv"
)

const (
	label             = "dev.quickrun"
	bundleID          = "dev.quickrun.app"
	macAppExecutable  = "/Applications/QuickRun.app/Contents/MacOS/quickrun"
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
<key>EnvironmentVariables</key><dict><key>QUICKRUN_HOME</key><string>%s</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>AbandonProcessGroup</key><true/>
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
		return errors.New("服务已安装，请先卸载")
	}
	raw := renderServicePlist(exe, home)
	var v any
	if e = xml.Unmarshal([]byte(raw), &v); e != nil {
		return e
	}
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
