package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hyperion/internal/scrub"
)

// DefaultStreamIdleTimeout bounds how long an open SSE stream may wait without
// receiving an event: or data: line before failing with ErrStreamIdleTimeout.
const DefaultStreamIdleTimeout = 120 * time.Second

// ErrStreamIdleTimeout indicates an SSE stream stalled without delivering event: or data: frames.
var ErrStreamIdleTimeout = errors.New("sse stream idle timeout")

const (
	sseInitBufSize       = 64 * 1024
	sseMaxBufSize        = 4 * 1024 * 1024
	maxErrBodySize       = 8 * 1024
	maxRetryAfterSeconds = 86400

	sseStateActive   int32 = 0
	sseStateDone     int32 = 1
	sseStateTimedOut int32 = 2
)

type sseEvent struct {
	Event string
	Data  string
}

// HTTPStatusError represents a non-2xx/3xx HTTP response from a model endpoint.
type HTTPStatusError struct {
	Endpoint   string
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Body == "" {
		return fmt.Sprintf("request %s failed with status %d", e.Endpoint, e.StatusCode)
	}
	return fmt.Sprintf("request %s failed with status %d: %s", e.Endpoint, e.StatusCode, e.Body)
}

type streamTransportError struct {
	msg   string
	cause error
}

func (e *streamTransportError) Error() string { return e.msg }
func (e *streamTransportError) Unwrap() error { return e.cause }

func resolveStreamIdleTimeout(configured time.Duration) time.Duration {
	if configured == 0 {
		return DefaultStreamIdleTimeout
	}
	if configured < 0 {
		return 0
	}
	return configured
}

// readSSEBody reads an SSE response body, closing body and returning a retryable
// *streamTransportError if idleTimeout > 0 elapses without any event: or data: line.
// SSE comment lines (such as ": keepalive") do not reset the idle timer.
func readSSEBody(ctx context.Context, body io.ReadCloser, idleTimeout time.Duration, onEvent func(sseEvent) error) error {
	closeBody := sync.OnceFunc(func() { _ = body.Close() })
	defer closeBody()

	if idleTimeout <= 0 {
		return readSSE(ctx, body, onEvent)
	}

	start := time.Now()
	var lastActivityOffset atomic.Int64
	var state atomic.Int32
	doneCh := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		watchSSEIdle(ctx, idleTimeout, start, &lastActivityOffset, &state, doneCh, closeBody)
	}()

	err := readSSEWithActivity(ctx, body, func() {
		lastActivityOffset.Store(int64(time.Since(start)))
	}, onEvent)
	state.CompareAndSwap(sseStateActive, sseStateDone)
	close(doneCh)
	wg.Wait()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if state.Load() == sseStateTimedOut {
		return &streamTransportError{
			msg:   fmt.Sprintf("sse stream idle timeout (%s) waiting for data event", idleTimeout),
			cause: ErrStreamIdleTimeout,
		}
	}
	return err
}

func watchSSEIdle(
	ctx context.Context,
	idleTimeout time.Duration,
	start time.Time,
	lastActivityOffset *atomic.Int64,
	state *atomic.Int32,
	doneCh <-chan struct{},
	closeBody func(),
) {
	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()

	for {
		select {
		case <-doneCh:
			return
		case <-ctx.Done():
			closeBody()
			return
		case <-timer.C:
			remaining := idleTimeout - (time.Since(start) - time.Duration(lastActivityOffset.Load()))
			if remaining > 0 {
				timer.Reset(remaining)
				continue
			}
			if state.CompareAndSwap(sseStateActive, sseStateTimedOut) {
				closeBody()
			}
			return
		}
	}
}

// readSSE parses a Server-Sent Events stream from r and invokes onEvent for each
// complete event. It stops cleanly on EOF or when ctx is cancelled.
func readSSE(ctx context.Context, r io.Reader, onEvent func(sseEvent) error) error {
	return readSSEWithActivity(ctx, r, nil, onEvent)
}

func readSSEWithActivity(ctx context.Context, r io.Reader, onActivity func(), onEvent func(sseEvent) error) error {
	if onActivity == nil {
		onActivity = func() {}
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, sseInitBufSize), sseMaxBufSize)

	var eventName string
	var payloadLines []string

	dispatch := func() error {
		if len(payloadLines) == 0 {
			eventName = ""
			return nil
		}
		ev := sseEvent{
			Event: eventName,
			Data:  strings.Join(payloadLines, "\n"),
		}
		eventName = ""
		payloadLines = payloadLines[:0]
		return onEvent(ev)
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if val, ok := parseSSEField(line, "event:"); ok {
			onActivity()
			eventName = val
			continue
		}
		if val, ok := parseSSEField(line, "data:"); ok {
			onActivity()
			payloadLines = append(payloadLines, val)
		}
	}

	if err := scanner.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Flush a trailing event if the upstream closed without a final blank line.
	return dispatch()
}

func parseSSEField(line, prefix string) (string, bool) {
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	val := strings.TrimPrefix(line, prefix)
	// Per the SSE spec, strip at most one leading U+0020 space after the colon.
	return strings.TrimPrefix(val, " "), true
}

// readErrorBody reads up to 8 KiB from r, trims surrounding whitespace, and
// redacts secret material so upstream errors can be surfaced safely.
func readErrorBody(r io.Reader) string {
	if r == nil {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(r, maxErrBodySize))
	return scrub.ScrubText(strings.TrimSpace(string(raw)))
}

// parseRetryAfter parses an HTTP Retry-After header as delay-seconds or HTTP-date.
func parseRetryAfter(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, maxRetryAfterSeconds)) * time.Second
	}
	if secs, err := strconv.ParseFloat(trimmed, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
			return 0
		}
		capped := min(secs, float64(maxRetryAfterSeconds))
		return time.Duration(capped * float64(time.Second))
	}
	if parsedAt, err := http.ParseTime(trimmed); err == nil {
		wait := parsedAt.Sub(now)
		if wait <= 0 {
			return 0
		}
		return min(wait, maxRetryAfterSeconds*time.Second)
	}
	return 0
}

// mergeRequestHeaders builds request headers in deterministic precedence order:
// default session-affinity headers (when sessionID is non-empty), custom
// headers, and finally required auth/protocol headers so custom headers can
// override affinity defaults without overriding required headers.
func mergeRequestHeaders(sessionID string, includeSessionID bool, custom, required map[string]string) map[string]string {
	out := make(map[string]string, 3+len(custom)+len(required))
	if sid := strings.TrimSpace(sessionID); sid != "" {
		out[http.CanonicalHeaderKey("x-session-affinity")] = sid
		out[http.CanonicalHeaderKey("x-client-request-id")] = sid
		if includeSessionID {
			out[http.CanonicalHeaderKey("session_id")] = sid
		}
	}
	applyCanonicalHeaders(out, custom)
	applyCanonicalHeaders(out, required)
	return out
}

func applyCanonicalHeaders(dst, src map[string]string) {
	for k, v := range src {
		if strings.TrimSpace(k) == "" {
			continue
		}
		dst[http.CanonicalHeaderKey(k)] = v
	}
}

// openSSEStream marshals payload as JSON, executes a streaming POST request, and
// returns the open response on 2xx/3xx or a scrubbed error on failure.
func openSSEStream(ctx context.Context, httpClient *http.Client, endpoint string, headers map[string]string, payload any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %s", scrub.ScrubText(err.Error()))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		safeEndpoint := scrub.ScrubText(endpoint)
		msg := fmt.Sprintf("request %s: %s", safeEndpoint, scrub.ScrubText(err.Error()))
		var cause error
		if errors.Is(err, context.Canceled) {
			cause = context.Canceled
		} else if errors.Is(err, context.DeadlineExceeded) {
			cause = context.DeadlineExceeded
		}
		if strings.Contains(err.Error(), "unsupported protocol scheme") {
			return nil, errors.New(msg)
		}
		return nil, &streamTransportError{msg: msg, cause: cause}
	}

	if resp.StatusCode >= http.StatusBadRequest {
		errBody := readErrorBody(resp.Body)
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		_ = resp.Body.Close()
		return nil, &HTTPStatusError{
			Endpoint:   scrub.ScrubText(endpoint),
			StatusCode: resp.StatusCode,
			Body:       errBody,
			RetryAfter: retryAfter,
		}
	}
	return resp, nil
}
