package update

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// AttemptReceipt is a bounded diagnostic outside the gateway database. It
// survives replacement of the process that produced it. No credentials,
// command bodies or arbitrary subprocess output belong in this record.
type AttemptReceipt struct {
	From     string `json:"from"`
	Target   string `json:"target"`
	Phase    string `json:"phase"`
	Outcome  string `json:"outcome"`
	Reason   string `json:"reason,omitempty"`
	Evidence string `json:"evidence,omitempty"`
	At       int64  `json:"at"`
}

func attemptPath(dir string) string { return filepath.Join(dir, "update-attempt.json") }
func ReadAttempt(dir string) (AttemptReceipt, error) {
	var v AttemptReceipt
	if dir == "" {
		return v, os.ErrNotExist
	}
	b, e := os.ReadFile(attemptPath(dir))
	if e != nil {
		return v, e
	}
	if len(b) > 16384 {
		return v, errors.New("invalid update receipt size")
	}
	e = json.Unmarshal(b, &v)
	return v, e
}
func WriteAttempt(dir string, v AttemptReceipt) error {
	if dir == "" {
		return nil
	}
	v.At = time.Now().UnixMilli()
	if len(v.Evidence) > 1024 {
		v.Evidence = v.Evidence[:1024]
	}
	if len(v.Reason) > 1024 {
		v.Reason = v.Reason[:1024]
	}
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".update-attempt-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), attemptPath(dir)); e != nil {
		return e
	}
	// The latest receipt is authoritative; preserve a small independent history
	// for diagnosis of repeated failures. Each immutable event is written once.
	history := filepath.Join(dir, "update-diagnostics")
	if e = os.MkdirAll(history, 0700); e != nil {
		return e
	}
	event, e := os.CreateTemp(history, "event-")
	if e != nil {
		return e
	}
	if _, e = event.Write(b); e == nil {
		e = event.Sync()
	}
	if ce := event.Close(); e == nil {
		e = ce
	}
	if e != nil {
		_ = os.Remove(event.Name())
		return e
	}
	dst := filepath.Join(history, time.Now().UTC().Format("20060102T150405.000000000")+"-"+filepath.Base(event.Name())+".json")
	if e = os.Rename(event.Name(), dst); e != nil {
		_ = os.Remove(event.Name())
		return e
	}
	entries, e := os.ReadDir(history)
	if e != nil {
		return e
	}
	var names []string
	for _, x := range entries {
		if x.Type().IsRegular() && strings.HasSuffix(x.Name(), ".json") {
			names = append(names, x.Name())
		}
	}
	sort.Strings(names)
	for len(names) > 32 {
		_ = os.Remove(filepath.Join(history, names[0]))
		names = names[1:]
	}
	return nil
}

// ReadAttemptHistory returns only the bounded, structured upgrade records.
// It does not read the execution database, arbitrary logs or task payloads.
func ReadAttemptHistory(dir string) ([]AttemptReceipt, error) {
	out := []AttemptReceipt{}
	if dir == "" {
		return out, nil
	}
	root := filepath.Join(dir, "update-diagnostics")
	entries, e := os.ReadDir(root)
	if errors.Is(e, os.ErrNotExist) {
		return out, nil
	}
	if e != nil {
		return nil, e
	}
	for i := len(entries) - 1; i >= 0 && len(out) < 32; i-- {
		x := entries[i]
		if !x.Type().IsRegular() || !strings.HasSuffix(x.Name(), ".json") {
			continue
		}
		info, e := x.Info()
		if e != nil || info.Size() > 16384 {
			continue
		}
		b, e := os.ReadFile(filepath.Join(root, x.Name()))
		if e != nil {
			return nil, e
		}
		var r AttemptReceipt
		if e = json.Unmarshal(b, &r); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, nil
}
