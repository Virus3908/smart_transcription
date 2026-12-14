package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type fakeHandler struct {
	t       *testing.T
	uploads int
	texts   int
}

type textHandler func(context.Context, int64, string) (string, error)

func (h textHandler) Text(ctx context.Context, user, _ int64, text string) (string, error) {
	return h(ctx, user, text)
}

func (h textHandler) Upload(context.Context, int64, int64, app.File) (string, error) {
	panic("unexpected upload")
}

func telegramResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestPollingReadinessFollowsResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bot := New("1:fixture", nil, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second)
	responses := []struct {
		ready  bool
		status int
		body   string
	}{
		{false, http.StatusOK, `{"ok":true,"result":[]}`},
		{true, http.StatusTooManyRequests, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`},
		{false, http.StatusOK, `{"ok":true,"result":[]}`},
		{true, http.StatusConflict, `{"ok":false,"error_code":409}`},
	}
	next := 0
	bot.api.http.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		response := responses[next]
		if bot.PollingReady() != response.ready {
			t.Errorf("before poll %d, readiness = %t, want %t", next+1, bot.PollingReady(), response.ready)
		}
		next++
		return telegramResponse(response.status, response.body), nil
	})
	var err *apiError
	if runErr := bot.Run(ctx); !errors.As(runErr, &err) || err.code != http.StatusConflict {
		t.Fatalf("Run returned %v, want the polling conflict", runErr)
	}
	if bot.PollingReady() {
		t.Fatal("bot remained ready after polling stopped")
	}
}

func TestRateLimitedReplyRetriesBeforeConfirmation(t *testing.T) {
	for _, response := range []struct{ method, text string }{
		{"sendMessage", "Встреча №42 принята"},
		{"sendDocument", strings.Repeat("я", 4200)},
	} {
		t.Run(response.method, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			var commands, attempts int
			var first time.Time
			var delivered atomic.Bool
			bot := New("1:fixture", textHandler(func(context.Context, int64, string) (string, error) {
				commands++
				return response.text, nil
			}), slog.New(slog.NewTextHandler(io.Discard, nil)), 4*time.Second)
			bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/bot1:fixture/getUpdates":
					var params struct{ Offset int }
					if err := json.NewDecoder(req.Body).Decode(&params); err != nil {
						return nil, err
					}
					if params.Offset == 0 {
						return telegramResponse(200, `{"ok":true,"result":[{"update_id":10,"message":{"text":"question","from":{"id":1},"chat":{"id":1,"type":"private"}}}]}`), nil
					}
					if params.Offset != 11 || !delivered.Load() {
						t.Error("update confirmed before delivery")
					}
					cancel()
					return nil, context.Canceled
				case "/bot1:fixture/" + response.method:
					body, err := io.ReadAll(req.Body)
					if err != nil || !strings.Contains(string(body), response.text) {
						t.Error("incorrect reply contents")
					}
					attempts++
					if attempts == 1 {
						first = time.Now()
						return telegramResponse(429, `{"ok":false,"error_code":429,"parameters":{"retry_after":2}}`), nil
					}
					if time.Since(first) < 2*time.Second {
						t.Error("retried before retry_after elapsed")
					}
					delivered.Store(true)
					return telegramResponse(200, `{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected request")
				}
			})
			if err := bot.Run(ctx); err != nil || ctx.Err() != context.Canceled || commands != 1 || attempts != 2 || !delivered.Load() {
				t.Fatalf("run=%v context=%v commands=%d attempts=%d delivered=%t", err, ctx.Err(), commands, attempts, delivered.Load())
			}
		})
	}
}

func TestReplyRetryLimits(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statuses   []int
		retryAfter int
		timeout    time.Duration
	}{
		{"network and server recovery", []int{0, http.StatusInternalServerError, http.StatusOK}, 0, 3 * time.Second},
		{"server retry limit", []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}, 0, 3 * time.Second},
		{"rate limit retry limit", []int{http.StatusTooManyRequests, http.StatusTooManyRequests, http.StatusTooManyRequests}, 1, 4 * time.Second},
		{"rate limit beyond deadline", []int{http.StatusTooManyRequests}, 3600, time.Second},
		{"permanent error", []int{http.StatusBadRequest}, 0, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			commands, attempts := 0, 0
			bot := New("1:fixture", textHandler(func(context.Context, int64, string) (string, error) {
				commands++
				return "Готовый ответ", nil
			}), slog.New(slog.NewTextHandler(io.Discard, nil)), tc.timeout)
			var deadline time.Time
			bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
				if attempts >= len(tc.statuses) {
					t.Fatal("unexpected reply retry")
				}
				var msg struct{ Text string }
				if err := json.NewDecoder(req.Body).Decode(&msg); err != nil || msg.Text != "Готовый ответ" {
					t.Fatalf("reply = %q, err = %v", msg.Text, err)
				}
				if current, ok := req.Context().Deadline(); !ok || attempts > 0 && !current.Equal(deadline) {
					t.Fatal("reply attempts must share one deadline")
				} else {
					deadline = current
				}
				status := tc.statuses[attempts]
				attempts++
				switch status {
				case 0:
					return nil, io.ErrUnexpectedEOF
				case http.StatusOK:
					return telegramResponse(status, `{"ok":true,"result":{}}`), nil
				default:
					body, err := json.Marshal(map[string]any{
						"ok": false, "error_code": status, "parameters": map[string]int{"retry_after": tc.retryAfter},
					})
					if err != nil {
						t.Fatal(err)
					}
					return telegramResponse(status, string(body)), nil
				}
			})
			var m message
			if err := json.Unmarshal([]byte(`{"message_id":8,"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"/chat вопрос"}`), &m); err != nil {
				t.Fatal(err)
			}
			bot.handle(context.Background(), &m)
			if commands != 1 || attempts != len(tc.statuses) {
				t.Fatalf("got %d command executions and %d attempts, want 1 and %d", commands, attempts, len(tc.statuses))
			}
		})
	}
}

func TestPollingProcessesChatsInParallelAndConfirmsCompletedBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	chatStarted := make(chan int64, 6)
	release := make(chan struct{}, 6)
	firstReplyDone := make(chan struct{})
	var replies atomic.Int32
	polls := 0
	bot := New("1:fixture", textHandler(func(ctx context.Context, user int64, text string) (string, error) {
		if text == "second" {
			select {
			case <-firstReplyDone:
			default:
				t.Error("second message started before the first reply finished")
			}
		} else {
			chatStarted <- user
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return text, nil
	}), slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second)
	bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/bot1:fixture/getUpdates":
			polls++
			var params struct{ Offset, Limit int }
			if err := json.NewDecoder(req.Body).Decode(&params); err != nil {
				return nil, err
			}
			if params.Limit != pollBatchSize {
				t.Errorf("poll limit = %d, want %d", params.Limit, pollBatchSize)
			}
			if polls == 1 && params.Offset != 0 {
				t.Errorf("initial poll offset = %d, want 0", params.Offset)
			}
			if params.Offset < 32 {
				return telegramResponse(http.StatusOK, `{"ok":true,"result":[
					{"update_id":13,"message":{"text":"second","from":{"id":1},"chat":{"id":1,"type":"private"}}},
					{"update_id":10,"message":{"text":"first","from":{"id":1},"chat":{"id":1,"type":"private"}}},
					{"update_id":11,"message":{"text":"other","from":{"id":2},"chat":{"id":2,"type":"private"}}},
					{"update_id":15,"message":{"text":"other","from":{"id":3},"chat":{"id":3,"type":"private"}}},
					{"update_id":20,"message":{"text":"other","from":{"id":4},"chat":{"id":4,"type":"private"}}},
					{"update_id":25,"message":{"text":"other","from":{"id":5},"chat":{"id":5,"type":"private"}}},
					{"update_id":31}
				]}`), nil
			}
			if params.Offset != 32 || replies.Load() != 6 {
				t.Errorf("poll offset = %d with %d replies, want offset 32 after 6 replies", params.Offset, replies.Load())
			}
			return telegramResponse(http.StatusUnauthorized, `{"ok":false,"error_code":401}`), nil
		case "/bot1:fixture/sendMessage":
			var reply struct{ Text string }
			if err := json.NewDecoder(req.Body).Decode(&reply); err != nil {
				return nil, err
			}
			replies.Add(1)
			if reply.Text == "first" {
				close(firstReplyDone)
			}
			return telegramResponse(http.StatusOK, `{"ok":true,"result":{}}`), nil
		default:
			return nil, errors.New("unexpected Telegram request")
		}
	})
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx) }()
	for range parallelChats {
		select {
		case <-chatStarted:
		case <-ctx.Done():
			t.Fatal("different chats did not start concurrently")
		}
	}
	select {
	case user := <-chatStarted:
		t.Errorf("chat %d started while all workers were busy", user)
	default:
	}
	for range 5 {
		release <- struct{}{}
	}
	select {
	case err := <-done:
		var apiErr *apiError
		if !errors.As(err, &apiErr) || apiErr.code != http.StatusUnauthorized {
			t.Fatalf("Run returned %v, want the fatal polling error", err)
		}
	case <-ctx.Done():
		t.Fatal("batch did not finish")
	}
}

func TestPollingCancellationWaitsForActiveHandlerAndLeavesQueueUnconfirmed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{}, 1)
	defer close(release)
	defer cancel()
	bot := New("1:fixture", textHandler(func(ctx context.Context, _ int64, text string) (string, error) {
		if text == "queued" {
			t.Error("queued message started during shutdown")
			return "", nil
		}
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return "", ctx.Err()
	}), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Minute)
	bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		var params struct{ Offset int64 }
		if req.URL.Path != "/bot1:fixture/getUpdates" || json.NewDecoder(req.Body).Decode(&params) != nil || params.Offset != 0 {
			t.Errorf("unexpected Telegram request during shutdown: %s", req.URL.Path)
			return telegramResponse(http.StatusUnauthorized, `{"ok":false,"error_code":401}`), nil
		}
		return telegramResponse(http.StatusOK, `{"ok":true,"result":[
			{"update_id":10,"message":{"text":"active","from":{"id":1},"chat":{"id":1,"type":"private"}}},
			{"update_id":11,"message":{"text":"queued","from":{"id":1},"chat":{"id":1,"type":"private"}}}
		]}`), nil
	})
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx) }()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	select {
	case <-started:
	case <-timeout.C:
		t.Fatal("handler did not start")
	}
	cancel()
	select {
	case <-cancelled:
	case <-timeout.C:
		t.Fatal("cancellation did not reach the handler")
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned before the handler finished: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	release <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v during cancellation", err)
		}
	case <-timeout.C:
		t.Fatal("Run did not stop after the handler finished")
	}
}

type uploadAndTextHandler struct {
	textHandler
	upload func(context.Context) (string, error)
}

func (h uploadAndTextHandler) Upload(ctx context.Context, _, _ int64, _ app.File) (string, error) {
	return h.upload(ctx)
}

func TestPollingHandlesLaterChatWhileUploadRemainsUnconfirmed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	uploadStarted := make(chan struct{})
	releaseUpload := make(chan struct{})
	statusReplied := make(chan struct{})
	polledAgain := make(chan struct{})
	var uploads, statuses, replies atomic.Int32
	h := uploadAndTextHandler{
		upload: func(ctx context.Context) (string, error) {
			if uploads.Add(1) == 1 {
				close(uploadStarted)
			}
			select {
			case <-releaseUpload:
				return "uploaded", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		textHandler: func(_ context.Context, user int64, text string) (string, error) {
			if statuses.Add(1) != 1 || user != 2 || text != "/status 7" {
				t.Errorf("unexpected status dispatch: %d %q", user, text)
			}
			return "status", nil
		},
	}
	bot := New("1:fixture", h, slog.New(slog.NewTextHandler(io.Discard, nil)), 5*time.Second)
	polls := 0
	bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/bot1:fixture/getUpdates":
			var params struct{ Offset, Timeout int }
			if err := json.NewDecoder(req.Body).Decode(&params); err != nil {
				return nil, err
			}
			if params.Timeout != 25 {
				t.Errorf("poll timeout = %d, want 25", params.Timeout)
			}
			polls++
			status := `{"update_id":30,"message":{"text":"/status 7","from":{"id":2},"chat":{"id":2,"type":"private"}}}`
			switch params.Offset {
			case 0:
				upload := `{"update_id":10,"message":{"document":{"file_id":"demo","file_name":"demo.txt"},"from":{"id":1},"chat":{"id":1,"type":"private"}}}`
				if polls == 1 {
					return telegramResponse(http.StatusOK, `{"ok":true,"result":[`+upload+`]}`), nil
				}
				if polls == 3 {
					close(polledAgain)
				}
				return telegramResponse(http.StatusOK, `{"ok":true,"result":[`+upload+`,`+status+`]}`), nil
			case 11:
				select {
				case <-releaseUpload:
				default:
					t.Error("upload confirmed before it was released")
				}
				return telegramResponse(http.StatusOK, `{"ok":true,"result":[`+status+`]}`), nil
			case 31:
				if replies.Load() != 2 {
					t.Errorf("updates confirmed with %d replies, want 2", replies.Load())
				}
			default:
				t.Errorf("unexpected poll offset %d", params.Offset)
			}
			return telegramResponse(http.StatusUnauthorized, `{"ok":false,"error_code":401}`), nil
		case "/bot1:fixture/getFile":
			return telegramResponse(http.StatusOK, `{"ok":true,"result":{"file_path":"demo.txt"}}`), nil
		case "/file/bot1:fixture/demo.txt":
			return telegramResponse(http.StatusOK, "meeting text"), nil
		case "/bot1:fixture/sendMessage":
			var response struct{ Text string }
			if err := json.NewDecoder(req.Body).Decode(&response); err != nil {
				return nil, err
			}
			replies.Add(1)
			if response.Text == "status" && statuses.Load() == 1 {
				close(statusReplied)
			}
			return telegramResponse(http.StatusOK, `{"ok":true,"result":{}}`), nil
		default:
			return nil, errors.New("unexpected Telegram request")
		}
	})
	done := make(chan error, 1)
	go func() { done <- bot.Run(ctx) }()
	for _, event := range []struct {
		ready <-chan struct{}
		name  string
	}{
		{uploadStarted, "upload start"},
		{statusReplied, "status reply while upload is blocked"},
		{polledAgain, "further poll without confirming the unfinished upload"},
	} {
		select {
		case <-event.ready:
		case err := <-done:
			t.Fatalf("polling stopped before %s: %v", event.name, err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", event.name)
		}
	}
	close(releaseUpload)
	select {
	case err := <-done:
		var apiErr *apiError
		if !errors.As(err, &apiErr) || apiErr.code != http.StatusUnauthorized {
			t.Fatalf("Run returned %v, want the fatal polling error", err)
		}
	case <-ctx.Done():
		t.Fatal("completed upload and status were not confirmed")
	}
	if uploads.Load() != 1 || statuses.Load() != 1 {
		t.Fatalf("duplicate dispatches: %d uploads, %d status calls", uploads.Load(), statuses.Load())
	}
}

func (h *fakeHandler) Text(_ context.Context, user, message int64, text string) (string, error) {
	h.texts++
	if user != 123 || message != 8 || text != "/start" {
		h.t.Fatalf("unexpected text: %d %d %q", user, message, text)
	}
	return "Готово", nil
}

func (h *fakeHandler) Upload(_ context.Context, user, message int64, file app.File) (string, error) {
	h.uploads++
	if user != 123 || message != 9 || file.Name != "demo.txt" || file.MediaType != "text/plain" || string(file.Data) != "Текст встречи" {
		h.t.Fatalf("unexpected upload: %d %d %+v", user, message, file)
	}
	return "Встреча №1 принята", nil
}

func TestSetMenu(t *testing.T) {
	var logs strings.Builder
	bot := New("1:fixture", &fakeHandler{t: t}, slog.New(slog.NewTextHandler(&logs, nil)), time.Second)
	var sent struct{ Commands []commands.MenuCommand }
	status := http.StatusOK
	bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/bot1:fixture/setMyCommands" || json.NewDecoder(req.Body).Decode(&sent) != nil {
			t.Errorf("unexpected menu request %s", req.URL.Path)
		}
		body := `{"ok":true,"result":true}`
		if status != http.StatusOK {
			body = `{"ok":false,"error_code":400}`
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	bot.SetMenu(context.Background())
	if len(sent.Commands) != len(commands.Menu) || sent.Commands[0] != commands.Menu[0] || logs.Len() != 0 {
		t.Fatalf("menu %+v, logs %q", sent.Commands, logs.String())
	}
	status = http.StatusBadRequest
	bot.SetMenu(context.Background())
	if !strings.Contains(logs.String(), "telegram menu not updated") {
		t.Fatalf("menu failure not logged: %q", logs.String())
	}
}

func TestTelegramMessageAndFile(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &fakeHandler{t: t}
	bot := New("1:fixture", h, log, time.Second)
	var paths []string
	bot.api.http.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.Method+" "+req.URL.EscapedPath())
		var body string
		switch req.URL.Path {
		case "/bot1:fixture/getFile":
			data, _ := io.ReadAll(req.Body)
			if req.Method != "POST" || !strings.Contains(string(data), "document-id") {
				t.Fatalf("invalid getFile: %s %s", req.Method, data)
			}
			body = `{"ok":true,"result":{"file_path":"documents/meeting 1.txt"}}`
		case "/file/bot1:fixture/documents/meeting 1.txt":
			body = "Текст встречи"
		case "/bot1:fixture/sendMessage":
			data, _ := io.ReadAll(req.Body)
			if !strings.Contains(string(data), `"chat_id":123`) {
				t.Fatalf("reply sent to wrong chat: %s", data)
			}
			body = `{"ok":true,"result":{}}`
		default:
			t.Fatalf("unexpected Telegram request: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for _, raw := range []string{
		`{"message_id":8,"from":{"id":123},"chat":{"id":123,"type":"private"},"text":"/start"}`,
		`{"message_id":9,"from":{"id":123},"chat":{"id":123,"type":"private"},"document":{"file_id":"document-id","file_name":"demo.txt"}}`,
		`{"message_id":10,"from":{"id":123},"chat":{"id":234,"type":"group"},"text":"/start"}`,
	} {
		var m message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		bot.handle(context.Background(), &m)
	}
	if h.texts != 1 || h.uploads != 1 || len(paths) != 4 || paths[2] != "GET /file/bot1:fixture/documents/meeting%201.txt" {
		t.Fatalf("Telegram handling: %d text, %d uploads, %v", h.texts, h.uploads, paths)
	}
}
