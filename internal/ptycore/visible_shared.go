package ptycore

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// The viewer only presents the existing PTY through its private local byte transport.
// Windows uses inherited pipes; Unix uses a same-user private Unix socket.
type visiblePTY struct {
	LocalPTY
	input         io.ReadCloser
	output        io.WriteCloser
	kill          func()
	queue         chan []byte
	done          chan struct{}
	once          sync.Once
	writeMu       sync.Mutex
	interaction   bool
	line          interactionInput
	onInteraction func(InteractionEvent)
	clock         interactionClock
	readers       int
	lastTitle     string
}

func (v *visiblePTY) stop() {
	v.once.Do(func() {
		close(v.done)
		_ = v.input.Close()
		_ = v.output.Close()
		if v.kill != nil {
			v.kill()
		}
	})
}
func (v *visiblePTY) Read(b []byte) (int, error) {
	n, err := v.LocalPTY.Read(b)
	if n > 0 {
		chunk := append([]byte(nil), b[:n]...)
		select {
		case v.queue <- chunk:
		case <-v.done:
		case <-time.After(2 * time.Second):
			// A window that cannot show the stream must not silently become headless.
			v.stop()
			_ = v.LocalPTY.Signal("SIGKILL", false)
		}
	}
	return n, err
}
func (v *visiblePTY) Write(b []byte) (int, error) {
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	if v.interaction {
		return 0, errors.New("现场正在持续对话；执行任务请使用独立 exec")
	}
	return v.LocalPTY.Write(b)
}

func (v *visiblePTY) display(s string) error {
	select {
	case v.queue <- []byte(s):
		return nil
	case <-v.done:
		return io.ErrClosedPipe
	case <-time.After(2 * time.Second):
		return errors.New("现场窗口输出阻塞")
	}
}

func (v *visiblePTY) ReplyInteraction(prompt string, policy ...InteractionPolicy) (bool, error) {
	if e := ValidateInteractionPrompt(prompt); e != nil {
		return false, e
	}
	p := DefaultInteractionPolicy()
	if len(policy) > 0 {
		p = policy[0]
	}
	if p.InitialS < 1 || p.MaxS < p.InitialS || p.MaxS > 3600 {
		return false, errors.New("invalid interaction policy")
	}
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	started := !v.interaction
	select {
	case <-v.done:
		return false, io.ErrClosedPipe
	default:
	}
	text := "\r\n[Magterm] " + strings.ReplaceAll(prompt, "\n", "\r\n") + "\r\n"
	if started {
		text += "Enter 发送；j + Enter 加时5秒；Ctrl+C 挂断。\r\n"
	}
	text += "> " + string(v.line.draft)
	if e := v.display(text); e != nil {
		return false, e
	}
	v.interaction = true
	v.clock.start(time.Now(), p)
	v.lastTitle = ""
	v.updateTitle(time.Now())
	return started, nil
}

// Only bytes originating in the actual visible window enter this line editor.
// Remote stdin continues to mean process input, and is refused during dialogue.
func (v *visiblePTY) localInput(p []byte) error {
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	if !v.interaction {
		_, e := v.LocalPTY.Write(p)
		return e
	}
	var out strings.Builder
	alive := v.line.feed(p, func(event InteractionEvent) {
		now := time.Now()
		if event.State == "answered" && (strings.TrimSpace(event.Text) == "j" || strings.TrimSpace(event.Text) == "加") && v.clock.started && !v.clock.completed {
			if v.clock.extend(now) {
				left := v.clock.remaining(now)
				out.WriteString(fmt.Sprintf("\r\n[Magterm] 已加时，剩余 %d 秒。\r\n", left))
				v.onInteraction(InteractionEvent{State: "extended", RemainingS: left})
			} else {
				out.WriteString("\r\n[Magterm] 已达到等待上限，不能再加时。\r\n")
			}
			return
		}
		if event.State == "answered" {
			v.clock.complete()
		}
		v.onInteraction(event)
	}, func(s string) { out.WriteString(s) })
	if !alive {
		return io.EOF
	}
	v.updateTitle(time.Now())
	if out.Len() > 0 {
		return v.display(out.String())
	}
	return nil
}
func (v *visiblePTY) Close() error { v.stop(); return v.LocalPTY.Close() }

// IO presence is actual outstanding reads, never inferred from a previous reply.
func (v *visiblePTY) InteractionStarted() bool {
	v.writeMu.Lock()
	defer v.writeMu.Unlock()
	return v.interaction
}
func (v *visiblePTY) BeginInteractionRead() func() {
	v.writeMu.Lock()
	v.readers++
	v.updateTitle(time.Now())
	v.writeMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() { v.writeMu.Lock(); v.readers--; v.updateTitle(time.Now()); v.writeMu.Unlock() })
	}
}
func (v *visiblePTY) updateTitle(now time.Time) {
	if !v.interaction {
		return
	}
	status := "后台接收 · AI未挂IO"
	if v.readers > 0 {
		status = "AI读取中"
	}
	if v.clock.running {
		if v.clock.remaining(now) == 0 {
			v.clock.running = false
			v.onInteraction(InteractionEvent{State: "timed_out"})
			_ = v.display("\r\n[Magterm] 本轮等待已到期，仍可发送消息；请 AI 确认是否继续。\r\n> " + string(v.line.draft))
		} else {
			status += fmt.Sprintf(" · 剩余 %ds（j 加5s）", v.clock.remaining(now))
		}
	} else if v.clock.started && !v.clock.completed {
		status += " · 本轮已超时"
	} else {
		status += " · 等待回复"
	}
	if status != v.lastTitle {
		v.lastTitle = status
		_ = v.display("\x1b]0;Magterm - " + status + "\x07")
	}
}
func newVisiblePTY(lp LocalPTY, input io.ReadCloser, output io.WriteCloser, kill func(), onInteraction func(InteractionEvent)) *visiblePTY {
	if onInteraction == nil {
		onInteraction = func(InteractionEvent) {}
	}
	return &visiblePTY{LocalPTY: lp, input: input, output: output, kill: kill, queue: make(chan []byte, 32), done: make(chan struct{}), onInteraction: onInteraction}
}
func (v *visiblePTY) runTransport() {
	go func() {
		for {
			select {
			case <-v.done:
				return
			case b := <-v.queue:
				if _, e := v.output.Write(b); e != nil {
					v.stop()
					_ = v.LocalPTY.Signal("SIGKILL", false)
					return
				}
			}
		}
	}()
	go func() {
		defer func() { v.stop(); _ = v.LocalPTY.Signal("SIGKILL", false) }()
		var b [4096]byte
		for {
			n, e := v.input.Read(b[:])
			if n > 0 && v.localInput(b[:n]) != nil {
				return
			}
			if e != nil {
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-v.done:
				return
			case now := <-t.C:
				v.writeMu.Lock()
				v.updateTitle(now)
				v.writeMu.Unlock()
			}
		}
	}()
}
