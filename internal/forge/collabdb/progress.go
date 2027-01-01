package collabdb

// Only the projector gets EXECUTE. A false result means the caller lost the
// comparison and must discard its work. See ADR 0138.
const projectionProgress = `
CREATE FUNCTION margit_projection.advance(
 expected margit_projection.control, head_seq numeric, head_id text, batch jsonb
) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
 saved margit_projection.control%ROWTYPE;
 item jsonb;
BEGIN
 SET LOCAL synchronous_commit = on;
 SELECT * INTO saved FROM margit_projection.control
  WHERE repository_id = expected.repository_id FOR UPDATE;
 IF NOT FOUND OR saved IS DISTINCT FROM expected OR saved.state = 'blocked' THEN
  RETURN false;
 END IF;

 IF batch IS NULL THEN
  IF head_seq IS NULL OR head_id IS NULL OR (saved.target_seq IS NOT NULL AND
     (saved.cursor_seq IS DISTINCT FROM saved.target_seq OR head_seq <= saved.target_seq)) THEN
   RAISE EXCEPTION 'invalid projection target';
  END IF;
  UPDATE margit_projection.control SET target_seq = head_seq, target_id = head_id
   WHERE repository_id = saved.repository_id;
  RETURN true;
 END IF;

 IF head_seq IS NOT NULL OR head_id IS NOT NULL OR saved.target_seq IS NULL
    OR jsonb_array_length(batch) NOT BETWEEN 1 AND 100 THEN
  RAISE EXCEPTION 'invalid projection batch';
 END IF;
 FOR item IN SELECT value FROM jsonb_array_elements(batch) LOOP
  saved.cursor_seq := coalesce(saved.cursor_seq, 0) + 1;
  saved.cursor_id := item->>'entry_id';
  IF item->>'repository_id' IS DISTINCT FROM saved.repository_id
     OR item->>'seq' IS DISTINCT FROM saved.cursor_seq::text
     OR saved.cursor_id IS NULL OR saved.cursor_seq > saved.target_seq
     OR jsonb_typeof(item->'Updates') IS DISTINCT FROM 'array' THEN
   RAISE EXCEPTION 'invalid projection entry';
  END IF;
  INSERT INTO margit_projection.ref_updates
   (repository_id, seq, position, entry_id, ref_raw, old_oid, new_oid)
  SELECT saved.repository_id, saved.cursor_seq, n-1, saved.cursor_id,
         decode(u->>'RefRaw','base64'), u->>'OldOID', u->>'NewOID'
  FROM jsonb_array_elements(item->'Updates') WITH ORDINALITY AS updates(u,n);
 END LOOP;
 UPDATE margit_projection.control SET cursor_seq = saved.cursor_seq, cursor_id = saved.cursor_id
  WHERE repository_id = saved.repository_id;
 RETURN true;
END
$$;
REVOKE ALL ON FUNCTION margit_projection.advance FROM PUBLIC;

-- History evidence survives concurrent progress within the same generation.
CREATE FUNCTION margit_projection.block_if_current(repo text, observed text, fresh text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
 previous text;
BEGIN
 SET LOCAL synchronous_commit = on;
 SELECT state INTO previous FROM margit_projection.control
  WHERE repository_id = repo AND generation = observed FOR UPDATE;
 IF NOT FOUND THEN
  RETURN false;
 END IF;
 PERFORM margit_projection.operate('block',repo,previous,observed,fresh,false);
 RETURN true;
END
$$;
REVOKE ALL ON FUNCTION margit_projection.block_if_current FROM PUBLIC;
`
