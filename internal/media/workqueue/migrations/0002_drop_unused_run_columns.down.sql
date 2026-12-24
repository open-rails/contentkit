ALTER TABLE encode_run
    ADD COLUMN tenant_id text NOT NULL DEFAULT '',
    ADD COLUMN source_key text NOT NULL DEFAULT '',
    ADD COLUMN class text NOT NULL DEFAULT '',
    ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();

CREATE INDEX encode_run_active_tenant_idx ON encode_run (tenant_id, state)
    WHERE state IN ('planned', 'encoding', 'assembling');
