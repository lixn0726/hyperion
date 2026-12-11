package model

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestResolveFirstByteTimeout(t *testing.T) {
	if got := resolveFirstByteTimeout(0); got != DefaultFirstByteTimeout {
		t.Fatalf("resolveFirstByteTimeout(0) = %v, want %v", got, DefaultFirstByteTimeout)
	}
	if got := resolveFirstByteTimeout(-time.Second); got != 0 {
		t.Fatalf("resolveFirstByteTimeout(-1s) = %v, want 0", got)
	}
	if got := resolveFirstByteTimeout(25 * time.Millisecond); got != 25*time.Millisecond {
		t.Fatalf("resolveFirstByteTimeout(25ms) = %v", got)
	}
}

func TestFirstByteTimeoutDuringHeadersIsRetryable(t *testing.T) {
	var calls atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")),
			Header:     make(http.Header),
		}, nil
	})
	client := &OpenAIClient{
		BaseURL:           "http://model.test/v1",
		HTTPClient:        &http.Client{Transport: transport},
		FirstByteTimeout:  15 * time.Millisecond,
		StreamIdleTimeout: -1,
	}
	retrying := WithRetry(RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond})(client)
	var retries []StreamRetryInfo
	resp, err := retrying.Stream(context.Background(), Request{Model: "test"}, func(ev StreamEvent) {
		if ev.Kind == StreamRetry && ev.Retry != nil {
			retries = append(retries, *ev.Retry)
		}
	})
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	if got := resp.Message.Blocks[0].Text; got != "ok" {
		t.Fatalf("response text = %q, want ok", got)
	}
	if calls.Load() != 2 || len(retries) != 1 {
		t.Fatalf("calls=%d retries=%d, want 2 and 1", calls.Load(), len(retries))
	}
	if !errors.Is(&streamTransportError{cause: ErrFirstByteTimeout}, ErrFirstByteTimeout) {
		t.Fatal("ErrFirstByteTimeout should be unwrap-compatible")
	}
	if retries[0].Reason == "" || retries[0].Attempt != 1 || retries[0].MaxAttempts != 2 {
		t.Fatalf("unexpected retry info: %+v", retries[0])
	}
}

func TestKeepaliveCommentsDoNotSatisfyFirstByteTimeout(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	go func() {
		_, _ = writer.Write([]byte(": keepalive\n"))
		<-time.After(200 * time.Millisecond)
	}()
	client := &OpenAIClient{
		BaseURL: "http://model.test/v1",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
		})},
		FirstByteTimeout:  20 * time.Millisecond,
		StreamIdleTimeout: -1,
	}
	_, err := client.Stream(context.Background(), Request{Model: "test"}, nil)
	if !errors.Is(err, ErrFirstByteTimeout) {
		t.Fatalf("expected ErrFirstByteTimeout, got %v", err)
	}
}

func TestFirstByteTimeoutStopsAfterFirstFrameAndIdleTakesOver(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	go func() {
		_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n"))
		<-time.After(200 * time.Millisecond)
	}()
	client := &OpenAIClient{
		BaseURL: "http://model.test/v1",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
		})},
		FirstByteTimeout:  15 * time.Millisecond,
		StreamIdleTimeout: 25 * time.Millisecond,
	}
	_, err := client.Stream(context.Background(), Request{Model: "test"}, nil)
	if !errors.Is(err, ErrStreamIdleTimeout) {
		t.Fatalf("expected ErrStreamIdleTimeout after first frame, got %v", err)
	}
}

func TestNegativeFirstByteTimeoutLeavesIdleTimeoutEnabled(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	go func() {
		_, _ = writer.Write([]byte(": keepalive\n"))
		<-time.After(200 * time.Millisecond)
	}()
	client := &OpenAIClient{
		BaseURL: "http://model.test/v1",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
		})},
		FirstByteTimeout:  -1,
		StreamIdleTimeout: 20 * time.Millisecond,
	}
	_, err := client.Stream(context.Background(), Request{Model: "test"}, nil)
	if !errors.Is(err, ErrStreamIdleTimeout) {
		t.Fatalf("expected ErrStreamIdleTimeout with TTFT disabled, got %v", err)
	}
}

func TestRetryNotificationsDoNotPoisonSubsequentRetries(t *testing.T) {
	var calls atomic.Int32
	client := &scriptedRetryClient{stream: func(_ context.Context, _ Request, _ func(StreamEvent)) (Response, error) {
		if calls.Add(1) < 3 {
			return Response{}, &streamTransportError{msg: "upstream sk-test-secret failed", cause: io.ErrUnexpectedEOF}
		}
		return Response{Message: Message{Role: RoleAssistant, Blocks: []Block{{Kind: BlockText, Text: "ok"}}}}, nil
	}}
	retrying := WithRetry(RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond})(client)
	var events []StreamEvent
	_, err := retrying.Stream(context.Background(), Request{}, func(ev StreamEvent) { events = append(events, ev) })
	if err != nil {
		t.Fatalf("Stream returned error: %v", err)
	}
	var retries []StreamRetryInfo
	for _, ev := range events {
		if ev.Kind == StreamRetry && ev.Retry != nil {
			retries = append(retries, *ev.Retry)
		}
	}
	if len(retries) != 2 || retries[0].Attempt != 1 || retries[1].Attempt != 2 {
		t.Fatalf("retry events = %+v, want attempts 1 and 2", retries)
	}
	if strings.Contains(retries[0].Reason, "sk-test-secret") {
		t.Fatalf("retry reason leaked secret: %q", retries[0].Reason)
	}
}

type scriptedRetryClient struct {
	stream func(context.Context, Request, func(StreamEvent)) (Response, error)
}

func (c *scriptedRetryClient) Provider() string { return "test" }
func (c *scriptedRetryClient) Stream(ctx context.Context, req Request, onEvent func(StreamEvent)) (Response, error) {
	return c.stream(ctx, req, onEvent)
}
