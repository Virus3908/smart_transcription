-- name: RegisterUser :execrows
INSERT INTO users (id) VALUES (sqlc.arg(user_id)) ON CONFLICT DO NOTHING;

-- name: CreateMeeting :one
INSERT INTO meetings (owner_id, message_id, name, media_type, source)
VALUES (
    sqlc.arg(owner_id),
    coalesce(nullif(sqlc.arg(message_id)::bigint, 0), nextval('cli_upload_ids')),
    sqlc.arg(name), sqlc.arg(media_type), sqlc.arg(source)
)
ON CONFLICT (owner_id, message_id) DO NOTHING
RETURNING id;

-- name: MeetingByMessage :one
SELECT id FROM meetings WHERE owner_id = sqlc.arg(owner_id) AND message_id = sqlc.arg(message_id);

-- name: CreateJob :exec
INSERT INTO jobs (meeting_id) VALUES (sqlc.arg(meeting_id));

-- name: GetMeeting :one
SELECT m.id, m.name, j.status, m.created_at, j.updated_at,
    coalesce(t.transcript, '')::text AS transcript,
    coalesce(t.summary, '')::text AS summary,
    coalesce(j.error, '')::text AS error
FROM meetings m
JOIN jobs j ON j.meeting_id = m.id
LEFT JOIN materials t ON t.meeting_id = m.id
WHERE m.id = sqlc.arg(id)
    AND (m.owner_id = sqlc.arg(user_id) OR EXISTS (
        SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)));

-- name: MeetingStatus :one
SELECT m.id, j.status, m.created_at, j.updated_at, coalesce(j.error, '')::text AS error
FROM meetings m
JOIN jobs j ON j.meeting_id = m.id
WHERE m.id = sqlc.arg(id)
    AND (m.owner_id = sqlc.arg(user_id) OR EXISTS (
        SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)));

-- name: LatestCompletedMeeting :one
SELECT m.id, m.name, j.status, m.created_at, j.updated_at,
    coalesce(t.transcript, '')::text AS transcript,
    coalesce(t.summary, '')::text AS summary,
    coalesce(j.error, '')::text AS error
FROM meetings m
JOIN jobs j ON j.meeting_id = m.id
LEFT JOIN materials t ON t.meeting_id = m.id
WHERE j.status = 'completed'
    AND (m.owner_id = sqlc.arg(user_id) OR EXISTS (
        SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)))
ORDER BY m.id DESC
LIMIT 1;

-- name: ListMeetings :many
SELECT m.id, m.name, j.status, m.created_at, j.updated_at,
    coalesce(left(t.transcript, 250), '')::text AS transcript,
    coalesce(left(t.summary, 250), '')::text AS summary,
    coalesce(j.error, '')::text AS error
FROM meetings m
JOIN jobs j ON j.meeting_id = m.id
LEFT JOIN materials t ON t.meeting_id = m.id
WHERE (m.owner_id = sqlc.arg(user_id) OR EXISTS (
        SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)))
    AND (sqlc.arg(before)::bigint = 0 OR m.id < sqlc.arg(before)::bigint)
ORDER BY m.id DESC
LIMIT sqlc.arg(page_limit);

-- name: SearchMeetings :many
WITH hits AS (
    SELECT m.id, m.name, j.status, m.created_at, j.updated_at, coalesce(j.error, '') AS error,
        t.transcript, t.summary, plainto_tsquery('russian', sqlc.arg(query)::text) AS terms,
        coalesce(ts_rank_cd(t.search_vector, plainto_tsquery('russian', sqlc.arg(query)::text)), 0) AS rank
    FROM meetings m
    JOIN jobs j ON j.meeting_id = m.id
    LEFT JOIN materials t ON t.meeting_id = m.id
    WHERE (m.owner_id = sqlc.arg(user_id) OR EXISTS (
            SELECT 1 FROM meeting_readers r WHERE r.meeting_id = m.id AND r.reader_id = sqlc.arg(user_id)))
        AND (t.search_vector @@ plainto_tsquery('russian', sqlc.arg(query)::text)
            OR lower(t.transcript || E'\n' || t.summary) LIKE lower(sqlc.arg(pattern)::text)
            OR lower(m.name) LIKE lower(sqlc.arg(pattern)::text))
    ORDER BY rank DESC, m.id DESC
    LIMIT sqlc.arg(page_limit)
), snippets AS (
    SELECT *, concat_ws(' ', summary, transcript) AS body,
        strpos(lower(concat_ws(' ', summary, transcript)), lower(sqlc.arg(query)::text)) AS position
    FROM hits
)
SELECT id, name, status, created_at, updated_at, ''::text AS transcript,
    (CASE
        WHEN position > 0 THEN
            concat(right(left(body, position - 1), 35), '【',
                substr(body, position, length(sqlc.arg(query)::text)), '】',
                substr(body, position + length(sqlc.arg(query)::text), 55))
        WHEN to_tsvector('russian', body) @@ terms THEN
            ts_headline('russian', body, terms, 'StartSel=【, StopSel=】, MaxFragments=2, MaxWords=14, MinWords=4')
        ELSE concat('Файл: ', name)
    END)::text AS summary,
    error::text AS error
FROM snippets
ORDER BY rank DESC, id DESC;

-- name: LockOwnedJobStatus :one
SELECT j.status FROM jobs j JOIN meetings m ON m.id = j.meeting_id
WHERE m.id = sqlc.arg(id) AND m.owner_id = sqlc.arg(owner_id)
FOR UPDATE OF j;

-- name: DeleteMaterials :exec
DELETE FROM materials WHERE meeting_id = sqlc.arg(meeting_id);

-- name: DeleteMeeting :execrows
DELETE FROM meetings WHERE id = sqlc.arg(id) AND owner_id = sqlc.arg(owner_id);
