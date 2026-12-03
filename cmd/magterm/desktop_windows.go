//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
)

func findWindowsAppBrowser() string {
	var candidates []string
	for _, envKey := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		root := os.Getenv(envKey)
		if root == "" {
			continue
		}
		candidates = append(candidates,
			filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe"),
		)
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func desktopLaunch(_ []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if !healthzOK(ctx, defaultURL, "") {
		if err := ensureLocalDaemon(ctx, defaultURL); err != nil {
			return err
		}
	}
	remote, err := localRemote(false)
	if err != nil {
		return err
	}
	raw, err := remote.Request(ctx, "PUT", "/api/v1/web-console", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		return err
	}
	var status gateway.BrowserConsoleStatus
	if err = json.Unmarshal(raw, &status); err != nil {
		return err
	}
	if !status.Enabled || status.URL == "" {
		return errors.New("Web 控制台未开启")
	}
	u := status.URL + "/"
	if b, rErr := os.ReadFile(filepath.Join(engine.DefaultDir(), "admin.token")); rErr == nil {
		if tok := strings.TrimSpace(string(b)); tok != "" {
			u += "#token=" + url.PathEscape(tok)
		}
	}
	if browser := findWindowsAppBrowser(); browser != "" {
		cmd := exec.Command(browser, "--app="+u)
		setDetachedDaemonCmd(cmd)
		if err := cmd.Start(); err == nil {
			_ = cmd.Process.Release()
			return nil
		}
	}
	return openBrowserURL(u)
}
