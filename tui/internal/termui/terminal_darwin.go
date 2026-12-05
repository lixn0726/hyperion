//go:build darwin

package termui

import (
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"unsafe"
)

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

type darwinTerminal struct {
	in       *os.File
	out      *os.File
	resizeCh chan struct{}

	mu      sync.Mutex
	inRaw   bool
	hasOrig bool
	orig    syscall.Termios
	sigCh   chan os.Signal
	stopSig chan struct{}
}

// NewOSTerminal constructs a macOS Terminal backed by syscall ioctls.
func NewOSTerminal(in, out *os.File) (Terminal, error) {
	in, out = resolveStdFiles(in, out)
	return &darwinTerminal{
		in:       in,
		out:      out,
		resizeCh: make(chan struct{}, 1),
	}, nil
}

func (t *darwinTerminal) IsTTY() bool {
	return isTerminalFd(t.in.Fd()) && isTerminalFd(t.out.Fd())
}

func (t *darwinTerminal) EnterRaw() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.inRaw {
		return nil
	}

	var orig syscall.Termios
	if err := ioctlGetTermios(t.in.Fd(), &orig); err != nil {
		return fmt.Errorf("termui: read termios: %w", err)
	}

	raw := orig
	// Raw input without breaking OPOST|ONLCR output processing so '\n'
	// translates cleanly and unexpected stderr/panic output never staircases.
	raw.Iflag &^= syscall.BRKINT | syscall.ICRNL | syscall.INPCK | syscall.ISTRIP | syscall.IXON
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.IEXTEN | syscall.ISIG
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0

	if err := ioctlSetTermios(t.in.Fd(), &raw); err != nil {
		return fmt.Errorf("termui: set raw termios: %w", err)
	}

	if _, err := t.out.Write([]byte(seqEnterRaw)); err != nil {
		_ = ioctlSetTermios(t.in.Fd(), &orig)
		return fmt.Errorf("termui: enable terminal modes: %w", err)
	}

	sigCh := make(chan os.Signal, 1)
	stopSig := make(chan struct{})
	signal.Notify(sigCh, syscall.SIGWINCH)
	go t.forwardWinch(sigCh, stopSig)

	t.orig = orig
	t.hasOrig = true
	t.inRaw = true
	t.sigCh = sigCh
	t.stopSig = stopSig
	return nil
}

func (t *darwinTerminal) forwardWinch(sigCh <-chan os.Signal, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-sigCh:
			select {
			case t.resizeCh <- struct{}{}:
			default:
			}
		}
	}
}

func (t *darwinTerminal) Restore() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.inRaw {
		return nil
	}
	t.inRaw = false

	if t.sigCh != nil {
		signal.Stop(t.sigCh)
		t.sigCh = nil
	}
	if t.stopSig != nil {
		close(t.stopSig)
		t.stopSig = nil
	}

	var firstErr error
	if _, err := t.out.Write([]byte(seqExitRaw)); err != nil {
		firstErr = fmt.Errorf("termui: restore terminal modes: %w", err)
	}
	if t.hasOrig {
		if err := ioctlSetTermios(t.in.Fd(), &t.orig); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("termui: restore termios: %w", err)
		}
	}
	return firstErr
}

func (t *darwinTerminal) Size() (cols, rows int) {
	if c, r, ok := ioctlGetWinSize(t.out.Fd()); ok {
		return c, r
	}
	if c, r, ok := ioctlGetWinSize(t.in.Fd()); ok {
		return c, r
	}
	return defaultCols, defaultRows
}

func (t *darwinTerminal) Read(p []byte) (int, error) {
	return t.in.Read(p)
}

func (t *darwinTerminal) Write(p []byte) (int, error) {
	return t.out.Write(p)
}

func (t *darwinTerminal) ResizeCh() <-chan struct{} {
	return t.resizeCh
}

func isTerminalFd(fd uintptr) bool {
	var termios syscall.Termios
	return ioctlGetTermios(fd, &termios) == nil
}

func ioctlGetTermios(fd uintptr, termios *syscall.Termios) error {
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TIOCGETA),
		uintptr(unsafe.Pointer(termios)),
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func ioctlSetTermios(fd uintptr, termios *syscall.Termios) error {
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TIOCSETA),
		uintptr(unsafe.Pointer(termios)),
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func ioctlGetWinSize(fd uintptr) (cols, rows int, ok bool) {
	var ws winsize
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno != 0 || ws.Col == 0 || ws.Row == 0 {
		return 0, 0, false
	}
	return int(ws.Col), int(ws.Row), true
}
