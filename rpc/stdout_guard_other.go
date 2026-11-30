//go:build !unix

package rpc

import (
	"errors"
	"io"
	"os"
	"sync"
)

// StdoutGuard reserves the original os.Stdout writer for RPC protocol frames
// while redirecting os.Stdout to os.Stderr on non-Unix platforms.
type StdoutGuard struct {
	mu         sync.Mutex
	prevStdout *os.File
	closed     bool
}

// AcquireStdoutGuard swaps os.Stdout to os.Stderr and exposes the original
// os.Stdout through ProtocolWriter().
func AcquireStdoutGuard() (*StdoutGuard, error) {
	if os.Stdout == nil || os.Stderr == nil {
		return nil, errors.New("rpc: stdout and stderr must be initialized")
	}
	prev := os.Stdout
	os.Stdout = os.Stderr
	return &StdoutGuard{prevStdout: prev}, nil
}

// ProtocolWriter returns the original os.Stdout file reserved for protocol output.
func (g *StdoutGuard) ProtocolWriter() io.Writer {
	if g == nil {
		return nil
	}
	return g.prevStdout
}

// Close restores os.Stdout to its original value. Close is idempotent.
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
	prev := g.prevStdout
	g.mu.Unlock()

	if prev != nil {
		os.Stdout = prev
	}
	return nil
}
