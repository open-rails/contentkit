-- A reading may be known to have happened without its first day: an import
-- that sends no first read leaves it unknown. Opened is last_seen_at.
ALTER TABLE reading_state DROP CONSTRAINT reading_state_opened_check;
ALTER TABLE reading_state ADD CONSTRAINT reading_state_first_day_check CHECK ((first_day IS NULL OR last_seen_at IS NOT NULL));
