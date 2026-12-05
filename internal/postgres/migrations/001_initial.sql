CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;

CREATE TABLE users (
    telegram_id bigint PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE meetings (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    owner_id bigint NOT NULL REFERENCES users(telegram_id),
    message_id bigint NOT NULL,
    name text NOT NULL,
    media_type text NOT NULL,
    source bytea NOT NULL CHECK (octet_length(source) BETWEEN 1 AND 20000000),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (owner_id, message_id)
);
CREATE INDEX meetings_owner_id_idx ON meetings (owner_id, id DESC);

CREATE TABLE jobs (
    meeting_id bigint PRIMARY KEY REFERENCES meetings(id) ON DELETE CASCADE,
    status text NOT NULL DEFAULT 'created'
        CHECK (status IN ('created', 'processing', 'transcribed', 'summarized', 'completed', 'failed')),
    error text,
    claim_token text,
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((status = 'failed') = (error IS NOT NULL)),
    CHECK ((status IN ('processing', 'transcribed', 'summarized')) = (claim_token IS NOT NULL))
);
CREATE INDEX jobs_status_id_idx ON jobs (status, meeting_id);

CREATE TABLE materials (
    meeting_id bigint PRIMARY KEY REFERENCES meetings(id) ON DELETE CASCADE,
    transcript text NOT NULL,
    summary text NOT NULL DEFAULT ''
);
CREATE INDEX materials_search_idx ON materials
    USING gin (lower(transcript || E'\n' || summary) public.gin_trgm_ops);
