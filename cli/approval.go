package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"hyperion"
	"hyperion/sdk"
)

const nonTTYApprovalDenyReason = "mutating capability requires interactive terminal approval or -auto-approve"

// newTerminalApprover returns an Approver for mutating host capabilities.
// Auto-approve and non-TTY single-shot branches delegate directly to sdk.ApproveAll
// and sdk.DenyAll. In REPL mode (lines != nil), prompts read from the shared stdin
// channel so they never race with the REPL loop.
func newTerminalApprover(autoApprove bool, lines <-chan stdinLine, in *os.File, errOut io.Writer) hyperion.Approver {
	if autoApprove {
		return sdk.ApproveAll()
	}
	if lines == nil && !isInteractiveTerminal(in) {
		return sdk.DenyAll(nonTTYApprovalDenyReason)
	}
	if errOut == nil {
		errOut = io.Discard
	}

	var mu sync.Mutex
	return func(ctx context.Context, req hyperion.ApprovalRequest) (bool, string) {
		mu.Lock()
		defer mu.Unlock()

		if err := ctx.Err(); err != nil {
			return false, "canceled"
		}

		if lines != nil {
			writeApprovalPrompt(errOut, req)
			select {
			case <-ctx.Done():
				return false, "canceled"
			case item, ok := <-lines:
				if !ok || item.err != nil {
					return false, "denied by user"
				}
				if isApprovalYes(item.text) {
					return true, ""
				}
				return false, "denied by user"
			}
		}

		writeApprovalPrompt(errOut, req)
		readCh := make(chan stdinLine, 1)
		go func() {
			text, err := readSingleLine(in)
			readCh <- stdinLine{text: text, err: err}
		}()

		select {
		case <-ctx.Done():
			return false, "canceled"
		case item := <-readCh:
			if item.err != nil || !isApprovalYes(item.text) {
				return false, "denied by user"
			}
			return true, ""
		}
	}
}

func writeApprovalPrompt(w io.Writer, req hyperion.ApprovalRequest) {
	args := strings.TrimSpace(string(req.Args))
	if args == "" {
		args = "{}"
	}
	fmt.Fprintf(w, "\n[approve] %s (%s)\n  args: %s\nAllow? [y/N]: ",
		req.Capability, req.Risk, hyperion.ScrubText(args))
}

func isApprovalYes(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

func isInteractiveTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func readSingleLine(r io.Reader) (string, error) {
	// Read byte-by-byte so sequential TTY prompts in single-shot mode never lose buffered input.
	var buf []byte
	var b [1]byte
	for {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				break
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			if len(buf) > 0 && err == io.EOF {
				break
			}
			return "", err
		}
	}
	return strings.TrimSuffix(string(buf), "\r"), nil
}
