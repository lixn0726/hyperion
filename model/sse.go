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
	"time"

	"hydrion/internal/scrub"
)

const (
	sseInitBufSize       = 64 * 1024
	sseMaxBufSize        = 4 * 1024 * 1024
	maxErrBodySize       = 8 * 1024
	maxRetryAfterSeconds = 86400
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

// readSSE parses a Server-Sent Events stream from r and invokes onEvent for each
// complete event. It stops cleanly on EOF or when ctx is cancelled.
func readSSE(ctx context.Context, r io.Reader, onEvent func(sseEvent) error) error {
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
			eventName = val
			continue
		}
		if val, ok := parseSSEField(line, "data:"); ok {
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
