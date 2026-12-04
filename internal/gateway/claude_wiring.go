package gateway

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"magterm/internal/engine"
)

// Claude Desktop's 1p and 3p userData are distinct. Code also supports
// separate config directories. Discover only installed profiles, not
// arbitrary projects or session-local sandbox directories.
func claudeProfilePaths(home, primary, name, goos, configDir, localAppData string) []string {
	paths := []string{primary}
	add := func(p string) {
		p = filepath.Clean(p)
		for _, existing := range paths {
			if existing == p {
				return
			}
		}
		paths = append(paths, p)
	}
	existingConfig := func(p string) {
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			add(p)
		}
	}
	existingProfile := func(dir string) {
		if st, err := os.Lstat(dir); err == nil && st.IsDir() {
			add(filepath.Join(dir, "claude_desktop_config.json"))
		}
	}
	if strings.Contains(name, "claude-code") {
		if configDir != "" && filepath.IsAbs(configDir) && filepath.Clean(configDir) != filepath.Join(home, ".claude") {
			if st, err := os.Lstat(configDir); err == nil && st.IsDir() {
				add(filepath.Join(configDir, ".claude.json"))
			}
		}
		// Magpie and other user-owned Claude Code profiles live beside ~/.claude.
		if entries, err := os.ReadDir(home); err == nil {
			for _, e := range entries {
				if e.IsDir() && strings.HasPrefix(e.Name(), ".claude-") {
					existingConfig(filepath.Join(home, e.Name(), ".claude.json"))
				}
			}
		}
	} else {
		switch goos {
		case "darwin":
			base := filepath.Join(home, "Library", "Application Support")
			existingProfile(filepath.Join(base, "Claude-3p"))
			existingProfile(filepath.Join(base, "Claude-Magpie-3p"))
		case "windows":
			if localAppData == "" {
				localAppData = filepath.Join(home, "AppData", "Local")
			}
			existingProfile(filepath.Join(localAppData, "Claude-3p"))
		}
	}
	return paths
}

func (s Server) claudeWiringTargets(home string, v engine.LocalClient, primary string) []wiringTarget {
	configDir, localAppData := "", ""
	realHome, _ := os.UserHomeDir()
	if filepath.Clean(realHome) == filepath.Clean(home) {
		configDir = os.Getenv("CLAUDE_CONFIG_DIR")
		localAppData = os.Getenv("LOCALAPPDATA")
	}
	paths := claudeProfilePaths(home, primary, v.Name, runtime.GOOS, configDir, localAppData)
	// Retain previously managed external profiles while they still exist,
	// even when CLAUDE_CONFIG_DIR changed since registration.
	for _, outcome := range loadWiringOutcomes(s.Store.Dir, v.Name) {
		p := outcome.Target
		if !filepath.IsAbs(p) {
			continue
		}
		t := jsonTarget(p, "mcpServers")
		j, exists, err := readJournal(journalPath(s.Store.Dir, t))
		if err != nil || !exists || j.Owner != v.Name {
			continue
		}
		if st, err := os.Lstat(p); err != nil || !st.Mode().IsRegular() {
			continue
		}
		found := false
		for _, known := range paths {
			if known == p {
				found = true
				break
			}
		}
		if !found {
			paths = append(paths, p)
		}
	}
	out := make([]wiringTarget, 0, len(paths))
	for _, p := range paths {
		out = append(out, jsonTarget(p, "mcpServers"))
	}
	return out
}

func (s Server) claudeWiringIssues(v engine.LocalClient) []wiringOutcome {
	if strings.Contains(v.Name, "opencode") || strings.Contains(v.Name, "zed") {
		return nil
	}
	var issues []wiringOutcome
	for _, t := range s.agentWiringTargets(v) {
		cur, err := t.read()
		j, exists, je := readJournal(journalPath(s.Store.Dir, t))
		if err != nil || je != nil || !exists || j.Owner != v.Name || j.Pending != nil || !cur.Present || !sameEntry(cur, j.Applied) {
			msg := "未注册或配置已变化，重新接入时保留用户修改"
			issues = append(issues, wiringOutcome{Target: t.path, State: "conflict", Message: msg})
		}
	}
	return issues
}
