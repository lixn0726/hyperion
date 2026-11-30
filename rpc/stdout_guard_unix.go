//go:build unix

package rpc

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
)

// StdoutGuard reserves the original stdout file descriptor exclusively for RPC
// protocol frames while redirecting process stdout (fd 1) to stderr so stray
// logs and child processes cannot corrupt the JSONL stream.
type StdoutGuard struct {
	mu       sync.Mutex
	raw      *os.File
	stdoutFD int
	closed   bool
}

// AcquireStdoutGuard duplicates os.Stdout's underlying file descriptor with
// CloseOnExec set and redirects that descriptor to os.Stderr. Callers write
// protocol frames to ProtocolWriter() and call Close() to restore stdout.
func AcquireStdoutGuard() (*StdoutGuard, error) {
	if os.Stdout == nil || os.Stderr == nil {
		return nil, errors.New("rpc: stdout and stderr must be initialized")
	}
	stdoutFD := int(os.Stdout.Fd())
	stderrFD := int(os.Stderr.Fd())

	rawFD, err := syscall.Dup(stdoutFD)
	if err != nil {
		return nil, fmt.Errorf("rpc: dup stdout fd: %w", err)
	}
	syscall.CloseOnExec(rawFD)

	if err := dupFD(stderrFD, stdoutFD); err != nil {
		_ = syscall.Close(rawFD)
		return nil, fmt.Errorf("rpc: redirect stdout to stderr: %w", err)
	}

	raw := os.NewFile(uintptr(rawFD), "rpc-stdout")
	return &StdoutGuard{
		raw:      raw,
		stdoutFD: stdoutFD,
	}, nil
}

// ProtocolWriter returns the exclusive writer targeting the original stdout stream.
func (g *StdoutGuard) ProtocolWriter() io.Writer {
	if g == nil {
		return nil
	}
	return g.raw
}

// Close restores the original stdout descriptor and closes the duplicated
// protocol descriptor. Close is safe to call multiple times.
func (g *StdoutGuard) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	raw := g.raw
	stdoutFD := g.stdoutFD
	g.mu.Unlock()

	if raw == nil {
		return nil
	}
	restoreErr := dupFD(int(raw.Fd()), stdoutFD)
	closeErr := raw.Close()
	return errors.Join(restoreErr, closeErr)
}
