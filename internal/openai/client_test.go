package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"smart_transcription/internal/app"
)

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
			c, err := New(server.URL+"/v1", "model", "test-key")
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
