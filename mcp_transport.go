package hydrion

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"hydrion/internal/scrub"
)

const (
	mcpMaxMessageBytes   = 4 * 1024 * 1024
	mcpStderrBufferBytes = 4 * 1024
	mcpCloseGracePeriod  = 1500 * time.Millisecond
)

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

// Close shuts down the MCP child process cleanly, forcing termination after 1.5s
// if it does not exit on stdin EOF. Close is idempotent.
func (c *MCPClient) Close() error {
	c.closeOnce.Do(func() {
		c.failAllPending(errors.New("mcp client closed"))

		c.writeMu.Lock()
		if !c.stdinClosed && c.stdin != nil {
			c.stdinClosed = true
			_ = c.stdin.Close()
		}
		c.writeMu.Unlock()

		timer := time.NewTimer(mcpCloseGracePeriod)
		defer timer.Stop()

		select {
		case <-c.waitDone:
		case <-timer.C:
			if c.cmd != nil && c.cmd.Process != nil {
				if err := c.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					c.closeErr = err
				}
			}
			<-c.waitDone
		}
	})
	return c.closeErr
}

func (c *MCPClient) notify(method string, params any) error {
	return c.writeMessage(rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
}

func (c *MCPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("mcp client closed")
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()

	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	}
	if err := c.writeMessage(req); err != nil {
		c.deletePending(id)
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		c.deletePending(id)
		return nil, ctx.Err()
	}
}

func (c *MCPClient) writeMessage(msg rpcRequest) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdinClosed || c.stdin == nil {
		return errors.New("mcp stdin closed")
	}
	_, err = c.stdin.Write(payload)
	if err != nil {
		return fmt.Errorf("write mcp stdin: %s", scrub.ScrubText(err.Error()))
	}
	return nil
}

func (c *MCPClient) deletePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *MCPClient) drainStderr(r io.Reader, done chan<- struct{}) {
	defer close(done)
	_, _ = io.Copy(c.stderr, r)
}

func (c *MCPClient) readStdout(r io.Reader, done chan<- struct{}) {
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
		c.dispatchResponse(id, msg)
	}

	c.failAllPending(c.streamClosedError(scanner.Err()))
}

func (c *MCPClient) awaitSubprocessExit(stdoutDone, stderrDone <-chan struct{}) {
	// Wait for pipe readers to finish before calling cmd.Wait, per os/exec contract.
	<-stdoutDone
	<-stderrDone
	_ = c.cmd.Wait()
	close(c.waitDone)
}

func (c *MCPClient) dispatchResponse(id int64, msg rpcMessage) {
	c.mu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.mu.Unlock()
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

func (c *MCPClient) failAllPending(err error) {
	c.mu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = make(map[int64]chan rpcResponse)
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- rpcResponse{err: err}
	}
}

func (c *MCPClient) streamClosedError(scanErr error) error {
	base := "mcp stdout closed"
	if scanErr != nil {
		base = fmt.Sprintf("read mcp stdout: %s", scrub.ScrubText(scanErr.Error()))
	}
	tail := scrub.ScrubText(strings.TrimSpace(c.stderr.String()))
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
