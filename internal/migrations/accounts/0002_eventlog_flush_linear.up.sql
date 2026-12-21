-- The flush appends a transaction's events in one statement and moves each
-- stream once; the trigger's later firings for rows it already flushed return.
DO $ckdo$
BEGIN
    EXECUTE replace($ckfn$
CREATE OR REPLACE FUNCTION "__contentkit_schema__".eventlog_flush() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'pg_temp'
    AS $$
DECLARE
 locked_scope record;
 setting_name text := 'contentkit.eventlog_flushed_' || TG_RELID;
 max_ordinal_flushed bigint;
BEGIN
 IF NEW.ordinal <= coalesce(nullif(current_setting(setting_name,true),'')::bigint,0) THEN
  RETURN NULL;
 END IF;
 FOR locked_scope IN SELECT DISTINCT source,scope FROM "__contentkit_schema__".eventlog_pending
          WHERE transaction_id=pg_current_xact_id() ORDER BY source,scope
 LOOP
  INSERT INTO "__contentkit_schema__".eventlog_streams(source,scope) VALUES(locked_scope.source,locked_scope.scope) ON CONFLICT DO NOTHING;
  PERFORM 1 FROM "__contentkit_schema__".eventlog_streams WHERE source=locked_scope.source AND scope=locked_scope.scope FOR UPDATE;
 END LOOP;
 IF EXISTS (
  SELECT 1 FROM "__contentkit_schema__".eventlog_pending p
  JOIN "__contentkit_schema__".eventlog_events e USING (source,scope,id)
  WHERE p.transaction_id=pg_current_xact_id()
   AND (p.event_source,p.event_type,p.version,p.occurred_at,p.subject_type,p.subject_id,p.data)
       IS DISTINCT FROM (e.event_source,e.event_type,e.version,e.occurred_at,e.subject_type,e.subject_id,e.data)
 ) OR EXISTS (
  SELECT 1 FROM "__contentkit_schema__".eventlog_pending
  WHERE transaction_id=pg_current_xact_id() GROUP BY source,scope,id
  HAVING count(DISTINCT (event_source,event_type,version,occurred_at,subject_type,subject_id,data)) > 1
 ) THEN
  RAISE EXCEPTION 'event ID already records a different fact' USING ERRCODE='23505';
 END IF;
 WITH candidates AS (
  SELECT DISTINCT ON (p.source,p.scope,p.id) p.*
  FROM "__contentkit_schema__".eventlog_pending p
  LEFT JOIN "__contentkit_schema__".eventlog_events e USING (source,scope,id)
  WHERE p.transaction_id=pg_current_xact_id() AND e.id IS NULL
  ORDER BY p.source,p.scope,p.id,p.ordinal
 ), stamped AS MATERIALIZED (
  SELECT candidates.*,clock_timestamp() AS stamp FROM candidates ORDER BY ordinal
 ), appended AS (
  INSERT INTO "__contentkit_schema__".eventlog_events
   (source,scope,position,id,boundary,event_source,event_type,version,occurred_at,recorded_at,subject_type,subject_id,data)
  SELECT p.source,p.scope,s.position+row_number() OVER w,p.id,coalesce(p.boundary,p.id),
   p.event_source,p.event_type,p.version,p.occurred_at,greatest(s.recorded_at,max(p.stamp) OVER w),
   p.subject_type,p.subject_id,p.data
  FROM stamped p JOIN "__contentkit_schema__".eventlog_streams s USING (source,scope)
  WINDOW w AS (PARTITION BY p.source,p.scope ORDER BY p.ordinal ROWS UNBOUNDED PRECEDING)
  ORDER BY p.ordinal
  RETURNING source,scope,position,boundary,recorded_at
 ), heads AS (
  SELECT DISTINCT ON (source,scope) * FROM appended ORDER BY source,scope,position DESC
 )
 UPDATE "__contentkit_schema__".eventlog_streams s
 SET position=h.position,head_id=h.boundary,recorded_at=h.recorded_at
 FROM heads h WHERE s.source=h.source AND s.scope=h.scope;
 WITH deleted AS (
  DELETE FROM "__contentkit_schema__".eventlog_pending WHERE transaction_id=pg_current_xact_id() RETURNING ordinal
 )
 SELECT max(ordinal) INTO max_ordinal_flushed FROM deleted;
 PERFORM set_config(setting_name,max_ordinal_flushed::text,true);
 RETURN NULL;
END $$
$ckfn$, '"__contentkit_schema__"', quote_ident(current_schema()));
END
$ckdo$;
