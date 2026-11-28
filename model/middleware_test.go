package model

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type stubModelClient struct {
	provider string
	streamFn func(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error)
}

func (s *stubModelClient) Provider() string { return s.provider }

func (s *stubModelClient) Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
	return s.streamFn(ctx, req, onEvent)
}

func TestWrapClientMiddlewareOrderAndNilSafety(t *testing.T) {
	if WrapClient(nil, WithRetry(RetryPolicy{})) != nil {
		t.Fatal("expected WrapClient(nil, ...) to return nil")
	}

	var trace []string
	base := &stubModelClient{
		provider: "stub-provider",
		streamFn: func(_ context.Context, req Request, _ func(StreamEvent)) (Response, error) {
			trace = append(trace, "base:"+req.Model)
			return Response{StopReason: "end_turn"}, nil
		},
	}

	mwOuter := func(next Client) Client {
		return &stubModelClient{
			provider: next.Provider(),
			streamFn: func(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
				trace = append(trace, "outer:before")
				req.Model += "-outer"
				resp, err := next.Stream(ctx, req, onEvent)
				trace = append(trace, "outer:after")
				return resp, err
			},
		}
	}
	mwInner := func(next Client) Client {
		return &stubModelClient{
			provider: next.Provider(),
			streamFn: func(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
				trace = append(trace, "inner:before")
				req.Model += "-inner"
				resp, err := next.Stream(ctx, req, onEvent)
				trace = append(trace, "inner:after")
				return resp, err
			},
		}
	}

	wrapped := WrapClient(base, nil, mwOuter, nil, mwInner)
	if wrapped.Provider() != "stub-provider" {
		t.Fatalf("Provider() = %q, want stub-provider", wrapped.Provider())
	}
	if _, err := wrapped.Stream(context.Background(), Request{Model: "m"}, nil); err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	want := "outer:before,inner:before,base:m-outer-inner,inner:after,outer:after"
	if got := strings.Join(trace, ","); got != want {
		t.Fatalf("middleware trace = %q, want %q", got, want)
	}
}

func TestHTTPStatusErrorFormatAndRetryAfterParsing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Case") {
		case "empty":
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.Header().Set("Retry-After", "0.02")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "overloaded with token hbr_0123456789abcdef0123")
		}
	}))
	defer srv.Close()

	client := &OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL, Headers: map[string]string{"X-Case": "empty"}}
	_, err := client.Stream(context.Background(), Request{Model: "gpt-4o"}, nil)
	if err == nil {
		t.Fatal("expected 429 error")
	}

	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected *HTTPStatusError via errors.As, got %T (%v)", err, err)
	}
	wantEmpty := "request " + srv.URL + "/chat/completions failed with status 429"
	if err.Error() != wantEmpty {
		t.Fatalf("Error() = %q, want %q", err.Error(), wantEmpty)
	}
	if statusErr.StatusCode != http.StatusTooManyRequests || statusErr.RetryAfter != 3*time.Second {
		t.Fatalf("unexpected statusErr: %+v", statusErr)
	}

	client.Headers = map[string]string{"X-Case": "body"}
	_, err = client.Stream(context.Background(), Request{Model: "gpt-4o"}, nil)
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected *HTTPStatusError, got %T", err)
	}
	wantBody := "request " + srv.URL + "/chat/completions failed with status 503: overloaded with token [REDACTED]"
	if err.Error() != wantBody {
		t.Fatalf("Error() = %q, want %q", err.Error(), wantBody)
	}
	if statusErr.RetryAfter != 20*time.Millisecond {
		t.Fatalf("RetryAfter = %v, want 20ms", statusErr.RetryAfter)
	}

	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	httpDate := now.Add(4 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(httpDate, now); got != 4*time.Second {
		t.Fatalf("parseRetryAfter(HTTP-date) = %v, want 4s", got)
	}
	for _, invalid := range []string{"", "-5", "0", "not-a-duration", now.Add(-time.Second).Format(http.TimeFormat)} {
		if got := parseRetryAfter(invalid, now); got != 0 {
			t.Fatalf("parseRetryAfter(%q) = %v, want 0", invalid, got)
		}
	}
}

func TestWithRetryTransientStatusesAndRetryAfter(t *testing.T) {
	for _, code := range []int{408, 429, 500, 502, 503, 504} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if n == 1 {
				if code == http.StatusTooManyRequests {
					w.Header().Set("Retry-After", "0.015")
				}
				w.WriteHeader(code)
				_, _ = io.WriteString(w, "temporary upstream glitch")
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"recovered"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		}))

		var retryAttempts []int
		var retryDelays []time.Duration
		wrapped := WrapClient(
			&OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL},
			WithRetry(RetryPolicy{
				MaxAttempts: 3,
				BaseDelay:   2 * time.Millisecond,
				MaxDelay:    10 * time.Millisecond,
				OnRetry: func(attempt int, _ error, delay time.Duration) {
					retryAttempts = append(retryAttempts, attempt)
					retryDelays = append(retryDelays, delay)
				},
			}),
		)

		var deltas []string
		resp, err := wrapped.Stream(context.Background(), Request{Model: "gpt-4o"}, func(ev StreamEvent) {
			deltas = append(deltas, ev.Text)
		})
		srv.Close()

		if err != nil {
			t.Fatalf("status %d: expected recovery on retry, got %v", code, err)
		}
		if calls.Load() != 2 || len(retryAttempts) != 1 || retryAttempts[0] != 1 {
			t.Fatalf("status %d: calls=%d retryAttempts=%v", code, calls.Load(), retryAttempts)
		}
		if code == http.StatusTooManyRequests && retryDelays[0] < 15*time.Millisecond {
			t.Fatalf("expected Retry-After >= 15ms to override MaxDelay, got %v", retryDelays[0])
		}
		if strings.Join(deltas, "") != "recovered" || resp.StopReason != "end_turn" {
			t.Fatalf("status %d: unexpected response %+v deltas=%v", code, resp, deltas)
		}
	}

	// Non-transient status codes must never retry.
	for _, nonTransient := range []int{400, 401, 403, 404, 422} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(nonTransient)
		}))
		wrapped := WrapClient(
			&OpenAIClient{APIKey: "sk-test-123456", BaseURL: srv.URL},
			WithRetry(RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond}),
		)
		_, err := wrapped.Stream(context.Background(), Request{Model: "gpt-4o"}, nil)
		srv.Close()
		if err == nil || calls.Load() != 1 {
			t.Fatalf("status %d: expected single non-retried failure, calls=%d err=%v", nonTransient, calls.Load(), err)
		}
	}
}

func TestWithRetryNeverRetriesAfterStreamDelta(t *testing.T) {
	t.Run("non_nil_onEvent_mid_stream_drop", func(t *testing.T) {
		var calls atomic.Int32
		base := &stubModelClient{
			provider: "openai",
			streamFn: func(_ context.Context, _ Request, onEvent func(StreamEvent)) (Response, error) {
				calls.Add(1)
				if onEvent != nil {
					onEvent(StreamEvent{Kind: StreamTextDelta, Text: "partial-"})
				}
				return Response{}, io.ErrUnexpectedEOF
			},
		}

		wrapped := WrapClient(base, WithRetry(RetryPolicy{
			MaxAttempts: 4,
			BaseDelay:   time.Millisecond,
			OnRetry: func(attempt int, err error, delay time.Duration) {
				t.Errorf("OnRetry must not fire after delta emitted (attempt=%d err=%v delay=%v)", attempt, err, delay)
			},
		}))

		var emitted []string
		_, err := wrapped.Stream(context.Background(), Request{Model: "gpt-4o"}, func(ev StreamEvent) {
			emitted = append(emitted, ev.Text)
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected io.ErrUnexpectedEOF, got %v", err)
		}
		if calls.Load() != 1 || len(emitted) != 1 || emitted[0] != "partial-" {
			t.Fatalf("expected exactly 1 attempt and 1 delta, calls=%d emitted=%v", calls.Load(), emitted)
		}
	})

	t.Run("nil_caller_onEvent_still_blocks_mid_stream_retry", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"hello`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// Emit one valid text delta first, then a malformed/truncated event or connection hijack.
		}))
		defer srv.Close()

		var hijackCalls atomic.Int32
		hijackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hijackCalls.Add(1)
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("ResponseWriter does not support Hijacker")
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				t.Fatalf("Hijack: %v", err)
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"tok1\"}}]}\n\n"
			_, _ = rw.WriteString("34\r\n" + chunk + "\r\n")
			_ = rw.Flush()
			// Abruptly close TCP without terminating chunked encoding so readSSE sees unexpected EOF!
			_ = conn.Close()
		}))
		defer hijackSrv.Close()

		wrapped := WrapClient(
			&OpenAIClient{APIKey: "sk-test-123456", BaseURL: hijackSrv.URL},
			WithRetry(RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond}),
		)
		if _, err := wrapped.Stream(context.Background(), Request{Model: "gpt-4o"}, nil); err == nil {
			t.Fatal("expected mid-stream unexpected EOF error")
		}
		if hijackCalls.Load() != 1 {
			t.Fatalf("expected 1 call when mid-stream delta already emitted even with nil onEvent, got %d", hijackCalls.Load())
		}
	})
}

func TestWithRetryPreStreamNetworkFailureAndContextCancel(t *testing.T) {
	// Pre-stream closed TCP server fails in client.Do before any SSE events.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := deadSrv.URL
	deadSrv.Close()

	var attempts atomic.Int32
	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}))
	defer liveSrv.Close()

	switching := &AnthropicClient{APIKey: "sk-ant-123456", BaseURL: deadURL}
	wrapped := WrapClient(switching, WithRetry(RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   2 * time.Millisecond,
		MaxDelay:    5 * time.Millisecond,
		OnRetry: func(attempt int, _ error, _ time.Duration) {
			attempts.Add(1)
			if attempt == 1 {
				switching.BaseURL = liveSrv.URL
			}
		},
	}))

	if _, err := wrapped.Stream(context.Background(), Request{Model: "claude-sonnet-4-5"}, nil); err != nil {
		t.Fatalf("expected pre-stream network error to recover on retry, got %v", err)
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 retry callback, got %d", attempts.Load())
	}

	// Context cancellation during Retry-After backoff must return promptly without a second attempt.
	ctx, cancel := context.WithCancel(context.Background())
	var cancelCalls atomic.Int32
	slowRetryClient := WrapClient(&stubModelClient{
		provider: "anthropic",
		streamFn: func(_ context.Context, _ Request, _ func(StreamEvent)) (Response, error) {
			cancelCalls.Add(1)
			return Response{}, &HTTPStatusError{
				Endpoint:   "https://api.anthropic.com/v1/messages",
				StatusCode: http.StatusTooManyRequests,
				RetryAfter: 10 * time.Second,
			}
		},
	}, WithRetry(RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   5 * time.Second,
		OnRetry: func(_ int, _ error, _ time.Duration) {
			go func() {
				time.Sleep(5 * time.Millisecond)
				cancel()
			}()
		},
	}))

	started := time.Now()
	_, err := slowRetryClient.Stream(ctx, Request{Model: "claude-sonnet-4-5"}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during backoff sleep, got %v", err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("backoff did not abort promptly on ctx.Done(): took %v", time.Since(started))
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("expected only 1 attempt before ctx cancel, got %d", cancelCalls.Load())
	}
}
