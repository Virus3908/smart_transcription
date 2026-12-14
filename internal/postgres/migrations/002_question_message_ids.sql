ALTER TABLE questions ADD COLUMN message_id bigint;
ALTER TABLE questions ADD UNIQUE (author_id, message_id);
