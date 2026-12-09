package commands

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/demo"
)

type repo struct {
	app.Repository
	registered int64
	createdFor int64
	searched   string
}

func (r *repo) Register(_ context.Context, user int64) (bool, error) {
	r.registered = user
	return true, nil
}

func (r *repo) Create(_ context.Context, user, _ int64, _ app.File) (int64, bool, error) {
	r.createdFor = user
	return 42, true, nil
}

func (r *repo) Get(_ context.Context, user, id int64) (app.Meeting, error) {
	if user != 7 || id != 42 {
		return app.Meeting{}, app.ErrNotFound
	}
	return app.Meeting{ID: id, Status: app.Completed, Transcript: demo.Transcript}, nil
}

func (r *repo) Search(_ context.Context, user int64, query string) ([]app.Meeting, error) {
	r.searched = query
	return []app.Meeting{{ID: user, Status: app.Completed}}, nil
}

func TestCommands(t *testing.T) {
	ctx := context.Background()
	r := &repo{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	woken := 0
	c := New(app.New(r, demo.LLM{}, log, time.Second), func() { woken++ })
	for _, tc := range []struct {
		command string
		user    int64
		want    string
		err     error
	}{
		{"/start", 7, "/list", nil},
		{"  /find@meeting_bot \t резервное копирование ", 7, "№7", nil},
		{"/get 42", 7, demo.Transcript, nil},
		{"/get 42", 8, "", app.ErrNotFound},
		{"/status -42", 7, "", app.ErrInput},
		{"/get", 7, "", app.ErrInput},
		{"/find  ", 7, "", app.ErrInput},
		{"/chat #42", 7, "", app.ErrInput},
		{"/chat #42 Когда релиз?", 7, "пятницу", nil},
		{"/other", 7, "Неизвестная команда", nil},
	} {
		got, err := c.Text(ctx, tc.user, tc.command)
		if !errors.Is(err, tc.err) || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got (%q, %v), want substring %q and error %v", tc.command, got, err, tc.want, tc.err)
		}
	}
	if r.registered != 7 || r.searched != "резервное копирование" {
		t.Fatalf("unexpected registration or search: %d %q", r.registered, r.searched)
	}
	if _, err := c.Upload(ctx, 8, 1, app.File{}); !errors.Is(err, app.ErrInvalidFile) || woken != 0 {
		t.Fatalf("empty upload: %v, wakes=%d", err, woken)
	}
	got, err := c.Upload(ctx, 8, 1, app.File{Name: "test.txt", Data: []byte("hello")})
	if err != nil || !strings.Contains(got, "/status 42") || r.createdFor != 8 || woken != 1 {
		t.Fatalf("upload: %q, %v, owner=%d, wakes=%d", got, err, r.createdFor, woken)
	}
}
