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
	clockWake     chan struct{}
	once          sync.Once
	writeMu       sync.Mutex
	interaction   bool
	ended         bool
	line          interactionInput
	onInteraction func(InteractionEvent)
	clock         interactionClock
	readers       int
	lastTitle     string
	lastPrompt    string
	policy        InteractionPolicy
}

func (v *visiblePTY) signalClock() {
	select {
	case v.clockWake <- struct{}{}:
	default:
	}
}

func (v *visiblePTY) emitHangupIfActive() {
	v.writeMu.Lock()
	shouldEmit := v.interaction && !v.ended
	if shouldEmit {
		v.ended = true
		v.clock.running = false
	}
	v.writeMu.Unlock()
	if shouldEmit {
		v.onInteraction(InteractionEvent{State: "canceled"})
	}
}

func (v *visiblePTY) stop() {
	v.once.Do(func() {
		close(v.done)
		if v.input != nil {
			_ = v.input.Close()
		}
		if v.output != nil {
			_ = v.output.Close()
		}
		if v.kill != nil {
			v.kill()
		}
	})
}

func (v *visiblePTY) Read(b []byte) (int, error) {
	n, err := v.LocalPTY.Read(b)
	if n > 0 {
		v.writeMu.Lock()
		defer v.writeMu.Unlock()
		if v.interaction {
			return n, err
		}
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
	if p.InitialS < 1 || p.MaxS < p.InitialS || p.MaxS > MaxInteractionMs/1000 {
		return false, errors.New("invalid interaction policy")
	}
	v.writeMu.Lock()
	started := !v.interaction
	select {
	case <-v.done:
		v.writeMu.Unlock()
		return false, io.ErrClosedPipe
	default:
	}
	text := "\r\n[Magterm] " + strings.ReplaceAll(prompt, "\n", "\r\n") + "\r\n"
	if started {
		text += "本轮倒计时由系统显示。Enter 发送；j + Enter 或 F2 加5秒；Ctrl+C 挂断。\r\n"
	}
	text = "\r\x1b[2K" + text
	if e := v.display(text); e != nil {
		v.writeMu.Unlock()
		return false, e
	}
	v.interaction = true
	v.policy = p
	v.lastTitle = ""
	v.lastPrompt = ""
	v.updateTitle(time.Now())
	running := v.clock.running
	v.writeMu.Unlock()
	if running {
		v.signalClock()
	}
	return started, nil
}

// Only bytes originating in the actual visible window enter this line editor.
// Remote stdin continues to mean process input, and is refused during dialogue.
func (v *visiblePTY) localInput(p []byte) error {
	v.writeMu.Lock()
	if !v.interaction {
		v.writeMu.Unlock()
		_, e := v.LocalPTY.Write(p)
		return e
	}
	v.updateTitle(time.Now())
	var out strings.Builder
	clockChanged := false
	alive := v.line.feed(p, func(event InteractionEvent) {
		now := time.Now()
		if event.State == "extend_request" || event.State == "answered" && (strings.TrimSpace(event.Text) == "j" || strings.TrimSpace(event.Text) == "加") {
			if v.clock.extend(now) {
				left := v.clock.remaining(now)
				out.WriteString(fmt.Sprintf("\r\x1b[2K[Magterm] 加时成功，剩余 %d 秒。\r\n", left))
				v.onInteraction(InteractionEvent{State: "extended", RemainingS: left})
				clockChanged = true
			} else {
				out.WriteString("\r\x1b[2K[Magterm] 本轮未等待、已到期或达到上限，不能加时。\r\n")
			}
			return
		}
		if event.State == "answered" {
			v.clock.complete()
			clockChanged = true
			out.WriteString("\r\x1b[2K> " + event.Text + "\r\n")
		}
		if event.State == "canceled" {
			v.ended = true
			v.clock.running = false
			clockChanged = true
		}
		v.onInteraction(event)
	}, func(string) {})
	if !alive {
		v.writeMu.Unlock()
		if clockChanged {
			v.signalClock()
		}
		return io.EOF
	}
	if out.Len() > 0 {
		if e := v.display(out.String()); e != nil {
			v.writeMu.Unlock()
			return e
		}
		v.lastPrompt = ""
	}
	v.updateTitle(time.Now())
	v.writeMu.Unlock()
	if clockChanged {
		v.signalClock()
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

// A logical round starts only with a blocking IO, never with an AI reply.
// Transport slices reattach to the same deadline; queued answers are read
// before a new round is armed. The return budget includes receipt margin.
func (v *visiblePTY) BeginInteractionRead(waitMs int) (func(bool), time.Duration) {
	if waitMs <= 0 {
		return func(bool) {}, 0
	}
	v.writeMu.Lock()
	now := time.Now()
	if !v.clock.running && !v.ended {
		p := v.policy
		if p.MaxS <= 0 {
			p = DefaultInteractionPolicy()
		}
		v.clock.startWait(now, time.Duration(min(waitMs, MaxInteractionMs))*time.Millisecond, time.Duration(p.MaxS)*time.Second)
	}
	v.readers++
	v.updateTitle(now)
	budget := max(time.Duration(0), time.Until(v.clock.limit)) + InteractionReceiptMargin
	v.writeMu.Unlock()
	v.signalClock()
	var once sync.Once
	return func(ready bool) {
		once.Do(func() {
			v.writeMu.Lock()
			if ready && v.clock.running {
				v.clock.complete()
			}
			v.readers--
			v.updateTitle(time.Now())
			v.writeMu.Unlock()
			v.signalClock()
		})
	}, budget
}

// Keep the editable prompt on one line. Only the visible tail is clipped;
// the complete draft is preserved and printed when Enter submits it.
func visibleDraftTail(d []rune) string {
	cells := 0
	i := len(d)
	for i > 0 {
		n := 1
		if d[i-1] > 127 {
			n = 2
		}
		if cells+n > 24 {
			break
		}
		cells += n
		i--
	}
	if i > 0 {
		return "…" + string(d[i:])
	}
	return string(d)
}

func (v *visiblePTY) updateTitle(now time.Time) {
	if !v.interaction {
		return
	}
	status := "后台接收 · AI未挂IO"
	prefix := "[BG ---] > "
	if v.readers > 0 {
		status = "AI读取中"
		prefix = "[AI ---] > "
	}
	if v.clock.running && !now.Before(v.clock.deadline) {
		v.clock.running = false
		v.onInteraction(InteractionEvent{State: "timed_out"})
		_ = v.display("\r\x1b[2K[Magterm] 本轮等待已到期，草稿保留。\r\n")
		v.lastPrompt = ""
	}
	if v.clock.running {
		left := v.clock.remaining(now)
		status += fmt.Sprintf(" · 本轮剩余 %ds（j/F2 加5s）", left)
		if v.readers > 0 {
			prefix = fmt.Sprintf("[IO %02ds] > ", left)
		} else {
			prefix = fmt.Sprintf("[BG %02ds] > ", left)
		}
	} else if v.clock.started && !v.clock.completed {
		status += " · 本轮已超时"
		prefix = "[超时] > "
	} else {
		status += " · 等待回复"
	}
	if status != v.lastTitle {
		v.lastTitle = status
		_ = v.display("\x1b]0;Magterm - " + status + "\x07")
	}
	prompt := prefix + visibleDraftTail(v.line.draft)
	if prompt != v.lastPrompt {
		v.lastPrompt = prompt
		_ = v.display("\r\x1b[2K" + prompt)
	}
}

func newVisiblePTY(lp LocalPTY, input io.ReadCloser, output io.WriteCloser, kill func(), onInteraction func(InteractionEvent)) *visiblePTY {
	if onInteraction == nil {
		onInteraction = func(InteractionEvent) {}
	}
	return &visiblePTY{
		LocalPTY:      lp,
		input:         input,
		output:        output,
		kill:          kill,
		queue:         make(chan []byte, 32),
		done:          make(chan struct{}),
		clockWake:     make(chan struct{}, 1),
		onInteraction: onInteraction,
	}
}

func (v *visiblePTY) nextClockTick(now time.Time) (bool, time.Duration) {
	if !v.interaction || !v.clock.running {
		return false, 0
	}
	rem := v.clock.deadline.Sub(now)
	if rem <= 0 {
		return true, time.Millisecond
	}
	frac := rem % time.Second
	if frac == 0 {
		return true, min(time.Second, rem)
	}
	return true, frac
}

func (v *visiblePTY) runTransport() {
	go func() {
		for {
			select {
			case <-v.done:
				return
			case b := <-v.queue:
				if _, e := v.output.Write(b); e != nil {
					v.emitHangupIfActive()
					v.stop()
					if v.LocalPTY != nil {
						_ = v.LocalPTY.Signal("SIGKILL", false)
					}
					return
				}
			}
		}
	}()
	go func() {
		defer func() {
			v.emitHangupIfActive()
			v.stop()
			if v.LocalPTY != nil {
				_ = v.LocalPTY.Signal("SIGKILL", false)
			}
		}()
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
		var timer *time.Timer
		stopTimer := func() {
			if timer != nil && !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		defer stopTimer()
		for {
			v.writeMu.Lock()
			now := time.Now()
			if v.interaction && v.clock.running {
				v.updateTitle(now)
				now = time.Now()
			}
			active, wait := v.nextClockTick(now)
			v.writeMu.Unlock()

			if !active {
				stopTimer()
				select {
				case <-v.done:
					return
				case <-v.clockWake:
					continue
				}
			}
			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				stopTimer()
				timer.Reset(wait)
			}
			select {
			case <-v.done:
				return
			case <-v.clockWake:
			case <-timer.C:
			}
		}
	}()
}
