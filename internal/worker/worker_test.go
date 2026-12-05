package worker

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"smart_transcription/internal/app"
)

type fakeStore struct {
	app.JobStore
	next     atomic.Int64
	requeued chan int64
	failed   chan string
}

func (s *fakeStore) Claim(context.Context) (app.Job, error) {
	return app.Job{ID: s.next.Add(1), ClaimToken: "test"}, nil
}

func (s *fakeStore) Requeue(_ context.Context, id int64, _ string) error {
	s.requeued <- id
	return nil
}

func (s *fakeStore) Fail(_ context.Context, _ int64, _, description string) error {
	s.failed <- description
	return nil
}

type blockingSpeech struct {
	started chan struct{}
}

func (s blockingSpeech) Transcribe(ctx context.Context, _ app.File) (string, error) {
	select {
	case s.started <- struct{}{}:
	case <-ctx.Done():
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestPoolLimitsParallelismAndRequeuesOnShutdown(t *testing.T) {
	store := &fakeStore{requeued: make(chan int64, 4)}
	speech := blockingSpeech{started: make(chan struct{}, 10)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := New(store, speech, nil, log, 2, time.Minute, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); pool.Run(ctx) }()
	for range 2 {
		select {
		case <-speech.started:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not start")
		}
	}
	select {
	case <-speech.started:
		t.Fatal("more than two jobs ran at once")
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker pool did not shut down")
	}
	if len(store.requeued) != 2 || store.next.Load() != 2 {
		t.Fatalf("requeued %d jobs after %d claims", len(store.requeued), store.next.Load())
	}
}

func TestTimeoutBecomesFailure(t *testing.T) {
	store := &fakeStore{failed: make(chan string, 1)}
	speech := blockingSpeech{started: make(chan struct{}, 1)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := New(store, speech, nil, log, 1, 25*time.Millisecond, time.Second)
	pool.process(context.Background(), app.Job{ID: 1, ClaimToken: "test"})
	select {
	case reason := <-store.failed:
		if !strings.Contains(reason, "таймаут") {
			t.Fatalf("unexpected failure %q", reason)
		}
	default:
		t.Fatal("job was not marked as failed")
	}
}
