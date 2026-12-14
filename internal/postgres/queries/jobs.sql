-- name: NextCreatedJob :one
SELECT m.id, m.name, m.media_type, m.source
FROM jobs j JOIN meetings m ON m.id = j.meeting_id
WHERE j.status = 'created'
ORDER BY j.meeting_id
LIMIT 1
FOR UPDATE OF j SKIP LOCKED;

-- name: MarkJobClaimed :exec
UPDATE jobs SET status = 'processing', updated_at = now(), started_at = now(),
    claim_token = sqlc.arg(claim_token)::text
WHERE meeting_id = sqlc.arg(meeting_id);

-- name: ClaimedJobStatus :one
SELECT status FROM jobs
WHERE meeting_id = sqlc.arg(meeting_id)
    AND (claim_token = sqlc.arg(claim_token)::text OR status = 'completed')
FOR UPDATE;

-- name: ClaimedTranscript :one
SELECT m.transcript FROM materials m JOIN jobs j USING (meeting_id)
WHERE j.meeting_id = sqlc.arg(meeting_id) AND j.claim_token = sqlc.arg(claim_token)::text
    AND j.status = 'transcribed';

-- name: TransitionJob :execrows
UPDATE jobs SET status = sqlc.arg(to_status)::text, updated_at = now(), error = NULL,
    claim_token = CASE WHEN sqlc.arg(to_status)::text IN ('created', 'completed') THEN NULL ELSE claim_token END
WHERE meeting_id = sqlc.arg(meeting_id)
    AND status = sqlc.arg(from_status)::text
    AND coalesce(claim_token, '') = sqlc.arg(claim_token)::text;

-- name: InsertTranscript :exec
INSERT INTO materials (meeting_id, transcript) VALUES (sqlc.arg(meeting_id), sqlc.arg(transcript));

-- name: UpdateSummary :execrows
UPDATE materials SET summary = sqlc.arg(summary) WHERE meeting_id = sqlc.arg(meeting_id);

-- name: FailJob :execrows
UPDATE jobs SET status = 'failed', failed_attempts = failed_attempts + 1, updated_at = now(),
    error = sqlc.arg(error)::text, claim_token = NULL
WHERE meeting_id = sqlc.arg(meeting_id)
    AND claim_token = sqlc.arg(claim_token)::text
    AND status = sqlc.arg(from_status)::text
    AND status IN ('processing', 'transcribed', 'summarized');

-- name: RequeueJob :one
WITH reset AS (
    UPDATE jobs SET status = 'created', updated_at = now(), claim_token = NULL
    WHERE jobs.meeting_id = sqlc.arg(meeting_id)
        AND jobs.claim_token = sqlc.arg(claim_token)::text
        AND jobs.status IN ('processing', 'transcribed', 'summarized')
    RETURNING jobs.meeting_id
), deleted AS (
    DELETE FROM materials USING reset WHERE materials.meeting_id = reset.meeting_id
)
SELECT EXISTS (SELECT 1 FROM reset) AS changed;

-- name: RecoverJobs :many
WITH reset AS (
    UPDATE jobs SET status = 'created', updated_at = now(), claim_token = NULL
    WHERE jobs.status IN ('processing', 'transcribed', 'summarized')
    RETURNING jobs.meeting_id
), deleted AS (
    DELETE FROM materials USING reset WHERE materials.meeting_id = reset.meeting_id
)
SELECT meeting_id FROM reset;
