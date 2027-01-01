-- Displayed view totals, pushed by hosts: ContentKit measures no views itself.
-- Apart from content_interaction_counts, whose every update recounts entity
-- rollups and marks the content changed for hosts' catalog sync.
CREATE TABLE content_view_counts (
    tenant_id text NOT NULL,
    content_id text NOT NULL,
    legacy_views bigint DEFAULT 0 NOT NULL,
    measured_views bigint DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT content_view_counts_check CHECK (legacy_views >= 0 AND measured_views >= 0),
    CONSTRAINT content_view_counts_pkey PRIMARY KEY (tenant_id, content_id),
    CONSTRAINT content_view_counts_content_fkey FOREIGN KEY (tenant_id, content_id) REFERENCES content_items(tenant_id, id) ON DELETE CASCADE
);
