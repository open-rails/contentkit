-- Drop public search index, dirty queues, backfill state, and recent searches
-- (public search is now owned by user-intelligence). Management quick-search
-- views (content_management_content_names / content_management_entity_names)
-- and their PGroonga/normalization helpers remain intact.
DROP TABLE IF EXISTS content_search_documents;
DROP TABLE IF EXISTS content_search_dirty;
DROP TABLE IF EXISTS content_search_entity_dirty;
DROP TABLE IF EXISTS content_search_invalid;
DROP TABLE IF EXISTS content_search_backfill;
DROP TABLE IF EXISTS content_searches;
DROP FUNCTION IF EXISTS contentkit_search_text(text, text[], text[]);
DROP FUNCTION IF EXISTS contentkit_bump_dirty_revision();
