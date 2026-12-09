package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"smart_transcription/internal/app"
	"smart_transcription/internal/demo"
	"smart_transcription/internal/postgres"
	"smart_transcription/internal/worker"
)

func TestInstanceRecoversAfterLockConnectionDies(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	must(t, err)
	defer admin.Close(context.Background())
	name := fmt.Sprintf("bot_session_test_%d", time.Now().UnixNano())
	schema := pgx.Identifier{name}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	must(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		if err != nil {
			t.Error(err)
		}
	}()
	cfg, err := pgxpool.ParseConfig(dsn)
	must(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.ConnConfig.RuntimeParams["application_name"] = name
	dial := cfg.ConnConfig.DialFunc
	var available atomic.Bool
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !available.Load() {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		return dial(ctx, network, addr)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	must(t, err)
	defer pool.Close()
	store := postgres.New(pool)

	retry := make(chan struct{}, 1)
	log := slog.New(recoveryLog{slog.NewTextHandler(io.Discard, nil), retry})
	speech := blockingSpeech{make(chan struct{}, 2), make(chan struct{}, 2)}
	workers := worker.New(store, speech, demo.LLM{}, log, 1, time.Minute, time.Second)
	pollStarted, pollStopped := make(chan struct{}, 2), make(chan struct{}, 2)
	poll := func(ctx context.Context) error {
		pollStarted <- struct{}{}
		<-ctx.Done()
		pollStopped <- struct{}{}
		return nil
	}
	runCtx, stop := context.WithCancel(ctx)
	stopped, result := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(stopped)
		result <- superviseInstance(runCtx, pool, time.Second, log, func(ctx context.Context) error {
			return serveInstance(ctx, workers.Run, poll)
		})
	}()
	defer func() { stop(); <-stopped }()

	await(t, ctx, retry, "retry after PostgreSQL was unavailable at startup")
	available.Store(true)
	await(t, ctx, pollStarted, "starting polling on the migrated database")
	_, err = store.Register(ctx, 100)
	must(t, err)
	id, _, err := store.Create(ctx, 100, 1, app.File{Name: "test.txt", MediaType: "text/plain", Data: []byte("fixture")})
	must(t, err)
	workers.Wake()
	await(t, ctx, speech.started, "worker claiming the job")

	var terminated bool
	err = admin.QueryRow(ctx, `SELECT pg_terminate_backend(l.pid)
		FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND a.datname = current_database() AND a.application_name = $1
		AND l.classid = 179321 AND l.objid = 2 AND l.objsubid = 2 AND l.granted`, name).Scan(&terminated)
	must(t, err)
	if !terminated {
		t.Fatal("could not terminate the lock backend")
	}
	_, err = admin.Exec(ctx, "SELECT pg_advisory_lock(179321, 2)")
	must(t, err)
	await(t, ctx, pollStopped, "polling stopping after losing the lock")
	await(t, ctx, speech.stopped, "worker stopping after losing the lock")
	await(t, ctx, retry, "a failed reconnect while the lock is held")
	select {
	case <-pollStarted:
		t.Fatal("polling restarted while another session held the lock")
	default:
	}

	// Simulate a job left incomplete by the competing instance.
	job, err := store.Claim(ctx)
	must(t, err)
	if job.ID != id {
		t.Fatalf("claimed job %d, want %d", job.ID, id)
	}
	must(t, store.SaveTranscript(ctx, id, job.ClaimToken, "orphaned transcript"))
	_, err = admin.Exec(ctx, "SELECT pg_advisory_unlock(179321, 2)")
	must(t, err)

	await(t, ctx, pollStarted, "polling restarting after reacquiring the lock")
	await(t, ctx, speech.started, "worker claiming the recovered job")
	meeting, err := store.Get(ctx, 100, id)
	must(t, err)
	if meeting.Status != app.Processing || meeting.Transcript != "" {
		t.Fatalf("recovered job has stale state: %+v", meeting)
	}

	stop()
	must(t, await(t, ctx, result, "instance shutdown"))
	await(t, ctx, pollStopped, "polling stopping on shutdown")
	await(t, ctx, speech.stopped, "worker stopping on shutdown")
	meeting, err = store.Get(ctx, 100, id)
	must(t, err)
	if meeting.Status != app.Created {
		t.Fatalf("job status after shutdown: got %s, want %s", meeting.Status, app.Created)
	}
	var acquired bool
	must(t, admin.QueryRow(ctx, "SELECT pg_try_advisory_lock(179321, 2)").Scan(&acquired))
	if !acquired {
		t.Fatal("instance lock was not released on shutdown")
	}
}

type blockingSpeech struct {
	started, stopped chan struct{}
}

func (s blockingSpeech) Transcribe(ctx context.Context, _ app.File) (string, error) {
	s.started <- struct{}{}
	<-ctx.Done()
	s.stopped <- struct{}{}
	return "", ctx.Err()
}

type recoveryLog struct {
	slog.Handler
	retry chan struct{}
}

func (h recoveryLog) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "postgres instance recovery failed" {
		select {
		case h.retry <- struct{}{}:
		default:
		}
	}
	return h.Handler.Handle(ctx, r)
}

func await[T any](t *testing.T, ctx context.Context, ch <-chan T, operation string) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", operation)
		var zero T
		return zero
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
