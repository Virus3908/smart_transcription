package worker

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/providerhttp"
)

type fakeStore struct {
	app.JobStore
	next     atomic.Int64
	requeued chan int64
	failed   chan string
	noChange bool
}

func (s *fakeStore) Claim(context.Context) (app.Job, error) {
	return app.Job{ID: s.next.Add(1), ClaimToken: "test"}, nil
}

func (s *fakeStore) Requeue(_ context.Context, id int64, _ string) (bool, error) {
	s.requeued <- id
	return !s.noChange, nil
}

func (s *fakeStore) Fail(_ context.Context, _ int64, _ string, _ app.Status, description string) (bool, error) {
	s.failed <- description
	return !s.noChange, nil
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

func TestFinishLogsOnlyChangedStatus(t *testing.T) {
	for _, tt := range []struct {
		status  app.Status
		failure string
	}{
		{status: app.Created},
		{status: app.Failed, failure: "processing failed"},
	} {
		t.Run(string(tt.status), func(t *testing.T) {
			store := &fakeStore{noChange: true, requeued: make(chan int64, 2), failed: make(chan string, 2)}
			var logs bytes.Buffer
			pool := New(store, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)), 1, time.Second, time.Second)
			job := app.Job{ID: 1, ClaimToken: "test"}

			pool.finish(context.Background(), job, app.Processing, tt.failure)
			if logs.Len() != 0 {
				t.Fatalf("no-op produced logs: %s", &logs)
			}

			store.noChange = false
			pool.finish(context.Background(), job, app.Processing, tt.failure)
			if !strings.Contains(logs.String(), "status="+string(tt.status)) {
				t.Fatalf("changed status was not logged: %s", &logs)
			}
		})
	}
}

type storeError string

func (e storeError) Error() string    { return "private details" }
func (e storeError) SQLState() string { return string(e) }

type finalizationErrorStore struct {
	app.JobStore
	err   error
	calls []time.Time
}

func (*finalizationErrorStore) Retryable(err error) bool {
	return err == storeError("40001")
}

func (s *finalizationErrorStore) Fail(context.Context, int64, string, app.Status, string) (bool, error) {
	s.calls = append(s.calls, time.Now())
	return false, s.err
}

func TestFinishRetriesOnlyTransientErrors(t *testing.T) {
	for _, tc := range []struct {
		code      string
		wantCalls int
	}{
		{"23514", 1},
		{"42501", 1},
		{"40001", 3},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			store := &finalizationErrorStore{err: storeError(tc.code)}
			var logs bytes.Buffer
			pool := New(store, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)), 1, time.Second, time.Second)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			pool.finish(ctx, app.Job{ID: 1, ClaimToken: "test"}, app.Processing, "processing failed")
			wantPending := 0
			if tc.wantCalls == maxDBAttempts {
				wantPending = 1
			}
			if len(pool.pending) != wantPending {
				t.Fatalf("pending recoveries = %d, want %d", len(pool.pending), wantPending)
			}
			if len(store.calls) != tc.wantCalls {
				t.Fatalf("finalization calls = %d, want %d", len(store.calls), tc.wantCalls)
			}
			for i := 1; i < len(store.calls); i++ {
				if got, want := store.calls[i].Sub(store.calls[i-1]), dbRetryDelay<<(i-1); got < want {
					t.Fatalf("retry delay = %s, want at least %s", got, want)
				}
			}
			if !strings.Contains(logs.String(), "sqlstate="+tc.code) || strings.Contains(logs.String(), "private details") {
				t.Fatalf("unexpected logs: %s", &logs)
			}
		})
	}
}

type recoveryErrorStore struct {
	*finalizationErrorStore
	status app.Status
}

func (s recoveryErrorStore) ClaimedStatus(context.Context, int64, string) (app.Status, error) {
	if s.status == "" {
		return "", s.err
	}
	return s.status, nil
}

func (s recoveryErrorStore) ClaimedTranscript(context.Context, int64, string) (string, error) {
	return "", s.err
}

func TestRecoveryStopsOnPermanentError(t *testing.T) {
	for _, tc := range []struct {
		step   string
		status app.Status
	}{
		{"read status", ""},
		{"finish", app.Processing},
		{"read transcript", app.Transcribed},
	} {
		t.Run(tc.step, func(t *testing.T) {
			store := recoveryErrorStore{&finalizationErrorStore{err: storeError("42501")}, tc.status}
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			pool := New(store, nil, nil, log, 1, time.Second, time.Second)
			pool.recoverJob(context.Background(), recovery{id: 1, token: "test", from: app.Processing, failure: "failed"})
			if len(pool.pending) != 0 {
				t.Fatal("permanent failure scheduled another recovery")
			}
		})
	}
}

func TestPoolLeavesNoGoroutinesAfterShutdown(t *testing.T) {
	const size = 8
	before := runtime.NumGoroutine()
	store := &fakeStore{requeued: make(chan int64, 2*size)}
	speech := blockingSpeech{started: make(chan struct{}, 2*size)}
	pool := New(store, speech, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), size, time.Minute, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); pool.Run(ctx) }()
	for range size {
		select {
		case <-speech.started:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not start")
		}
	}
	for range 100 {
		pool.Wake()
	}
	if running := runtime.NumGoroutine(); running < before+size {
		t.Fatalf("expected at least %d goroutines while processing, got %d", before+size, running)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker pool did not shut down")
	}
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			stacks := make([]byte, 1<<20)
			stacks = stacks[:runtime.Stack(stacks, true)]
			t.Fatalf("%d goroutines left after shutdown, started with %d:\n%s", runtime.NumGoroutine(), before, stacks)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type recordingStore struct {
	app.JobStore
	failed chan string
}

func (recordingStore) SaveTranscript(context.Context, int64, string, string) error { return nil }
func (recordingStore) SaveSummary(context.Context, int64, string, string) error    { return nil }
func (recordingStore) Complete(context.Context, int64, string) error               { return nil }

func (s recordingStore) Fail(_ context.Context, _ int64, _ string, _ app.Status, description string) (bool, error) {
	s.failed <- description
	return true, nil
}

type textSpeech struct{}

func (textSpeech) Transcribe(context.Context, app.File) (string, error) { return "текст", nil }

type failingLLM struct{ app.LLM }

func (failingLLM) Summarize(context.Context, string) (string, error) {
	return "", providerhttp.StepError{Step: "oauth", Err: providerhttp.StatusError(429)}
}

type fixedLLM struct{ app.LLM }

func (fixedLLM) Summarize(context.Context, string) (string, error) { return "выжимка", nil }

func TestProviderCallsLogDuration(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	New(recordingStore{}, textSpeech{}, fixedLLM{}, log, 1, time.Second, time.Second).
		process(context.Background(), app.Job{ID: 1, ClaimToken: "test"})
	for _, want := range []string{
		`msg="provider completed" meeting_id=1 provider=speech duration_ms=`,
		`msg="provider completed" meeting_id=1 provider=llm duration_ms=`,
		"status=completed",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, &logs)
		}
	}

	logs.Reset()
	store := recordingStore{failed: make(chan string, 1)}
	New(store, textSpeech{}, failingLLM{}, log, 1, time.Second, time.Second).
		process(context.Background(), app.Job{ID: 2, ClaimToken: "test"})
	if want := `msg="provider failed" meeting_id=2 provider=llm error_type=provider_limit duration_ms=`; !strings.Contains(logs.String(), want) || !strings.Contains(logs.String(), "step=oauth http_status=429") {
		t.Fatalf("log lacks %q:\n%s", want, &logs)
	}
	if reason := <-store.failed; !strings.Contains(reason, app.ErrProviderLimit.Error()) {
		t.Fatalf("unexpected failure %q", reason)
	}
}

func TestTranscriptLengthFailureIsSaved(t *testing.T) {
	store := recordingStore{failed: make(chan string, 1)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := New(store, nil, nil, log, 1, time.Second, time.Second)
	pool.externalFailure(context.Background(), app.Job{ID: 1, ClaimToken: "test"}, app.Transcribed, "Не удалось получить выжимку", app.ErrTranscriptTooLong)
	select {
	case reason := <-store.failed:
		if reason != app.ErrTranscriptTooLong.Error() {
			t.Fatalf("unexpected failure %q", reason)
		}
	default:
		t.Fatal("failure reason was not saved")
	}
}

type idleStore struct {
	app.JobStore
	claims chan time.Time
}

func (s idleStore) Claim(context.Context) (app.Job, error) {
	s.claims <- time.Now()
	return app.Job{}, nil
}

func TestIdleWorkerBacksOffAndResetsOnWake(t *testing.T) {
	store := idleStore{claims: make(chan time.Time, 10)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := New(store, nil, nil, log, 1, time.Second, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); pool.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("idle worker did not shut down")
		}
	}()

	claim := func(timeout time.Duration) time.Time {
		t.Helper()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case claimedAt := <-store.claims:
			return claimedAt
		case <-timer.C:
			t.Fatal("worker did not check the queue")
			return time.Time{}
		}
	}

	claim(time.Second)
	second := claim(time.Second)
	third := claim(2 * time.Second)
	if elapsed := third.Sub(second); elapsed < 2*initialPollInterval {
		t.Fatalf("worker polled after %s without backing off", elapsed)
	}

	pool.Wake()
	claim(750 * time.Millisecond)
	claim(750 * time.Millisecond)
}
