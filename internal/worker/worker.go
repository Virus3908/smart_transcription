package worker

import (
	"context"
	"errors"
	"log/slog"
	"runtime/trace"
	"strconv"
	"sync"
	"time"

	"smart_transcription/internal/app"
	"smart_transcription/internal/providerhttp"
)

const (
	initialPollInterval = 500 * time.Millisecond
	maxPollInterval     = 5 * time.Second
	dbRetryDelay        = 500 * time.Millisecond
	maxDBAttempts       = 3
)

type Pool struct {
	store       app.JobStore
	speech      app.Speech
	llm         app.LLM
	log         *slog.Logger
	size        int
	callTimeout time.Duration
	dbTimeout   time.Duration
	wake        chan struct{}
	recoveryMu  sync.Mutex
	pending     []recovery
}

func New(store app.JobStore, speech app.Speech, llm app.LLM, log *slog.Logger, size int, callTimeout, dbTimeout time.Duration) *Pool {
	return &Pool{store: store, speech: speech, llm: llm, log: log, size: size,
		callTimeout: callTimeout, dbTimeout: dbTimeout, wake: make(chan struct{}, 1)}
}

func (p *Pool) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *Pool) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range p.size {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.runWorker(ctx)
		}()
	}
	wg.Wait()
	// The next lock session restores outstanding claims from PostgreSQL.
	p.pending = nil
}

func (p *Pool) runWorker(ctx context.Context) {
	pollInterval := initialPollInterval
	for ctx.Err() == nil {
		// Alternate recovery with normal claims, even under continuous load.
		if item, ok := p.nextRecovery(); ok {
			p.recoverJob(ctx, item)
			pollInterval = initialPollInterval
			if ctx.Err() != nil {
				return
			}
		}
		dbCtx, cancel := context.WithTimeout(ctx, p.dbTimeout)
		job, err := p.store.Claim(dbCtx)
		cancel()
		switch {
		case err != nil:
			if ctx.Err() == nil {
				p.logDBError("job claim failed", err)
			}
			// A connection failure at COMMIT can leave the outcome unknown.
			if job.ClaimToken != "" {
				p.finish(ctx, job, app.Processing, "")
			}
		case job.ID != 0:
			pollInterval = initialPollInterval
			p.Wake()
			p.process(ctx, job)
			continue
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
		case <-p.wake:
			pollInterval = initialPollInterval
		case <-timer.C:
			pollInterval = min(2*pollInterval, maxPollInterval)
		}
		timer.Stop()
	}
}

func (p *Pool) process(ctx context.Context, job app.Job) {
	ctx, task := trace.NewTask(ctx, "meeting.process")
	defer task.End()
	trace.Log(ctx, "meeting_id", strconv.FormatInt(job.ID, 10))
	p.status(job.ID, app.Processing)
	p.log.Info("speech requested", "meeting_id", job.ID)
	transcript, err := p.call(ctx, job, "speech", "speech.transcribe", func(ctx context.Context) (string, error) {
		return p.speech.Transcribe(ctx, job.File)
	})
	if err != nil {
		p.externalFailure(ctx, job, app.Processing, "Не удалось получить транскрипцию", err)
		return
	}
	if !p.save(ctx, job, app.Processing, app.Transcribed, func(dbCtx context.Context) error {
		return p.store.SaveTranscript(dbCtx, job.ID, job.ClaimToken, transcript)
	}) {
		return
	}
	p.summarize(ctx, job, transcript)
}

func (p *Pool) summarize(ctx context.Context, job app.Job, transcript string) {
	p.log.Info("llm summary requested", "meeting_id", job.ID)
	summary, err := p.call(ctx, job, "llm", "llm.summarize", func(ctx context.Context) (string, error) {
		return p.llm.Summarize(ctx, transcript)
	})
	if err != nil {
		p.externalFailure(ctx, job, app.Transcribed, "Не удалось получить выжимку", err)
		return
	}
	if !p.save(ctx, job, app.Transcribed, app.Summarized, func(dbCtx context.Context) error {
		return p.store.SaveSummary(dbCtx, job.ID, job.ClaimToken, summary)
	}) {
		return
	}
	p.complete(ctx, job)
}

func (p *Pool) complete(ctx context.Context, job app.Job) {
	p.save(ctx, job, app.Summarized, app.Completed, func(dbCtx context.Context) error {
		return p.store.Complete(dbCtx, job.ID, job.ClaimToken)
	})
}

// call runs one provider request under the call timeout and logs its outcome with the duration.
func (p *Pool) call(ctx context.Context, job app.Job, provider, region string, request func(context.Context) (string, error)) (string, error) {
	callCtx, cancel := context.WithTimeout(ctx, p.callTimeout)
	defer cancel()
	started := time.Now()
	traced := trace.StartRegion(callCtx, region)
	text, err := request(callCtx)
	traced.End()
	err = callError(callCtx, err, text)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		attrs := []any{"meeting_id", job.ID, "provider", provider, "error_type", errorType(err), "duration_ms", elapsed}
		var step providerhttp.StepError
		if errors.As(err, &step) {
			attrs = append(attrs, "step", step.Step)
		}
		var status providerhttp.StatusError
		if errors.As(err, &status) {
			attrs = append(attrs, "http_status", int(status))
		}
		p.log.Warn("provider failed", attrs...)
		return "", err
	}
	p.log.Info("provider completed", "meeting_id", job.ID, "provider", provider, "duration_ms", elapsed)
	return text, nil
}

func callError(ctx context.Context, err error, text string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && !app.ValidText(text) {
		return errors.New("provider returned invalid text")
	}
	return err
}

func (p *Pool) save(ctx context.Context, job app.Job, from, to app.Status, op func(context.Context) error) bool {
	for attempt := 1; ctx.Err() == nil; attempt++ {
		dbCtx, cancel := context.WithTimeout(ctx, p.dbTimeout)
		err := op(dbCtx)
		cancel()
		if err == nil {
			p.status(job.ID, to)
			return true
		}
		if ctx.Err() != nil {
			break
		}
		p.logDBError("job save failed", err, "meeting_id", job.ID, "target_status", to, "attempt", attempt)
		canRetry := attempt < maxDBAttempts && p.store.Retryable(err)
		saved, retry := p.reconcileSave(ctx, job, from, to, canRetry)
		if !retry {
			return saved
		}
		waitDBRetry(ctx, attempt)
	}
	p.finish(ctx, job, from, "")
	return false
}

// A lost commit reply can mean the job has already advanced.
func (p *Pool) reconcileSave(ctx context.Context, job app.Job, from, to app.Status, canRetry bool) (saved, retry bool) {
	const failure = "Не удалось сохранить результат обработки"
	actual, err := p.claimedStatus(ctx, job)
	switch {
	case ctx.Err() != nil:
		p.finish(ctx, job, from, "")
	case err != nil:
		if canRetry && p.store.Retryable(err) {
			return false, true
		}
		p.deferIfTransient(job, from, failure, err)
	case actual == to:
		p.status(job.ID, to)
		return true, false
	case actual == from:
		if canRetry {
			return false, true
		}
		p.finish(ctx, job, from, failure)
	}
	return false, false
}

func (p *Pool) claimedStatus(ctx context.Context, job app.Job) (app.Status, error) {
	dbCtx, cancel := context.WithTimeout(ctx, p.dbTimeout)
	defer cancel()
	status, err := p.store.ClaimedStatus(dbCtx, job.ID, job.ClaimToken)
	if err != nil {
		p.logDBError("job status check failed", err, "meeting_id", job.ID)
	}
	return status, err
}

func (p *Pool) externalFailure(ctx context.Context, job app.Job, from app.Status, description string, err error) {
	switch {
	case errors.Is(err, app.ErrTranscriptTooLong):
		description = app.ErrTranscriptTooLong.Error()
	case errors.Is(err, app.ErrProviderLimit):
		description += " (" + app.ErrProviderLimit.Error() + ")"
	case errors.Is(err, app.ErrProviderAccess):
		description += " (" + app.ErrProviderAccess.Error() + ")"
	case errors.Is(err, context.DeadlineExceeded):
		description += " (таймаут)"
	}
	p.finish(ctx, job, from, description)
}

// finish retries transient errors within a bounded budget.
func (p *Pool) finish(ctx context.Context, job app.Job, from app.Status, failure string) {
	for attempt := 1; attempt <= maxDBAttempts; attempt++ {
		shutdown := ctx.Err() != nil
		base := ctx
		if shutdown {
			base = context.WithoutCancel(ctx)
			failure = ""
		}
		dbCtx, cancel := context.WithTimeout(base, p.dbTimeout)
		status := app.Failed
		var changed bool
		var err error
		if failure == "" {
			status = app.Created
			changed, err = p.store.Requeue(dbCtx, job.ID, job.ClaimToken)
		} else {
			changed, err = p.store.Fail(dbCtx, job.ID, job.ClaimToken, from, failure)
		}
		cancel()
		if err == nil && !changed {
			// A late commit may have advanced the job before Fail ran.
			if failure != "" {
				p.deferRecovery(job, from, failure)
			}
			return
		}
		if err == nil {
			p.status(job.ID, status)
			if status == app.Created && !shutdown {
				p.Wake()
			}
			return
		}
		p.logDBError("job finalization failed", err, "meeting_id", job.ID, "target_status", status, "attempt", attempt)
		if shutdown || !p.store.Retryable(err) {
			return
		}
		if attempt == maxDBAttempts {
			p.deferRecovery(job, from, failure)
			return
		}
		waitDBRetry(ctx, attempt)
	}
}

func waitDBRetry(ctx context.Context, attempt int) {
	timer := time.NewTimer(dbRetryDelay << (attempt - 1))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (p *Pool) logDBError(message string, err error, attrs ...any) {
	attrs = append(attrs, "error_type", errorType(err), "retryable", p.store.Retryable(err))
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		attrs = append(attrs, "sqlstate", state.SQLState())
	}
	p.log.Error(message, attrs...)
}

func (p *Pool) status(id int64, status app.Status) {
	p.log.Info("job status updated", "meeting_id", id, "status", status)
}

func errorType(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, app.ErrProviderLimit):
		return "provider_limit"
	case errors.Is(err, app.ErrProviderAccess):
		return "provider_access"
	case errors.Is(err, app.ErrTranscriptTooLong):
		return "transcript_too_long"
	default:
		return "operation_failed"
	}
}
