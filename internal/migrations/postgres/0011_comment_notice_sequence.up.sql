-- A notice's sequence orders its publications and withdrawals for the inbox:
-- each change stamps greatest(sequence + 1, the clock in microseconds).
-- revision and this default stay for the previous release's pods until a
-- later release drops them.
ALTER TABLE content_comment_notifications ADD COLUMN sequence bigint DEFAULT 1 NOT NULL
    CONSTRAINT content_comment_notifications_sequence_check CHECK ((sequence > 0));
