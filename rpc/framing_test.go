package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestFrameReaderStrictLFOnly(t *testing.T) {
	// Include U+2028 (LS), U+2029 (PS), and bare '\r' inside JSON string values;
	// only '\n' (0x0A) terminates frames, with optional preceding '\r' stripped.
	line1 := "{\"text\":\"hello\u2028world\u2029end\"}"
	line2 := "{\"text\":\"crlf-line\"}"
	line3 := "{\"text\":\"bare\\rinside\"}"
	line4 := "{\"text\":\"no-trailing-lf\"}"

	input := line1 + "\n" + line2 + "\r\n" + "\n" + line3 + "\n" + line4
	fr := NewFrameReader(strings.NewReader(input), 4096)

	want := []string{line1, line2, "", line3, line4}
	for i, w := range want {
		got, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("frame %d unexpected error: %v", i, err)
		}
		if string(got) != w {
			t.Fatalf("frame %d mismatch:\n got: %q\nwant: %q", i, string(got), w)
		}
	}
	if _, err := fr.ReadFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after final frame, got %v", err)
	}
}

func TestFrameReaderMaxLineLenRecovery(t *testing.T) {
	exact := strings.Repeat("a", 64)
	tooLong := strings.Repeat("b", 65)
	after := `{"ok":true}`

	input := exact + "\n" + tooLong + "\r\n" + after + "\n"
	fr := NewFrameReader(strings.NewReader(input), 64)

	f1, err := fr.ReadFrame()
	if err != nil {
		t.Fatalf("exact boundary frame failed: %v", err)
	}
	if string(f1) != exact {
		t.Fatalf("exact frame mismatch: len=%d", len(f1))
	}

	if _, err := fr.ReadFrame(); !errors.Is(err, ErrFrameTooLong) {
		t.Fatalf("expected ErrFrameTooLong, got %v", err)
	}

	// Reader must remain aligned on the next LF-delimited frame after draining oversized line.
	f3, err := fr.ReadFrame()
	if err != nil {
		t.Fatalf("frame after oversized line failed: %v", err)
	}
	if string(f3) != after {
		t.Fatalf("post-oversize frame = %q, want %q", string(f3), after)
	}
}

func TestFrameReaderMaxLineLenAtEOF(t *testing.T) {
	fr := NewFrameReader(strings.NewReader(strings.Repeat("x", 100)), 32)
	if _, err := fr.ReadFrame(); !errors.Is(err, ErrFrameTooLong) {
		t.Fatalf("expected ErrFrameTooLong at EOF, got %v", err)
	}
}

func TestFrameWriterConcurrentSerializationAndCompaction(t *testing.T) {
	var buf bytes.Buffer
	fw := NewFrameWriter(&buf)

	const goroutines = 12
	const perGoroutine = 25
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := range goroutines {
		go func(gid int) {
			defer wg.Done()
			for i := range perGoroutine {
				err := fw.WriteJSON(ToolStartEvent{
					Type:     EventTypeToolStart,
					TS:       "2026-11-29T13:15:00Z",
					TurnID:   "t1",
					Turn:     1,
					Step:     gid*100 + i,
					CallID:   fmt.Sprintf("call-%d-%d", gid, i),
					ToolName: "run_code",
					// Multi-line RawMessage must compact onto a single JSONL line.
					Input: json.RawMessage("{\n  \"intent\": \"test\",\n  \"code\": \"1+1\"\n}"),
				})
				if err != nil {
					t.Errorf("WriteJSON error: %v", err)
				}
			}
		}(g)
	}
	wg.Wait()

	fr := NewFrameReader(&buf, DefaultMaxLineLen)
	count := 0
	for {
		line, err := fr.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadFrame error on line %d: %v", count, err)
		}
		var ev ToolStartEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("invalid JSON line %d: %v (%q)", count, err, string(line))
		}
		if ev.Type != EventTypeToolStart || ev.ToolName != "run_code" {
			t.Fatalf("unexpected decoded event: %+v", ev)
		}
		count++
	}
	if count != goroutines*perGoroutine {
		t.Fatalf("got %d frames, want %d", count, goroutines*perGoroutine)
	}
}

// TestFrameWriterReusedBufferMatchesMarshal pins the reusable encode buffer to
// the exact bytes json.Marshal would produce, with no leakage between frames.
func TestFrameWriterReusedBufferMatchesMarshal(t *testing.T) {
	var buf bytes.Buffer
	fw := NewFrameWriter(&buf)

	frames := []any{
		TextDeltaEvent{Type: EventTypeTextDelta, TS: "2026-11-29T13:15:00Z", TurnID: "t1", Turn: 1, Delta: "a<b>&c"},
		NoticeEvent{Type: EventTypeNotice, Text: "line\nbreak \u2028 sep"},
		map[string]string{"type": "protocol_frame"},
		Response{ID: "r1", Type: EventTypeResponse, Command: CmdGetState, Success: true},
	}
	for i, frame := range frames {
		if err := fw.WriteJSON(frame); err != nil {
			t.Fatalf("frame %d: WriteJSON: %v", i, err)
		}
		want, err := json.Marshal(frame)
		if err != nil {
			t.Fatalf("frame %d: json.Marshal: %v", i, err)
		}
		remaining := buf.Bytes()
		if len(remaining) == 0 || remaining[len(remaining)-1] != '\n' {
			t.Fatalf("frame %d: frame is not newline terminated", i)
		}
		// The newest frame starts right after the previous terminating newline.
		start := bytes.LastIndexByte(remaining[:len(remaining)-1], '\n') + 1
		line := remaining[start:]
		if !bytes.Equal(line, append(want, '\n')) {
			t.Fatalf("frame %d mismatch:\n got: %q\nwant: %q", i, line, append(want, '\n'))
		}
		if !bytes.Equal(fw.buf.Bytes(), line) {
			t.Fatalf("frame %d: reusable buffer holds %d bytes, want exactly this frame (%d)", i, fw.buf.Len(), len(line))
		}
	}
}

// TestFrameWriterDropsOversizedBuffer proves a single huge frame does not pin
// its capacity for the lifetime of the writer.
func TestFrameWriterDropsOversizedBuffer(t *testing.T) {
	var buf bytes.Buffer
	fw := NewFrameWriter(&buf)

	big := TextDeltaEvent{Type: EventTypeTextDelta, Delta: strings.Repeat("x", 200<<10)}
	if err := fw.WriteJSON(big); err != nil {
		t.Fatalf("WriteJSON(big): %v", err)
	}
	if fw.buf.Cap() > frameWriterMaxRetainedBuffer {
		t.Fatalf("reusable buffer kept %d bytes of capacity after oversized frame", fw.buf.Cap())
	}
	if err := fw.WriteJSON(map[string]string{"type": "small"}); err != nil {
		t.Fatalf("WriteJSON(small): %v", err)
	}
	fr := NewFrameReader(&buf, DefaultMaxLineLen)
	for i := 0; i < 2; i++ {
		if _, err := fr.ReadFrame(); err != nil {
			t.Fatalf("frame %d: ReadFrame: %v", i, err)
		}
	}
}

func TestStdoutGuardRedirectsStdoutToStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix fd dup behavior tested on unix")
	}

	origStdout := os.Stdout
	origStderr := os.Stderr

	protoR, protoW, err := os.Pipe()
	if err != nil {
		t.Fatalf("proto pipe: %v", err)
	}
	defer protoR.Close()

	errR, errW, err := os.Pipe()
	if err != nil {
		protoW.Close()
		t.Fatalf("err pipe: %v", err)
	}
	defer errR.Close()

	os.Stdout = protoW
	os.Stderr = errW
	defer func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
		_ = protoW.Close()
		_ = errW.Close()
	}()

	guard, err := AcquireStdoutGuard()
	if err != nil {
		t.Fatalf("AcquireStdoutGuard: %v", err)
	}

	// Stray write to os.Stdout must go to stderr, NOT the protocol pipe.
	if _, err := fmt.Fprintln(os.Stdout, "stray-log-line"); err != nil {
		t.Fatalf("write stray stdout: %v", err)
	}
	// Protocol frame written to ProtocolWriter must go to the original stdout pipe.
	fw := NewFrameWriter(guard.ProtocolWriter())
	if err := fw.WriteJSON(map[string]string{"type": "protocol_frame"}); err != nil {
		t.Fatalf("write protocol frame: %v", err)
	}

	// Close is idempotent and restores stdout to the original pipe.
	if err := guard.Close(); err != nil {
		t.Fatalf("first guard.Close: %v", err)
	}
	if err := guard.Close(); err != nil {
		t.Fatalf("second guard.Close: %v", err)
	}

	// After Close(), writes to os.Stdout go back to the original stdout pipe.
	if _, err := fmt.Fprintln(os.Stdout, "restored-stdout-line"); err != nil {
		t.Fatalf("write restored stdout: %v", err)
	}

	_ = protoW.Close()
	_ = errW.Close()

	protoBytes, err := io.ReadAll(protoR)
	if err != nil {
		t.Fatalf("read proto pipe: %v", err)
	}
	errBytes, err := io.ReadAll(errR)
	if err != nil {
		t.Fatalf("read stderr pipe: %v", err)
	}

	protoText := string(protoBytes)
	errText := string(errBytes)

	if strings.Contains(protoText, "stray-log-line") {
		t.Fatalf("stray log leaked into protocol stream: %q", protoText)
	}
	if !strings.Contains(protoText, `"protocol_frame"`) {
		t.Fatalf("protocol frame missing from protocol stream: %q", protoText)
	}
	if !strings.Contains(protoText, "restored-stdout-line") {
		t.Fatalf("stdout was not restored after Close(): %q", protoText)
	}
	if !strings.Contains(errText, "stray-log-line") {
		t.Fatalf("stray log did not redirect to stderr: %q", errText)
	}
}
