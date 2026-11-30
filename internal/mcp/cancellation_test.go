package mcp

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRPCCancellationNotification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	s := NewServer(nil, nil)
	started := make(chan struct{})
	cancelled := make(chan struct{})
	AddTool(s, &Tool{Name: "wait"}, func(c context.Context, _ *CallToolRequest, _ struct{}) (*CallToolResult, any, error) {
		close(started)
		<-c.Done()
		close(cancelled)
		return nil, nil, c.Err()
	})
	a, b := NewInMemoryTransports()
	ss, e := s.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	cs, e := NewClient(nil, nil).Connect(ctx, b, &ClientSessionOptions{ProtocolVersion: "2025-06-18"})
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	callCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { _, e := cs.CallTool(callCtx, &CallToolParams{Name: "wait"}); done <- e }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop()
	select {
	case e := <-done:
		if !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("peer never received cancellation")
	}
	if _, e = cs.ListTools(ctx, nil); e != nil {
		t.Fatal("session lost", e)
	}
}
