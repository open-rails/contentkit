-- A deletion is a fact even when an import does not know its time.
-- deletion_recorded_at is when ContentKit recorded it, by the native delete or
-- an import that brings it; retention counts from deleted_at, else from it.
-- deleted_at stays NULL when unknown.
CREATE FUNCTION contentkit_deletion_recorded() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.state <> 'deleted' THEN
        NEW.deletion_recorded_at := NULL;
    ELSIF TG_OP = 'INSERT' THEN
        NEW.deletion_recorded_at := coalesce(NEW.deletion_recorded_at, clock_timestamp());
    ELSIF OLD.state <> 'deleted' THEN
        NEW.deletion_recorded_at := clock_timestamp();
    ELSE
        NEW.deletion_recorded_at := OLD.deletion_recorded_at;
    END IF;
    RETURN NEW;
END;
$$;

-- Rows deleted before this migration: their deletion time, else this
-- migration's, a fact about this system.
ALTER TABLE content_items ADD COLUMN deletion_recorded_at timestamp with time zone;
UPDATE content_items SET deletion_recorded_at = coalesce(deleted_at, now()) WHERE state = 'deleted';
ALTER TABLE content_items ADD CONSTRAINT content_items_deletion_recorded_check CHECK ((state = 'deleted') = (deletion_recorded_at IS NOT NULL));
CREATE TRIGGER content_items_deletion_recorded BEFORE INSERT OR UPDATE OF state ON content_items FOR EACH ROW EXECUTE FUNCTION contentkit_deletion_recorded();

ALTER TABLE content_versions ADD COLUMN deletion_recorded_at timestamp with time zone;
UPDATE content_versions SET deletion_recorded_at = coalesce(deleted_at, now()) WHERE state = 'deleted';
ALTER TABLE content_versions ADD CONSTRAINT content_versions_deletion_recorded_check CHECK ((state = 'deleted') = (deletion_recorded_at IS NOT NULL));
CREATE TRIGGER content_versions_deletion_recorded BEFORE INSERT OR UPDATE OF state ON content_versions FOR EACH ROW EXECUTE FUNCTION contentkit_deletion_recorded();

ALTER TABLE content_entities ADD COLUMN deletion_recorded_at timestamp with time zone;
UPDATE content_entities SET deletion_recorded_at = coalesce(deleted_at, now()) WHERE state = 'deleted';
ALTER TABLE content_entities ADD CONSTRAINT content_entities_deletion_recorded_check CHECK ((state = 'deleted') = (deletion_recorded_at IS NOT NULL));
CREATE TRIGGER content_entities_deletion_recorded BEFORE INSERT OR UPDATE OF state ON content_entities FOR EACH ROW EXECUTE FUNCTION contentkit_deletion_recorded();

DROP INDEX content_entities_purge_idx;
CREATE INDEX content_entities_purge_idx ON content_entities USING btree (tenant_id, COALESCE(deleted_at, deletion_recorded_at)) WHERE ((state = 'deleted'::text) AND (media_purged_at IS NULL));
