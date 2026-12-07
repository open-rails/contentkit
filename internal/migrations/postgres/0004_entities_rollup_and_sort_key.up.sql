-- Add denormalized title sort keys on content_facets and transactionally maintained
-- entity content/count rollups for /entities directory counts and automatic covers.

ALTER TABLE content_facets
    ADD COLUMN IF NOT EXISTS sort_key text DEFAULT ''::text NOT NULL,
    ADD COLUMN IF NOT EXISTS original_sort_key text DEFAULT ''::text NOT NULL,
    ADD COLUMN IF NOT EXISTS sort_keys jsonb DEFAULT '{}'::jsonb NOT NULL;

DO $ckck$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'content_facets'::regclass
          AND conname = 'content_facets_sort_keys_check'
    ) THEN
        ALTER TABLE content_facets
            ADD CONSTRAINT content_facets_sort_keys_check CHECK ((jsonb_typeof(sort_keys) = 'object'::text));
    END IF;
END
$ckck$;

UPDATE content_facets f
SET sort_key = calc.sort_key,
    original_sort_key = calc.original_sort_key,
    sort_keys = calc.sort_keys
FROM (
    SELECT
        v.tenant_id,
        v.id AS version_id,
        lower(COALESCE(v.original_title, ''::text)) AS original_sort_key,
        COALESCE(def.sk, ''::text) AS sort_key,
        COALESCE(ov.sort_keys, '{}'::jsonb) AS sort_keys
    FROM content_versions v
    LEFT JOIN LATERAL (
        SELECT lower(COALESCE(NULLIF(t.sort_key, ''::text), NULLIF(t.title, ''::text), ''::text)) AS sk
        FROM content_version_text t
        WHERE t.tenant_id = v.tenant_id
          AND t.version_id = v.id
        ORDER BY array_position(v.languages, t.language), t.language
        LIMIT 1
    ) def ON true
    LEFT JOIN LATERAL (
        SELECT jsonb_object_agg(
            t.language,
            lower(COALESCE(NULLIF(t.sort_key, ''::text), NULLIF(t.title, ''::text), ''::text))
        ) AS sort_keys
        FROM content_version_text t
        WHERE t.tenant_id = v.tenant_id
          AND t.version_id = v.id
          AND lower(COALESCE(NULLIF(t.sort_key, ''::text), NULLIF(t.title, ''::text), ''::text)) <> COALESCE(def.sk, ''::text)
    ) ov ON true
) calc
WHERE f.tenant_id = calc.tenant_id
  AND f.version_id = calc.version_id
  AND (f.sort_key, f.original_sort_key, f.sort_keys)
      IS DISTINCT FROM (calc.sort_key, calc.original_sort_key, calc.sort_keys);

CREATE INDEX IF NOT EXISTS content_facets_kind_sort_key_idx
    ON content_facets USING btree (tenant_id, kind, sort_key, content_id)
    WHERE (NOT deleted);

CREATE INDEX IF NOT EXISTS content_facets_kind_orig_sort_key_idx
    ON content_facets USING btree (tenant_id, kind, COALESCE(NULLIF(sort_key, ''::text), original_sort_key), content_id)
    WHERE (NOT deleted);

CREATE INDEX IF NOT EXISTS content_facets_sort_key_idx
    ON content_facets USING btree (tenant_id, sort_key, content_id)
    WHERE (NOT deleted);

CREATE INDEX IF NOT EXISTS content_facets_orig_sort_key_idx
    ON content_facets USING btree (tenant_id, COALESCE(NULLIF(sort_key, ''::text), original_sort_key), content_id)
    WHERE (NOT deleted);

CREATE INDEX IF NOT EXISTS content_facets_sort_keys_override_idx
    ON content_facets USING btree (tenant_id, kind, content_id)
    WHERE (NOT deleted AND sort_keys <> '{}'::jsonb);

CREATE INDEX IF NOT EXISTS content_facets_live_from_idx
    ON content_facets USING btree (tenant_id, live_from DESC)
    WHERE (NOT deleted AND released AND live_from IS NOT NULL);

CREATE TABLE IF NOT EXISTS content_entity_contents (
    tenant_id       text NOT NULL,
    entity_id       text NOT NULL,
    content_id      text NOT NULL,
    kind            text NOT NULL,
    languages       text[] DEFAULT '{}'::text[] NOT NULL,
    published_at    timestamp with time zone,
    public_cover    boolean DEFAULT false NOT NULL,
    public_cover_at timestamp with time zone,
    favorites       integer DEFAULT 0 NOT NULL,
    CONSTRAINT content_entity_contents_pkey PRIMARY KEY (tenant_id, entity_id, content_id)
);

CREATE INDEX IF NOT EXISTS content_entity_contents_content_idx
    ON content_entity_contents USING btree (tenant_id, content_id);

CREATE INDEX IF NOT EXISTS content_entity_contents_cover_idx
    ON content_entity_contents USING btree (tenant_id, entity_id, favorites DESC, published_at DESC NULLS LAST, content_id ASC);

CREATE INDEX IF NOT EXISTS content_entity_contents_public_cover_idx
    ON content_entity_contents USING btree (tenant_id, entity_id, favorites DESC, published_at DESC NULLS LAST, content_id ASC)
    WHERE (public_cover OR public_cover_at IS NOT NULL);

CREATE TABLE IF NOT EXISTS content_entity_counts (
    tenant_id     text NOT NULL,
    entity_id     text NOT NULL,
    content_kind  text NOT NULL,
    language      text NOT NULL,
    content_count integer NOT NULL,
    CONSTRAINT content_entity_counts_nonneg CHECK (content_count >= 0),
    CONSTRAINT content_entity_counts_pkey PRIMARY KEY (tenant_id, entity_id, content_kind, language)
);

CREATE INDEX IF NOT EXISTS content_entity_counts_kind_lang_count_idx
    ON content_entity_counts USING btree (tenant_id, content_kind, language, content_count DESC, entity_id ASC);

CREATE INDEX IF NOT EXISTS content_entity_counts_kind_lang_entity_idx
    ON content_entity_counts USING btree (tenant_id, content_kind, language, entity_id ASC);

INSERT INTO content_entity_contents (
    tenant_id, entity_id, content_id, kind, languages, published_at, public_cover, public_cover_at, favorites
)
SELECT
    f.tenant_id,
    m.entity_id,
    f.content_id,
    min(f.kind) AS kind,
    COALESCE(array_agg(DISTINCT l.lang ORDER BY l.lang) FILTER (WHERE l.lang IS NOT NULL AND l.lang <> ''::text), '{}'::text[]) AS languages,
    max(f.published_at) AS published_at,
    bool_or(f.access_level = 'public'::text) AS public_cover,
    min(pub_rel.at) AS public_cover_at,
    COALESCE(max(ic.favorites), 0) AS favorites
FROM content_facets f
CROSS JOIN LATERAL unnest(array_append(f.entity_ids, f.owner_entity_id)) AS m(entity_id)
LEFT JOIN LATERAL unnest(f.languages) AS l(lang) ON true
LEFT JOIN LATERAL (
    SELECT min((rel->>'at')::timestamptz) AS at
    FROM jsonb_array_elements(f.access_releases) AS rel
    WHERE rel->>'level' = 'public'::text
) pub_rel ON true
LEFT JOIN content_interaction_counts ic
    ON ic.tenant_id = f.tenant_id
   AND ic.content_kind = f.kind
   AND ic.content_id = f.content_id
   AND ic.content_version_id IS NULL
WHERE NOT f.deleted
  AND f.released
  AND m.entity_id IS NOT NULL
GROUP BY f.tenant_id, m.entity_id, f.content_id
ON CONFLICT (tenant_id, entity_id, content_id) DO UPDATE SET
    kind = EXCLUDED.kind,
    languages = EXCLUDED.languages,
    published_at = EXCLUDED.published_at,
    public_cover = EXCLUDED.public_cover,
    public_cover_at = EXCLUDED.public_cover_at,
    favorites = EXCLUDED.favorites;

INSERT INTO content_entity_counts (tenant_id, entity_id, content_kind, language, content_count)
SELECT
    cec.tenant_id,
    cec.entity_id,
    k.content_kind,
    l.language,
    count(*)::integer
FROM content_entity_contents cec
CROSS JOIN LATERAL (VALUES (cec.kind), (''::text)) AS k(content_kind)
CROSS JOIN LATERAL unnest(array_append(cec.languages, ''::text)) AS l(language)
GROUP BY cec.tenant_id, cec.entity_id, k.content_kind, l.language
ON CONFLICT (tenant_id, entity_id, content_kind, language) DO UPDATE SET
    content_count = EXCLUDED.content_count;

DO $ckdo$
BEGIN
    EXECUTE replace($ckfn$
CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_sync_facet_sort_keys(p_tenants text[], p_versions text[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
BEGIN
    IF coalesce(cardinality(p_tenants), 0) = 0 THEN
        RETURN;
    END IF;
    UPDATE "__contentkit_schema__".content_facets f
    SET sort_key = calc.sort_key,
        original_sort_key = calc.original_sort_key,
        sort_keys = calc.sort_keys
    FROM (
        SELECT
            v.tenant_id,
            v.id AS version_id,
            lower(COALESCE(v.original_title, ''::text)) AS original_sort_key,
            COALESCE(def.sk, ''::text) AS sort_key,
            COALESCE(ov.sort_keys, '{}'::jsonb) AS sort_keys
        FROM (
            SELECT DISTINCT t, vid
            FROM unnest(p_tenants, p_versions) AS u(t, vid)
        ) req
        JOIN "__contentkit_schema__".content_versions v
            ON v.tenant_id = req.t AND v.id = req.vid
        LEFT JOIN LATERAL (
            SELECT lower(COALESCE(NULLIF(t.sort_key, ''::text), NULLIF(t.title, ''::text), ''::text)) AS sk
            FROM "__contentkit_schema__".content_version_text t
            WHERE t.tenant_id = v.tenant_id AND t.version_id = v.id
            ORDER BY array_position(v.languages, t.language), t.language
            LIMIT 1
        ) def ON true
        LEFT JOIN LATERAL (
            SELECT jsonb_object_agg(
                t.language,
                lower(COALESCE(NULLIF(t.sort_key, ''::text), NULLIF(t.title, ''::text), ''::text))
            ) AS sort_keys
            FROM "__contentkit_schema__".content_version_text t
            WHERE t.tenant_id = v.tenant_id
              AND t.version_id = v.id
              AND lower(COALESCE(NULLIF(t.sort_key, ''::text), NULLIF(t.title, ''::text), ''::text)) <> COALESCE(def.sk, ''::text)
        ) ov ON true
    ) calc
    WHERE f.tenant_id = calc.tenant_id
      AND f.version_id = calc.version_id
      AND (f.sort_key, f.original_sort_key, f.sort_keys)
          IS DISTINCT FROM (calc.sort_key, calc.original_sort_key, calc.sort_keys);
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_vtext_sort_key_ins() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    versions text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(version_id)
    INTO tenants, versions
    FROM (SELECT DISTINCT tenant_id, version_id FROM new_rows) s;
    PERFORM "__contentkit_schema__".contentkit_sync_facet_sort_keys(tenants, versions);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_vtext_sort_key_upd() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    versions text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(version_id)
    INTO tenants, versions
    FROM (
        SELECT DISTINCT coalesce(n.tenant_id, o.tenant_id) AS tenant_id,
                        coalesce(n.version_id, o.version_id) AS version_id
        FROM old_rows o
        FULL OUTER JOIN new_rows n
            ON n.tenant_id = o.tenant_id
           AND n.version_id = o.version_id
           AND n.language = o.language
        WHERE o.version_id IS NULL
           OR n.version_id IS NULL
           OR (o.title, o.sort_key) IS DISTINCT FROM (n.title, n.sort_key)
    ) s;
    PERFORM "__contentkit_schema__".contentkit_sync_facet_sort_keys(tenants, versions);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_vtext_sort_key_del() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    versions text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(version_id)
    INTO tenants, versions
    FROM (SELECT DISTINCT tenant_id, version_id FROM old_rows) s;
    PERFORM "__contentkit_schema__".contentkit_sync_facet_sort_keys(tenants, versions);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_versions_sort_key_upd() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    versions text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(version_id)
    INTO tenants, versions
    FROM (
        SELECT DISTINCT coalesce(n.tenant_id, o.tenant_id) AS tenant_id,
                        coalesce(n.id, o.id) AS version_id
        FROM old_rows o
        FULL OUTER JOIN new_rows n ON n.tenant_id = o.tenant_id AND n.id = o.id
        WHERE o.id IS NULL
           OR n.id IS NULL
           OR (o.original_title, o.languages) IS DISTINCT FROM (n.original_title, n.languages)
    ) s;
    PERFORM "__contentkit_schema__".contentkit_sync_facet_sort_keys(tenants, versions);
    RETURN NULL;
END
$$;

-- Synchronizes content_entity_contents and content_entity_counts for affected
-- content items. Deltas within a statement are applied to content_entity_counts
-- in strict primary-key order (tenant_id, entity_id, content_kind, language),
-- which is deadlock-free under ContentKit's single-statement-per-transaction
-- facet refresh pattern (RefreshFacets / refreshFacets).
CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_sync_entity_rollup(p_tenants text[], p_contents text[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    lock_ns integer := ('"__contentkit_schema__".content_facets'::regclass)::oid::integer;
    rec record;
    d record;
    remaining integer;
BEGIN
    IF coalesce(cardinality(p_tenants), 0) = 0 THEN
        RETURN;
    END IF;

    -- Serialize concurrent per-content rollup updates using bounded 256-bucket
    -- striped locks in ascending order so bulk imports never exhaust
    -- max_locks_per_transaction while multi-version facet changes and favorite
    -- updates on the same content never suffer write skew.
    FOR rec IN
        SELECT DISTINCT (hashtext(u.t || ':' || u.c) & 255) AS bucket
        FROM unnest(p_tenants, p_contents) AS u(t, c)
        ORDER BY 1
    LOOP
        PERFORM pg_advisory_xact_lock(lock_ns, rec.bucket);
    END LOOP;

    FOR d IN
        WITH affected(tenant_id, content_id) AS (
            SELECT DISTINCT u.t, u.c
            FROM unnest(p_tenants, p_contents) AS u(t, c)
        ),
        existing AS (
            SELECT cec.tenant_id, cec.entity_id, cec.content_id, cec.kind, cec.languages
            FROM affected a
            JOIN "__contentkit_schema__".content_entity_contents cec
                ON cec.tenant_id = a.tenant_id AND cec.content_id = a.content_id
        ),
        desired AS (
            SELECT
                f.tenant_id,
                m.entity_id,
                f.content_id,
                min(f.kind) AS kind,
                COALESCE(array_agg(DISTINCT l.lang ORDER BY l.lang) FILTER (WHERE l.lang IS NOT NULL AND l.lang <> ''::text), '{}'::text[]) AS languages,
                max(f.published_at) AS published_at,
                bool_or(f.access_level = 'public'::text) AS public_cover,
                min(pub_rel.at) AS public_cover_at,
                COALESCE(max(ic.favorites), 0) AS favorites
            FROM affected a
            JOIN "__contentkit_schema__".content_facets f
                ON f.tenant_id = a.tenant_id
               AND f.content_id = a.content_id
               AND NOT f.deleted
               AND f.released
            CROSS JOIN LATERAL unnest(array_append(f.entity_ids, f.owner_entity_id)) AS m(entity_id)
            LEFT JOIN LATERAL unnest(f.languages) AS l(lang) ON true
            LEFT JOIN LATERAL (
                SELECT min((rel->>'at')::timestamptz) AS at
                FROM jsonb_array_elements(f.access_releases) AS rel
                WHERE rel->>'level' = 'public'::text
            ) pub_rel ON true
            LEFT JOIN "__contentkit_schema__".content_interaction_counts ic
                ON ic.tenant_id = f.tenant_id
               AND ic.content_kind = f.kind
               AND ic.content_id = f.content_id
               AND ic.content_version_id IS NULL
            WHERE m.entity_id IS NOT NULL
            GROUP BY f.tenant_id, m.entity_id, f.content_id
        ),
        deleted AS (
            DELETE FROM "__contentkit_schema__".content_entity_contents cec
            USING affected a
            WHERE cec.tenant_id = a.tenant_id
              AND cec.content_id = a.content_id
              AND NOT EXISTS (
                  SELECT 1
                  FROM desired dd
                  WHERE dd.tenant_id = cec.tenant_id
                    AND dd.entity_id = cec.entity_id
                    AND dd.content_id = cec.content_id
              )
        ),
        upserted AS (
            INSERT INTO "__contentkit_schema__".content_entity_contents (
                tenant_id, entity_id, content_id, kind, languages, published_at, public_cover, public_cover_at, favorites
            )
            SELECT tenant_id, entity_id, content_id, kind, languages, published_at, public_cover, public_cover_at, favorites
            FROM desired
            ON CONFLICT (tenant_id, entity_id, content_id) DO UPDATE SET
                kind = EXCLUDED.kind,
                languages = EXCLUDED.languages,
                published_at = EXCLUDED.published_at,
                public_cover = EXCLUDED.public_cover,
                public_cover_at = EXCLUDED.public_cover_at,
                favorites = EXCLUDED.favorites
            WHERE (
                "__contentkit_schema__".content_entity_contents.kind,
                "__contentkit_schema__".content_entity_contents.languages,
                "__contentkit_schema__".content_entity_contents.published_at,
                "__contentkit_schema__".content_entity_contents.public_cover,
                "__contentkit_schema__".content_entity_contents.public_cover_at,
                "__contentkit_schema__".content_entity_contents.favorites
            ) IS DISTINCT FROM (
                EXCLUDED.kind,
                EXCLUDED.languages,
                EXCLUDED.published_at,
                EXCLUDED.public_cover,
                EXCLUDED.public_cover_at,
                EXCLUDED.favorites
            )
        ),
        raw_deltas AS (
            SELECT e.tenant_id, e.entity_id, k.content_kind, l.language, -1 AS delta
            FROM existing e
            CROSS JOIN LATERAL (VALUES (e.kind), (''::text)) AS k(content_kind)
            CROSS JOIN LATERAL unnest(array_append(e.languages, ''::text)) AS l(language)
            UNION ALL
            SELECT dd.tenant_id, dd.entity_id, k.content_kind, l.language, 1 AS delta
            FROM desired dd
            CROSS JOIN LATERAL (VALUES (dd.kind), (''::text)) AS k(content_kind)
            CROSS JOIN LATERAL unnest(array_append(dd.languages, ''::text)) AS l(language)
        )
        SELECT tenant_id, entity_id, content_kind, language, sum(delta)::integer AS delta
        FROM raw_deltas
        GROUP BY tenant_id, entity_id, content_kind, language
        HAVING sum(delta) <> 0
        ORDER BY tenant_id, entity_id, content_kind, language
    LOOP
        IF d.delta > 0 THEN
            INSERT INTO "__contentkit_schema__".content_entity_counts (
                tenant_id, entity_id, content_kind, language, content_count
            )
            VALUES (d.tenant_id, d.entity_id, d.content_kind, d.language, d.delta)
            ON CONFLICT (tenant_id, entity_id, content_kind, language) DO UPDATE SET
                content_count = "__contentkit_schema__".content_entity_counts.content_count + EXCLUDED.content_count;
        ELSE
            UPDATE "__contentkit_schema__".content_entity_counts
            SET content_count = GREATEST(content_count + d.delta, 0)
            WHERE tenant_id = d.tenant_id
              AND entity_id = d.entity_id
              AND content_kind = d.content_kind
              AND language = d.language
            RETURNING content_count INTO remaining;
            IF FOUND AND remaining <= 0 THEN
                DELETE FROM "__contentkit_schema__".content_entity_counts
                WHERE tenant_id = d.tenant_id
                  AND entity_id = d.entity_id
                  AND content_kind = d.content_kind
                  AND language = d.language
                  AND content_count <= 0;
            END IF;
        END IF;
    END LOOP;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_facets_rollup_ins() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    contents text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(content_id)
    INTO tenants, contents
    FROM (
        SELECT DISTINCT tenant_id, content_id
        FROM new_rows
        WHERE NOT deleted AND released
    ) s;
    PERFORM "__contentkit_schema__".contentkit_sync_entity_rollup(tenants, contents);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_facets_rollup_upd() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    contents text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(content_id)
    INTO tenants, contents
    FROM (
        WITH changed AS (
            SELECT
                o.tenant_id AS old_tenant, o.content_id AS old_content,
                n.tenant_id AS new_tenant, n.content_id AS new_content
            FROM old_rows o
            FULL OUTER JOIN new_rows n ON n.tenant_id = o.tenant_id AND n.version_id = o.version_id
            WHERE ((o.version_id IS NOT NULL AND NOT o.deleted AND o.released)
                   OR (n.version_id IS NOT NULL AND NOT n.deleted AND n.released))
              AND (o.version_id IS NULL
                   OR n.version_id IS NULL
                   OR (o.content_id, o.kind, o.deleted, o.released, o.languages, o.entity_ids, o.owner_entity_id, o.published_at, o.access_level, o.access_releases)
                      IS DISTINCT FROM
                      (n.content_id, n.kind, n.deleted, n.released, n.languages, n.entity_ids, n.owner_entity_id, n.published_at, n.access_level, n.access_releases))
        )
        SELECT old_tenant AS tenant_id, old_content AS content_id FROM changed WHERE old_content IS NOT NULL
        UNION
        SELECT new_tenant AS tenant_id, new_content AS content_id FROM changed WHERE new_content IS NOT NULL
    ) s;
    PERFORM "__contentkit_schema__".contentkit_sync_entity_rollup(tenants, contents);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_facets_rollup_del() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    tenants text[];
    contents text[];
BEGIN
    SELECT array_agg(tenant_id), array_agg(content_id)
    INTO tenants, contents
    FROM (
        SELECT DISTINCT tenant_id, content_id
        FROM old_rows
        WHERE NOT deleted AND released
    ) s;
    PERFORM "__contentkit_schema__".contentkit_sync_entity_rollup(tenants, contents);
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_favorites_rollup_ins() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    lock_ns integer := ('"__contentkit_schema__".content_facets'::regclass)::oid::integer;
    rec record;
BEGIN
    FOR rec IN
        SELECT DISTINCT (hashtext(tenant_id || ':' || content_id) & 255) AS bucket
        FROM new_rows
        WHERE content_version_id IS NULL AND favorites <> 0
        ORDER BY 1
    LOOP
        PERFORM pg_advisory_xact_lock(lock_ns, rec.bucket);
    END LOOP;

    UPDATE "__contentkit_schema__".content_entity_contents cec
    SET favorites = n.favorites
    FROM (
        SELECT tenant_id, content_kind, content_id, favorites
        FROM new_rows
        WHERE content_version_id IS NULL AND favorites <> 0
    ) n
    WHERE cec.tenant_id = n.tenant_id
      AND cec.content_id = n.content_id
      AND cec.kind = n.content_kind
      AND cec.favorites IS DISTINCT FROM n.favorites;
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_favorites_rollup_upd() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    lock_ns integer := ('"__contentkit_schema__".content_facets'::regclass)::oid::integer;
    rec record;
BEGIN
    FOR rec IN
        WITH diff AS (
            SELECT
                o.tenant_id AS old_tenant, o.content_id AS old_content, o.content_version_id AS old_ver,
                n.tenant_id AS new_tenant, n.content_id AS new_content, n.content_version_id AS new_ver
            FROM old_rows o
            FULL OUTER JOIN new_rows n
                ON n.tenant_id = o.tenant_id
               AND n.content_kind = o.content_kind
               AND n.content_id = o.content_id
               AND n.content_version_id IS NOT DISTINCT FROM o.content_version_id
            WHERE ((o.content_id IS NOT NULL AND o.content_version_id IS NULL)
                   OR (n.content_id IS NOT NULL AND n.content_version_id IS NULL))
              AND (o.content_id IS NULL OR n.content_id IS NULL OR o.favorites IS DISTINCT FROM n.favorites)
        )
        SELECT DISTINCT (hashtext(tenant_id || ':' || content_id) & 255) AS bucket
        FROM (
            SELECT old_tenant AS tenant_id, old_content AS content_id FROM diff WHERE old_content IS NOT NULL AND old_ver IS NULL
            UNION
            SELECT new_tenant AS tenant_id, new_content AS content_id FROM diff WHERE new_content IS NOT NULL AND new_ver IS NULL
        ) affected
        ORDER BY 1
    LOOP
        PERFORM pg_advisory_xact_lock(lock_ns, rec.bucket);
    END LOOP;

    -- Reset favorites to 0 for any content-level rows whose key moved away.
    UPDATE "__contentkit_schema__".content_entity_contents cec
    SET favorites = 0
    FROM (
        SELECT o.tenant_id, o.content_kind, o.content_id
        FROM old_rows o
        LEFT JOIN new_rows n
            ON n.tenant_id = o.tenant_id
           AND n.content_kind = o.content_kind
           AND n.content_id = o.content_id
           AND n.content_version_id IS NOT DISTINCT FROM o.content_version_id
        WHERE o.content_version_id IS NULL
          AND n.content_id IS NULL
    ) moved
    WHERE cec.tenant_id = moved.tenant_id
      AND cec.content_id = moved.content_id
      AND cec.kind = moved.content_kind
      AND cec.favorites <> 0;

    -- Apply new favorites for updated or newly keyed content-level rows.
    UPDATE "__contentkit_schema__".content_entity_contents cec
    SET favorites = u.favorites
    FROM (
        SELECT n.tenant_id, n.content_kind, n.content_id, n.favorites
        FROM new_rows n
        LEFT JOIN old_rows o
            ON o.tenant_id = n.tenant_id
           AND o.content_kind = n.content_kind
           AND o.content_id = n.content_id
           AND o.content_version_id IS NOT DISTINCT FROM n.content_version_id
        WHERE n.content_version_id IS NULL
          AND (o.content_id IS NULL OR o.favorites IS DISTINCT FROM n.favorites)
    ) u
    WHERE cec.tenant_id = u.tenant_id
      AND cec.content_id = u.content_id
      AND cec.kind = u.content_kind
      AND cec.favorites IS DISTINCT FROM u.favorites;
    RETURN NULL;
END
$$;

CREATE OR REPLACE FUNCTION "__contentkit_schema__".contentkit_favorites_rollup_del() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
    lock_ns integer := ('"__contentkit_schema__".content_facets'::regclass)::oid::integer;
    rec record;
BEGIN
    FOR rec IN
        SELECT DISTINCT (hashtext(tenant_id || ':' || content_id) & 255) AS bucket
        FROM old_rows
        WHERE content_version_id IS NULL AND favorites <> 0
        ORDER BY 1
    LOOP
        PERFORM pg_advisory_xact_lock(lock_ns, rec.bucket);
    END LOOP;

    UPDATE "__contentkit_schema__".content_entity_contents cec
    SET favorites = 0
    FROM (
        SELECT tenant_id, content_kind, content_id
        FROM old_rows
        WHERE content_version_id IS NULL AND favorites <> 0
    ) o
    WHERE cec.tenant_id = o.tenant_id
      AND cec.content_id = o.content_id
      AND cec.kind = o.content_kind
      AND cec.favorites <> 0;
    RETURN NULL;
END
$$;

DROP TRIGGER IF EXISTS content_version_text_sort_key_ins ON "__contentkit_schema__".content_version_text;
CREATE TRIGGER content_version_text_sort_key_ins
    AFTER INSERT ON "__contentkit_schema__".content_version_text
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_vtext_sort_key_ins();

DROP TRIGGER IF EXISTS content_version_text_sort_key_upd ON "__contentkit_schema__".content_version_text;
CREATE TRIGGER content_version_text_sort_key_upd
    AFTER UPDATE ON "__contentkit_schema__".content_version_text
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_vtext_sort_key_upd();

DROP TRIGGER IF EXISTS content_version_text_sort_key_del ON "__contentkit_schema__".content_version_text;
CREATE TRIGGER content_version_text_sort_key_del
    AFTER DELETE ON "__contentkit_schema__".content_version_text
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_vtext_sort_key_del();

DROP TRIGGER IF EXISTS content_versions_sort_key_upd ON "__contentkit_schema__".content_versions;
CREATE TRIGGER content_versions_sort_key_upd
    AFTER UPDATE ON "__contentkit_schema__".content_versions
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_versions_sort_key_upd();

DROP TRIGGER IF EXISTS content_facets_entity_rollup_ins ON "__contentkit_schema__".content_facets;
CREATE TRIGGER content_facets_entity_rollup_ins
    AFTER INSERT ON "__contentkit_schema__".content_facets
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_facets_rollup_ins();

DROP TRIGGER IF EXISTS content_facets_entity_rollup_upd ON "__contentkit_schema__".content_facets;
CREATE TRIGGER content_facets_entity_rollup_upd
    AFTER UPDATE ON "__contentkit_schema__".content_facets
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_facets_rollup_upd();

DROP TRIGGER IF EXISTS content_facets_entity_rollup_del ON "__contentkit_schema__".content_facets;
CREATE TRIGGER content_facets_entity_rollup_del
    AFTER DELETE ON "__contentkit_schema__".content_facets
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_facets_rollup_del();

DROP TRIGGER IF EXISTS content_interaction_counts_rollup_ins ON "__contentkit_schema__".content_interaction_counts;
CREATE TRIGGER content_interaction_counts_rollup_ins
    AFTER INSERT ON "__contentkit_schema__".content_interaction_counts
    REFERENCING NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_favorites_rollup_ins();

DROP TRIGGER IF EXISTS content_interaction_counts_rollup_upd ON "__contentkit_schema__".content_interaction_counts;
CREATE TRIGGER content_interaction_counts_rollup_upd
    AFTER UPDATE ON "__contentkit_schema__".content_interaction_counts
    REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_favorites_rollup_upd();

DROP TRIGGER IF EXISTS content_interaction_counts_rollup_del ON "__contentkit_schema__".content_interaction_counts;
CREATE TRIGGER content_interaction_counts_rollup_del
    AFTER DELETE ON "__contentkit_schema__".content_interaction_counts
    REFERENCING OLD TABLE AS old_rows
    FOR EACH STATEMENT EXECUTE FUNCTION "__contentkit_schema__".contentkit_favorites_rollup_del();
$ckfn$, '"__contentkit_schema__"', quote_ident(current_schema()));
END
$ckdo$;
