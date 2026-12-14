package app_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"smart_transcription/internal/app"
)

type repo struct {
	app.Repository
	meetings map[int64]app.Meeting
	saved    []string
}

func (r *repo) Get(_ context.Context, user, id int64) (app.Meeting, error) {
	m, ok := r.meetings[id]
	if !ok || user != 1 {
		return app.Meeting{}, app.ErrNotFound
	}
	return m, nil
}

func (r *repo) LatestCompleted(_ context.Context, user int64) (app.Meeting, error) {
	return r.Get(context.Background(), user, 2)
}

func (r *repo) SaveAnswer(_ context.Context, _, id, _ int64, question, answer string) (int64, string, error) {
	r.saved = append(r.saved, question+"="+answer)
	return id, answer, nil
}

func (r *repo) Search(context.Context, int64, string) ([]app.Meeting, error) { return nil, nil }

func (r *repo) SetReader(context.Context, int64, int64, int64, bool) error { return nil }

type llm struct {
	answer string
	err    error
	block  bool
}

func (l llm) Summarize(context.Context, string) (string, error) { return "", nil }

func (l llm) Answer(ctx context.Context, _, _ string) (string, error) {
	if l.block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return l.answer, l.err
}

func service(r *repo, client app.LLM) *app.Service {
	return app.New(r, client, slog.New(slog.NewTextHandler(io.Discard, nil)), 20*time.Millisecond)
}

func newRepo() *repo {
	return &repo{meetings: map[int64]app.Meeting{
		1: {ID: 1, Status: app.Processing},
		2: {ID: 2, Status: app.Completed, Transcript: "релиз в пятницу"},
	}}
}

func TestChat(t *testing.T) {
	ctx := context.Background()
	r := newRepo()
	id, answer, err := service(r, llm{answer: "В пятницу"}).Chat(ctx, 1, 0, 0, "когда релиз")
	if err != nil || id != 2 || answer != "В пятницу" {
		t.Fatalf("chat with latest meeting: %d %q %v", id, answer, err)
	}
	if len(r.saved) != 1 || r.saved[0] != "когда релиз=В пятницу" {
		t.Fatalf("answer was not saved: %v", r.saved)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		user    int64
		meeting int64
		client  llm
		want    error
	}{
		{"not ready", ctx, 1, 1, llm{answer: "x"}, app.ErrNotReady},
		{"foreign", ctx, 2, 2, llm{answer: "x"}, app.ErrNotFound},
		{"provider limit", ctx, 1, 2, llm{err: app.ErrProviderLimit}, app.ErrProviderLimit},
		{"provider access", ctx, 1, 2, llm{err: app.ErrProviderAccess}, app.ErrProviderAccess},
		{"transcript too long", ctx, 1, 2, llm{err: app.ErrTranscriptTooLong}, app.ErrTranscriptTooLong},
		{"timeout", ctx, 1, 2, llm{block: true}, app.ErrTimeout},
		{"canceled", canceled, 1, 2, llm{block: true}, context.Canceled},
		{"provider down", ctx, 1, 2, llm{err: errors.New("connection refused")}, app.ErrUnavailable},
		{"empty answer", ctx, 1, 2, llm{answer: "  "}, app.ErrUnavailable},
	} {
		r := newRepo()
		if _, _, err := service(r, tc.client).Chat(tc.ctx, tc.user, tc.meeting, 0, "когда релиз"); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
		if len(r.saved) != 0 {
			t.Errorf("%s: failed answer was saved", tc.name)
		}
	}
}

func TestInputValidation(t *testing.T) {
	ctx := context.Background()
	s := service(newRepo(), llm{})
	for _, file := range []app.File{{}, {Data: make([]byte, app.MaxFileSize+1)}} {
		if _, err := s.Upload(ctx, 1, 1, file); !errors.Is(err, app.ErrInvalidFile) {
			t.Errorf("upload of %d bytes: %v", len(file.Data), err)
		}
	}
	for _, query := range []string{"", "  ", "a\x00b", strings.Repeat("я", 4001)} {
		if _, err := s.Find(ctx, 1, query); !errors.Is(err, app.ErrInput) {
			t.Errorf("find %q: %v", query[:min(len(query), 8)], err)
		}
		if _, _, err := s.Chat(ctx, 1, 2, 0, query); !errors.Is(err, app.ErrInput) {
			t.Errorf("chat %q: %v", query[:min(len(query), 8)], err)
		}
	}
	if err := s.SetReader(ctx, 1, 2, 1, true); !errors.Is(err, app.ErrInput) {
		t.Errorf("share with self: %v", err)
	}
	if err := s.SetReader(ctx, 1, 2, 0, true); !errors.Is(err, app.ErrInput) {
		t.Errorf("share with nobody: %v", err)
	}
}
