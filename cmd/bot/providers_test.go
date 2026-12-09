package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"smart_transcription/internal/app"
	"smart_transcription/internal/config"
	"smart_transcription/internal/demo"
)

func TestConfiguredChatCompletions(t *testing.T) {
	var transcript = demo.Transcript
	const question = "Когда релиз?"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("incorrect request method, path or headers")
		}
		var payload struct {
			Model    string
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		if payload.Model != "example-model" || len(payload.Messages) != 2 || payload.Messages[0].Role != "system" ||
			payload.Messages[1].Role != "user" {
			t.Error("missing model, instructions or user message")
			return
		}
		if payload.Messages[1].Content == transcript {
			io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"Выжимка"}}]}`)
			return
		}
		var input struct{ Transcript, Question string }
		if json.Unmarshal([]byte(payload.Messages[1].Content), &input) != nil || input.Transcript != transcript || input.Question != question {
			t.Error("missing transcript or question")
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"В пятницу"}}]}`)
	}))
	defer server.Close()
	t.Setenv("TELEGRAM_BOT_TOKEN", "1:fixture")
	t.Setenv("DATABASE_URL", "postgres://localhost/example")
	t.Setenv("SPEECH_PROVIDER", "mock")
	t.Setenv("LLM_PROVIDER", "openai")
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1/")
	t.Setenv("OPENAI_MODEL", "example-model")
	t.Setenv("OPENAI_API_KEY", "test-key")
	cfg, err := config.Load(true)
	if err != nil {
		t.Fatal(err)
	}
	_, llm, err := providers(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if summary, err := llm.Summarize(ctx, transcript); err != nil || summary != "Выжимка" {
		t.Fatalf("summary %q, err %v", summary, err)
	}
	if answer, err := llm.Answer(ctx, transcript, question); err != nil || answer != "В пятницу" {
		t.Fatalf("answer %q, err %v", answer, err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := llm.Summarize(cancelled, transcript); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	cfg.OpenAIKey = ""
	if _, _, err := providers(cfg); err == nil {
		t.Fatal("missing API key accepted")
	}
	cfg.LLMProvider = "mock"
	if _, _, err := providers(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestReadmeMeeting(t *testing.T) {
	data, err := os.ReadFile("../../examples/meeting.txt")
	if err != nil {
		t.Fatal(err)
	}
	text, err := (demo.Speech{}).Transcribe(context.Background(), app.File{MediaType: "text/plain", Data: data})
	if err != nil || text != demo.Transcript || !strings.Contains(text, "резервное копирование") {
		t.Fatal("demo file differs from the documented release meeting")
	}
}

func TestConfiguredGigaChat(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "1:fixture")
	t.Setenv("DATABASE_URL", "postgres://localhost/example")
	t.Setenv("SPEECH_PROVIDER", "mock")
	t.Setenv("LLM_PROVIDER", "gigachat")
	t.Setenv("GIGACHAT_CREDENTIALS", "test-credentials")
	for _, key := range []string{"GIGACHAT_SCOPE", "GIGACHAT_MODEL", "GIGACHAT_CA_FILE"} {
		t.Setenv(key, "")
	}
	cfg, err := config.Load(true)
	if err != nil || cfg.GigaModel != "GigaChat" || cfg.GigaScope != "GIGACHAT_API_PERS" {
		t.Fatalf("incorrect defaults: %v", err)
	}
	if _, client, err := providers(cfg); err != nil || client == nil {
		t.Fatalf("provider: %v", err)
	}
	cfg.GigaCredentials = ""
	if _, _, err := providers(cfg); err == nil {
		t.Fatal("accepted missing credentials")
	}
}
