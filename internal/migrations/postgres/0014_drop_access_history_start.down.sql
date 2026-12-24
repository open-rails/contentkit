CREATE TABLE content_access_history_start (
    tenant_id text NOT NULL,
    started_at timestamp with time zone NOT NULL,
    CONSTRAINT content_access_history_start_pkey PRIMARY KEY (tenant_id)
);
