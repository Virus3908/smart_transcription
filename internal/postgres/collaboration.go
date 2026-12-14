package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"smart_transcription/internal/app"
	"smart_transcription/internal/postgres/db"
)

func (s *Store) Delete(ctx context.Context, user, id int64) error {
	rows, err := s.q.DeleteMeeting(ctx, db.DeleteMeetingParams{ID: id, OwnerID: user})
	if err == nil && rows == 0 {
		return app.ErrNotFound
	}
	return err
}

func (s *Store) SetReader(ctx context.Context, owner, id, reader int64, grant bool) error {
	return s.tx(ctx, func(q *db.Queries) error {
		if _, err := q.LockOwnedMeeting(ctx, db.LockOwnedMeetingParams{OwnerID: owner, ID: id}); err != nil {
			return notFound(err)
		}
		if !grant {
			return q.RemoveReader(ctx, db.RemoveReaderParams{MeetingID: id, ReaderID: reader})
		}
		registered, err := q.UserExists(ctx, reader)
		if err != nil {
			return err
		}
		if !registered {
			return app.ErrUnknownReader
		}
		return q.AddReader(ctx, db.AddReaderParams{MeetingID: id, ReaderID: reader})
	})
}

func (s *Store) AnswerByMessage(ctx context.Context, user, message int64) (int64, string, error) {
	row, err := s.q.AnswerByMessage(ctx, db.AnswerByMessageParams{UserID: user, MessageID: message})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if !row.HasAccess.Bool {
		return 0, "", app.ErrNotFound
	}
	return row.MeetingID, row.Answer, nil
}

func (s *Store) SaveAnswer(ctx context.Context, user, id, message int64, question, answer string) (int64, string, error) {
	row, err := s.q.SaveAnswer(ctx, db.SaveAnswerParams{
		UserID: user, MeetingID: id, MessageID: message, Question: question, Answer: answer,
	})
	if errors.Is(err, pgx.ErrNoRows) && message > 0 {
		// In case another request inserted this message, return its persisted answer.
		meetingID, saved, lookupErr := s.AnswerByMessage(ctx, user, message)
		if lookupErr != nil || meetingID != 0 {
			return meetingID, saved, lookupErr
		}
	}
	if err != nil {
		return 0, "", notFound(err)
	}
	return row.MeetingID, row.Answer, nil
}

func (s *Store) History(ctx context.Context, user, id, before int64) ([]app.Exchange, error) {
	rows, err := s.q.History(ctx, db.HistoryParams{
		UserID: user, MeetingID: id, Before: before, PageLimit: app.HistoryPageSize + 1,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, app.ErrNotFound
	}
	if rows[0].ID == 0 {
		return nil, nil
	}
	items := make([]app.Exchange, 0, len(rows))
	for _, row := range rows {
		items = append(items, app.Exchange{ID: row.ID, Question: row.Question, Answer: row.Answer})
	}
	return items, nil
}

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) Metrics(ctx context.Context, user int64) (app.Metrics, error) {
	rows, err := s.q.JobMetrics(ctx, user)
	if err != nil {
		return app.Metrics{}, err
	}
	result := app.Metrics{ByStatus: make(map[app.Status]int64, len(rows))}
	for _, row := range rows {
		status := app.Status(row.Status)
		result.ByStatus[status] = row.Jobs
		result.Failures += row.Failures
		if status == app.Completed {
			result.MeanSeconds = row.MeanSeconds
		}
	}
	return result, nil
}
