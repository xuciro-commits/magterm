package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	StreamStdout byte = 1
	StreamStderr byte = 2
	StreamPTY    byte = 3

	frameHeaderLen = 5 // [1B stream][4B uint32 payload length]
)

// StreamBroker provides zero-polling event-driven pub/sub notifications
// whenever new output frames, prompt markers (OSC 133), or job state transitions occur.
type StreamBroker struct {
	mu  sync.Mutex
	chs map[string]chan struct{}
}

func NewStreamBroker() *StreamBroker {
	return &StreamBroker{chs: make(map[string]chan struct{})}
}

func (b *StreamBroker) Subscribe(id string) <-chan struct{} {
	if b == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ch, ok := b.chs[id]
	if !ok {
		ch = make(chan struct{})
		b.chs[id] = ch
	}
	return ch
}

func (b *StreamBroker) Publish(id string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	ch, ok := b.chs[id]
	if ok {
		delete(b.chs, id)
		close(ch)
	}
	b.mu.Unlock()
}

// framedWriter writes lossless raw byte frames with stream separation
// (stdout vs stderr vs pty) while guaranteeing contiguous frame writes up to MaxLogBytes.
type framedWriter struct {
	mu        sync.Mutex
	file      *os.File
	size      atomic.Int64
	truncated atomic.Bool
	notify    func()
}

func newFramedWriter(f *os.File, notify func()) *framedWriter {
	return &framedWriter{file: f, notify: notify}
}

func (w *framedWriter) Size() int64 {
	return w.size.Load()
}

func (w *framedWriter) Truncated() bool {
	return w.truncated.Load()
}

func writeAll(f *os.File, buf []byte) error {
	written := 0
	for written < len(buf) {
		n, err := f.Write(buf[written:])
		if n > 0 {
			written += n
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func (w *framedWriter) WriteStream(stream byte, p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	curSize := w.size.Load()
	avail := MaxLogBytes - curSize - frameHeaderLen
	if avail <= 0 {
		w.truncated.Store(true)
		w.mu.Unlock()
		if w.notify != nil {
			w.notify()
		}
		return len(p), nil
	}
	chunk := p
	if int64(len(chunk)) > avail {
		chunk = chunk[:avail]
		w.truncated.Store(true)
	}
	const maxFrameChunk = 256 << 10
	offset := 0
	wroteAny := false
	for offset < len(chunk) {
		end := min(offset+maxFrameChunk, len(chunk))
		part := chunk[offset:end]
		curSize = w.size.Load()
		if curSize+frameHeaderLen+int64(len(part)) > MaxLogBytes {
			availPart := MaxLogBytes - curSize - frameHeaderLen
			if availPart <= 0 {
				w.truncated.Store(true)
				break
			}
			part = part[:availPart]
			w.truncated.Store(true)
		}
		frame := make([]byte, frameHeaderLen+len(part))
		frame[0] = stream
		binary.BigEndian.PutUint32(frame[1:5], uint32(len(part)))
		copy(frame[frameHeaderLen:], part)
		if err := writeAll(w.file, frame); err != nil {
			w.mu.Unlock()
			if wroteAny && w.notify != nil {
				w.notify()
			}
			return len(p), err
		}
		w.size.Add(int64(len(frame)))
		wroteAny = true
		offset += len(part)
	}
	w.mu.Unlock()
	if wroteAny && w.notify != nil {
		w.notify()
	}
	return len(p), nil
}

func (w *framedWriter) streamAdapter(stream byte) io.Writer {
	return streamWriterFunc(func(p []byte) (int, error) {
		return w.WriteStream(stream, p)
	})
}

type streamWriterFunc func([]byte) (int, error)

func (f streamWriterFunc) Write(p []byte) (int, error) { return f(p) }

// osc133Filter intercepts Magterm's internal persistent-shell prompt markers:
// \x1b]133;D;<exit>;<cwd>\x07
// while passing all normal terminal output and ANSI sequences untouched.
type osc133Filter struct {
	dst    io.Writer
	onMark func(exitCode int, cwd string)
	pend   []byte
}

var oscPrefix = []byte("\x1b]133;D;")

func (f *osc133Filter) Write(p []byte) (int, error) {
	origLen := len(p)
	buf := p
	if len(f.pend) > 0 {
		buf = append(f.pend, p...)
		f.pend = nil
	}
	for len(buf) > 0 {
		idx := bytes.IndexByte(buf, 0x1b)
		if idx < 0 {
			_, err := f.dst.Write(buf)
			return origLen, err
		}
		if idx > 0 {
			if _, err := f.dst.Write(buf[:idx]); err != nil {
				return origLen, err
			}
			buf = buf[idx:]
		}
		if len(buf) < len(oscPrefix) {
			if bytes.HasPrefix(oscPrefix, buf) {
				f.pend = append([]byte(nil), buf...)
				return origLen, nil
			}
			if _, err := f.dst.Write(buf[:1]); err != nil {
				return origLen, err
			}
			buf = buf[1:]
			continue
		}
		if !bytes.HasPrefix(buf, oscPrefix) {
			if _, err := f.dst.Write(buf[:1]); err != nil {
				return origLen, err
			}
			buf = buf[1:]
			continue
		}
		end := bytes.IndexByte(buf[len(oscPrefix):], 0x07)
		if end < 0 {
			if len(buf) > 4096 {
				if _, err := f.dst.Write(buf[:1]); err != nil {
					return origLen, err
				}
				buf = buf[1:]
				continue
			}
			f.pend = append([]byte(nil), buf...)
			return origLen, nil
		}
		payload := string(buf[len(oscPrefix) : len(oscPrefix)+end])
		codeStr, cwdStr, ok := strings.Cut(payload, ";")
		if ok && f.onMark != nil {
			code, _ := strconv.Atoi(codeStr)
			f.onMark(code, cwdStr)
		}
		buf = buf[len(oscPrefix)+end+1:]
	}
	return origLen, nil
}

// StreamSlice is a read-only projection. Merged and a single split stream
// may share the same backing bytes. Cursors are framed-file byte offsets.
type StreamSlice struct {
	Stdout     []byte
	Stderr     []byte
	Merged     []byte
	Cursor     int64
	NextCursor int64
	TotalSize  int64
	More       bool
}

// tailFrameCursor walks complete frames once and retains only the suffix
// that can fit the requested payload budget (or one oversized final frame).
// Adjacent empty frames are represented by their earliest offset. The wire
// format, partial-frame visibility and tail selection are unchanged.
func tailFrameCursor(f *os.File, total int64, maxPayload int) (int64, bool) {
	type frameMeta struct {
		off int64
		len int64
	}
	var frames []frameMeta
	var head int
	var sum, pos int64
	var hdr [frameHeaderLen]byte
	// Dense tiny writes benefit from one bounded header read window; sparse
	// frames use direct header reads rather than fetching unused payloads.
	var window [4096]byte
	var windowOff, windowEnd int64
	prev := int64(-len(window))
	for pos+frameHeaderLen <= total {
		if pos >= windowOff && pos+frameHeaderLen <= windowEnd {
			copy(hdr[:], window[pos-windowOff:pos-windowOff+frameHeaderLen])
		} else if pos-prev < int64(len(window)) {
			n, _ := f.ReadAt(window[:min(int64(len(window)), total-pos)], pos)
			if n < frameHeaderLen {
				break
			}
			windowOff, windowEnd = pos, pos+int64(n)
			copy(hdr[:], window[:frameHeaderLen])
		} else if _, err := f.ReadAt(hdr[:], pos); err != nil {
			break
		}
		plen := int64(binary.BigEndian.Uint32(hdr[1:5]))
		if hdr[0] < 1 || hdr[0] > 3 || plen > total-pos-frameHeaderLen {
			break
		}
		if plen > int64(maxPayload) {
			frames = frames[:0]
			head, sum = 0, 0
		}
		if plen != 0 || head == len(frames) || frames[len(frames)-1].len != 0 {
			// Reuse the consumed prefix before growing the suffix buffer.
			if len(frames) == cap(frames) && head > 0 {
				frames = frames[:copy(frames, frames[head:])]
				head = 0
			}
			frames = append(frames, frameMeta{pos, plen})
			sum += plen
		}
		for head+1 < len(frames) && sum > int64(maxPayload) {
			sum -= frames[head].len
			head++
		}
		prev = pos
		pos += frameHeaderLen + plen
	}
	if head == len(frames) {
		return 0, false
	}
	return frames[head].off, true
}

func readFramedFile(path string, cursor int64, maxPayload int, streamFilter string) (StreamSlice, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return StreamSlice{}, nil
	}
	if err != nil {
		return StreamSlice{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return StreamSlice{}, err
	}
	total := st.Size()
	if total == 0 {
		return StreamSlice{TotalSize: 0}, nil
	}
	if maxPayload <= 0 {
		maxPayload = 65536
	}

	if cursor < 0 {
		var ok bool
		cursor, ok = tailFrameCursor(f, total, maxPayload)
		if !ok {
			return StreamSlice{}, nil
		}
	}

	if cursor > total {
		cursor = total
	}

	out := StreamSlice{Cursor: cursor, NextCursor: cursor, TotalSize: total}
	// Allocate the bounded read window once. Keep spans only for mixed
	// streams; a single-stream response can share its merged byte slice.
	type span struct {
		start, end int
		stdout     bool
	}
	var spans []span
	var stdoutBytes, stderrBytes int

	var hdr [frameHeaderLen]byte
	pos := cursor
	collected := 0
	committedTotal := total
	for pos+frameHeaderLen <= total {
		nHdr, e := f.ReadAt(hdr[:], pos)
		if nHdr < frameHeaderLen || e != nil {
			committedTotal = pos
			break
		}
		stype := hdr[0]
		plen := int(binary.BigEndian.Uint32(hdr[1:5]))
		if stype < 1 || stype > 3 || plen < 0 || int64(plen) > MaxLogBytes {
			return out, fmt.Errorf("日志流帧偏移 %d 无效（请从 cursor=0 或最新 next_cursor 读取）", pos)
		}
		if pos+frameHeaderLen+int64(plen) > total {
			committedTotal = pos
			break
		}
		if collected > 0 && collected+plen > maxPayload {
			break
		}
		// The writer emits bounded frames. Reject malformed oversized legacy
		// frames explicitly instead of advancing past bytes never returned.
		if plen > 4<<20 {
			return out, fmt.Errorf("日志流帧过大: %d", plen)
		}
		stdout := stype == StreamStdout || stype == StreamPTY
		wanted := streamFilter == "" || streamFilter == "all" || (stdout && streamFilter == "stdout") || (!stdout && streamFilter == "stderr")
		if wanted {
			start := len(out.Merged)
			if out.Merged == nil {
				capacity := max(plen, int(min(int64(maxPayload), total-cursor)))
				out.Merged = make([]byte, 0, capacity)
			}
			out.Merged = out.Merged[:start+plen]
			if _, e := f.ReadAt(out.Merged[start:], pos+frameHeaderLen); e != nil {
				return out, e
			}
			if len(spans) > 0 && spans[len(spans)-1].stdout == stdout {
				spans[len(spans)-1].end = start + plen
			} else {
				spans = append(spans, span{start, start + plen, stdout})
			}
			if stdout {
				stdoutBytes += plen
			} else {
				stderrBytes += plen
			}
		}
		collected += plen
		pos += frameHeaderLen + int64(plen)
		out.NextCursor = pos
		if collected >= maxPayload {
			break
		}
	}
	if pos+frameHeaderLen > total && pos < total {
		committedTotal = pos
	}
	// The split streams are exact-sized, not independently grown buffers.
	// StreamSlice is a read-only projection; single-stream and legacy slices
	// share backing bytes with Merged.
	switch {
	case stderrBytes == 0:
		out.Stdout = out.Merged
	case stdoutBytes == 0:
		out.Stderr = out.Merged
	default:
		out.Stdout = make([]byte, 0, stdoutBytes)
		out.Stderr = make([]byte, 0, stderrBytes)
		for _, sp := range spans {
			if sp.stdout {
				out.Stdout = append(out.Stdout, out.Merged[sp.start:sp.end]...)
			} else {
				out.Stderr = append(out.Stderr, out.Merged[sp.start:sp.end]...)
			}
		}
	}
	out.TotalSize = committedTotal
	out.More = out.NextCursor < committedTotal
	return out, nil
}
