package commands

import (
	"context"
	"errors"
	"fmt"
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

func (r *repo) SaveAnswer(context.Context, int64, int64, string, string) error { return nil }

type extraRepo struct {
	repo
	deleted, reader, before int64
	granted                 bool
}

func (r *extraRepo) Delete(_ context.Context, user, id int64) error {
	if user != 7 || id != 42 {
		return app.ErrNotFound
	}
	r.deleted = id
	return nil
}

func (r *extraRepo) SetReader(_ context.Context, _, _, reader int64, grant bool) error {
	r.reader, r.granted = reader, grant
	return nil
}

func (r *extraRepo) History(_ context.Context, _, id, before int64) ([]app.Exchange, error) {
	if id != 42 {
		return nil, app.ErrNotFound
	}
	r.before = before
	items := make([]app.Exchange, app.HistoryPageSize+1)
	for i := range items {
		items[i] = app.Exchange{ID: int64(100 - i), Question: fmt.Sprintf("вопрос %d", i), Answer: "ответ"}
	}
	return items, nil
}

func (r *extraRepo) Metrics(context.Context, int64) (app.Metrics, error) {
	return app.Metrics{ByStatus: map[app.Status]int64{app.Completed: 3, app.Failed: 1}, Failures: 2, MeanSeconds: 1.5}, nil
}

func (r *extraRepo) Ping(context.Context) error { return nil }

func (r *extraRepo) Retry(_ context.Context, _, id int64) error {
	if id != 42 {
		return app.ErrNotFound
	}
	return nil
}

func TestExtraCommands(t *testing.T) {
	ctx := context.Background()
	r := &extraRepo{}
	woken := 0
	c := New(app.New(r, demo.LLM{}, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second), func() { woken++ })
	run := func(user int64, command, want string, wantErr error) {
		t.Helper()
		got, err := c.Text(ctx, user, command)
		if !errors.Is(err, wantErr) || !strings.Contains(got, want) {
			t.Fatalf("%s: got (%q, %v), want substring %q and error %v", command, got, err, want, wantErr)
		}
	}

	run(7, "/delete 42", "удалена", nil)
	run(8, "/delete 42", "", app.ErrNotFound)
	if r.deleted != 42 {
		t.Fatalf("deleted %d", r.deleted)
	}

	run(7, "/share 42 cli:5", "предоставлен", nil)
	if r.reader != -5 || !r.granted {
		t.Fatalf("share stored reader %d granted %t", r.reader, r.granted)
	}
	run(7, "/unshare 42 tg:9", "отозван", nil)
	if r.reader != 9 || r.granted {
		t.Fatalf("unshare stored reader %d granted %t", r.reader, r.granted)
	}
	run(7, "/share 42 vk:1", "", app.ErrInput)
	run(7, "/share 42 tg:7", "", app.ErrInput)
	run(7, "/share 42", "", app.ErrInput)

	run(7, "/history 42", "Следующая страница /history 42 96", nil)
	run(7, "/history 42 96", "вопрос 0", nil)
	if r.before != 96 {
		t.Fatalf("history cursor %d", r.before)
	}
	run(7, "/history 43", "", app.ErrNotFound)
	run(7, "/history x", "", app.ErrInput)

	run(7, "/metrics", "completed — 3", nil)
	run(7, "/metrics", "Неудачных попыток — 2", nil)
	run(7, "/health", "PostgreSQL доступна", nil)
	run(7, "/whoami", "tg:7", nil)
	run(-3, "/whoami", "cli:3", nil)

	run(7, "/retry 42", "снова в очереди", nil)
	if woken != 1 {
		t.Fatalf("retry woke workers %d times", woken)
	}
	run(7, "/retry 43", "", app.ErrNotFound)
	if woken != 1 {
		t.Fatal("failed retry woke workers")
	}

	got, err := c.Text(ctx, 7, "/export 42")
	if err != nil || got != demo.Transcript {
		t.Fatalf("export: %q, %v", got, err)
	}
}

type sqlStateError struct{ text string }

func (e sqlStateError) Error() string    { return e.text }
func (e sqlStateError) SQLState() string { return "08006" }

func TestErrorMessage(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: укажите ID", app.ErrInput), "проверьте аргументы команды: укажите ID"},
		{fmt.Errorf("query: %w", app.ErrNotFound), app.ErrNotFound.Error()},
		{fmt.Errorf("llm: %w", app.ErrProviderLimit), app.ErrProviderLimit.Error()},
		{app.ErrFileFormat, app.ErrFileFormat.Error()},
		{context.DeadlineExceeded, app.ErrTimeout.Error()},
		{fmt.Errorf("call: %w", context.Canceled), app.ErrCanceled.Error()},
		{errors.New("password=secret"), app.ErrUnavailable.Error()},
	} {
		if got := ErrorMessage(tc.err); got != tc.want {
			t.Errorf("ErrorMessage(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}

	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))
	LogHidden(log, app.ErrNotFound)
	if logs.Len() != 0 {
		t.Fatalf("logged an error shown to the user: %s", logs.String())
	}
	LogHidden(log, fmt.Errorf("list: %w", sqlStateError{"password=secret"}))
	if !strings.Contains(logs.String(), "sqlstate=08006") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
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
