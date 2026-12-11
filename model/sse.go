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

// DefaultFirstByteTimeout bounds the time from request start until the first
// non-comment SSE event/data line is received.
const DefaultFirstByteTimeout = 60 * time.Second

// ErrStreamIdleTimeout indicates an SSE stream stalled without delivering event: or data: frames.
var ErrStreamIdleTimeout = errors.New("sse stream idle timeout")

// ErrFirstByteTimeout indicates that an SSE response did not produce a
// non-comment event/data line before the first-byte deadline.
var ErrFirstByteTimeout = errors.New("sse first byte timeout")

const (
	sseInitBufSize       = 64 * 1024
	sseMaxBufSize        = 4 * 1024 * 1024
	maxErrBodySize       = 8 * 1024
	maxRetryAfterSeconds = 86400

	sseStateActive   int32 = 0
	sseStateDone     int32 = 1
	sseStateTimedOut int32 = 2

	watchPhaseFirst int32 = iota
	watchPhaseIdle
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

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	if b.cancel != nil {
		b.cancel()
	}
	return err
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

func resolveFirstByteTimeout(configured time.Duration) time.Duration {
	if configured == 0 {
		return DefaultFirstByteTimeout
	}
	if configured < 0 {
		return 0
	}
	return configured
}

// readSSEBody reads an SSE response body, closing body and returning a retryable
// *streamTransportError if idleTimeout > 0 elapses without any event: or data: line.
// SSE comment lines (such as ": keepalive") do not reset the idle timer.
func readSSEBody(ctx context.Context, body io.ReadCloser, idleTimeout time.Duration, onEvent func(sseEvent) error, firstByteTimeout ...time.Duration) error {
	closeBody := sync.OnceFunc(func() { _ = body.Close() })
	defer closeBody()

	firstTimeout := time.Duration(0)
	if len(firstByteTimeout) > 0 {
		firstTimeout = firstByteTimeout[0]
	}
	if idleTimeout <= 0 && firstTimeout <= 0 {
		return readSSE(ctx, body, onEvent)
	}

	phase := watchPhaseIdle
	if firstTimeout > 0 {
		phase = watchPhaseFirst
	}
	// Preserve the existing idle-timeout behavior when it is stricter than
	// TTFT: a caller explicitly asking for a shorter idle bound should still
	// get ErrStreamIdleTimeout on a keepalive-only stream.
	if phase == watchPhaseFirst && idleTimeout > 0 && idleTimeout < firstTimeout {
		phase = watchPhaseIdle
	}
	activityCh := make(chan struct{}, 1)
	var state atomic.Int32
	var timeoutPhase atomic.Int32
	doneCh := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		watchSSETimeout(ctx, firstTimeout, idleTimeout, phase, activityCh, &state, &timeoutPhase, doneCh, closeBody)
	}()

	err := readSSEWithActivity(ctx, body, func() {
		select {
		case activityCh <- struct{}{}:
		default:
		}
	}, onEvent)
	state.CompareAndSwap(sseStateActive, sseStateDone)
	close(doneCh)
	wg.Wait()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if state.Load() == sseStateTimedOut {
		if firstTimeout > 0 && timeoutPhase.Load() == watchPhaseFirst+1 {
			return &streamTransportError{
				msg:   fmt.Sprintf("sse first byte timeout (%s) waiting for data event", firstTimeout),
				cause: ErrFirstByteTimeout,
			}
		}
		return &streamTransportError{
			msg:   fmt.Sprintf("sse stream idle timeout (%s) waiting for data event", idleTimeout),
			cause: ErrStreamIdleTimeout,
		}
	}
	return err
}

func watchSSETimeout(
	ctx context.Context,
	firstTimeout time.Duration,
	idleTimeout time.Duration,
	initialPhase int32,
	activityCh <-chan struct{},
	state *atomic.Int32,
	timeoutPhase *atomic.Int32,
	doneCh <-chan struct{},
	closeBody func(),
) {
	phase := initialPhase
	timerDuration := idleTimeout
	if phase == watchPhaseFirst {
		timerDuration = firstTimeout
	}
	var timer *time.Timer
	var timerCh <-chan time.Time
	if timerDuration > 0 {
		timer = time.NewTimer(timerDuration)
		timerCh = timer.C
		defer timer.Stop()
	}

	for {
		select {
		case <-doneCh:
			return
		case <-ctx.Done():
			closeBody()
			return
		case <-activityCh:
			if phase == watchPhaseFirst {
				phase = watchPhaseIdle
				if timer != nil {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					if idleTimeout > 0 {
						timer.Reset(idleTimeout)
						timerCh = timer.C
					} else {
						timerCh = nil
					}
				}
				continue
			}
			if timer != nil && idleTimeout > 0 {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			}
		case <-timerCh:
			if state.CompareAndSwap(sseStateActive, sseStateTimedOut) {
				timeoutPhase.Store(phase + 1)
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
func openSSEStream(ctx context.Context, httpClient *http.Client, endpoint string, headers map[string]string, payload any, firstByteTimeout ...time.Duration) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	requestCtx := ctx
	var cancel context.CancelFunc
	var firstTimer *time.Timer
	var firstTimedOut atomic.Bool
	if len(firstByteTimeout) > 0 && firstByteTimeout[0] > 0 {
		requestCtx, cancel = context.WithCancel(ctx)
		firstTimer = time.AfterFunc(firstByteTimeout[0], func() {
			if ctx.Err() == nil {
				firstTimedOut.Store(true)
				cancel()
			}
		})
	}
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		if cancel != nil {
			cancel()
		}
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
		if firstTimer != nil {
			firstTimer.Stop()
		}
		if cancel != nil {
			cancel()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if firstTimedOut.Load() {
			return nil, &streamTransportError{
				msg:   fmt.Sprintf("request %s: %s", scrub.ScrubText(endpoint), ErrFirstByteTimeout),
				cause: ErrFirstByteTimeout,
			}
		}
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
	if firstTimer != nil {
		if !firstTimer.Stop() && firstTimedOut.Load() {
			_ = resp.Body.Close()
			if cancel != nil {
				cancel()
			}
			return nil, &streamTransportError{
				msg:   fmt.Sprintf("request %s: %s", scrub.ScrubText(endpoint), ErrFirstByteTimeout),
				cause: ErrFirstByteTimeout,
			}
		}
		if cancel != nil {
			resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
		}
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
