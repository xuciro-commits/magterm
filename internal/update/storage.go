package update

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// StorageReport reports logical file bytes, not filesystem allocated blocks.
// Only the versioned updater cache is eligible for deletion.
type StorageItem struct {
	Path  string `json:"path"`
	Class string `json:"class"`
	Bytes int64  `json:"bytes"`
	Files int    `json:"files"`
}
type CacheEntry struct {
	Version string `json:"version"`
	Bytes   int64  `json:"bytes"`
	Action  string `json:"action"`
	Reason  string `json:"reason"`
}
type StorageReport struct {
	Items            []StorageItem `json:"items"`
	Updates          []CacheEntry  `json:"updates"`
	TotalBytes       int64         `json:"total_bytes"`
	ReclaimableBytes int64         `json:"reclaimable_bytes"`
	RemovedBytes     int64         `json:"removed_bytes"`
	Removed          []string      `json:"removed,omitempty"`
	DryRun           bool          `json:"dry_run"`
}

var stableVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
var stageVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)
var archiveName = regexp.MustCompile(`^(Magterm-macos-arm64\.zip|magterm-[a-z0-9]+-[a-z0-9]+\.tar\.gz)(\.part)?$`)

func storageClass(name string) string {
	switch name {
	case "updates":
		return "update-cache"
	case "logs":
		return "execution-history"
	case "magterm.db", "magterm.db-wal", "magterm.db-shm":
		return "authoritative-database"
	case "backups":
		return "rollback-and-configuration-backups"
	case "relay-artifacts":
		return "relay-artifacts"
	case "run":
		return "active-runtime"
	default:
		return "configuration-or-unknown"
	}
}
func treeSize(fsys fs.FS, path string) (bytes int64, files int, newest time.Time, safe bool, err error) {
	safe = true
	err = fs.WalkDir(fsys, path, func(_ string, d fs.DirEntry, e error) error {
		if errors.Is(e, fs.ErrNotExist) {
			safe = false
			return nil
		}
		if e != nil {
			return e
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if info.Mode().IsRegular() {
			bytes += info.Size()
			files++
		} else if !info.IsDir() {
			safe = false
		}
		return nil
	})
	return
}
func knownLayout(fsys fs.FS, path string) bool {
	entries, e := fs.ReadDir(fsys, path)
	if e != nil {
		return false
	}
	for _, d := range entries {
		if d.IsDir() && d.Name() == "unpacked" {
			continue
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), "attempt-") {
			inner, e := fs.ReadDir(fsys, path+"/"+d.Name())
			if e != nil {
				return false
			}
			for _, f := range inner {
				if f.IsDir() && f.Name() == "unpacked" {
					continue
				}
				if f.Type().IsRegular() && archiveName.MatchString(f.Name()) {
					continue
				}
				return false
			}
			continue
		}
		if d.Type().IsRegular() && archiveName.MatchString(d.Name()) {
			continue
		}
		return false
	}
	return true
}

// InspectStorage is read-only by default. The daemon's UpdateManager is the
// sole apply caller, holding its state lock for the whole operation. No task
// facts, logs, credentials, rollback siblings, or arbitrary directories are
// deletion candidates. Unknown versions/layouts, symlinks and recent files
// fail closed. Keep current/newer releases plus two older release directories.
func InspectStorage(home, current, protected string, apply bool, now time.Time) (StorageReport, error) {
	r := StorageReport{DryRun: !apply, Items: []StorageItem{}, Updates: []CacheEntry{}}
	if strings.TrimSpace(home) == "" {
		return r, errors.New("missing storage root")
	}
	root, e := os.OpenRoot(home)
	if e != nil {
		return r, e
	}
	defer root.Close()
	entries, e := fs.ReadDir(root.FS(), ".")
	if e != nil {
		return r, e
	}
	for _, d := range entries {
		var n int64
		var files int
		if d.IsDir() || d.Type().IsRegular() {
			n, files, _, _, e = treeSize(root.FS(), d.Name())
		}
		if e != nil {
			return r, e
		}
		r.TotalBytes += n
		r.Items = append(r.Items, StorageItem{d.Name(), storageClass(d.Name()), n, files})
	}
	info, e := root.Lstat("updates")
	if errors.Is(e, fs.ErrNotExist) {
		return r, nil
	}
	if e != nil {
		return r, e
	}
	if !info.IsDir() {
		return r, errors.New("updates is not a real directory")
	}
	cache, e := root.OpenRoot("updates")
	if e != nil {
		return r, e
	}
	defer cache.Close()
	dirs, e := fs.ReadDir(cache.FS(), ".")
	if e != nil {
		return r, e
	}
	current = NormalizeVersion(current)
	validCurrent := stableVersion.MatchString(current)
	var older []string
	for _, d := range dirs {
		if d.IsDir() && validCurrent && stableVersion.MatchString(d.Name()) && Newer(current, d.Name()) {
			older = append(older, d.Name())
		}
	}
	sort.Slice(older, func(i, j int) bool { return Newer(older[i], older[j]) })
	keep := map[string]bool{}
	for _, v := range older[:min(2, len(older))] {
		keep[v] = true
	}
	// Recheck the protected version even when it is outside normal ordering.
	for _, d := range dirs {
		name := d.Name()
		var n int64
		var newest time.Time
		safe := false
		if d.IsDir() || d.Type().IsRegular() {
			n, _, newest, safe, e = treeSize(cache.FS(), name)
		}
		if e != nil {
			return r, e
		}
		entry := CacheEntry{Version: name, Bytes: n, Action: "keep"}
		switch {
		case !validCurrent || !stableVersion.MatchString(name) || !d.IsDir() || !safe || !knownLayout(cache.FS(), name):
			entry.Reason = "unknown-layout-or-version"
		case name == protected || !Newer(current, name):
			entry.Reason = "current-future-or-referenced"
		case keep[name]:
			entry.Reason = "rollback-cache"
		case newest.After(now.Add(-24 * time.Hour)):
			entry.Reason = "recent"
		default:
			entry.Action = "prune"
			entry.Reason = "obsolete-update-cache"
			r.ReclaimableBytes += n
		}
		r.Updates = append(r.Updates, entry)
	}
	if !apply {
		return r, nil
	}
	var errs []error
	for i := range r.Updates {
		entry := &r.Updates[i]
		if entry.Action != "prune" {
			continue
		}
		// Re-evaluate before deletion. Root-relative removal cannot escape the
		// opened cache, even if an unexpected symlink appears.
		n, _, newest, safe, e := treeSize(cache.FS(), entry.Version)
		if e != nil || !safe || !knownLayout(cache.FS(), entry.Version) || newest.After(now.Add(-24*time.Hour)) {
			entry.Action = "skipped"
			entry.Reason = "changed-since-scan"
			continue
		}
		if e = cache.RemoveAll(entry.Version); e != nil {
			entry.Action = "failed"
			errs = append(errs, fmt.Errorf("%s: %w", entry.Version, e))
			continue
		}
		entry.Action = "removed"
		r.Removed = append(r.Removed, entry.Version)
		r.RemovedBytes += n
	}
	return r, errors.Join(errs...)
}

func targetInCache(home, target string) bool {
	if target == "" {
		return false
	}
	a, e := filepath.Abs(filepath.Join(home, "updates"))
	if e != nil {
		return true
	}
	b, e := filepath.Abs(target)
	if e != nil {
		return true
	}
	within := func(a, b string) bool {
		rel, e := filepath.Rel(a, b)
		return e != nil || rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
	}
	if within(a, b) {
		return true
	}
	// Resolve existing ancestors too, including paths whose leaf is missing.
	resolve := func(path string) (string, error) {
		suffix := ""
		for {
			resolved, e := filepath.EvalSymlinks(path)
			if e == nil {
				return filepath.Join(resolved, suffix), nil
			}
			if !errors.Is(e, fs.ErrNotExist) {
				return "", e
			}
			parent := filepath.Dir(path)
			if parent == path {
				return "", e
			}
			suffix = filepath.Join(filepath.Base(path), suffix)
			path = parent
		}
	}
	a, e = resolve(a)
	if e != nil {
		return true
	}
	b, e = resolve(b)
	if e != nil {
		return true
	}
	return within(a, b)
}

// Targets inside the cache are not managed installation targets.
func CanPrune(home, target string) bool { return !targetInCache(home, target) }
