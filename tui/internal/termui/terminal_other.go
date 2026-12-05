//go:build !darwin

package termui

import (
	"errors"
	"os"
)

// NewOSTerminal returns an unsupported-OS error on non-darwin platforms.
func NewOSTerminal(_, _ *os.File) (Terminal, error) {
	return nil, errors.New("termui: OS terminal is only supported on darwin")
}
