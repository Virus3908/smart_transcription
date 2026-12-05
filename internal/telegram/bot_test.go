package telegram

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"smart_transcription/internal/app"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type fakeHandler struct {
	t       *testing.T
	uploads int
	texts   int
}

func (h *fakeHandler) Text(_ context.Context, user int64, text string) (string, error) {
	h.texts++
	if user != 123 || text != "/start" {
		h.t.Fatalf("unexpected text: %d %q", user, text)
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
