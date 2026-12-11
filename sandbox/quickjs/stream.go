package quickjs

import (
	"bytes"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"hyperion"
)

const (
	maxStreamRetain   = 512 * 1024
	retainedCapNotice = "\n... [sandbox stream retained cap reached at 512 KiB] ...\n"
)

// Stream coalescing thresholds (mirrors streamCoalesceBytes/Window in
// sandbox_bun.go): emit when the pending buffer reaches streamCoalesceBytes, or
// when streamCoalesceWindow elapses since the window opened, so a chatty script
// does not produce one wire frame per console.log call.
const (
	streamCoalesceBytes  = 16 * 1024
	streamCoalesceWindow = 16 * time.Millisecond
)

// streamCapture retains up to 512 KiB of UTF-8 output per stream while
// forwarding output to the optional onChunk callback in coalesced batches.
//
// Finalize flushes everything still pending synchronously and permanently
// silences the capture, so no callback can arrive after Exec returns. Close
// exists for early exits (e.g. ctx.Canceled) where Finalize is never reached: it
// only stops the background timer, preventing a leaked callback.
//
// Lock ordering: c.mu is held while calling onChunk, and onChunk is serialized
// against the peer stream through chunkMu. Nothing re-enters a capture, so this
// cannot deadlock.
type streamCapture struct {
	streamName string
	onChunk    func(hyperion.StreamChunk)
	chunkMu    *sync.Mutex

	mu        sync.Mutex
	retained  bytes.Buffer
	truncated bool
	pending   []byte
	timer     *time.Timer
	closed    bool
}

func newStreamCapture(streamName string, onChunk func(hyperion.StreamChunk), chunkMu *sync.Mutex) *streamCapture {
	return &streamCapture{
		streamName: streamName,
		onChunk:    onChunk,
		chunkMu:    chunkMu,
	}
}

func (c *streamCapture) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	c.mu.Lock()
	c.truncated = appendCapped(&c.retained, p) || c.truncated
	c.enqueueLocked(p)
	c.mu.Unlock()
	return len(p), nil
}

func (c *streamCapture) WriteString(s string) {
	if s == "" {
		return
	}
	_, _ = c.Write([]byte(s))
}

// enqueueLocked buffers output for the next coalesced batch.
func (c *streamCapture) enqueueLocked(p []byte) {
	if c.onChunk == nil || c.closed {
		return
	}
	c.pending = append(c.pending, p...)
	if len(c.pending) >= streamCoalesceBytes {
		c.flushLocked(false)
		return
	}
	if c.timer == nil {
		c.timer = time.AfterFunc(streamCoalesceWindow, c.flushTimer)
	}
}

// flushTimer enforces the maximum latency invariant: bytes sitting in a silent
// stream are flushed when the window elapses rather than waiting for more writes.
func (c *streamCapture) flushTimer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer = nil
	if c.closed {
		return
	}
	c.flushLocked(false)
}

// Finalize returns the retained text and truncation flag, and before returning
// flushes every pending chunk and marks the capture closed so that no callback
// can fire after it (and therefore after Exec) has returned.
func (c *streamCapture) Finalize() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true
	c.flushLocked(true)

	if !c.truncated {
		return strings.ToValidUTF8(c.retained.String(), ""), false
	}
	trimmed := trimTrailingIncompleteUTF8(c.retained.Bytes())
	clean := strings.ToValidUTF8(string(trimmed), "")
	return clean + retainedCapNotice, true
}

// Close stops the coalescing timer and permanently silences the capture. It is
// idempotent and does not flush; it exists so early-return paths can release the
// background timer without emitting a late chunk.
func (c *streamCapture) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.pending = nil
}

// flushLocked emits the pending batch. Non-final flushes hold back a trailing
// incomplete multi-byte rune (at most utf8.UTFMax-1 bytes) so a rune split
// across writes is never emitted half-formed; the final flush sanitizes.
func (c *streamCapture) flushLocked(final bool) {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if len(c.pending) == 0 || c.onChunk == nil {
		c.pending = nil
		return
	}
	data := c.pending
	if !final {
		complete := trimTrailingIncompleteUTF8(data)
		held := append([]byte(nil), data[len(complete):]...)
		data = complete
		c.pending = held
	} else {
		c.pending = nil
	}
	if len(data) == 0 {
		return
	}
	text := string(data)
	if final {
		text = strings.ToValidUTF8(text, "")
	}
	if c.chunkMu != nil {
		c.chunkMu.Lock()
		c.onChunk(hyperion.StreamChunk{Stream: c.streamName, Text: text})
		c.chunkMu.Unlock()
		return
	}
	c.onChunk(hyperion.StreamChunk{Stream: c.streamName, Text: text})
}

func appendCapped(dst *bytes.Buffer, chunk []byte) bool {
	if dst.Len() >= maxStreamRetain {
		return true
	}
	rem := maxStreamRetain - dst.Len()
	if len(chunk) <= rem {
		dst.Write(chunk)
		return false
	}
	dst.Write(chunk[:rem])
	return true
}

func trimTrailingIncompleteUTF8(raw []byte) []byte {
	limit := max(0, len(raw)-(utf8.UTFMax-1))
	for i := len(raw) - 1; i >= limit; i-- {
		if !utf8.RuneStart(raw[i]) {
			continue
		}
		if raw[i] >= utf8.RuneSelf && !utf8.FullRune(raw[i:]) {
			return raw[:i]
		}
		return raw
	}
	return raw
}
