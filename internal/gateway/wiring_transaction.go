package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// A journal owns a single logical entry, never a whole host configuration.
// Pending is written before the host mutation so interrupted writes can be
// resolved from the actual entry on the next explicit operation.
type wiringEntry struct {
	Present bool   `json:"present"`
	Data    []byte `json:"data,omitempty"`
}
type wiringJournal struct {
	Owner   string       `json:"owner"`
	Before  wiringEntry  `json:"before"`
	Applied wiringEntry  `json:"applied"`
	Pending *wiringEntry `json:"pending,omitempty"`
}
type wiringOutcome struct {
	Target  string `json:"target"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

var wiringMu sync.Mutex
var errWiringConflict = errors.New("宿主配置已变化，保留用户配置")

type wiringTarget struct {
	path, kind string
	read       func() (wiringEntry, error)
	write      func(expected, desired wiringEntry) error
}

func sameEntry(a, b wiringEntry) bool { return a.Present == b.Present && bytes.Equal(a.Data, b.Data) }
func journalPath(dir string, t wiringTarget) string {
	return filepath.Join(dir, "wiring-journal", fmt.Sprintf("%x.json", sha256.Sum256([]byte(t.kind+"\x00"+filepath.Clean(t.path)))))
}
func atomicConfigWrite(path string, raw []byte, mode os.FileMode) error {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".magterm-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = f.Chmod(mode); e == nil {
		_, e = f.Write(raw)
	}
	if e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	d, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func saveJournal(path string, j wiringJournal) error {
	b, e := json.Marshal(j)
	if e != nil {
		return e
	}
	return atomicConfigWrite(path, b, 0600)
}
func readJournal(path string) (wiringJournal, bool, error) {
	var j wiringJournal
	b, e := os.ReadFile(path)
	if errors.Is(e, os.ErrNotExist) {
		return j, false, nil
	}
	if e != nil {
		return j, false, e
	}
	e = json.Unmarshal(b, &j)
	if e == nil && j.Owner == "" {
		e = errors.New("invalid wiring journal")
	}
	return j, true, e
}
func recoverJournal(path string, j wiringJournal, current wiringEntry) (wiringJournal, error) {
	if j.Pending == nil {
		return j, nil
	}
	switch {
	case sameEntry(current, *j.Pending):
		j.Applied = *j.Pending
	case sameEntry(current, j.Applied):
	default:
		return j, errWiringConflict
	}
	j.Pending = nil
	return j, saveJournal(path, j)
}
func applyWiring(dir, owner string, t wiringTarget, desired wiringEntry, expected ...wiringEntry) error {
	path := journalPath(dir, t)
	current, e := t.read()
	if e != nil {
		return e
	}
	if len(expected) > 0 && !sameEntry(current, expected[0]) {
		return errWiringConflict
	}
	j, exists, e := readJournal(path)
	if e != nil {
		return e
	}
	if exists {
		if j.Owner != owner {
			return errWiringConflict
		}
		j, e = recoverJournal(path, j, current)
		if e != nil {
			return e
		}
		if !sameEntry(current, j.Applied) {
			return errWiringConflict
		}
	} else {
		j = wiringJournal{Owner: owner, Before: current, Applied: current}
	}
	if sameEntry(current, desired) {
		return saveJournal(path, j)
	}
	j.Pending = &desired
	if e = saveJournal(path, j); e != nil {
		return e
	}
	if e = t.write(current, desired); e != nil {
		return e
	}
	j.Applied = desired
	j.Pending = nil
	return saveJournal(path, j)
}
func restoreWiring(dir, owner string, t wiringTarget) wiringOutcome {
	result := wiringOutcome{Target: t.path, State: "restored"}
	path := journalPath(dir, t)
	j, exists, e := readJournal(path)
	if e == nil && !exists {
		result.State = "untracked"
		result.Message = "无历史三方记录，未修改宿主配置"
		return result
	}
	if e == nil && j.Owner != owner {
		e = errWiringConflict
	}
	if e == nil {
		var current wiringEntry
		current, e = t.read()
		if e == nil {
			j, e = recoverJournal(path, j, current)
		}
		if e == nil && !sameEntry(current, j.Applied) && !sameEntry(current, j.Before) {
			e = errWiringConflict
		}
		if e == nil && !sameEntry(current, j.Before) {
			j.Pending = &j.Before
			if e = saveJournal(path, j); e == nil {
				e = t.write(current, j.Before)
			}
		}
		if e == nil {
			e = os.Remove(path)
		}
	}
	if e != nil {
		result.State = "error"
		if errors.Is(e, errWiringConflict) {
			result.State = "conflict"
		}
		result.Message = e.Error()
	}
	return result
}
func readConfig(path string) ([]byte, os.FileMode, error) {
	st, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, 0600, nil
	}
	if e != nil {
		return nil, 0, e
	}
	if !st.Mode().IsRegular() {
		return nil, 0, errors.New("配置不是普通文件，未修改")
	}
	b, e := os.ReadFile(path)
	return b, st.Mode().Perm(), e
}
func jsonTarget(path, top string) wiringTarget {
	parse := func(raw []byte) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
		root := map[string]json.RawMessage{}
		if len(bytes.TrimSpace(raw)) > 0 {
			if e := json.Unmarshal(raw, &root); e != nil {
				return nil, nil, e
			}
		}
		if root == nil {
			return nil, nil, errors.New("配置根不是对象")
		}
		group := map[string]json.RawMessage{}
		if v, ok := root[top]; ok {
			if e := json.Unmarshal(v, &group); e != nil {
				return nil, nil, e
			}
			if group == nil {
				return nil, nil, errors.New("MCP 配置不是对象")
			}
		}
		return root, group, nil
	}
	entry := func(group map[string]json.RawMessage) (wiringEntry, error) {
		raw, ok := group["magterm"]
		if !ok {
			return wiringEntry{}, nil
		}
		var v any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if e := d.Decode(&v); e != nil {
			return wiringEntry{}, e
		}
		canonical, e := json.Marshal(v)
		return wiringEntry{Present: true, Data: canonical}, e
	}
	return wiringTarget{path: path, kind: "json/" + top, read: func() (wiringEntry, error) {
		raw, _, e := readConfig(path)
		if e != nil {
			return wiringEntry{}, e
		}
		_, g, e := parse(raw)
		if e != nil {
			return wiringEntry{}, e
		}
		return entry(g)
	}, write: func(expected, desired wiringEntry) error {
		raw, mode, e := readConfig(path)
		if e != nil {
			return e
		}
		root, g, e := parse(raw)
		if e != nil {
			return e
		}
		cur, e := entry(g)
		if e != nil {
			return e
		}
		if !sameEntry(cur, expected) {
			return errWiringConflict
		}
		if desired.Present {
			g["magterm"] = desired.Data
		} else {
			delete(g, "magterm")
		}
		root[top], e = json.Marshal(g)
		if e != nil {
			return e
		}
		out, e := json.MarshalIndent(root, "", "  ")
		if e != nil {
			return e
		}
		now, _, e := readConfig(path)
		if e != nil {
			return e
		}
		if !bytes.Equal(raw, now) {
			return errWiringConflict
		}
		return atomicConfigWrite(path, append(out, '\n'), mode)
	}}
}
func jsonDesired(exe string, args []string) wiringEntry {
	b, _ := json.Marshal(map[string]any{"command": exe, "args": args})
	return wiringEntry{Present: true, Data: b}
}

const codexStart = "# --- magterm mcp start ---"
const codexEnd = "# --- magterm mcp end ---"

// Only our exact marked section is writable. Unmarked same-name sections and
// malformed/duplicate markers are ambiguous and require manual resolution.
func codexEntry(raw []byte) (wiringEntry, int, int, error) {
	lines := strings.SplitAfter(string(raw), "\n")
	start, end, off := -1, -1, 0
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		switch trim {
		case codexStart:
			if start >= 0 {
				return wiringEntry{}, 0, 0, errWiringConflict
			}
			start = off
		case codexEnd:
			if start < 0 || end >= 0 {
				return wiringEntry{}, 0, 0, errWiringConflict
			}
			end = off + len(line)
		default:
			if strings.HasPrefix(trim, "[mcp_servers.magterm") || strings.HasPrefix(trim, `[mcp_servers."magterm"`) {
				if start < 0 || end >= 0 {
					return wiringEntry{}, 0, 0, errWiringConflict
				}
			}
		}
		off += len(line)
	}
	if start < 0 {
		return wiringEntry{}, 0, 0, nil
	}
	if end < 0 {
		return wiringEntry{}, 0, 0, errWiringConflict
	}
	return wiringEntry{Present: true, Data: append([]byte(nil), raw[start:end]...)}, start, end, nil
}
func codexTarget(path string) wiringTarget {
	return wiringTarget{path: path, kind: "toml", read: func() (wiringEntry, error) {
		raw, _, e := readConfig(path)
		if e != nil {
			return wiringEntry{}, e
		}
		v, _, _, e := codexEntry(raw)
		return v, e
	}, write: func(expected, desired wiringEntry) error {
		raw, mode, e := readConfig(path)
		if e != nil {
			return e
		}
		cur, start, end, e := codexEntry(raw)
		if e != nil {
			return e
		}
		if !sameEntry(cur, expected) {
			return errWiringConflict
		}
		var out []byte
		if cur.Present {
			out = append(append(append([]byte{}, raw[:start]...), desired.Data...), raw[end:]...)
		} else {
			out = append([]byte{}, raw...)
			if len(out) > 0 && out[len(out)-1] != '\n' {
				out = append(out, '\n')
			}
			out = append(out, desired.Data...)
		}
		now, _, e := readConfig(path)
		if e != nil {
			return e
		}
		if !bytes.Equal(raw, now) {
			return errWiringConflict
		}
		return atomicConfigWrite(path, out, mode)
	}}
}
func codexDesired(exe string, args []string) wiringEntry {
	x, _ := json.Marshal(exe)
	a, _ := json.Marshal(args)
	return wiringEntry{Present: true, Data: []byte(fmt.Sprintf("%s\n[mcp_servers.magterm]\ncommand = %s\nargs = %s\n%s\n", codexStart, x, a, codexEnd))}
}

type wiringPlan struct {
	target           wiringTarget
	current, desired wiringEntry
	prior            wiringJournal
	existed          bool
}

func planWiring(dir, owner string, t wiringTarget, desired func(wiringEntry) (wiringEntry, error), legacy bool) (wiringPlan, error) {
	p := wiringPlan{target: t}
	var e error
	p.current, e = t.read()
	if e != nil {
		return p, e
	}
	path := journalPath(dir, t)
	p.prior, p.existed, e = readJournal(path)
	if e != nil {
		return p, e
	}
	if p.existed {
		if p.prior.Owner != owner {
			return p, errWiringConflict
		}
		p.prior, e = recoverJournal(path, p.prior, p.current)
		if e != nil {
			return p, e
		}
		if !sameEntry(p.prior.Applied, p.current) {
			return p, errWiringConflict
		}
	} else if legacy && p.current.Present {
		return p, errors.New("旧版接入缺少三方记录；保留现有配置，请手动处理")
	}
	p.desired, e = desired(p.current)
	return p, e
}

// Roll back only entries changed by this attempt, never unrelated host data.
func rollbackWiring(dir, owner string, p wiringPlan) wiringOutcome {
	t := p.target
	result := wiringOutcome{Target: t.path, State: "rolled_back"}
	cur, e := t.read()
	if e == nil && !sameEntry(cur, p.current) {
		j, exists, err := readJournal(journalPath(dir, t))
		if err != nil {
			e = err
		} else if !exists || j.Owner != owner {
			e = errWiringConflict
		} else if !sameEntry(cur, p.desired) {
			e = errWiringConflict
		} else {
			// Apply through the same write-ahead journal for interruption recovery.
			e = applyWiring(dir, owner, t, p.current, cur)
		}
	}
	if e == nil {
		path := journalPath(dir, t)
		if p.existed {
			e = saveJournal(path, p.prior)
		} else {
			e = os.Remove(path)
			if errors.Is(e, os.ErrNotExist) {
				e = nil
			}
		}
	}
	if e != nil {
		result.State = "error"
		result.Message = e.Error()
	}
	return result
}
func executeWiring(dir, owner string, plans []wiringPlan) []wiringOutcome {
	var out []wiringOutcome
	for i, p := range plans {
		if e := applyWiring(dir, owner, p.target, p.desired, p.current); e != nil {
			out = append(out, wiringOutcome{Target: p.target.path, State: "error", Message: e.Error()})
			for j := i; j >= 0; j-- {
				out = append(out, rollbackWiring(dir, owner, plans[j]))
			}
			return out
		}
		out = append(out, wiringOutcome{Target: p.target.path, State: "applied"})
	}
	return out
}
func wiringAll(out []wiringOutcome, state string) bool {
	if len(out) == 0 {
		return false
	}
	for _, x := range out {
		if x.State != state {
			return false
		}
	}
	return true
}
