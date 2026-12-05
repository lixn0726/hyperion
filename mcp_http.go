package hyperion

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hyperion/internal/scrub"
)

const (
	mcpHTTPProtocolVersion    = "2025-03-26"
	mcpHTTPMaxResponseBytes   = 16 * 1024 * 1024
	mcpHTTPDefaultCallTimeout = 60 * time.Second
	mcpHTTPCloseTimeout       = 2 * time.Second
	mcpHTTPErrorSnippetBytes  = 512
)

type httpMCPTransport struct {
	name        string
	url         string
	headers     map[string]string
	callTimeout time.Duration
	httpClient  *http.Client

	nextID atomic.Int64

	mu        sync.RWMutex
	sessionID string
	closed    bool

	closeOnce sync.Once
	closeErr  error
}

// ConnectMCPHTTP connects to a Streamable HTTP MCP server, performs the
// MCP initialization handshake, and fetches the server's tool catalog.
func ConnectMCPHTTP(ctx context.Context, cfg MCPServerConfig) (*MCPClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rawURL := strings.TrimSpace(cfg.URL)
	if rawURL == "" {
		return nil, fmt.Errorf("mcp server %q: url must not be empty", cfg.Name)
	}
	lower := strings.ToLower(rawURL)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return nil, fmt.Errorf("mcp server %q: invalid http url %q", cfg.Name, scrub.ScrubText(rawURL))
	}

	cfg.Transport = "http"
	cfg.URL = rawURL
	callTimeout := mcpHTTPDefaultCallTimeout
	if cfg.CallTimeoutSec > 0 {
		callTimeout = time.Duration(cfg.CallTimeoutSec) * time.Second
	}
	tr := &httpMCPTransport{
		name:        cfg.Name,
		url:         rawURL,
		headers:     maps.Clone(cfg.Headers),
		callTimeout: callTimeout,
		httpClient:  &http.Client{},
	}

	client := &MCPClient{
		cfg:       cfg,
		transport: tr,
	}

	if err := client.initializeWithVersion(ctx, mcpHTTPProtocolVersion); err != nil {
		_ = client.Close()
		return nil, err
	}
	if err := client.notify(ctx, "notifications/initialized", nil); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("mcp initialized notification %q: %w", cfg.Name, err)
	}
	tools, err := client.listTools(ctx)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	client.tools = tools
	return client, nil
}

func (t *httpMCPTransport) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.isClosed() {
		return nil, errors.New("mcp client closed")
	}

	callCtx, cancel := t.withCallTimeout(ctx)
	defer cancel()

	id := t.nextID.Add(1)
	reqBody := rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	}

	status, contentType, body, err := t.doPost(callCtx, reqBody)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, formatMCPHTTPError(status, body)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, fmt.Errorf("empty mcp http response body for %s", method)
	}

	mediaType, _, _ := mime.ParseMediaType(contentType)
	if strings.EqualFold(mediaType, "text/event-stream") {
		return parseMCPSSEResponse(id, body)
	}
	return parseMCPJSONResponse(id, body)
}

func (t *httpMCPTransport) notify(ctx context.Context, method string, params any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.isClosed() {
		return errors.New("mcp client closed")
	}

	callCtx, cancel := t.withCallTimeout(ctx)
	defer cancel()

	reqBody := rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	status, _, body, err := t.doPost(callCtx, reqBody)
	if err != nil {
		return err
	}
	if status == http.StatusOK || status == http.StatusAccepted || status == http.StatusNoContent {
		return nil
	}
	return formatMCPHTTPError(status, body)
}

func (t *httpMCPTransport) effectiveCallTimeout() time.Duration {
	if t != nil && t.callTimeout > 0 {
		return t.callTimeout
	}
	return mcpHTTPDefaultCallTimeout
}

func (t *httpMCPTransport) withCallTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, t.effectiveCallTimeout())
}

func (t *httpMCPTransport) close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		sid := t.sessionID
		t.mu.Unlock()

		if sid != "" {
			ctx, cancel := context.WithTimeout(context.Background(), mcpHTTPCloseTimeout)
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.url, nil)
			if err == nil {
				t.applyCommonHeaders(req, sid, false)
				resp, doErr := t.httpClient.Do(req)
				if doErr == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
				}
			}
			cancel()
		}

		t.httpClient.CloseIdleConnections()
	})
	return t.closeErr
}

func (t *httpMCPTransport) isClosed() bool {
	t.mu.RLock()
	closed := t.closed
	t.mu.RUnlock()
	return closed
}

func (t *httpMCPTransport) doPost(ctx context.Context, payload rpcRequest) (int, string, []byte, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return 0, "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(encoded))
	if err != nil {
		return 0, "", nil, fmt.Errorf("build mcp http request: %s", scrub.ScrubText(err.Error()))
	}

	t.mu.RLock()
	sid := t.sessionID
	t.mu.RUnlock()
	t.applyCommonHeaders(req, sid, true)

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return 0, "", nil, fmt.Errorf("mcp http request failed: %s", scrub.ScrubText(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if respSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id")); respSID != "" {
		t.mu.Lock()
		t.sessionID = respSID
		t.mu.Unlock()
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, mcpHTTPMaxResponseBytes+1))
	if err != nil {
		return 0, "", nil, fmt.Errorf("read mcp http response: %s", scrub.ScrubText(err.Error()))
	}
	if len(body) > mcpHTTPMaxResponseBytes {
		return 0, "", nil, fmt.Errorf("mcp http response exceeded %d bytes", mcpHTTPMaxResponseBytes)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), body, nil
}

func (t *httpMCPTransport) applyCommonHeaders(req *http.Request, sessionID string, includeContentType bool) {
	if includeContentType {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpHTTPProtocolVersion)
	req.Header.Set("User-Agent", mcpClientName+"/"+mcpClientVersion)
	for k, v := range t.headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if includeContentType && strings.EqualFold(strings.TrimSpace(k), "Content-Type") && strings.TrimSpace(v) == "" {
			continue
		}
		req.Header.Set(k, v)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
}

func formatMCPHTTPError(status int, body []byte) error {
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > mcpHTTPErrorSnippetBytes {
		trimmed, _ := truncateUTF8(snippet, mcpHTTPErrorSnippetBytes)
		snippet = trimmed + "..."
	}
	snippet = scrub.ScrubText(snippet)
	if snippet == "" {
		return fmt.Errorf("mcp http error: status %d", status)
	}
	return fmt.Errorf("mcp http error: status %d: %s", status, snippet)
}

func parseMCPSSEResponse(wantID int64, body []byte) (json.RawMessage, error) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), mcpHTTPMaxResponseBytes)

	var dataLines []string
	flush := func() (json.RawMessage, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" || payload == "[DONE]" {
			return nil, false, nil
		}
		res, matched, err := extractRPCResponseForID(wantID, []byte(payload))
		return res, matched, err
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if res, matched, err := flush(); matched || err != nil {
				return res, err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, hasColon := strings.Cut(line, ":")
		if hasColon && field == "data" {
			dataLines = append(dataLines, strings.TrimPrefix(val, " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan mcp sse stream: %s", scrub.ScrubText(err.Error()))
	}
	if res, matched, err := flush(); matched || err != nil {
		return res, err
	}
	return nil, fmt.Errorf("mcp sse stream ended without response for request id %d", wantID)
}

func parseMCPJSONResponse(wantID int64, body []byte) (json.RawMessage, error) {
	res, matched, err := extractRPCResponseForID(wantID, body)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, fmt.Errorf("mcp http response missing matching json-rpc id %d", wantID)
	}
	return res, nil
}

func extractRPCResponseForID(wantID int64, raw []byte) (json.RawMessage, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if trimmed[0] == '[' {
		var batch []rpcMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return nil, false, fmt.Errorf("decode mcp rpc batch: %w", err)
		}
		for _, msg := range batch {
			res, matched, err := matchRPCMessage(wantID, msg)
			if matched || err != nil {
				return res, matched, err
			}
		}
		return nil, false, nil
	}

	var msg rpcMessage
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return nil, false, fmt.Errorf("decode mcp rpc response: %w", err)
	}
	return matchRPCMessage(wantID, msg)
}

func matchRPCMessage(wantID int64, msg rpcMessage) (json.RawMessage, bool, error) {
	if msg.Method != "" || len(msg.ID) == 0 || bytes.Equal(bytes.TrimSpace(msg.ID), []byte("null")) {
		return nil, false, nil
	}
	var gotID int64
	if err := json.Unmarshal(msg.ID, &gotID); err != nil || gotID != wantID {
		return nil, false, nil
	}
	if msg.Error != nil {
		return nil, true, fmt.Errorf("rpc error %d: %s", msg.Error.Code, scrub.ScrubText(msg.Error.Message))
	}
	return msg.Result, true, nil
}
