package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
	"smart_transcription/internal/demo"
)

type repo struct {
	app.Repository
	created    app.File
	owner      int64
	getErr     error
	transcript string
}

func (r *repo) Register(context.Context, int64) (bool, error) { return false, nil }

func (r *repo) Create(_ context.Context, user, _ int64, file app.File) (int64, bool, error) {
	r.owner, r.created = user, file
	return 42, true, nil
}

func (r *repo) Get(_ context.Context, user, id int64) (app.Meeting, error) {
	if r.getErr != nil {
		return app.Meeting{}, r.getErr
	}
	if user != -3 || id != 42 {
		return app.Meeting{}, app.ErrNotFound
	}
	return app.Meeting{ID: id, Status: app.Completed, Transcript: r.transcript}, nil
}

func (r *repo) List(context.Context, int64, int64) ([]app.Meeting, error) {
	return []app.Meeting{{ID: 42, Status: app.Completed, Summary: "Релиз в пятницу"}}, nil
}

func setup(t *testing.T) (*repo, func(args ...string) (string, error), *strings.Builder) {
	t.Helper()
	r := &repo{transcript: demo.Transcript}
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))
	controller := commands.New(app.New(r, demo.LLM{}, log, time.Second), func() {})
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := Run(context.Background(), args, controller, time.Second, strings.NewReader(""), &out, log)
		return out.String(), err
	}
	return r, run, &logs
}

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	r, run, _ := setup(t)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no user", []string{"list"}, "использование"},
		{"no command", []string{"-user", "3"}, "использование"},
		{"bad user", []string{"-user", "-1", "list"}, "использование"},
		{"missing path", []string{"-user", "3", "load"}, "укажите путь"},
		{"missing file", []string{"-user", "3", "load", filepath.Join(t.TempDir(), "nope.mp3")}, "файл не найден"},
		{"directory", []string{"-user", "3", "load", t.TempDir()}, "а не к каталогу"},
		{"format", []string{"-user", "3", "load", write(t, "notes.pdf", "pdf")}, app.ErrFileFormat.Error()},
		{"empty", []string{"-user", "3", "load", write(t, "empty.txt", "")}, app.ErrInvalidFile.Error()},
	} {
		if _, err := run(tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}

	out, err := run("-user", "3", "load", write(t, "meeting.txt", "Анна: релиз в пятницу."))
	if err != nil || !strings.Contains(out, "Встреча №42 принята") {
		t.Fatalf("load: %q, %v", out, err)
	}
	if r.owner != -3 || r.created.Name != "meeting.txt" || r.created.MediaType != "text/plain" {
		t.Fatalf("unexpected upload for %d: %+v", r.owner, r.created)
	}
	if _, err := run("-user", "3", "load", write(t, "call.MP3", "audio")); err != nil || r.created.MediaType != "audio/*" {
		t.Fatalf("audio load: %v, %+v", err, r.created)
	}
}

func TestExportAndErrors(t *testing.T) {
	r, run, logs := setup(t)
	path := filepath.Join(t.TempDir(), "meeting.txt")
	if out, err := run("-user", "3", "export", "42", path); err != nil || !strings.Contains(out, path) {
		t.Fatalf("export: %q, %v", out, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != demo.Transcript {
		t.Fatalf("exported %q, %v", data, err)
	}
	if _, err := run("-user", "3", "export", "42", path); err == nil || !strings.Contains(err.Error(), "уже существует") {
		t.Fatalf("overwrite: %v", err)
	}
	if _, err := run("-user", "4", "get", "42"); err == nil || err.Error() != app.ErrNotFound.Error() {
		t.Fatalf("foreign meeting: %v", err)
	}
	if out, err := run("-user", "3", "frobnicate"); err != nil || !strings.Contains(out, "Неизвестная команда") {
		t.Fatalf("unknown command: %q, %v", out, err)
	}
	if logs.Len() != 0 {
		t.Fatalf("user errors were logged: %s", logs.String())
	}

	r.getErr = errors.New("dial tcp: password=secret")
	if _, err := run("-user", "3", "get", "42"); err == nil || err.Error() != app.ErrUnavailable.Error() {
		t.Fatalf("internal error: %v", err)
	}
	if !strings.Contains(logs.String(), "command failed") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("unexpected log: %s", logs.String())
	}
}

func TestCommandOutputFiltersControlCharacters(t *testing.T) {
	r, run, _ := setup(t)
	r.transcript = "Первая\x1b строка\r\n\tВторая\x07 строка\u009b"
	want := "Первая строка\n\tВторая строка"
	out, err := run("-user", "3", "get", "42")
	if err != nil || !strings.Contains(out, want) || strings.ContainsAny(out, "\x1b\r\x07\u009b") {
		t.Fatalf("get: %q, %v", out, err)
	}

	path := filepath.Join(t.TempDir(), "meeting.txt")
	if _, err := run("-user", "3", "export", "42", path); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != r.transcript {
		t.Fatalf("exported %q, %v", data, err)
	}
}

func TestMenu(t *testing.T) {
	r := &repo{transcript: demo.Transcript}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	controller := commands.New(app.New(r, demo.LLM{}, log, time.Second), func() {})
	var out strings.Builder
	in := strings.NewReader("2\n4\n42\n4\n7\nx\n0\n")
	if err := Run(context.Background(), []string{"-user", "3", "tui"}, controller, time.Second, in, &out, log); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Список встреч", "Релиз в пятницу", demo.Transcript, app.ErrNotFound.Error()} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("menu output lacks %q", want)
		}
	}

	if err := Run(context.Background(), []string{"-user", "3", "tui"}, controller, time.Second, strings.NewReader("2\n"), io.Discard, log); err != nil {
		t.Fatalf("closed input: %v", err)
	}
}
