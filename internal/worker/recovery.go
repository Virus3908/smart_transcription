package worker

import (
	"context"
	"time"

	"smart_transcription/internal/app"
)

// Keep only claim metadata. Audio and transcripts can be large.
type recovery struct {
	id      int64
	token   string
	from    app.Status
	failure string
	after   time.Time
}

func (p *Pool) deferIfTransient(job app.Job, from app.Status, failure string, err error) {
	if p.store.Retryable(err) {
		p.deferRecovery(job, from, failure)
	}
}

func (p *Pool) deferRecovery(job app.Job, from app.Status, failure string) {
	p.recoveryMu.Lock()
	defer p.recoveryMu.Unlock()
	p.pending = append(p.pending, recovery{
		id: job.ID, token: job.ClaimToken, from: from, failure: failure,
		after: time.Now().Add(dbRetryDelay << (maxDBAttempts - 1)),
	})
}

func (p *Pool) nextRecovery() (recovery, bool) {
	p.recoveryMu.Lock()
	defer p.recoveryMu.Unlock()
	if len(p.pending) == 0 || time.Now().Before(p.pending[0].after) {
		return recovery{}, false
	}
	item := p.pending[0]
	p.pending[0] = recovery{}
	p.pending = p.pending[1:]
	return item, true
}

func (p *Pool) recoverJob(ctx context.Context, item recovery) {
	job := app.Job{ID: item.id, ClaimToken: item.token}
	actual, err := p.claimedStatus(ctx, job)
	if err != nil {
		p.deferIfTransient(job, item.from, item.failure, err)
		return
	}
	switch actual {
	case "", app.Completed:
		// Deleted, finalized or claimed by someone else.
		return
	case item.from:
		// The original write did not advance the job. Retry only finalization.
		p.finish(ctx, job, item.from, item.failure)
	case app.Transcribed:
		dbCtx, cancel := context.WithTimeout(ctx, p.dbTimeout)
		transcript, err := p.store.ClaimedTranscript(dbCtx, job.ID, job.ClaimToken)
		cancel()
		if err != nil {
			p.logDBError("job transcript recovery failed", err, "meeting_id", job.ID)
			p.deferIfTransient(job, item.from, item.failure, err)
			return
		}
		p.summarize(ctx, job, transcript)
	case app.Summarized:
		p.complete(ctx, job)
	}
}
