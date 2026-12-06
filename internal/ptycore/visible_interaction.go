package ptycore

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Interaction uses the existing visible console and its stdin/stdout pipes.
// It does not execute the user's text as shell commands. Only complete lines
// are published to the caller. The next line is accepted immediately.
type VisibleInteraction interface {
	ReplyInteraction(string, ...InteractionPolicy) (bool, error)
	BeginInteractionRead(int) (func(bool), time.Duration)
	InteractionStarted() bool
}

type InteractionEvent struct {
	State      string `json:"state"`
	Text       string `json:"text,omitempty"`
	RemainingS int    `json:"remaining_s,omitempty"`
}

func ValidateInteractionPrompt(prompt string) error {
	if len(prompt) > 16384 || !utf8.ValidString(prompt) || strings.TrimSpace(prompt) == "" {
		return errors.New("invalid interaction prompt")
	}
	for _, r := range prompt {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return errors.New("interaction prompt contains control characters")
		}
	}
	return nil
}

// A small UTF-8 line editor, used by the already-running visible console.
// No per-message process, no timer-driven shell re-entry, no PTY output marker.
type interactionInput struct {
	draft     []rune
	pending   []byte
	escape    uint8
	escapeSeq string
	skipLF    bool
}

func (d *interactionInput) feed(p []byte, emit func(InteractionEvent), display func(string)) bool {
	d.pending = append(d.pending, p...)
	for len(d.pending) > 0 && utf8.FullRune(d.pending) {
		r, n := utf8.DecodeRune(d.pending)
		d.pending = d.pending[n:]
		if r == 3 {
			d.draft = nil
			d.pending = nil
			emit(InteractionEvent{State: "canceled"})
			return false
		}
		if d.escape != 0 {
			if d.escape == 1 && (r == '[' || r == 'O') {
				d.escape = 2
				d.escapeSeq = string(r)
				continue
			}
			if d.escape == 2 && r >= 0x20 && r < 0x40 {
				if len(d.escapeSeq) < 16 {
					d.escapeSeq += string(r)
				}
				continue
			}
			if d.escape == 2 && (d.escapeSeq+string(r) == "OQ" || d.escapeSeq+string(r) == "[12~") {
				emit(InteractionEvent{State: "extend_request"})
			}
			d.escapeSeq = ""
			d.escape = 0
			continue
		}
		if r == 27 {
			d.escape = 1
			continue
		}
		if r == '\n' && d.skipLF {
			d.skipLF = false
			continue
		}
		d.skipLF = false
		switch r {
		case '\r', '\n':
			d.skipLF = r == '\r'
			body := string(d.draft)
			d.draft = nil
			if strings.TrimSpace(body) != "" {
				emit(InteractionEvent{State: "answered", Text: body})
			}
			display("\r\n> ")
		case '\b', 127:
			if len(d.draft) > 0 {
				d.draft = d.draft[:len(d.draft)-1]
				display("\r\x1b[2K> " + string(d.draft))
			}
		default:
			if r != utf8.RuneError && !unicode.IsControl(r) && len(d.draft) < 4096 {
				d.draft = append(d.draft, r)
				display(string(r))
			}
		}
	}
	return true
}

// Initial response window and hard per-round cap are independent of tool IO yield.
type InteractionPolicy struct {
	InitialS int `json:"initial_s"`
	MaxS     int `json:"max_s"`
}

const (
	DefaultInteractionMs = 30000
	MaxInteractionMs     = 60000
	// Reserve a small scheduling margin to collect the exact deadline event.
	InteractionReceiptMargin = 200 * time.Millisecond
)

func DefaultInteractionPolicy() InteractionPolicy { return InteractionPolicy{InitialS: 30, MaxS: 60} }
func InteractionWaitMs(yield, wait *int) int {
	n := DefaultInteractionMs
	if yield != nil {
		n = *yield
	} else if wait != nil {
		n = *wait
	}
	return min(max(n, 0), MaxInteractionMs)
}
func InteractionTransportBudget(budget time.Duration, ms int) time.Duration {
	if ms > 0 {
		return min(budget, time.Duration(min(ms, MaxInteractionMs))*time.Millisecond)
	}
	return budget
}
func InteractionReady(events []InteractionEvent) bool {
	for _, e := range events {
		if e.State != "extended" {
			return true
		}
	}
	return false
}
func ResolveInteractionPolicy(initial, aiMax, userMax int) (InteractionPolicy, error) {
	if userMax < 1 || userMax > 3600 || initial < 0 || aiMax < 0 || aiMax > 3600 || initial > 3600 {
		return InteractionPolicy{}, errors.New("现场等待时间须为1–3600秒")
	}
	cap := min(userMax, MaxInteractionMs/1000)
	if aiMax > 0 {
		cap = min(cap, aiMax)
	}
	if initial == 0 {
		initial = DefaultInteractionMs / 1000
	}
	return InteractionPolicy{InitialS: min(initial, cap), MaxS: cap}, nil
}

type interactionClock struct {
	deadline, limit             time.Time
	started, running, completed bool
}

func (c *interactionClock) start(now time.Time, p InteractionPolicy) {
	c.startWait(now, time.Duration(p.InitialS)*time.Second, time.Duration(p.MaxS)*time.Second)
}
func (c *interactionClock) startWait(now time.Time, initial, cap time.Duration) {
	c.started = true
	c.running = true
	c.completed = false
	c.limit = now.Add(cap)
	c.deadline = now.Add(min(initial, cap))
}
func (c *interactionClock) remaining(now time.Time) int {
	return max(0, int((c.deadline.Sub(now)+time.Second-1)/time.Second))
}
func (c *interactionClock) extend(now time.Time) bool {
	if !c.running || !now.Before(c.deadline) || !c.deadline.Before(c.limit) {
		return false
	}
	c.deadline = c.deadline.Add(5 * time.Second)
	if c.deadline.After(c.limit) {
		c.deadline = c.limit
	}
	return true
}
func (c *interactionClock) complete() { c.running = false; c.completed = true }
