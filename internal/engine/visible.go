package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"magterm/internal/ptycore"
)

// The existing per-job worker control socket owns both reply and pending IO.
// The existing framed log retains interaction records independently of raw PTY.
type VisibleRead struct {
	Events     []ptycore.InteractionEvent `json:"messages"`
	Cursor     int64                      `json:"cursor"`
	NextCursor int64                      `json:"next_cursor"`
	More       bool                       `json:"more"`
	Active     bool                       `json:"active"`
	Gap        bool                       `json:"gap"`
}
type visibleReadRequest struct {
	Cursor      int64 `json:"cursor"`
	WaitMs      int   `json:"wait_ms"`
	TransportMs int   `json:"transport_ms,omitempty"`
}
type visibleReplyRequest struct {
	Prompt string                    `json:"prompt"`
	Policy ptycore.InteractionPolicy `json:"policy"`
}

func visibleLogRead(path string, cursor int64, active, gap bool) (VisibleRead, error) {
	sl, e := readFramedFile(path, cursor, 128<<10, "interaction")
	if e != nil {
		return VisibleRead{}, e
	}
	out := VisibleRead{Events: []ptycore.InteractionEvent{}, Cursor: cursor, NextCursor: sl.NextCursor, More: sl.More, Active: active, Gap: gap || sl.Cursor != cursor}
	for _, line := range bytes.Split(sl.Merged, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var event ptycore.InteractionEvent
		if e = json.Unmarshal(line, &event); e != nil {
			return out, fmt.Errorf("现场交互记录不完整: %w", e)
		}
		out.Events = append(out.Events, event)
		if event.State == "canceled" {
			out.Active = false
		}
	}
	return out, nil
}
func registerVisibleControl(mux *http.ServeMux, view ptycore.VisibleInteraction, path string, broker *StreamBroker, id string, fw *framedWriter) {
	mux.HandleFunc("POST /interaction/reply", func(w http.ResponseWriter, r *http.Request) {
		var q visibleReplyRequest
		if json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&q) != nil {
			http.Error(w, "invalid reply", 400)
			return
		}
		policy, e := ptycore.ResolveInteractionPolicy(q.Policy.InitialS, q.Policy.MaxS, q.Policy.MaxS)
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		started, e := view.ReplyInteraction(q.Prompt, policy)
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"started": started})
	})
	mux.HandleFunc("POST /interaction/read", func(w http.ResponseWriter, r *http.Request) {
		var q visibleReadRequest
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&q) != nil || q.Cursor < 0 || !view.InteractionStarted() {
			http.Error(w, "invalid interaction read", 400)
			return
		}
		// Drain already-submitted input before arming a new waiting round.
		// "extended" is a control event, not a completed user turn.
		cursor := q.Cursor
		out := VisibleRead{Events: []ptycore.InteractionEvent{}, Cursor: cursor, NextCursor: cursor, Active: true}
		read := func() error {
			part, e := visibleLogRead(path, cursor, true, fw.Truncated())
			if e != nil {
				return e
			}
			out.Events = append(out.Events, part.Events...)
			out.NextCursor = part.NextCursor
			out.More = part.More
			out.Gap = out.Gap || part.Gap
			out.Active = part.Active
			cursor = part.NextCursor
			return nil
		}
		ready := func() bool { return ptycore.InteractionReady(out.Events) || out.More || out.Gap || !out.Active }
		if e := read(); e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		if q.WaitMs <= 0 || ready() {
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		stop, budget := view.BeginInteractionRead(q.WaitMs)
		defer func() { stop(ptycore.InteractionReady(out.Events)) }()
		ctx, cancel := context.WithTimeout(r.Context(), ptycore.InteractionTransportBudget(budget, q.TransportMs))
		defer cancel()
		for {
			ch := broker.Subscribe(id)
			if e := read(); e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			if ready() || ctx.Err() != nil {
				_ = json.NewEncoder(w).Encode(out)
				return
			}
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				if e := read(); e != nil {
					http.Error(w, e.Error(), 400)
					return
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
		}
	})
}
func (s *Store) visibleJob(p Principal, id string) (Job, error) {
	j, e := s.Job(p, id)
	if e != nil {
		return j, e
	}
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return j, e
	}
	if !fresh.CanUsePTY(Workspace{}) || !j.Spec.Visible || j.Node != "local" {
		return j, ErrDenied
	}
	return j, nil
}
func (s *Store) visibleCall(ctx context.Context, id, route string, request, response any) error {
	body, e := json.Marshal(request)
	if e != nil {
		return e
	}
	hc, e := s.controlClientWithTimeout(id, 75*time.Second)
	if e != nil {
		return e
	}
	defer hc.CloseIdleConnections()
	req, e := http.NewRequestWithContext(ctx, "POST", "http://unix"+route, bytes.NewReader(body))
	if e != nil {
		return e
	}
	resp, e := hc.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New(string(b))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(response)
}
func (s *Store) ReplyVisible(ctx context.Context, p Principal, id, prompt string, policy ptycore.InteractionPolicy) (bool, error) {
	j, e := s.visibleJob(p, id)
	if e != nil {
		return false, e
	}
	if !j.Active() {
		return false, errors.New("现场会话已结束")
	}
	var rep struct {
		Started bool `json:"started"`
	}
	e = s.visibleCall(ctx, id, "/interaction/reply", visibleReplyRequest{prompt, policy}, &rep)
	return rep.Started, e
}
func (s *Store) ReadVisible(ctx context.Context, p Principal, id string, cursor int64, wait int, transport ...int) (VisibleRead, error) {
	j, e := s.visibleJob(p, id)
	if e != nil {
		return VisibleRead{}, e
	}
	if cursor < 0 {
		return VisibleRead{}, errors.New("invalid interaction cursor")
	}
	if !j.Active() {
		return visibleLogRead(s.FrameLogPath(id), cursor, false, j.Truncated)
	}
	var rep VisibleRead
	q := visibleReadRequest{Cursor: cursor, WaitMs: wait}
	if len(transport) > 0 {
		q.TransportMs = transport[0]
	}
	e = s.visibleCall(ctx, id, "/interaction/read", q, &rep)
	if e != nil {
		if current, je := s.visibleJob(p, id); je == nil && !current.Active() {
			return visibleLogRead(s.FrameLogPath(id), cursor, false, current.Truncated)
		}
	}
	return rep, e
}
