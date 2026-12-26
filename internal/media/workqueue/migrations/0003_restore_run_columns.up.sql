-- v0.174.11 and older media workers and hosts still read and write these.
ALTER TABLE encode_run
    ADD COLUMN IF NOT EXISTS tenant_id text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS source_key text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS class text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS updated_at timestamptz NOT NULL DEFAULT now();
