package termui

import "os"

const (
	defaultCols = 80
	defaultRows = 24

	// Terminal mode activation sequences on EnterRaw:
	// - ?2004h: bracketed paste mode
	// - >1u:    Kitty keyboard protocol (disambiguate escape codes)
	// - >4;2m:  xterm modifyOtherKeys level 2 fallback
	seqEnterRaw = "\x1b[?2004h\x1b[>1u\x1b[>4;2m"

	// Terminal mode teardown sequences on Restore:
	// - ?2004l: disable bracketed paste
	// - <u:     pop Kitty keyboard protocol stack
	// - >4;0m:  disable xterm modifyOtherKeys
	// - ?25h:   show hardware cursor
	// - 0m:     reset SGR attributes
	seqExitRaw = "\x1b[?2004l\x1b[<u\x1b[>4;0m\x1b[?25h\x1b[0m"
)

// Terminal abstracts raw terminal I/O, sizing, and resize notifications.
type Terminal interface {
	EnterRaw() error
	Restore() error // idempotent, safe on defer/panic/signal
	Size() (cols, rows int)
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	ResizeCh() <-chan struct{}
	IsTTY() bool
}

func resolveStdFiles(in, out *os.File) (*os.File, *os.File) {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	return in, out
}
