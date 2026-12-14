CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;

CREATE TABLE users (
    id bigint PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT now()
);
COMMENT ON COLUMN users.id IS 'Telegram user ID when positive, negated CLI user ID when negative';

-- CLI uploads have no Telegram message ID, so they take one from this sequence.
CREATE SEQUENCE cli_upload_ids;

CREATE TABLE meetings (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    owner_id bigint NOT NULL REFERENCES users(id),
    message_id bigint NOT NULL,
    name text NOT NULL,
    media_type text NOT NULL,
    source bytea NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 20000000),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (owner_id, message_id)
);
CREATE INDEX meetings_owner_id_idx ON meetings (owner_id, id DESC);
CREATE INDEX meetings_name_idx ON meetings USING gin (lower(name) public.gin_trgm_ops);

CREATE TABLE meeting_readers (
    meeting_id bigint NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
    reader_id bigint NOT NULL REFERENCES users(id),
    PRIMARY KEY (meeting_id, reader_id)
);
CREATE INDEX readers_user_idx ON meeting_readers (reader_id, meeting_id DESC);

CREATE TABLE jobs (
    meeting_id bigint PRIMARY KEY REFERENCES meetings(id) ON DELETE CASCADE,
    status text NOT NULL DEFAULT 'created'
        CHECK (status IN ('created', 'processing', 'transcribed', 'summarized', 'completed', 'failed')),
    error text,
    claim_token text,
    updated_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz,
    failed_attempts bigint NOT NULL DEFAULT 0,
    CHECK ((status = 'failed') = (error IS NOT NULL)),
    CHECK ((status IN ('processing', 'transcribed', 'summarized')) = (claim_token IS NOT NULL))
);
CREATE INDEX jobs_status_id_idx ON jobs (status, meeting_id);

CREATE TABLE materials (
    meeting_id bigint PRIMARY KEY REFERENCES meetings(id) ON DELETE CASCADE,
    transcript text NOT NULL,
    summary text NOT NULL DEFAULT '',
    search_vector tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('russian', summary), 'A') ||
        setweight(to_tsvector('russian', transcript), 'B')
    ) STORED
);
CREATE INDEX materials_search_idx ON materials
    USING gin (lower(transcript || E'\n' || summary) public.gin_trgm_ops);
CREATE INDEX materials_fts_idx ON materials USING gin (search_vector);

CREATE TABLE questions (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    meeting_id bigint NOT NULL REFERENCES meetings(id) ON DELETE CASCADE,
    author_id bigint NOT NULL REFERENCES users(id),
    question text NOT NULL,
    answer text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX questions_history_idx ON questions (meeting_id, author_id, id DESC);
