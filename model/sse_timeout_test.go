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

func TestSSEIdleTimeoutDefaultsAndKeepaliveDoesNotResetTimer(t *testing.T) {
	if DefaultStreamIdleTimeout != 120*time.Second {
		t.Fatalf("DefaultStreamIdleTimeout = %v, want 120s", DefaultStreamIdleTimeout)
	}
	if got := resolveStreamIdleTimeout(0); got != DefaultStreamIdleTimeout {
		t.Fatalf("resolveStreamIdleTimeout(0) = %v, want %v", got, DefaultStreamIdleTimeout)
	}
	if got := resolveStreamIdleTimeout(-1); got != 0 {
		t.Fatalf("resolveStreamIdleTimeout(-1) = %v, want 0", got)
	}

	srv := newZombieKeepaliveServer(t, 8*time.Millisecond)
	defer srv.Close()

	idleLimit := 45 * time.Millisecond
	clients := []Client{
		&AnthropicClient{APIKey: "sk-ant-test-123456", BaseURL: srv.URL, StreamIdleTimeout: idleLimit},
		&OpenAIClient{APIKey: "sk-oai-test-123456", BaseURL: srv.URL, StreamIdleTimeout: idleLimit},
		&OpenAIResponsesClient{APIKey: "sk-resp-test-123456", BaseURL: srv.URL, StreamIdleTimeout: idleLimit},
	}

	for _, c := range clients {
		started := time.Now()
		_, err := c.Stream(context.Background(), Request{Model: "test-model"}, nil)
		elapsed := time.Since(started)
		if err == nil {
			t.Fatalf("%s: expected idle timeout error on :keepalive-only stream", c.Provider())
		}
		if !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("%s: expected errors.Is(err, ErrStreamIdleTimeout), got %v", c.Provider(), err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: idle timeout must not masquerade as caller context.DeadlineExceeded: %v", c.Provider(), err)
		}
		if !strings.Contains(err.Error(), "sse stream idle timeout") {
			t.Fatalf("%s: unexpected error message %q", c.Provider(), err.Error())
		}
		if elapsed > time.Second {
			t.Fatalf("%s: took too long to abort keepalive zombie stream: %v", c.Provider(), elapsed)
		}
	}
}

func TestSSEIdleTimeoutResetsOnDataFramesAndDisablesWhenNegative(t *testing.T) {
	t.Run("active_data_frames_reset_watchdog", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				": keepalive\n\n",
				`data: {"choices":[{"delta":{"content":"step-"}}]}` + "\n\n",
				`data: {"choices":[{"delta":{"content":"by-"}}]}` + "\n\n",
				`data: {"choices":[{"delta":{"content":"step"},"finish_reason":"stop"}]}` + "\n\n",
				"data: [DONE]\n\n",
			}
			for _, chunk := range chunks {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
				_, _ = io.WriteString(w, chunk)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}))
		defer srv.Close()

		// Total stream takes ~100ms, exceeding the 65ms idle limit, while inter-data gaps are 20-40ms.
		client := &OpenAIClient{
			APIKey:            "sk-test-123456",
			BaseURL:           srv.URL,
			StreamIdleTimeout: 65 * time.Millisecond,
		}
		resp, err := client.Stream(context.Background(), Request{Model: "gpt-4o"}, nil)
		if err != nil {
			t.Fatalf("expected active stream to succeed, got %v", err)
		}
		if len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Text != "step-by-step" {
			t.Fatalf("unexpected response message: %+v", resp.Message)
		}
	})

	t.Run("negative_timeout_disables_watchdog", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(60 * time.Millisecond)
			_, _ = io.WriteString(w, "event: message_stop\ndata: {}\n\n")
		}))
		defer srv.Close()

		client := &AnthropicClient{
			APIKey:            "sk-ant-123456",
			BaseURL:           srv.URL,
			StreamIdleTimeout: -1,
		}
		if _, err := client.Stream(context.Background(), Request{Model: "claude-sonnet-4-5"}, nil); err != nil {
			t.Fatalf("expected disabled idle timeout to succeed, got %v", err)
		}
	})
}

func TestSSEIdleTimeoutWithRetryIntegration(t *testing.T) {
	t.Run("pre_first_delta_zombie_keepalive_is_retried_and_recovers", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			if attempts.Add(1) == 1 {
				streamKeepaliveUntilDone(r.Context(), w, flusher, 8*time.Millisecond)
				return
			}
			_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"recovered"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n")
		}))
		defer srv.Close()

		wrapped := WrapClient(
			&OpenAIResponsesClient{
				APIKey:            "sk-resp-123456",
				BaseURL:           srv.URL,
				StreamIdleTimeout: 40 * time.Millisecond,
			},
			WithRetry(RetryPolicy{MaxAttempts: 3, BaseDelay: 5 * time.Millisecond}),
		)

		resp, err := wrapped.Stream(context.Background(), Request{Model: "gpt-5.3-codex"}, nil)
		if err != nil {
			t.Fatalf("expected retry recovery after pre-delta keepalive hang, got %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if len(resp.Message.Blocks) != 1 || resp.Message.Blocks[0].Text != "recovered" {
			t.Fatalf("unexpected recovered response: %+v", resp.Message)
		}
	})

	t.Run("post_delta_zombie_keepalive_aborts_without_duplicate_retry", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"partial-"}}]}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			streamKeepaliveUntilDone(r.Context(), w, flusher, 8*time.Millisecond)
		}))
		defer srv.Close()

		wrapped := WrapClient(
			&OpenAIClient{
				APIKey:            "sk-oai-123456",
				BaseURL:           srv.URL,
				StreamIdleTimeout: 40 * time.Millisecond,
			},
			WithRetry(RetryPolicy{MaxAttempts: 3, BaseDelay: 5 * time.Millisecond}),
		)

		var deltas []string
		_, err := wrapped.Stream(context.Background(), Request{Model: "gpt-4o"}, func(ev StreamEvent) {
			deltas = append(deltas, ev.Text)
		})
		if !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("expected ErrStreamIdleTimeout after mid-stream stall, got %v", err)
		}
		if attempts.Load() != 1 || strings.Join(deltas, "") != "partial-" {
			t.Fatalf("expected 1 attempt with partial delta preserved, attempts=%d deltas=%v", attempts.Load(), deltas)
		}
	})

	t.Run("caller_context_cancellation_returns_context_canceled", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()

		err := readSSEBody(ctx, pr, 5*time.Second, func(sseEvent) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func newZombieKeepaliveServer(t *testing.T, interval time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		streamKeepaliveUntilDone(r.Context(), w, flusher, interval)
	}))
}

func streamKeepaliveUntilDone(ctx context.Context, w io.Writer, flusher http.Flusher, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		_, writeErr := io.WriteString(w, ": keepalive\n\n")
		if writeErr != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
