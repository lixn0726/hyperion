package model

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"time"

	"hyperion/internal/scrub"
)

const (
	defaultRetryMaxAttempts = 3
	defaultRetryBaseDelay   = 250 * time.Millisecond
	defaultRetryMaxDelay    = 5 * time.Second
)

// Middleware wraps a Client with cross-cutting behavior (retry, logging, tracing, rate limiting).
type Middleware func(Client) Client

// WrapClient composes middlewares around base in outer-to-inner order so the first
// middleware in middlewares executes outermost. Nil middlewares are skipped.
func WrapClient(base Client, middlewares ...Middleware) Client {
	if base == nil {
		return nil
	}
	wrapped := base
	for i := len(middlewares) - 1; i >= 0; i-- {
		if middlewares[i] != nil {
			wrapped = middlewares[i](wrapped)
		}
	}
	return wrapped
}

// RetryPolicy configures pre-stream retry behavior for WithRetry.
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	OnRetry     func(attempt int, err error, delay time.Duration)
}

// WithRetry returns a Middleware that retries transient HTTP status codes
// (408, 429, 500, 502, 503, 504) and pre-stream transport failures ONLY when
// zero StreamEvent deltas were emitted during the failed attempt.
func WithRetry(policy RetryPolicy) Middleware {
	maxAttempts := policy.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultRetryMaxAttempts
	}
	baseDelay := policy.BaseDelay
	if baseDelay <= 0 {
		baseDelay = defaultRetryBaseDelay
	}
	maxDelay := policy.MaxDelay
	if maxDelay <= 0 {
		maxDelay = max(baseDelay, defaultRetryMaxDelay)
	} else if maxDelay < baseDelay {
		maxDelay = baseDelay
	}

	return func(next Client) Client {
		if next == nil {
			return nil
		}
		return &retryClient{
			next:        next,
			maxAttempts: maxAttempts,
			baseDelay:   baseDelay,
			maxDelay:    maxDelay,
			onRetry:     policy.OnRetry,
		}
	}
}

type retryClient struct {
	next        Client
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration
	onRetry     func(attempt int, err error, delay time.Duration)
}

func (r *retryClient) Provider() string {
	return r.next.Provider()
}

func (r *retryClient) Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
	for attempt := 1; attempt <= r.maxAttempts; attempt++ {
		emittedDelta := false
		resp, err := r.next.Stream(ctx, req, func(ev StreamEvent) {
			if ev.Kind != StreamRetry {
				emittedDelta = true
			}
			if onEvent != nil {
				onEvent(ev)
			}
		})
		if err == nil || attempt == r.maxAttempts {
			return resp, err
		}

		retryable, retryAfter := classifyRetryableError(ctx, err, emittedDelta)
		if !retryable {
			return resp, err
		}

		delay := computeRetryDelay(attempt, r.baseDelay, r.maxDelay, retryAfter)
		if r.onRetry != nil {
			r.onRetry(attempt, err, delay)
		}
		if onEvent != nil {
			onEvent(StreamEvent{
				Kind: StreamRetry,
				Retry: &StreamRetryInfo{
					Attempt:     attempt,
					MaxAttempts: r.maxAttempts,
					DelayMS:     delay.Milliseconds(),
					Reason:      scrub.ScrubText(err.Error()),
				},
			})
		}
		if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
			return Response{}, sleepErr
		}
	}
	return Response{}, nil
}

func classifyRetryableError(ctx context.Context, err error, emittedDelta bool) (bool, time.Duration) {
	if err == nil || emittedDelta || ctx.Err() != nil {
		return false, 0
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}

	var statusErr *HTTPStatusError
	if errors.As(err, &statusErr) {
		if isTransientHTTPStatus(statusErr.StatusCode) {
			return true, statusErr.RetryAfter
		}
		return false, 0
	}

	var transportErr *streamTransportError
	if errors.As(err, &transportErr) {
		return true, 0
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true, 0
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) {
		return true, 0
	}
	return false, 0
}

func isTransientHTTPStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func computeRetryDelay(attempt int, baseDelay, maxDelay, retryAfter time.Duration) time.Duration {
	delay := baseDelay
	for step := 1; step < attempt && delay < maxDelay; step++ {
		if delay > maxDelay/2 {
			delay = maxDelay
			break
		}
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	if retryAfter > delay {
		return retryAfter
	}
	return delay
}

func sleepWithContext(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
