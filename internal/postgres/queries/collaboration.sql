-- name: LockOwnedMeeting :one
SELECT id FROM meetings WHERE owner_id = sqlc.arg(owner_id) AND id = sqlc.arg(id) FOR UPDATE;

-- name: UserExists :one
SELECT EXISTS (SELECT 1 FROM users WHERE id = sqlc.arg(user_id)) AS registered;

-- name: AddReader :exec
INSERT INTO meeting_readers (meeting_id, reader_id) VALUES (sqlc.arg(meeting_id), sqlc.arg(reader_id))
ON CONFLICT DO NOTHING;

-- name: RemoveReader :exec
DELETE FROM meeting_readers WHERE meeting_id = sqlc.arg(meeting_id) AND reader_id = sqlc.arg(reader_id);

-- name: SaveAnswer :one
INSERT INTO questions (meeting_id, author_id, message_id, question, answer)
SELECT m.id, sqlc.arg(user_id), NULLIF(sqlc.arg(message_id)::bigint, 0), sqlc.arg(question)::text, sqlc.arg(answer)::text
FROM meetings m
WHERE m.id = sqlc.arg(meeting_id)
    AND (m.owner_id = sqlc.arg(user_id) OR EXISTS (
        SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)))
ON CONFLICT (author_id, message_id) DO NOTHING
RETURNING meeting_id, answer;

-- name: AnswerByMessage :one
SELECT q.meeting_id, q.answer, (m.owner_id = q.author_id OR EXISTS (
    SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = q.author_id
)) AS has_access
FROM questions q JOIN meetings m ON m.id = q.meeting_id
WHERE q.author_id = sqlc.arg(user_id) AND q.message_id = sqlc.arg(message_id)::bigint;

-- name: History :many
-- A left join distinguishes an accessible empty history from an inaccessible meeting.
SELECT coalesce(q.id, 0)::bigint AS id,
    coalesce(q.question, '')::text AS question,
    coalesce(q.answer, '')::text AS answer
FROM meetings m
LEFT JOIN questions q ON q.meeting_id = m.id AND q.author_id = sqlc.arg(user_id)
    AND (sqlc.arg(before)::bigint = 0 OR q.id < sqlc.arg(before)::bigint)
WHERE m.id = sqlc.arg(meeting_id)
    AND (m.owner_id = sqlc.arg(user_id) OR EXISTS (
        SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)))
ORDER BY q.id DESC
LIMIT sqlc.arg(page_limit);

-- name: JobMetrics :many
SELECT j.status, count(*) AS jobs, sum(j.failed_attempts)::bigint AS failures,
    coalesce(avg(extract(epoch FROM j.updated_at - j.started_at)) FILTER (WHERE j.status = 'completed'), 0)::float8 AS mean_seconds
FROM jobs j JOIN meetings m ON m.id = j.meeting_id
WHERE m.owner_id = sqlc.arg(owner_id)
GROUP BY j.status;
