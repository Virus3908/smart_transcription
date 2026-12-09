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
	finalizeRetryDelay  = 500 * time.Millisecond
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
}

func (p *Pool) runWorker(ctx context.Context) {
	pollInterval := initialPollInterval
	for ctx.Err() == nil {
		dbCtx, cancel := context.WithTimeout(ctx, p.dbTimeout)
		job, err := p.store.Claim(dbCtx)
		cancel()
		switch {
		case err != nil:
			if ctx.Err() == nil {
				p.log.Error("job claim failed", "error_type", errorType(err))
			}
			// A connection failure at COMMIT can leave the outcome unknown.
			if job.ClaimToken != "" {
				p.finish(ctx, job, "")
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
		p.externalFailure(ctx, job, "Не удалось получить транскрипцию", err)
		return
	}
	if !p.save(ctx, job, app.Transcribed, func(dbCtx context.Context) error {
		return p.store.SaveTranscript(dbCtx, job.ID, job.ClaimToken, transcript)
	}) {
		return
	}
	p.log.Info("llm summary requested", "meeting_id", job.ID)
	summary, err := p.call(ctx, job, "llm", "llm.summarize", func(ctx context.Context) (string, error) {
		return p.llm.Summarize(ctx, transcript)
	})
	if err != nil {
		p.externalFailure(ctx, job, "Не удалось получить выжимку", err)
		return
	}
	if !p.save(ctx, job, app.Summarized, func(dbCtx context.Context) error {
		return p.store.SaveSummary(dbCtx, job.ID, job.ClaimToken, summary)
	}) {
		return
	}
	p.save(ctx, job, app.Completed, func(dbCtx context.Context) error {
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

func (p *Pool) save(ctx context.Context, job app.Job, status app.Status, op func(context.Context) error) bool {
	dbCtx, cancel := context.WithTimeout(ctx, p.dbTimeout)
	defer cancel()
	if err := op(dbCtx); err != nil {
		p.log.Error("job save failed", "meeting_id", job.ID, "target_status", status, "error_type", errorType(err))
		p.finish(ctx, job, "Не удалось сохранить результат обработки")
		return false
	}
	p.status(job.ID, status)
	return true
}

func (p *Pool) externalFailure(ctx context.Context, job app.Job, description string, err error) {
	switch {
	case errors.Is(err, app.ErrProviderLimit):
		description += " (" + app.ErrProviderLimit.Error() + ")"
	case errors.Is(err, app.ErrProviderAccess):
		description += " (" + app.ErrProviderAccess.Error() + ")"
	case errors.Is(err, context.DeadlineExceeded):
		description += " (таймаут)"
	}
	p.finish(ctx, job, description)
}

func (p *Pool) finish(ctx context.Context, job app.Job, failure string) {
	for {
		shutdown := ctx.Err() != nil
		if shutdown {
			failure = ""
		}
		base := ctx
		if shutdown {
			base = context.WithoutCancel(ctx)
		}
		dbCtx, cancel := context.WithTimeout(base, p.dbTimeout)
		var status app.Status
		var changed bool
		var err error
		if failure == "" {
			status = app.Created
			changed, err = p.store.Requeue(dbCtx, job.ID, job.ClaimToken)
		} else {
			status = app.Failed
			changed, err = p.store.Fail(dbCtx, job.ID, job.ClaimToken, failure)
		}
		cancel()
		if err == nil {
			if changed {
				p.status(job.ID, status)
				if status == app.Created && !shutdown {
					p.Wake()
				}
			}
			return
		}
		p.log.Error("job finalization failed", "meeting_id", job.ID, "error_type", errorType(err))
		if shutdown {
			return
		}
		timer := time.NewTimer(finalizeRetryDelay)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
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
	default:
		return "operation_failed"
	}
}
