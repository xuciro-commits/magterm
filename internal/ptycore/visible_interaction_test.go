package ptycore

import (
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestInteractionContinuousInput(t *testing.T) {
	d := interactionInput{}
	var events []InteractionEvent
	var screen strings.Builder
	emit := func(e InteractionEvent) { events = append(events, e) }
	display := func(s string) { screen.WriteString(s) }
	chinese := []byte("看一下")
	for _, b := range chinese {
		if !d.feed([]byte{b}, emit, display) {
			t.Fatal("early close")
		}
	}
	if len(events) != 0 {
		t.Fatal("partial line published")
	}
	if !d.feed([]byte("\r\n第二行\r第三行\r"), emit, display) {
		t.Fatal("enter ended interaction")
	}
	if !d.feed([]byte("改错了\b\b正确\r"), emit, display) {
		t.Fatal("editing ended interaction")
	}
	if d.feed([]byte("unfinished\x03after\r"), emit, display) {
		t.Fatal("Ctrl+C did not end")
	}
	want := []InteractionEvent{{State: "answered", Text: "看一下"}, {State: "answered", Text: "第二行"}, {State: "answered", Text: "第三行"}, {State: "answered", Text: "改正确"}, {State: "canceled"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("got %+v want %+v", events, want)
	}
}
func TestInteractionPromptRejectsControls(t *testing.T) {
	if ValidateInteractionPrompt("normal\n中文") != nil || ValidateInteractionPrompt("bad\x1b[2J") == nil {
		t.Fatal("prompt validation")
	}
}

func TestInteractionClockHardCap(t *testing.T) {
	now := time.Unix(100, 0)
	p, e := ResolveInteractionPolicy(10, 23, 300)
	if e != nil || p.InitialS != 10 || p.MaxS != 23 {
		t.Fatal(p, e)
	}
	var c interactionClock
	c.start(now, p)
	if c.remaining(now) != 10 {
		t.Fatal("initial")
	}
	for _, want := range []int{15, 20, 23} {
		if !c.extend(now) || c.remaining(now) != want {
			t.Fatalf("extend: want %d got %d", want, c.remaining(now))
		}
	}
	if c.extend(now) || c.extend(now.Add(23*time.Second)) {
		t.Fatal("exceeded hard cap")
	}
	c.complete()
	if c.extend(now) {
		t.Fatal("extended completed round")
	}
	p, e = ResolveInteractionPolicy(20, 500, 8)
	if e != nil || p.InitialS != 8 || p.MaxS != 8 {
		t.Fatal("user cap", p, e)
	}
}
func TestInteractionCountdownAndIOPresence(t *testing.T) {
	var events []InteractionEvent
	v := newVisiblePTY(nil, nil, nil, nil, func(e InteractionEvent) { events = append(events, e) })
	if _, e := v.ReplyInteraction("请输入", InteractionPolicy{InitialS: 10, MaxS: 20}); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(v.lastTitle, "后台接收") {
		t.Fatal(v.lastTitle)
	}
	stop, _ := v.BeginInteractionRead(10000)
	if !strings.Contains(v.lastTitle, "AI读取中") {
		t.Fatal(v.lastTitle)
	}
	stop(false)
	stop(false)
	if v.readers != 0 || !strings.Contains(v.lastTitle, "AI未挂IO") {
		t.Fatal(v.readers, v.lastTitle)
	}
	for _, key := range []string{"j\r", "j\r", "j\r"} {
		if e := v.localInput([]byte(key)); e != nil {
			t.Fatal(e)
		}
	}
	if len(events) != 2 || events[0].State != "extended" || events[0].RemainingS != 15 || events[1].RemainingS != 20 {
		t.Fatalf("%+v", events)
	}
	if e := v.localInput([]byte("中文草稿")); e != nil {
		t.Fatal(e)
	}
	v.updateTitle(v.clock.deadline.Add(time.Second))
	v.updateTitle(v.clock.deadline.Add(2 * time.Second))
	if len(events) != 3 || events[2].State != "timed_out" || string(v.line.draft) != "中文草稿" {
		t.Fatalf("events=%+v draft=%s", events, string(v.line.draft))
	}
	if e := v.localInput([]byte("\r")); e != nil {
		t.Fatal(e)
	}
	if len(events) != 4 || events[3].Text != "中文草稿" {
		t.Fatal(events)
	}
}

func TestInteractionRoundStartsOnIOAndSurvivesTransportYield(t *testing.T) {
	var events []InteractionEvent
	v := newVisiblePTY(nil, nil, nil, nil, func(e InteractionEvent) { events = append(events, e) })
	// Drain the display queue to simulate an active viewer.
	var screen strings.Builder
	drain := func() {
		for {
			select {
			case b := <-v.queue:
				screen.Write(b)
			default:
				return
			}
		}
	}
	if _, e := v.ReplyInteraction("first", InteractionPolicy{InitialS: 5, MaxS: 60}); e != nil {
		t.Fatal(e)
	}
	if v.clock.started {
		t.Fatal("reply must not arm input timer")
	}
	stop, budget := v.BeginInteractionRead(5000)
	if budget < 59*time.Second || budget > 61*time.Second || v.clock.remaining(time.Now()) != 5 {
		t.Fatal(budget, v.clock.remaining(time.Now()))
	}
	drain()
	if !strings.Contains(screen.String(), "[IO 05s] > ") {
		t.Fatal("no in-terminal countdown", screen.String())
	}
	before := v.clock.deadline
	limit := v.clock.limit
	stop(false)
	if e := v.localInput([]byte("j\r")); e != nil {
		t.Fatal(e)
	}
	if !v.clock.deadline.Equal(before.Add(5 * time.Second)) {
		t.Fatal("extension lost in transport gap")
	}
	stop2, _ := v.BeginInteractionRead(30000)
	if !v.clock.deadline.Equal(before.Add(5*time.Second)) || !v.clock.limit.Equal(limit) {
		t.Fatal("transport yield reset round")
	}
	if e := v.localInput([]byte("草稿\x1bOQ")); e != nil {
		t.Fatal(e)
	}
	if string(v.line.draft) != "草稿" || !v.clock.deadline.Equal(before.Add(10*time.Second)) {
		t.Fatal("F2 altered draft", v.line.draft)
	}
	drain()
	if e := v.localInput([]byte("\r")); e != nil {
		t.Fatal(e)
	}
	stop2(true)
	drain()
	if len(events) != 3 || events[2].Text != "草稿" || v.clock.running {
		t.Fatal(events)
	}
	if _, e := v.ReplyInteraction("next"); e != nil {
		t.Fatal(e)
	}
	if v.clock.running {
		t.Fatal("reply restarted timer")
	}
	stop3, _ := v.BeginInteractionRead(10000)
	if v.clock.remaining(time.Now()) != 10 || v.clock.limit.Sub(v.clock.deadline) != 50*time.Second {
		t.Fatal("new round didn't reset")
	}
	stop3(false)
	drain()
	if len(events) != 3 {
		t.Fatal(events)
	}
}

func TestVisibleTransportEventTimerAndWindowCloseHangup(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer outR.Close()
	go func() { _, _ = io.Copy(io.Discard, outR) }()

	var mu sync.Mutex
	var events []InteractionEvent
	gotEvent := make(chan InteractionEvent, 8)
	v := newVisiblePTY(nil, inR, outW, nil, func(e InteractionEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		gotEvent <- e
	})
	v.runTransport()
	defer v.stop()

	active, _ := v.nextClockTick(time.Now())
	if active {
		t.Fatal("idle visible session must not arm countdown timer")
	}
	if _, e := v.ReplyInteraction("请回复", InteractionPolicy{InitialS: 1, MaxS: 5}); e != nil {
		t.Fatal(e)
	}
	stop, _ := v.BeginInteractionRead(1000)
	select {
	case ev := <-gotEvent:
		if ev.State != "timed_out" {
			t.Fatalf("expected event-driven timed_out, got %+v", ev)
		}
	case <-time.After(2500 * time.Millisecond):
		t.Fatal("event-driven timer did not fire timed_out")
	}
	stop(false)

	v.writeMu.Lock()
	activeAfter, _ := v.nextClockTick(time.Now())
	v.writeMu.Unlock()
	if activeAfter {
		t.Fatal("completed/expired round must disarm timer back to zero idle wakeups")
	}

	// Simulate user closing the visible window directly (viewer pipe EOF) without Ctrl+C.
	_ = inW.Close()
	select {
	case ev := <-gotEvent:
		if ev.State != "canceled" {
			t.Fatalf("expected window EOF to emit canceled hangup, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("closing visible window did not emit canceled hangup event")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0].State != "timed_out" || events[1].State != "canceled" {
		t.Fatalf("unexpected interaction events: %+v", events)
	}
}
