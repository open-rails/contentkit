-- User-submitted comment reports for moderation review.
CREATE TABLE IF NOT EXISTS content_comment_reports (
    id uuid DEFAULT uuidv7() NOT NULL,
    tenant_id text NOT NULL,
    comment_id uuid NOT NULL,
    reporter_id text NOT NULL,
    reason text NOT NULL,
    details text DEFAULT ''::text NOT NULL,
    status text DEFAULT 'open'::text NOT NULL,
    resolved_by text,
    resolved_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT content_comment_reports_pkey PRIMARY KEY (tenant_id, id),
    CONSTRAINT content_comment_reports_comment_fkey FOREIGN KEY (tenant_id, comment_id) REFERENCES content_comments(tenant_id, id) ON DELETE CASCADE,
    CONSTRAINT content_comment_reports_status_ck CHECK ((status = ANY (ARRAY['open'::text, 'resolved'::text, 'dismissed'::text])))
);

-- One open report per reporter per comment prevents duplicate report spam.
CREATE UNIQUE INDEX IF NOT EXISTS content_comment_reports_open_uq
    ON content_comment_reports USING btree (tenant_id, comment_id, reporter_id)
    WHERE (status = 'open'::text);

-- Moderation queue order: open reports oldest first.
CREATE INDEX IF NOT EXISTS content_comment_reports_open_idx
    ON content_comment_reports USING btree (tenant_id, created_at, id)
    WHERE (status = 'open'::text);

CREATE INDEX IF NOT EXISTS content_comment_reports_comment_idx
    ON content_comment_reports USING btree (tenant_id, comment_id);

CREATE INDEX IF NOT EXISTS content_comment_reports_reporter_idx
    ON content_comment_reports USING btree (tenant_id, reporter_id);
