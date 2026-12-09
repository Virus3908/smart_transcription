package llm

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"smart_transcription/internal/app"
)

func TestGigaChatTokenLifecycle(t *testing.T) {
	var exchanges, calls atomic.Int32
	var revoke atomic.Bool
	var seenIDs sync.Map
	uuid4 := regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Error("unexpected method")
		}
		switch r.URL.Path {
		case "/oauth":
			id := r.Header.Get("RqUID")
			_, duplicate := seenIDs.LoadOrStore(id, true)
			if !uuid4.MatchString(id) || duplicate || r.Header.Get("Authorization") != "Basic credential" || r.PostFormValue("scope") != "GIGACHAT_API_PERS" {
				t.Error("invalid OAuth request")
			}
			n := exchanges.Add(1)
			expiry := time.Now().Add(time.Hour)
			timestamp := expiry.UnixMilli()
			if n == 2 {
				timestamp = expiry.Unix()
			}
			fmt.Fprintf(w, `{"access_token":"token-%d","expires_at":%d}`, n, timestamp)
		case "/chat/completions":
			calls.Add(1)
			auth := r.Header.Get("Authorization")
			if revoke.Load() && auth == "Bearer token-1" {
				w.WriteHeader(401)
				return
			}
			if auth != fmt.Sprintf("Bearer token-%d", exchanges.Load()) {
				t.Error("wrong bearer token")
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"готово"},"finish_reason":"stop"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, ca, 0600); err != nil {
		t.Fatal(err)
	}
	c, err := NewGigaChat("credential", "GIGACHAT_API_PERS", "GigaChat", caFile)
	if err != nil {
		t.Fatal(err)
	}
	c.endpoint, c.oauth.endpoint = server.URL+"/chat/completions", server.URL+"/oauth"
	batch := func() {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				result, err := c.Answer(context.Background(), "встреча", "когда?")
				if err != nil || result != "готово" {
					t.Errorf("answer %q, err %v", result, err)
				}
			}()
		}
		wg.Wait()
	}
	batch()
	if exchanges.Load() != 1 || calls.Load() != 8 {
		t.Fatalf("exchanges %d, chat calls %d", exchanges.Load(), calls.Load())
	}
	revoke.Store(true)
	batch()
	if exchanges.Load() != 2 {
		t.Fatalf("exchanges after 401: %d", exchanges.Load())
	}
	c.oauth.expiry = time.Now().Add(time.Second)
	if _, err := c.Summarize(context.Background(), "встреча"); err != nil || exchanges.Load() != 3 {
		t.Fatalf("refresh before expiry: %v, exchanges %d", err, exchanges.Load())
	}
}

func TestGigaChatOAuthFailure(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{403, "", app.ErrProviderAccess},
		{200, `{"access_token":"stale","expires_at":1}`, app.ErrUnavailable},
		{200, `{}`, app.ErrUnavailable},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/oauth" {
				t.Error("chat called after failed authorization")
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		c, err := NewGigaChat("credential", "GIGACHAT_API_B2B", "GigaChat", "")
		if err != nil {
			t.Fatal(err)
		}
		c.oauth.endpoint, c.endpoint = server.URL+"/oauth", server.URL+"/chat"
		_, err = c.Summarize(context.Background(), "встреча")
		server.Close()
		if !errors.Is(err, tc.want) {
			t.Fatalf("status %d: %v", tc.status, err)
		}
	}
}

func TestGigaChatRefreshWaitHonorsDeadline(t *testing.T) {
	c, err := NewGigaChat("credential", "GIGACHAT_API_CORP", "GigaChat", "")
	if err != nil {
		t.Fatal(err)
	}
	c.oauth.lock <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Summarize(ctx, "встреча"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
