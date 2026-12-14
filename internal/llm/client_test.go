package llm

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

	"smart_transcription/internal/app"
)

func TestTranscriptLengthLimit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer server.Close()
	client, err := NewOpenAI(server.URL, "model", "key")
	if err != nil {
		t.Fatal(err)
	}

	atLimit := strings.Repeat("я", maxTranscriptRunes)
	for _, tc := range []struct {
		name string
		call func(context.Context, string) (string, error)
	}{
		{"summarize", client.Summarize},
		{"answer", func(ctx context.Context, text string) (string, error) {
			return client.Answer(ctx, text, "Вопрос?")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			if _, err := tc.call(context.Background(), atLimit+"я"); !errors.Is(err, app.ErrTranscriptTooLong) {
				t.Fatalf("oversized transcript: got %v, want %v", err, app.ErrTranscriptTooLong)
			}
			if calls.Load() != before {
				t.Fatal("oversized transcript reached the provider")
			}
			if result, err := tc.call(context.Background(), atLimit); err != nil || result != "ok" || calls.Load() != before+1 {
				t.Fatalf("transcript at limit: result %q, err %v, calls %d", result, err, calls.Load()-before)
			}
		})
	}
}

func TestProviderErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"unauthorized", 401, "private provider detail", app.ErrProviderAccess},
		{"forbidden", 403, "private provider detail", app.ErrProviderAccess},
		{"quota", 429, "private provider detail", app.ErrProviderLimit},
		{"server error", 503, "private provider detail", nil},
		{"invalid JSON", 200, "{", nil},
		{"no choices", 200, `{"choices":[]}`, nil},
		{"empty content", 200, `{"choices":[{"message":{"content":" "}}]}`, nil},
		{"incomplete", 200, `{"choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c, err := NewOpenAI(server.URL+"/v1", "model", "test-key")
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Summarize(context.Background(), "meeting")
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private provider detail") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statuses   []int
		retryAfter string
		want       error
	}{
		{"recovered", []int{429, 429, 200}, "", nil},
		{"exhausted", []int{429, 429, 429}, "", app.ErrProviderLimit},
		{"internal server error", []int{500}, "", app.ErrUnavailable},
		{"bad gateway", []int{502}, "", app.ErrUnavailable},
		{"service unavailable", []int{503}, "", app.ErrUnavailable},
		{"gateway timeout", []int{504}, "", app.ErrUnavailable},
		{"retry later", []int{429}, "30", app.ErrProviderLimit},
		{"payment", []int{402}, "", app.ErrProviderLimit},
		{"credentials", []int{401}, "", app.ErrProviderAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1))
				if n > len(tc.statuses) {
					t.Error("extra request")
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(tc.statuses[n-1])
				io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
			}))
			defer server.Close()
			c, err := NewOpenAI(server.URL, "model", "key")
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.Summarize(context.Background(), "text")
			if !errors.Is(err, tc.want) || (err == nil && result != "ok") || int(calls.Load()) != len(tc.statuses) {
				t.Fatalf("result %q, err %v, calls %d", result, err, calls.Load())
			}
		})
	}
}

func TestCancelDuringRetry(t *testing.T) {
	received := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		received <- struct{}{}
	}))
	defer server.Close()
	c, err := NewOpenAI(server.URL, "model", "key")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.Summarize(ctx, "text"); done <- err }()
	<-received
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("request ignored cancellation")
	}
}
