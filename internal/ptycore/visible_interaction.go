package ptycore

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Interaction uses the existing visible console and its stdin/stdout pipes.
// It does not execute the user's text as shell commands. Only complete lines
// are published to the caller. The next line is accepted immediately.
type VisibleInteraction interface {
	ReplyInteraction(string) (bool, error)
}

type InteractionEvent struct {
	State string `json:"state"`
	Text  string `json:"text,omitempty"`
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
	draft   []rune
	pending []byte
	escape  uint8
	skipLF  bool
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
				continue
			}
			if d.escape == 2 && r >= 0x20 && r < 0x40 {
				continue
			}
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
