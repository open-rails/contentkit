-- External ranking snapshots pushed by hosts or User Intelligence.
-- ContentKit stores and orders by these snapshots in PostgreSQL without
-- computing behavioral telemetry or ML rankings internally.

CREATE TABLE IF NOT EXISTS ranking_snapshots (
    app_id      TEXT NOT NULL,
    ranking_key TEXT NOT NULL,
    content_id  UUID NOT NULL,
    rank_order  INTEGER NOT NULL,
    score       DOUBLE PRECISION NOT NULL DEFAULT 0,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (app_id, ranking_key, content_id)
);

CREATE INDEX IF NOT EXISTS idx_ranking_snapshots_order
    ON ranking_snapshots (app_id, ranking_key, rank_order ASC, content_id ASC);
