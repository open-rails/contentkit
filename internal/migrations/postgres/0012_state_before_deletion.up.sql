-- A restore brings an item back in the state it was deleted from. Whether it
-- was ever published (published) does not say: an unpublished item stays
-- published=true.
ALTER TABLE content_items ADD COLUMN state_before_deletion text;
-- Items deleted before this column: what restore assumed until now.
UPDATE content_items SET state_before_deletion = CASE WHEN published OR publish_at IS NOT NULL THEN 'published' ELSE 'draft' END
 WHERE state = 'deleted';
ALTER TABLE content_items ADD CONSTRAINT content_items_state_before_deletion_check
 CHECK ((state = 'deleted') = (state_before_deletion IS NOT NULL) AND state_before_deletion IN ('draft', 'published'));
