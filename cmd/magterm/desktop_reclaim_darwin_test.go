//go:build darwin

package main

import "testing"

func TestDesktopIdleReclaimCancelsPreviousTimer(t *testing.T) {
	h := &desktopHost{windowOnly: true}
	defer h.cancelIdleReclaim()
	h.scheduleIdleReclaim()
	first := h.hiddenTimer
	if first == nil {
		t.Fatal("missing renderer timer")
	}
	h.scheduleIdleReclaim()
	second := h.hiddenTimer
	if second == nil || second == first {
		t.Fatal("timer was not replaced")
	}
	if first.Stop() {
		t.Fatal("previous timer remained active")
	}
	h.cancelIdleReclaim()
	if h.hiddenTimer != nil || second.Stop() {
		t.Fatal("renderer resume left timer active")
	}
	tray := &desktopHost{}
	tray.scheduleIdleReclaim()
	if tray.hiddenTimer != nil {
		t.Fatal("tray must not schedule renderer exit")
	}
}
