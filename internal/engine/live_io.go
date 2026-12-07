package engine

import (
	"sort"
	"time"
)

type liveIOKey struct{ actor, worker, node, id string }
type liveIORef struct {
	updated time.Time
	readers int
}
type LiveIORef struct {
	Node string `json:"node"`
	ID   string `json:"id"`
}

// These are bounded reminders attached to the existing worker identity,
// not a second message channel, task registry or model-wake mechanism.
func (s *Store) ObserveLiveIO(actor, worker, node, id string, active bool) {
	if actor == "" || worker == "" || id == "" {
		return
	}
	if node == "" {
		node = "local"
	}
	r := &s.Collab
	r.mu.Lock()
	defer r.mu.Unlock()
	key := liveIOKey{actor, worker, node, id}
	if !active {
		delete(r.liveIO, key)
		return
	}
	now := time.Now()
	if r.liveIO == nil {
		r.liveIO = map[liveIOKey]liveIORef{}
	}
	for k, v := range r.liveIO {
		if v.readers == 0 && now.Sub(v.updated) > time.Hour {
			delete(r.liveIO, k)
		}
	}
	if len(r.liveIO) >= 512 {
		if _, exists := r.liveIO[key]; !exists {
			return
		}
	}
	ref := r.liveIO[key]
	ref.updated = now
	r.liveIO[key] = ref
}
func (s *Store) BeginLiveIO(actor, worker, node, id string) func() {
	if node == "" {
		node = "local"
	}
	k := liveIOKey{actor, worker, node, id}
	r := &s.Collab
	r.mu.Lock()
	ref, ok := r.liveIO[k]
	if ok {
		ref.readers++
		ref.updated = time.Now()
		r.liveIO[k] = ref
	}
	r.mu.Unlock()
	return func() {
		if !ok {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if ref, exists := r.liveIO[k]; exists {
			ref.readers = max(0, ref.readers-1)
			ref.updated = time.Now()
			r.liveIO[k] = ref
		}
	}
}
func (s *Store) PendingLiveIO(actor, worker string) []LiveIORef {
	if actor == "" || worker == "" {
		return nil
	}
	r := &s.Collab
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []LiveIORef
	now := time.Now()
	for k, v := range r.liveIO {
		if k.actor == actor && k.worker == worker && v.readers == 0 && now.Sub(v.updated) <= time.Hour {
			out = append(out, LiveIORef{k.node, k.id})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Node != out[j].Node {
			return out[i].Node < out[j].Node
		}
		return out[i].ID < out[j].ID
	})
	return out[:min(len(out), 3)]
}

func (s *Store) ClearLiveIOForTask(node, id string) {
	if id == "" {
		return
	}
	if node == "" {
		node = "local"
	}
	r := &s.Collab
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.liveIO {
		if k.node == node && k.id == id {
			delete(r.liveIO, k)
		}
	}
}
