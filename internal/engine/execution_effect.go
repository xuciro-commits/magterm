package engine

import (
	"errors"
	"fmt"
)

type Effect string

const (
	EffectNone    Effect = "none"
	EffectUnknown Effect = "unknown"
)

type effectError struct {
	effect Effect
	cause  error
}

func (e *effectError) Error() string { return e.cause.Error() }
func (e *effectError) Unwrap() error { return e.cause }
func ErrorEffect(err error) Effect {
	var e *effectError
	if errors.As(err, &e) {
		return e.effect
	}
	return ""
}
func WithEffect(err error, e Effect) error {
	if err == nil || ErrorEffect(err) != "" {
		return err
	}
	if e != EffectNone && e != EffectUnknown {
		e = EffectUnknown
	}
	return &effectError{e, err}
}

func AfterDispatchError(err error) error {
	if err == nil || ErrorEffect(err) == EffectUnknown {
		return err
	}
	return &effectError{EffectUnknown, err}
}

func (s *Store) markDispatched(id string) (bool, error) {
	r, e := s.DB.Exec("UPDATE jobs SET effect='unknown' WHERE id=? AND state='starting' AND cancel_requested=0", id)
	if e != nil {
		return false, e
	}
	n, e := r.RowsAffected()
	return n == 1, e
}
func (s *Store) finishBeforeStart(id, state, detail string) error {
	_, e := s.DB.Exec("UPDATE jobs SET effect='none' WHERE id=? AND state='starting'", id)
	if e != nil {
		return fmt.Errorf("record pre-dispatch failure: %w", e)
	}
	return s.finish(id, state, nil, "", detail, false)
}
