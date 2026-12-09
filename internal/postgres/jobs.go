package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"smart_transcription/internal/app"
	"smart_transcription/internal/postgres/db"
)

func (s *Store) Claim(ctx context.Context) (job app.Job, err error) {
	err = s.tx(ctx, func(q *db.Queries) error {
		row, err := q.NextCreatedJob(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		job = app.Job{
			ID: row.ID, ClaimToken: hex.EncodeToString(token[:]),
			File: app.File{Name: row.Name, MediaType: row.MediaType, Data: row.Source},
		}
		return q.MarkJobClaimed(ctx, db.MarkJobClaimedParams{MeetingID: row.ID, ClaimToken: job.ClaimToken})
	})
	return job, err
}

func transition(ctx context.Context, q *db.Queries, id int64, token string, from, to app.Status) error {
	rows, err := q.TransitionJob(ctx, db.TransitionJobParams{
		MeetingID: id, ClaimToken: token, FromStatus: string(from), ToStatus: string(to),
	})
	if err == nil && rows != 1 {
		return fmt.Errorf("invalid job transition %s to %s for %d", from, to, id)
	}
	return err
}

func (s *Store) SaveTranscript(ctx context.Context, id int64, token, transcript string) error {
	return s.tx(ctx, func(q *db.Queries) error {
		if err := transition(ctx, q, id, token, app.Processing, app.Transcribed); err != nil {
			return err
		}
		return q.InsertTranscript(ctx, db.InsertTranscriptParams{MeetingID: id, Transcript: transcript})
	})
}

func (s *Store) SaveSummary(ctx context.Context, id int64, token, summary string) error {
	return s.tx(ctx, func(q *db.Queries) error {
		if err := transition(ctx, q, id, token, app.Transcribed, app.Summarized); err != nil {
			return err
		}
		rows, err := q.UpdateSummary(ctx, db.UpdateSummaryParams{MeetingID: id, Summary: summary})
		if err == nil && rows != 1 {
			return errors.New("missing transcript")
		}
		return err
	})
}

func (s *Store) Complete(ctx context.Context, id int64, token string) error {
	return transition(ctx, s.q, id, token, app.Summarized, app.Completed)
}

func (s *Store) Fail(ctx context.Context, id int64, token, description string) (bool, error) {
	rows, err := s.q.FailJob(ctx, db.FailJobParams{MeetingID: id, ClaimToken: token, Error: description})
	return err == nil && rows == 1, err
}

func (s *Store) Requeue(ctx context.Context, id int64, token string) (bool, error) {
	changed, err := s.q.RequeueJob(ctx, db.RequeueJobParams{MeetingID: id, ClaimToken: token})
	return err == nil && changed, err
}
