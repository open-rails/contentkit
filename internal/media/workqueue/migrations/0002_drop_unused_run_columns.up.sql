DROP INDEX IF EXISTS encode_run_active_tenant_idx;

ALTER TABLE encode_run
    DROP COLUMN IF EXISTS tenant_id,
    DROP COLUMN IF EXISTS source_key,
    DROP COLUMN IF EXISTS class,
    DROP COLUMN IF EXISTS updated_at;
