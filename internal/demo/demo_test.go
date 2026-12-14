package demo

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"smart_transcription/internal/app"
)

func TestFixturesAndCancellation(t *testing.T) {
	ctx := context.Background()
	speech := Speech{}
	text, err := speech.Transcribe(ctx, app.File{MediaType: "audio/ogg", Data: []byte("fixture")})
	if err != nil || text != Transcript {
		t.Fatalf("audio fixture: %q %v", text, err)
	}
	llm := LLM{}
	summary, err := llm.Summarize(ctx, text)
	if err != nil || !strings.Contains(summary, "резервное копирование") {
		t.Fatalf("summary: %q %v", summary, err)
	}

	file := app.File{MediaType: "text/plain", Data: []byte("\uFEFFПриветствие.\nБюджет согласован.")}
	text, err = speech.Transcribe(ctx, file)
	if err != nil || text != "Приветствие.\nБюджет согласован." {
		t.Fatalf("text fixture: %q %v", text, err)
	}
	answer, err := llm.Answer(ctx, text, "Какой бюджет?")
	if err != nil || !strings.Contains(answer, "Бюджет согласован") {
		t.Fatalf("answer: %q %v", answer, err)
	}
	file.Data = []byte("DEMO_FAIL")
	if _, err := speech.Transcribe(ctx, file); err == nil {
		t.Fatal("expected fixture failure")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := (Speech{Delay: time.Second}).Transcribe(canceled, file); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled speech: %v", err)
	}
	if _, err := llm.Answer(canceled, Transcript, "Когда релиз?"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled answer: %v", err)
	}
}
