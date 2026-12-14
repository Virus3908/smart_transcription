package postgres_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"smart_transcription/internal/app"
	"smart_transcription/internal/commands"
	"smart_transcription/internal/demo"
	"smart_transcription/internal/postgres"
	"smart_transcription/internal/worker"
)

func setup(t *testing.T) (*postgres.Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	must(t, err)
	t.Cleanup(admin.Close)
	schema := pgx.Identifier{fmt.Sprintf("bot_test_%d", time.Now().UnixNano())}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	must(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	must(t, err)
	t.Cleanup(pool.Close)
	store := postgres.New(pool)
	must(t, store.Migrate(ctx))
	must(t, store.Migrate(ctx))
	return store, pool
}

func TestMeetingLifecycle(t *testing.T) {
	store, db := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var events bytes.Buffer
	service := app.New(store, demo.LLM{}, slog.New(slog.NewTextHandler(&events, nil)), time.Second)
	workers := worker.New(store, demo.Speech{}, demo.LLM{}, log, 2, time.Second, time.Second)
	controller := commands.New(service, workers.Wake)
	const owner, other = 100, 200
	_, err := controller.Text(ctx, owner, 0, "/start")
	must(t, err)
	must(t, service.Register(ctx, other))

	// A database failure creating the job must also roll back the meeting.
	_, err = db.Exec(ctx, "ALTER TABLE jobs ADD CONSTRAINT block_created CHECK (status <> 'created')")
	must(t, err)
	file := app.File{Name: "release.ogg", MediaType: "audio/ogg", Data: []byte("fixture")}
	if _, err := service.Upload(ctx, owner, 1, file); err == nil {
		t.Fatal("expected failure creating the job")
	}
	var count int
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM meetings").Scan(&count))
	if count != 0 {
		t.Fatal("meeting was committed without its job")
	}
	_, err = db.Exec(ctx, "ALTER TABLE jobs DROP CONSTRAINT block_created")
	must(t, err)

	id, err := service.Upload(ctx, owner, 1, file)
	must(t, err)
	dup, err := service.Upload(ctx, owner, 1, file)
	must(t, err)
	if dup != id {
		t.Fatalf("replayed upload returned %d, want %d", dup, id)
	}
	if strings.Count(events.String(), `msg="job created"`) != 1 ||
		!strings.Contains(events.String(), fmt.Sprintf(`msg="job created" meeting_id=%d status=created`, id)) ||
		!strings.Contains(events.String(), fmt.Sprintf(`msg="duplicate upload" meeting_id=%d`, id)) {
		t.Fatalf("unexpected events after rollback, creation and replay:\n%s", events.String())
	}
	status(t, service, owner, id, app.Created)
	failed, err := service.Upload(ctx, owner, 2, app.File{Name: "fail.txt", MediaType: "text/plain", Data: []byte("DEMO_FAIL")})
	must(t, err)
	otherID, err := service.Upload(ctx, other, 1, file)
	must(t, err)

	job, err := store.Claim(ctx)
	must(t, err)
	if job.ID != id {
		t.Fatalf("claimed %d, want %d", job.ID, id)
	}
	status(t, service, owner, id, app.Processing)
	must(t, store.SaveTranscript(ctx, id, job.ClaimToken, "old transcript"))
	status(t, service, owner, id, app.Transcribed)
	conn, err := db.Acquire(ctx)
	must(t, err)
	err = postgres.Recover(ctx, conn.Conn(), log)
	conn.Release()
	must(t, err)
	if m := status(t, service, owner, id, app.Created); m.Transcript != "" {
		t.Fatal("recovery left partial material")
	}

	done := make(chan struct{})
	go func() { defer close(done); workers.Run(ctx) }()
	defer func() { cancel(); <-done }()
	workers.Wake()
	waitStatus(t, ctx, service, owner, id, app.Completed)
	waitStatus(t, ctx, service, owner, failed, app.Failed)
	waitStatus(t, ctx, service, other, otherID, app.Completed)
	for _, command := range []string{
		fmt.Sprintf("/get %d", id), fmt.Sprintf("/status %d", id), fmt.Sprintf("/retry %d", id),
		fmt.Sprintf("/chat #%d когда релиз", id),
	} {
		if _, err := controller.Text(ctx, other, 0, command); !errors.Is(err, app.ErrNotFound) {
			t.Fatalf("foreign command %s returned %v", command, err)
		}
	}
	found, err := service.Find(ctx, owner, "РЕЗЕРВНОЕ КОПИРОВАНИЕ")
	must(t, err)
	if len(found) != 1 || found[0].ID != id {
		t.Fatalf("search: %+v", found)
	}
	found, err = service.Find(ctx, owner, "%")
	must(t, err)
	if len(found) != 0 {
		t.Fatal("percent was interpreted as a wildcard")
	}
	listed, err := service.List(ctx, other, 0)
	must(t, err)
	if len(listed) != 1 || listed[0].ID != otherID {
		t.Fatalf("owner isolation in list: %+v", listed)
	}
	answer, err := controller.Text(ctx, owner, 0, "/chat когда релиз?")
	must(t, err)
	if !strings.Contains(answer, "пятницу") {
		t.Fatalf("unexpected answer %q", answer)
	}
	result, err := controller.Text(ctx, owner, 0, fmt.Sprintf("/get %d", id))
	must(t, err)
	if !strings.Contains(result, demo.Transcript) || !strings.Contains(result, "Выжимка") {
		t.Fatalf("missing transcript or summary: %s", result)
	}
	m := status(t, service, owner, failed, app.Failed)
	if m.Error == "" {
		t.Fatal("missing failure diagnostic")
	}
	meta, err := service.Status(ctx, owner, failed)
	must(t, err)
	if meta.ID != m.ID || meta.Status != m.Status || !meta.CreatedAt.Equal(m.CreatedAt) ||
		!meta.UpdatedAt.Equal(m.UpdatedAt) || meta.Error != m.Error {
		t.Fatalf("status metadata mismatch: %+v", meta)
	}
	if err := service.Retry(ctx, owner, id); !errors.Is(err, app.ErrNotFailed) {
		t.Fatalf("retry completed meeting: %v", err)
	}

	cancel()
	<-done
	retryCtx, stopRetry := context.WithTimeout(context.Background(), time.Second)
	defer stopRetry()
	must(t, service.Retry(retryCtx, owner, failed))
	if strings.Count(events.String(), "reason=retry") != 1 ||
		!strings.Contains(events.String(), fmt.Sprintf("meeting_id=%d previous_status=failed status=created reason=retry", failed)) {
		t.Fatalf("unexpected retry events:\n%s", events.String())
	}
	if m := status(t, service, owner, failed, app.Created); m.Error != "" {
		t.Fatal("retry retained failure")
	}
}

func status(t *testing.T, s *app.Service, owner, id int64, want app.Status) app.Meeting {
	t.Helper()
	m, err := s.Get(context.Background(), owner, id)
	must(t, err)
	if m.Status != want || m.CreatedAt.IsZero() || m.UpdatedAt.Before(m.CreatedAt) {
		t.Fatalf("expected %s, got %+v", want, m)
	}
	return m
}

func waitStatus(t *testing.T, ctx context.Context, s *app.Service, owner, id int64, want app.Status) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		m, err := s.Get(ctx, owner, id)
		must(t, err)
		if m.Status == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("expected %s, last seen %s", want, m.Status)
		case <-ticker.C:
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
