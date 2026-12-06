package ptycore

import (
	"reflect"
	"strings"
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
	stop := v.BeginInteractionRead()
	if !strings.Contains(v.lastTitle, "AI读取中") {
		t.Fatal(v.lastTitle)
	}
	stop()
	stop()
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
