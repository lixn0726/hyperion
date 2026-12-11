package hyperion

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// chunkRecorder collects streamed chunks from coalescer/timer goroutines.
type chunkRecorder struct {
	mu     sync.Mutex
	chunks []StreamChunk
}

func (r *chunkRecorder) onChunk(c StreamChunk) {
	r.mu.Lock()
	r.chunks = append(r.chunks, c)
	r.mu.Unlock()
}

func (r *chunkRecorder) snapshot() []StreamChunk {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]StreamChunk, len(r.chunks))
	copy(out, r.chunks)
	return out
}

func (r *chunkRecorder) count() int { return len(r.snapshot()) }

func (r *chunkRecorder) joined() string {
	var b strings.Builder
	for _, c := range r.snapshot() {
		b.WriteString(c.Text)
	}
	return b.String()
}

// TestStreamCoalescerBatchesBurstyWrites covers (a): a high-frequency burst of
// small reads collapses into a handful of chunks without altering one byte.
func TestStreamCoalescerBatchesBurstyWrites(t *testing.T) {
	rec := &chunkRecorder{}
	c := newStreamCoalescer("stdout", rec.onChunk, &sync.Mutex{})

	var want bytes.Buffer
	for i := range 5_000 {
		line := fmt.Sprintf("step-line-%05d\n", i)
		want.WriteString(line)
		c.write([]byte(line))
	}
	c.close()

	chunks := rec.snapshot()
	if len(chunks) == 0 {
		t.Fatal("no chunks emitted")
	}
	if len(chunks) >= 5_000/20 {
		t.Fatalf("expected aggressive coalescing, got %d chunks for 5000 writes", len(chunks))
	}
	if len(chunks) > 40 {
		t.Fatalf("got %d chunks, want <= 40 for ~%d bytes", len(chunks), want.Len())
	}
	if got := rec.joined(); got != want.String() {
		t.Fatalf("coalesced content mismatch: len got=%d want=%d", len(got), want.Len())
	}
	for i, ch := range chunks {
		if ch.Stream != "stdout" {
			t.Fatalf("chunk %d stream = %q, want stdout", i, ch.Stream)
		}
	}
}

// TestStreamCoalescerHonorsByteThreshold covers the 16 KiB immediate-flush path.
func TestStreamCoalescerHonorsByteThreshold(t *testing.T) {
	rec := &chunkRecorder{}
	c := newStreamCoalescer("stderr", rec.onChunk, nil)

	block := bytes.Repeat([]byte("z"), 4096)
	for range 8 { // 32 KiB total, well under the retain cap
		c.write(block)
	}
	// Size-triggered flushes must have happened before close.
	if got := rec.count(); got < 2 {
		t.Fatalf("got %d chunks after 32 KiB, want size-triggered flushes", got)
	}
	c.close()

	want := strings.Repeat("z", 8*4096)
	if got := rec.joined(); got != want {
		t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(want))
	}
	for i, ch := range rec.snapshot() {
		if ch.Stream != "stderr" {
			t.Fatalf("chunk %d stream = %q, want stderr", i, ch.Stream)
		}
	}
}

// TestStreamCoalescerHoldsIncompleteUTF8 covers (c): a multi-byte rune split
// across a size-triggered flush boundary is never emitted half-formed.
func TestStreamCoalescerHoldsIncompleteUTF8(t *testing.T) {
	rec := &chunkRecorder{}
	c := newStreamCoalescer("stdout", rec.onChunk, nil)

	runeBytes := []byte("中") // 3 bytes
	head := append(bytes.Repeat([]byte("a"), streamCoalesceBytes), runeBytes[:2]...)
	c.write(head) // >= threshold -> flush, but trailing 2 bytes are a partial rune
	if got := rec.joined(); !utf8.ValidString(got) {
		t.Fatalf("intermediate flush emitted invalid UTF-8: %q", got[len(got)-8:])
	}
	if got := rec.count(); got == 0 {
		t.Fatal("size threshold did not flush")
	}
	c.write(runeBytes[2:])
	c.write([]byte("done"))
	c.close()

	got := rec.joined()
	if got != strings.Repeat("a", streamCoalesceBytes)+"中done" {
		t.Fatalf("reassembled content mismatch: got %d bytes", len(got))
	}
	for i, ch := range rec.snapshot() {
		if !utf8.ValidString(ch.Text) {
			t.Fatalf("chunk %d is invalid UTF-8: %q", i, ch.Text)
		}
	}
}

// TestStreamCoalescerFlushesOnWindow covers (b): output followed by silence is
// flushed by the timer rather than waiting for the next read or EOF.
func TestStreamCoalescerFlushesOnWindow(t *testing.T) {
	rec := &chunkRecorder{}
	c := newStreamCoalescer("stdout", rec.onChunk, nil)

	start := time.Now()
	c.write([]byte("partial output"))

	deadline := time.Now().Add(2 * time.Second)
	for rec.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	elapsed := time.Since(start)
	if rec.count() == 0 {
		t.Fatal("timer never flushed a silent pending buffer")
	}
	if elapsed > time.Second {
		t.Fatalf("flush latency = %v, want ~%v", elapsed, streamCoalesceWindow)
	}
	c.close()
	if got := rec.joined(); got != "partial output" {
		t.Fatalf("joined = %q", got)
	}
}

// TestStreamCoalescerNoCallbacksAfterClose covers (d): close() flushes
// synchronously and permanently silences the pending timer.
func TestStreamCoalescerNoCallbacksAfterClose(t *testing.T) {
	rec := &chunkRecorder{}
	c := newStreamCoalescer("stdout", rec.onChunk, &sync.Mutex{})

	c.write([]byte("tail-data"))
	c.close()
	c.close() // idempotent

	if got := rec.joined(); got != "tail-data" {
		t.Fatalf("close did not flush synchronously: %q", got)
	}
	before := rec.count()
	c.write([]byte("ignored-after-close"))

	time.Sleep(6 * streamCoalesceWindow) // far past the window
	if got := rec.count(); got != before {
		t.Fatalf("chunks after close: %d, want %d", got, before)
	}
	if got := rec.joined(); got != "tail-data" {
		t.Fatalf("late mutation of delivered content: %q", got)
	}
}

// TestReadStreamCoalescesBeforeReturn is the end-to-end invariant: chunks are
// emitted while the stream is open, and nothing arrives after readStream returns.
func TestReadStreamCoalescesBeforeReturn(t *testing.T) {
	pr, pw := io.Pipe()
	rec := &chunkRecorder{}

	type result struct {
		text      string
		truncated bool
	}
	done := make(chan result, 1)
	go func() {
		text, truncated := readStream(pr, "stdout", rec.onChunk, &sync.Mutex{})
		done <- result{text: text, truncated: truncated}
	}()

	if _, err := pw.Write([]byte("hello ")); err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	// The pipe is still open: only the coalescer timer can deliver this.
	deadline := time.Now().Add(2 * time.Second)
	for rec.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if rec.count() == 0 {
		t.Fatal("no chunk delivered while the pipe was still open")
	}
	if _, err := pw.Write([]byte("world")); err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	if err := pw.Close(); err != nil {
		t.Fatalf("pipe close: %v", err)
	}

	var res result
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readStream did not return after EOF")
	}

	if res.text != "hello world" || res.truncated {
		t.Fatalf("readStream result = %+v, want full text without truncation", res)
	}
	if got := rec.joined(); got != "hello world" {
		t.Fatalf("streamed chunks = %q, want %q", got, "hello world")
	}

	// Every step_chunk must strictly precede step_end, i.e. no late callbacks.
	before := rec.count()
	time.Sleep(6 * streamCoalesceWindow)
	if got := rec.count(); got != before {
		t.Fatalf("late chunk after readStream returned: %d -> %d", before, got)
	}
}

// TestReadStreamCoalescerNilCallback guards the no-callback path used by
// non-streaming callers.
func TestReadStreamCoalescerNilCallback(t *testing.T) {
	payload := strings.Repeat("no-chunk-needle ", 500)
	text, truncated := readStream(strings.NewReader(payload), "stdout", nil, &sync.Mutex{})
	if text != payload || truncated {
		t.Fatalf("text len=%d truncated=%v, want %d/false", len(text), truncated, len(payload))
	}
}
