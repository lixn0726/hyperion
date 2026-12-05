package hyperion

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"hyperion/internal/scrub"
)

const (
	mcpMaxMessageBytes   = 4 * 1024 * 1024
	mcpStderrBufferBytes = 4 * 1024
	mcpCloseGracePeriod  = 1500 * time.Millisecond
)

type mcpRPCTransport interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
	notify(ctx context.Context, method string, params any) error
	close() error
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

type stdioMCPTransport struct {
	cmd      *exec.Cmd
	stderr   *rollingBuffer
	waitDone chan struct{}

	writeMu     sync.Mutex
	stdin       io.WriteCloser
	stdinClosed bool

	mu      sync.Mutex
	closed  bool
	nextID  int64
	pending map[int64]chan rpcResponse

	closeOnce sync.Once
	closeErr  error
}

func startStdioMCPTransport(cfg MCPServerConfig) (*stdioMCPTransport, error) {
	// Do not bind cmd to the connect ctx so the server outlives the handshake context.
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if dir := strings.TrimSpace(cfg.Dir); dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = scrub.ScrubChildEnv(os.Environ(), sortedEnvEntries(cfg.Env))

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("mcp stdin pipe %q: %w", cfg.Name, err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("mcp stdout pipe %q: %w", cfg.Name, err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return nil, fmt.Errorf("mcp stderr pipe %q: %w", cfg.Name, err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
		return nil, fmt.Errorf("start mcp server %q: %s", cfg.Name, scrub.ScrubText(err.Error()))
	}

	tr := &stdioMCPTransport{
		cmd:      cmd,
		stdin:    stdinPipe,
		stderr:   newRollingBuffer(mcpStderrBufferBytes),
		waitDone: make(chan struct{}),
		pending:  make(map[int64]chan rpcResponse),
	}

	stdoutDone := make(chan struct{})
	stderrDone := make(chan struct{})
	go tr.drainStderr(stderrPipe, stderrDone)
	go tr.readStdout(stdoutPipe, stdoutDone)
	go tr.awaitSubprocessExit(stdoutDone, stderrDone)
	return tr, nil
}

// close shuts down the MCP child process cleanly, forcing termination after 1.5s
// if it does not exit on stdin EOF. close is idempotent.
func (t *stdioMCPTransport) close() error {
	t.closeOnce.Do(func() {
		t.failAllPending(errors.New("mcp client closed"))

		t.writeMu.Lock()
		if !t.stdinClosed && t.stdin != nil {
			t.stdinClosed = true
			_ = t.stdin.Close()
		}
		t.writeMu.Unlock()

		timer := time.NewTimer(mcpCloseGracePeriod)
		defer timer.Stop()

		select {
		case <-t.waitDone:
		case <-timer.C:
			if t.cmd != nil && t.cmd.Process != nil {
				if err := t.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.closeErr = err
				}
			}
			<-t.waitDone
		}
	})
	return t.closeErr
}

func (t *stdioMCPTransport) notify(_ context.Context, method string, params any) error {
	return t.writeMessage(rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (t *stdioMCPTransport) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ch := make(chan rpcResponse, 1)
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("mcp client closed")
	}
	t.nextID++
	id := t.nextID
	t.pending[id] = ch
	t.mu.Unlock()

	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	}
	if err := t.writeMessage(req); err != nil {
		t.deletePending(id)
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		t.deletePending(id)
		return nil, ctx.Err()
	}
}

func (t *stdioMCPTransport) writeMessage(msg rpcRequest) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if t.stdinClosed || t.stdin == nil {
		return errors.New("mcp stdin closed")
	}
	_, err = t.stdin.Write(payload)
	if err != nil {
		return fmt.Errorf("write mcp stdin: %s", scrub.ScrubText(err.Error()))
	}
	return nil
}

func (t *stdioMCPTransport) deletePending(id int64) {
	t.mu.Lock()
	delete(t.pending, id)
	t.mu.Unlock()
}

func (t *stdioMCPTransport) drainStderr(r io.Reader, done chan<- struct{}) {
	defer close(done)
	_, _ = io.Copy(t.stderr, r)
}

func (t *stdioMCPTransport) readStdout(r io.Reader, done chan<- struct{}) {
	defer close(done)

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), mcpMaxMessageBytes)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.Method != "" || len(msg.ID) == 0 || bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null")) {
			continue
		}
		var id int64
		if err := json.Unmarshal(msg.ID, &id); err != nil {
			continue
		}
		t.dispatchResponse(id, msg)
	}

	t.failAllPending(t.streamClosedError(scanner.Err()))
}

func (t *stdioMCPTransport) awaitSubprocessExit(stdoutDone, stderrDone <-chan struct{}) {
	// Wait for pipe readers to finish before calling cmd.Wait, per os/exec contract.
	<-stdoutDone
	<-stderrDone
	_ = t.cmd.Wait()
	close(t.waitDone)
}

func (t *stdioMCPTransport) dispatchResponse(id int64, msg rpcMessage) {
	t.mu.Lock()
	ch, ok := t.pending[id]
	if ok {
		delete(t.pending, id)
	}
	t.mu.Unlock()
	if !ok {
		return
	}

	if msg.Error != nil {
		ch <- rpcResponse{
			err: fmt.Errorf("rpc error %d: %s", msg.Error.Code, scrub.ScrubText(msg.Error.Message)),
		}
		return
	}
	ch <- rpcResponse{result: msg.Result}
}

func (t *stdioMCPTransport) failAllPending(err error) {
	t.mu.Lock()
	t.closed = true
	pending := t.pending
	t.pending = make(map[int64]chan rpcResponse)
	t.mu.Unlock()

	for _, ch := range pending {
		ch <- rpcResponse{err: err}
	}
}

func (t *stdioMCPTransport) streamClosedError(scanErr error) error {
	base := "mcp stdout closed"
	if scanErr != nil {
		base = fmt.Sprintf("read mcp stdout: %s", scrub.ScrubText(scanErr.Error()))
	}
	tail := scrub.ScrubText(strings.TrimSpace(t.stderr.String()))
	if tail == "" {
		return errors.New(base)
	}
	return fmt.Errorf("%s (stderr: %s)", base, tail)
}

type rollingBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newRollingBuffer(maxBytes int) *rollingBuffer {
	return &rollingBuffer{max: maxBytes}
}

func (r *rollingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(p) >= r.max {
		r.buf = append(r.buf[:0], p[len(p)-r.max:]...)
		return len(p), nil
	}
	if overflow := len(r.buf) + len(p) - r.max; overflow > 0 {
		copy(r.buf, r.buf[overflow:])
		r.buf = r.buf[:len(r.buf)-overflow]
	}
	r.buf = append(r.buf, p...)
	return len(p), nil
}

func (r *rollingBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}
