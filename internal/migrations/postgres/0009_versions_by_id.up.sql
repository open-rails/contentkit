-- A version is addressed by its own id. Its media item is its folder,
-- {kind}/{version id}/: the cache row is keyed by that id alone, and a
-- version's access history is found by its id.
DO $ckdo$
BEGIN
    -- The catalog and account tables may share a schema: whichever of the two
    -- migrations runs first re-keys the shared table.
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = current_schema()
               AND table_name = 'content_media_items' AND column_name = 'content_version_id') THEN
        UPDATE content_media_items SET content_id = content_version_id WHERE content_version_id <> '';
        ALTER TABLE content_media_items DROP CONSTRAINT content_media_items_pkey, DROP COLUMN content_version_id;
        ALTER TABLE content_media_items ADD CONSTRAINT content_media_items_pkey PRIMARY KEY (tenant_id, content_kind, content_id);
    END IF;
END
$ckdo$;

-- Purging a content deletes its history by content_id (the existing index);
-- a version's history is found by its id.
CREATE INDEX IF NOT EXISTS content_access_history_by_version ON content_access_history USING btree (tenant_id, version_id, occurred_at, id);

-- Work queued before this release names a version beside its parent: a
-- release job's args ({content, version}), a media job's ref and a video
-- run's ({content_id: parent, content_version_id: version}). This catalog's
-- (its release queues, its apps' media partitions) are rewritten to name the
-- version alone, in every River schema of the database it may change, with
-- River's unique key recomputed for the new args (sha256 of "&kind=K&args="
-- and the args object with its keys sorted), so a job queued later for the
-- same work joins it. Running jobs go first. A rewritten job whose key a
-- waiting job holds is redundant and dropped; one whose key a running job
-- holds follows it ("after", as the runtime queues a follow-up); a running
-- job keeps running, without the key when another holds it. Finished jobs
-- are history and left as they are.
DO $ckdo$
DECLARE
    queues text[];
    partitions text[];
    s text;
    r record;
    args jsonb;
    key bytea;
    holder bigint;
    holder_state text;
    redundant boolean;
    hops int;
BEGIN
    SELECT coalesce(array_agg('contentkit_publication_' || left(encode(sha256(convert_to(catalog_key, 'UTF8')), 'hex'), 32)), '{}'),
           coalesce(array_agg('tenant_' || tenant_id || '_app_' || app_id), '{}')
      INTO queues, partitions FROM content_app_bindings;
    IF cardinality(queues) = 0 THEN
        RETURN;
    END IF;
    FOR s IN SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE c.relname = 'river_job' AND c.relkind IN ('r', 'p') AND has_schema_privilege(n.oid, 'USAGE')
               AND has_table_privilege(c.oid, 'SELECT') AND has_table_privilege(c.oid, 'UPDATE') AND has_table_privilege(c.oid, 'DELETE')
               AND (SELECT count(*) FROM pg_attribute a WHERE a.attrelid = c.oid AND NOT a.attisdropped
                     AND a.attname IN ('args', 'kind', 'queue', 'state', 'finalized_at', 'unique_key', 'unique_states')) = 7
             ORDER BY 1 LOOP
      -- Another deployment's schema may be dropped meanwhile.
      BEGIN
        FOR r IN EXECUTE format($q$
SELECT j.id, j.kind, j.state::text AS state, j.unique_key IS NOT NULL AS had_key,
       CASE WHEN j.kind = 'contentkit_publication' THEN j.args - 'content'
            ELSE jsonb_set(j.args, '{ref}', ((j.args->'ref') - 'content_version_id')
                 || jsonb_build_object('content_id', j.args->'ref'->>'content_version_id')) END AS args
  FROM %1$I.river_job j
 WHERE j.finalized_at IS NULL
   AND (j.kind = 'contentkit_publication' AND j.queue = ANY($1) AND j.args ? 'content'
        OR j.kind IN ('contentkit_media_ingest', 'contentkit_media_derivatives', 'contentkit_media_gc')
           AND j.args->'ref'->>'tenant_id' = ANY($2) AND coalesce(j.args->'ref'->>'content_version_id', '') <> '')
 ORDER BY j.state = 'running' DESC, j.id
   FOR UPDATE
$q$, s) USING queues, partitions LOOP
            args := r.args;
            key := NULL;
            redundant := false;
            hops := 0;
            WHILE r.had_key LOOP
                SELECT sha256(convert_to('&kind=' || r.kind || '&args={' || string_agg(to_json(e.key)::text || ':' || CASE
                         WHEN e.key = 'ref' THEN '{"tenant_id":' || to_json(e.value->>'tenant_id')::text
                             || ',"content_kind":' || to_json(e.value->>'content_kind')::text
                             || ',"content_id":' || to_json(e.value->>'content_id')::text || '}'
                         WHEN jsonb_typeof(e.value) = 'string' THEN to_json(e.value #>> '{}')::text
                         ELSE e.value::text END, ',' ORDER BY e.key COLLATE "C") || '}', 'UTF8'))
                  INTO key FROM jsonb_each(args) e;
                EXECUTE format($q$
SELECT o.id, o.state::text FROM %1$I.river_job o
 WHERE o.unique_key = $1 AND o.id <> $2 AND o.unique_states IS NOT NULL AND %1$I.river_job_state_in_bitmask(o.unique_states, o.state)
$q$, s) INTO holder, holder_state USING key, r.id;
                EXIT WHEN holder IS NULL;
                IF r.state = 'running' OR holder_state <> 'running' OR hops = 8 THEN
                    redundant := r.state <> 'running' AND holder_state <> 'running';
                    key := NULL;
                    EXIT;
                END IF;
                args := jsonb_set(args, '{after}', to_jsonb(holder));
                hops := hops + 1;
            END LOOP;
            IF redundant THEN
                EXECUTE format('DELETE FROM %1$I.river_job WHERE id = $1', s) USING r.id;
            ELSE
                EXECUTE format('UPDATE %1$I.river_job SET args = $2, unique_key = $3 WHERE id = $1', s) USING r.id, args, key;
            END IF;
        END LOOP;
      EXCEPTION WHEN undefined_table OR invalid_schema_name OR undefined_function THEN
        NULL;
      END;
    END LOOP;
    -- A media worker's video runs, keyed by their item's ref: an interrupted
    -- conversion resumes from its chunks.
    FOR s IN SELECT n.nspname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE c.relname = 'encode_run' AND c.relkind IN ('r', 'p') AND has_schema_privilege(n.oid, 'USAGE')
               AND has_table_privilege(c.oid, 'SELECT') AND has_table_privilege(c.oid, 'UPDATE') AND has_table_privilege(c.oid, 'DELETE')
               AND (SELECT count(*) FROM pg_attribute a WHERE a.attrelid = c.oid AND NOT a.attisdropped
                     AND a.attname IN ('ref', 'file_name', 'source_name', 'source_etag', 'spec', 'rung')) = 6
             ORDER BY 1 LOOP
      BEGIN
        EXECUTE format($q$
UPDATE %1$I.encode_run r SET ref = (r.ref - 'content_version_id') || jsonb_build_object('content_id', r.ref->>'content_version_id')
 WHERE r.ref->>'tenant_id' = ANY($1) AND coalesce(r.ref->>'content_version_id', '') <> ''
   AND NOT EXISTS (SELECT 1 FROM %1$I.encode_run o
                    WHERE o.ref = (r.ref - 'content_version_id') || jsonb_build_object('content_id', r.ref->>'content_version_id')
                      AND o.file_name = r.file_name AND o.source_name = r.source_name AND o.source_etag = r.source_etag
                      AND o.spec = r.spec AND o.rung = r.rung)
$q$, s) USING partitions;
        -- One already in the new form makes the old run redundant.
        EXECUTE format($q$
DELETE FROM %1$I.encode_run r WHERE r.ref->>'tenant_id' = ANY($1) AND coalesce(r.ref->>'content_version_id', '') <> ''
$q$, s) USING partitions;
      EXCEPTION WHEN undefined_table OR invalid_schema_name THEN
        NULL;
      END;
    END LOOP;
END
$ckdo$;
