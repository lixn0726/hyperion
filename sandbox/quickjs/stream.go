package quickjs

import (
	"bytes"
	"strings"
	"sync"
	"unicode/utf8"

	"hyperion"
)

const (
	maxStreamRetain   = 512 * 1024
	retainedCapNotice = "\n... [sandbox stream retained cap reached at 512 KiB] ...\n"
)

// streamCapture retains up to 512 KiB of UTF-8 output per stream while
// forwarding every write immediately to the optional onChunk callback.
type streamCapture struct {
	streamName string
	onChunk    func(hyperion.StreamChunk)
	chunkMu    *sync.Mutex

	mu        sync.Mutex
	retained  bytes.Buffer
	truncated bool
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
	c.mu.Unlock()

	if c.onChunk != nil {
		text := string(p)
		c.chunkMu.Lock()
		c.onChunk(hyperion.StreamChunk{Stream: c.streamName, Text: text})
		c.chunkMu.Unlock()
	}
	return len(p), nil
}

func (c *streamCapture) WriteString(s string) {
	if s == "" {
		return
	}
	_, _ = c.Write([]byte(s))
}

func (c *streamCapture) Finalize() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.truncated {
		return strings.ToValidUTF8(c.retained.String(), ""), false
	}
	trimmed := trimTrailingIncompleteUTF8(c.retained.Bytes())
	clean := strings.ToValidUTF8(string(trimmed), "")
	return clean + retainedCapNotice, true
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
