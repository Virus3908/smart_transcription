package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"smart_transcription/internal/app"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	pool *pgxpool.Pool
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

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
func Recover(ctx context.Context, conn *pgx.Conn) error {
	_, err := conn.Exec(ctx, `
		WITH reset AS (
			UPDATE jobs SET status = 'created', updated_at = now(), claim_token = NULL
			WHERE status IN ('processing', 'transcribed', 'summarized') RETURNING meeting_id
		)
		DELETE FROM materials USING reset WHERE materials.meeting_id = reset.meeting_id`)
	return err
}

func (s *Store) Register(ctx context.Context, user int64) (bool, error) {
	tag, err := s.pool.Exec(ctx, "INSERT INTO users (telegram_id) VALUES ($1) ON CONFLICT DO NOTHING", user)
	return tag.RowsAffected() > 0, err
}

func (s *Store) Create(ctx context.Context, user, message int64, file app.File) (id int64, created bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO meetings (owner_id, message_id, name, media_type, source)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (owner_id, message_id) DO NOTHING RETURNING id`,
			user, message, file.Name, file.MediaType, file.Data).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.QueryRow(ctx, "SELECT id FROM meetings WHERE owner_id = $1 AND message_id = $2", user, message).Scan(&id)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO jobs (meeting_id) VALUES ($1)", id)
		created = err == nil
		return err
	})
	if err != nil {
		return 0, false, err
	}
	return id, created, nil
}

const meetingFields = `
	m.id, m.name, j.status, m.created_at, j.updated_at,
	coalesce(t.transcript, ''), coalesce(t.summary, ''), coalesce(j.error, '')
	FROM meetings m JOIN jobs j ON j.meeting_id = m.id
	LEFT JOIN materials t ON t.meeting_id = m.id
	WHERE m.owner_id = $1`

const previewFields = `
	m.id, m.name, j.status, m.created_at, j.updated_at,
	coalesce(left(t.transcript, 250), ''), coalesce(left(t.summary, 250), ''), coalesce(j.error, '')
	FROM meetings m JOIN jobs j ON j.meeting_id = m.id
	LEFT JOIN materials t ON t.meeting_id = m.id
	WHERE m.owner_id = $1`

func scanMeeting(row pgx.Row) (app.Meeting, error) {
	var m app.Meeting
	err := row.Scan(&m.ID, &m.Name, &m.Status, &m.CreatedAt, &m.UpdatedAt, &m.Transcript, &m.Summary, &m.Error)
	if errors.Is(err, pgx.ErrNoRows) {
		err = app.ErrNotFound
	}
	return m, err
}

func (s *Store) Get(ctx context.Context, user, id int64) (app.Meeting, error) {
	return scanMeeting(s.pool.QueryRow(ctx, "SELECT "+meetingFields+" AND m.id = $2", user, id))
}

func (s *Store) Status(ctx context.Context, user, id int64) (app.Meeting, error) {
	var m app.Meeting
	err := s.pool.QueryRow(ctx, `
		SELECT m.id, j.status, m.created_at, j.updated_at, coalesce(j.error, '')
		FROM meetings m JOIN jobs j ON j.meeting_id = m.id
		WHERE m.owner_id = $1 AND m.id = $2`, user, id).
		Scan(&m.ID, &m.Status, &m.CreatedAt, &m.UpdatedAt, &m.Error)
	if errors.Is(err, pgx.ErrNoRows) {
		err = app.ErrNotFound
	}
	return m, err
}

func (s *Store) LatestCompleted(ctx context.Context, user int64) (app.Meeting, error) {
	m, err := scanMeeting(s.pool.QueryRow(ctx,
		"SELECT "+meetingFields+" AND j.status = 'completed' ORDER BY m.id DESC LIMIT 1", user))
	if errors.Is(err, app.ErrNotFound) {
		err = app.ErrNoContext
	}
	return m, err
}

func (s *Store) list(ctx context.Context, query string, args ...any) ([]app.Meeting, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []app.Meeting
	for rows.Next() {
		m, err := scanMeeting(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

func (s *Store) List(ctx context.Context, user, before int64) ([]app.Meeting, error) {
	return s.list(ctx, "SELECT "+previewFields+" AND ($2::bigint = 0 OR m.id < $2) ORDER BY m.id DESC LIMIT $3",
		user, before, app.PageSize+1)
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

func (s *Store) Search(ctx context.Context, user int64, query string) ([]app.Meeting, error) {
	return s.list(ctx, "SELECT "+previewFields+`
		AND lower(t.transcript || E'\n' || t.summary) LIKE lower($2)
		ORDER BY m.id DESC LIMIT $3`, user, "%"+likeEscaper.Replace(query)+"%", app.PageSize+1)
}

func (s *Store) Retry(ctx context.Context, user, id int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var status app.Status
		err := tx.QueryRow(ctx, `
			SELECT j.status FROM jobs j JOIN meetings m ON m.id = j.meeting_id
			WHERE m.id = $1 AND m.owner_id = $2 FOR UPDATE OF j`, id, user).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return app.ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != app.Failed {
			return app.ErrNotFailed
		}
		return reset(ctx, tx, id, app.Failed)
	})
}

func reset(ctx context.Context, tx pgx.Tx, id int64, expected app.Status) error {
	if err := transition(ctx, tx, id, "", expected, app.Created); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "DELETE FROM materials WHERE meeting_id = $1", id)
	return err
}
