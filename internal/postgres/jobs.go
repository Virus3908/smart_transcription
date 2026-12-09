package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"smart_transcription/internal/app"
)

func (s *Store) Claim(ctx context.Context) (job app.Job, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT m.id, m.name, m.media_type, m.source
			FROM jobs j JOIN meetings m ON m.id = j.meeting_id WHERE j.status = 'created'
			ORDER BY j.meeting_id LIMIT 1 FOR UPDATE OF j SKIP LOCKED`).Scan(
			&job.ID, &job.File.Name, &job.File.MediaType, &job.File.Data)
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
		job.ClaimToken = hex.EncodeToString(token[:])
		_, err = tx.Exec(ctx, "UPDATE jobs SET status = 'processing', updated_at = now(), claim_token = $2 WHERE meeting_id = $1", job.ID, job.ClaimToken)
		return err
	})
	return job, err
}

func transition(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, id int64, token string, from, to app.Status) error {
	tag, err := db.Exec(ctx, `
		UPDATE jobs SET status = $3, updated_at = now(), error = NULL,
        claim_token = CASE WHEN $3 IN ('created', 'completed') THEN NULL ELSE claim_token END
        WHERE meeting_id = $1 AND status = $2 AND coalesce(claim_token, '') = $4`, id, from, to, token)
	if err == nil && tag.RowsAffected() != 1 {
		return fmt.Errorf("invalid job transition %s to %s for %d", from, to, id)
	}
	return err
}

func (s *Store) SaveTranscript(ctx context.Context, id int64, token, transcript string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := transition(ctx, tx, id, token, app.Processing, app.Transcribed); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO materials (meeting_id, transcript) VALUES ($1, $2)", id, transcript)
		return err
	})
}

func (s *Store) SaveSummary(ctx context.Context, id int64, token, summary string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := transition(ctx, tx, id, token, app.Transcribed, app.Summarized); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE materials SET summary = $2 WHERE meeting_id = $1", id, summary)
		if err == nil && tag.RowsAffected() != 1 {
			return errors.New("missing transcript")
		}
		return err
	})
}

func (s *Store) Complete(ctx context.Context, id int64, token string) error {
	return transition(ctx, s.pool, id, token, app.Summarized, app.Completed)
}

func (s *Store) Fail(ctx context.Context, id int64, token, description string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE jobs SET status = 'failed', updated_at = now(), error = $2, claim_token = NULL
        WHERE meeting_id = $1 AND claim_token = $3 AND status IN ('processing', 'transcribed', 'summarized')`, id, description, token)
	return err == nil && tag.RowsAffected() == 1, err
}

func (s *Store) Requeue(ctx context.Context, id int64, token string) (bool, error) {
	var changed bool
	err := s.pool.QueryRow(ctx, `
		WITH reset AS (
			UPDATE jobs SET status = 'created', updated_at = now(), claim_token = NULL
			WHERE meeting_id = $1 AND claim_token = $2
            AND status IN ('processing', 'transcribed', 'summarized') RETURNING meeting_id
		), deleted AS (
			DELETE FROM materials USING reset WHERE materials.meeting_id = reset.meeting_id
		)
		SELECT EXISTS (SELECT 1 FROM reset)`, id, token).Scan(&changed)
	return err == nil && changed, err
}
