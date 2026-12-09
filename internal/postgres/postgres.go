package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"smart_transcription/internal/app"
	"smart_transcription/internal/postgres/db"
)

//go:generate sqlc generate -f ../../sqlc.yaml

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	pool *pgxpool.Pool
	q    *db.Queries
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, q: db.New(pool)}
}

func (s *Store) tx(ctx context.Context, fn func(*db.Queries) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(s.q.WithTx(tx))
	})
}

// Migrate executes whole migration files, which sqlc cannot express as queries.
func (s *Store) Migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(179321, 1)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY)"); err != nil {
			return err
		}
		files, err := migrations.ReadDir("migrations")
		if err != nil {
			return err
		}
		for _, file := range files {
			tag, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name) VALUES ($1) ON CONFLICT DO NOTHING", file.Name())
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			sql, err := migrations.ReadFile("migrations/" + file.Name())
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", file.Name(), err)
			}
		}
		return nil
	})
}

// Recover runs on the session that holds the bot's exclusive instance lock.
func Recover(ctx context.Context, conn *pgx.Conn, log *slog.Logger) error {
	ids, err := db.New(conn).RecoverJobs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		log.Info("job status updated", "meeting_id", id, "status", app.Created, "reason", "recovery")
	}
	return nil
}

func (s *Store) Register(ctx context.Context, user int64) (bool, error) {
	rows, err := s.q.RegisterUser(ctx, user)
	return rows > 0, err
}

func (s *Store) Create(ctx context.Context, user, message int64, file app.File) (id int64, created bool, err error) {
	err = s.tx(ctx, func(q *db.Queries) error {
		var err error
		id, err = q.CreateMeeting(ctx, db.CreateMeetingParams{
			OwnerID: user, MessageID: message, Name: file.Name, MediaType: file.MediaType, Source: file.Data,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			id, err = q.MeetingByMessage(ctx, db.MeetingByMessageParams{OwnerID: user, MessageID: message})
			return err
		}
		if err != nil {
			return err
		}
		if err := q.CreateJob(ctx, id); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return id, created, nil
}

func meeting(row db.GetMeetingRow) app.Meeting {
	return app.Meeting{
		ID: row.ID, Name: row.Name, Status: app.Status(row.Status),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		Transcript: row.Transcript, Summary: row.Summary, Error: row.Error,
	}
}

func meetings[T db.ListMeetingsRow | db.SearchMeetingsRow](rows []T) []app.Meeting {
	result := make([]app.Meeting, 0, len(rows))
	for _, row := range rows {
		result = append(result, meeting(db.GetMeetingRow(row)))
	}
	return result
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return app.ErrNotFound
	}
	return err
}

func (s *Store) Get(ctx context.Context, user, id int64) (app.Meeting, error) {
	row, err := s.q.GetMeeting(ctx, db.GetMeetingParams{ID: id, UserID: user})
	return meeting(row), notFound(err)
}

func (s *Store) Status(ctx context.Context, user, id int64) (app.Meeting, error) {
	row, err := s.q.MeetingStatus(ctx, db.MeetingStatusParams{ID: id, UserID: user})
	return app.Meeting{
		ID: row.ID, Status: app.Status(row.Status), CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Error: row.Error,
	}, notFound(err)
}

func (s *Store) LatestCompleted(ctx context.Context, user int64) (app.Meeting, error) {
	row, err := s.q.LatestCompletedMeeting(ctx, user)
	if errors.Is(err, pgx.ErrNoRows) {
		err = app.ErrNoContext
	}
	return meeting(db.GetMeetingRow(row)), err
}

func (s *Store) List(ctx context.Context, user, before int64) ([]app.Meeting, error) {
	rows, err := s.q.ListMeetings(ctx, db.ListMeetingsParams{UserID: user, Before: before, PageLimit: app.PageSize + 1})
	return meetings(rows), err
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

func (s *Store) Search(ctx context.Context, user int64, query string) ([]app.Meeting, error) {
	rows, err := s.q.SearchMeetings(ctx, db.SearchMeetingsParams{
		Query: query, UserID: user, Pattern: "%" + likeEscaper.Replace(query) + "%", PageLimit: app.PageSize + 1,
	})
	return meetings(rows), err
}

func (s *Store) Retry(ctx context.Context, user, id int64) error {
	return s.tx(ctx, func(q *db.Queries) error {
		status, err := q.LockOwnedJobStatus(ctx, db.LockOwnedJobStatusParams{ID: id, OwnerID: user})
		if err != nil {
			return notFound(err)
		}
		if app.Status(status) != app.Failed {
			return app.ErrNotFailed
		}
		if err := transition(ctx, q, id, "", app.Failed, app.Created); err != nil {
			return err
		}
		return q.DeleteMaterials(ctx, id)
	})
}
