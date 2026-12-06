package ptycore

import (
	"reflect"
	"strings"
	"testing"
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
