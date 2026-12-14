package postgres_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"smart_transcription/internal/app"
	"smart_transcription/internal/postgres"
	"smart_transcription/internal/worker"
)

type lostCommitReplies struct {
	app.JobStore
	reconciled chan struct{}
}

func (s lostCommitReplies) SaveTranscript(ctx context.Context, id int64, token, transcript string) error {
	if err := s.JobStore.SaveTranscript(ctx, id, token, transcript); err != nil {
		return err
	}
	return io.EOF
}

func (s lostCommitReplies) SaveSummary(ctx context.Context, id int64, token, summary string) error {
	if err := s.JobStore.SaveSummary(ctx, id, token, summary); err != nil {
		return err
	}
	return io.EOF
}

func (s lostCommitReplies) Complete(ctx context.Context, id int64, token string) error {
	if err := s.JobStore.Complete(ctx, id, token); err != nil {
		return err
	}
	return io.EOF
}

func (s lostCommitReplies) ClaimedStatus(ctx context.Context, id int64, token string) (app.Status, error) {
	status, err := s.JobStore.ClaimedStatus(ctx, id, token)
	if status == app.Completed && err == nil {
		close(s.reconciled)
	}
	return status, err
}

type jobProviders struct {
	app.LLM
	transcriptions, summaries int
}

func (p *jobProviders) Transcribe(context.Context, app.File) (string, error) {
	p.transcriptions++
	return "транскрипция", nil
}

func (p *jobProviders) Summarize(context.Context, string) (string, error) {
	p.summaries++
	return "выжимка", nil
}

func TestWorkerReconcilesCommittedWrites(t *testing.T) {
	store, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const owner = 100
	_, err := store.Register(ctx, owner)
	must(t, err)
	id, _, err := store.Create(ctx, owner, 1, app.File{
		Name: "meeting.txt", MediaType: "text/plain", Data: []byte("fixture"),
	})
	must(t, err)

	wrapped := lostCommitReplies{JobStore: store, reconciled: make(chan struct{})}
	providers := &jobProviders{}
	pool := worker.New(wrapped, providers, providers, slog.New(slog.NewTextHandler(io.Discard, nil)), 1, time.Second, time.Second)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		pool.Run(runCtx)
	}()
	defer func() { stop(); <-done }()
	select {
	case <-wrapped.reconciled:
	case <-ctx.Done():
		t.Fatal("worker did not reconcile the completed job")
	}
	stop()
	<-done
	meeting, err := store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Completed || meeting.Transcript != "транскрипция" || meeting.Summary != "выжимка" {
		t.Fatalf("unexpected meeting after lost commit replies: %+v", meeting)
	}
	if providers.transcriptions != 1 || providers.summaries != 1 {
		t.Fatalf("unexpected provider calls: %d transcriptions, %d summaries", providers.transcriptions, providers.summaries)
	}
}

func TestJobFinalizationReportsChanges(t *testing.T) {
	store, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const owner = 100
	_, err := store.Register(ctx, owner)
	must(t, err)
	id, _, err := store.Create(ctx, owner, 1, app.File{
		Name: "meeting.txt", MediaType: "text/plain", Data: []byte("fixture"),
	})
	must(t, err)

	claim := func() app.Job {
		t.Helper()
		job, err := store.Claim(ctx)
		must(t, err)
		if job.ID != id || job.ClaimToken == "" {
			t.Fatalf("expected claim for job %d, got %+v", id, job)
		}
		return job
	}
	check := func(want, changed bool, err error) {
		t.Helper()
		must(t, err)
		if changed != want {
			t.Fatalf("changed = %t, want %t", changed, want)
		}
	}

	first := claim()
	changed, err := store.Requeue(ctx, id, first.ClaimToken)
	check(true, changed, err)
	changed, err = store.Requeue(ctx, id, first.ClaimToken)
	check(false, changed, err)

	second := claim()
	must(t, store.SaveTranscript(ctx, id, second.ClaimToken, "transcript"))
	changed, err = store.Fail(ctx, id, second.ClaimToken, app.Processing, "stale stage")
	check(false, changed, err)
	changed, err = store.Requeue(ctx, id, first.ClaimToken)
	check(false, changed, err)
	meeting, err := store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Transcribed || meeting.Transcript != "transcript" {
		t.Fatalf("stale claim changed meeting: %+v", meeting)
	}
	changed, err = store.Requeue(ctx, id, second.ClaimToken)
	check(true, changed, err)
	meeting, err = store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Created || meeting.Transcript != "" {
		t.Fatalf("requeued meeting retained partial material: %+v", meeting)
	}

	third := claim()
	changed, err = store.Fail(ctx, id, second.ClaimToken, app.Processing, "stale")
	check(false, changed, err)
	changed, err = store.Fail(ctx, id, third.ClaimToken, app.Processing, "failed")
	check(true, changed, err)
	changed, err = store.Fail(ctx, id, third.ClaimToken, app.Processing, "new description")
	check(false, changed, err)
	meeting, err = store.Get(ctx, owner, id)
	must(t, err)
	if meeting.Status != app.Failed || meeting.Error != "failed" {
		t.Fatalf("unexpected failed meeting: %+v", meeting)
	}
}

// Simulate an outage isolated to worker connections. The instance lock stays live.
type outageStore struct {
	app.JobStore
	stage                   app.Status
	writes, reads, failures int
}

func (s *outageStore) SaveTranscript(ctx context.Context, id int64, token, text string) error {
	if s.stage == app.Summarized {
		return s.JobStore.SaveTranscript(ctx, id, token, text)
	}
	s.writes++
	if s.stage == app.Transcribed && s.writes == 1 {
		if err := s.JobStore.SaveTranscript(ctx, id, token, text); err != nil {
			return err
		}
	}
	return io.EOF
}

func (s *outageStore) SaveSummary(ctx context.Context, id int64, token, text string) error {
	if s.stage != app.Summarized {
		return s.JobStore.SaveSummary(ctx, id, token, text)
	}
	s.writes++
	if s.writes == 1 {
		if err := s.JobStore.SaveSummary(ctx, id, token, text); err != nil {
			return err
		}
	}
	return io.EOF
}

func (s *outageStore) ClaimedStatus(ctx context.Context, id int64, token string) (app.Status, error) {
	s.reads++
	if s.stage != app.Failed && s.reads <= 3 {
		return "", io.EOF
	}
	return s.JobStore.ClaimedStatus(ctx, id, token)
}

func (s *outageStore) Fail(ctx context.Context, id int64, token string, from app.Status, reason string) (bool, error) {
	s.failures++
	if s.stage == app.Failed && s.failures <= 3 {
		return false, io.EOF
	}
	return s.JobStore.Fail(ctx, id, token, from, reason)
}

func TestWorkerRecoversAfterRetryBudget(t *testing.T) {
	for _, stage := range []app.Status{app.Processing, app.Transcribed, app.Summarized, app.Failed} {
		t.Run(string(stage), func(t *testing.T) {
			t.Parallel()
			store, _ := setup(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			const owner = 100
			_, err := store.Register(ctx, owner)
			must(t, err)
			id, _, err := store.Create(ctx, owner, 1, app.File{
				Name: "meeting.txt", MediaType: "text/plain", Data: []byte("fixture"),
			})
			must(t, err)
			wrapped := &outageStore{JobStore: store, stage: stage}
			providers := &jobProviders{}
			pool := worker.New(wrapped, providers, providers, slog.New(slog.NewTextHandler(io.Discard, nil)), 1, time.Second, time.Second)
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); pool.Run(runCtx) }()
			defer func() { stop(); <-done }()
			for {
				meeting, err := store.Get(ctx, owner, id)
				must(t, err)
				if meeting.Status == app.Completed || meeting.Status == app.Failed {
					stop()
					<-done
					if wrapped.writes != 3 || wrapped.reads < 4 || providers.transcriptions != 1 {
						t.Fatalf("writes=%d reads=%d transcriptions=%d", wrapped.writes, wrapped.reads, providers.transcriptions)
					}
					if stage == app.Transcribed || stage == app.Summarized {
						if meeting.Status != app.Completed || meeting.Summary != "выжимка" || meeting.Transcript != "транскрипция" || providers.summaries != 1 {
							t.Fatalf("meeting=%+v summaries=%d", meeting, providers.summaries)
						}
					} else if meeting.Status != app.Failed || meeting.Error == "" || providers.summaries != 0 {
						t.Fatalf("meeting=%+v summaries=%d", meeting, providers.summaries)
					}
					return
				}
				select {
				case <-ctx.Done():
					t.Fatalf("job stuck in %s", meeting.Status)
				case <-time.After(50 * time.Millisecond):
				}
			}
		})
	}
}

func TestRetryableJobErrors(t *testing.T) {
	store := postgres.New(nil)
	for _, tc := range []struct {
		code string
		want bool
	}{
		{"23514", false}, {"42501", false}, {"40001", true}, {"08006", true}, {"40P01", true},
	} {
		err := fmt.Errorf("save: %w", &pgconn.PgError{Code: tc.code})
		if got := store.Retryable(err); got != tc.want {
			t.Errorf("SQLSTATE %s: retryable = %t, want %t", tc.code, got, tc.want)
		}
	}
}
