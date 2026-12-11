// Package rpc implements Hyperion's LF-JSONL wire protocol, headless RPC server,
// one-shot JSON output mode, stdout exclusivity guard, approval/dialog bridges,
// and first-party Go RPC client using only the Go standard library plus root
// hyperion and hyperion/model types.
package rpc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	// ProtocolVersion is the wire protocol schema version for package rpc.
	ProtocolVersion = 1
	// DefaultMaxLineLen is the default maximum LF-JSONL frame payload size (16 MiB).
	DefaultMaxLineLen = 16 << 20
)

// ErrFrameTooLong indicates an incoming LF-JSONL line exceeded the configured maximum length.
var ErrFrameTooLong = errors.New("rpc: frame exceeds maximum line length")

// FrameReader reads strict LF-delimited UTF-8 JSONL frames.
// It strips an optional preceding '\r' before '\n' and never splits on
// Unicode line separators (U+2028 / U+2029).
type FrameReader struct {
	br         *bufio.Reader
	maxLineLen int
}

// NewFrameReader constructs a FrameReader capped at maxLineLen bytes per frame.
// Values <= 0 default to DefaultMaxLineLen.
func NewFrameReader(r io.Reader, maxLineLen int) *FrameReader {
	if maxLineLen <= 0 {
		maxLineLen = DefaultMaxLineLen
	}
	return &FrameReader{
		br:         bufio.NewReaderSize(r, min(maxLineLen, 64<<10)),
		maxLineLen: maxLineLen,
	}
}

// ReadFrame returns the next LF-delimited frame without its trailing '\n' (and
// optional preceding '\r'). Returned slices are freshly allocated copies safe
// to retain across calls. If a line exceeds maxLineLen, ReadFrame drains until
// the next '\n' (or EOF) to preserve framing alignment and returns ErrFrameTooLong.
func (fr *FrameReader) ReadFrame() ([]byte, error) {
	if fr == nil || fr.br == nil {
		return nil, errors.New("rpc: frame reader is not initialized")
	}

	// Allow room for up to "\r\n" while scanning before final length validation.
	maxBuffered := fr.maxLineLen + 2
	var (
		buf     []byte
		tooLong bool
	)

	for {
		chunk, err := fr.br.ReadSlice('\n')
		if len(chunk) > 0 && !tooLong {
			if len(buf)+len(chunk) > maxBuffered {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}

		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if tooLong {
					return nil, ErrFrameTooLong
				}
				if len(buf) == 0 {
					return nil, io.EOF
				}
				return finalizeFrame(buf, fr.maxLineLen)
			}
			return nil, err
		}
		if tooLong {
			return nil, ErrFrameTooLong
		}
		return finalizeFrame(buf, fr.maxLineLen)
	}
}

func finalizeFrame(buf []byte, maxLineLen int) ([]byte, error) {
	if len(buf) > 0 && buf[len(buf)-1] == '\n' {
		buf = buf[:len(buf)-1]
	}
	if len(buf) > 0 && buf[len(buf)-1] == '\r' {
		buf = buf[:len(buf)-1]
	}
	if len(buf) > maxLineLen {
		return nil, ErrFrameTooLong
	}
	if buf == nil {
		return []byte{}, nil
	}
	return buf, nil
}

// frameWriterMaxRetainedBuffer is the capacity above which the reusable frame
// buffer is dropped after a write so one oversized frame cannot pin memory for
// the lifetime of the writer.
const frameWriterMaxRetainedBuffer = 64 << 10

// FrameWriter serializes LF-terminated JSON frames to an io.Writer under a mutex
// so concurrent emitters never interleave partial lines.
type FrameWriter struct {
	mu  sync.Mutex
	w   io.Writer
	buf bytes.Buffer // reusable encode buffer, guarded by mu
}

// NewFrameWriter constructs a mutex-serialized LF-JSONL writer over w.
func NewFrameWriter(w io.Writer) *FrameWriter {
	return &FrameWriter{w: w}
}

// WriteJSON marshals v as a single compact JSON line terminated by '\n' and
// writes the complete frame atomically under the writer mutex.
func (fw *FrameWriter) WriteJSON(v any) error {
	if fw == nil || fw.w == nil {
		return errors.New("rpc: frame writer is not initialized")
	}

	fw.mu.Lock()
	defer fw.mu.Unlock()

	// Reuse fw.buf so per-frame marshaling allocates nothing. json.Encoder
	// appends the trailing '\n' itself and escapes identically to json.Marshal,
	// so the produced line is byte-identical to the previous implementation.
	fw.buf.Reset()
	if err := json.NewEncoder(&fw.buf).Encode(v); err != nil {
		return fmt.Errorf("rpc: marshal frame: %w", err)
	}
	if _, err := fw.w.Write(fw.buf.Bytes()); err != nil {
		return err
	}
	if fw.buf.Cap() > frameWriterMaxRetainedBuffer {
		fw.buf = bytes.Buffer{}
	}
	return nil
}
