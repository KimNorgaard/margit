package collabdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrProjectionExists leaves an existing installation untouched.
var ErrProjectionExists = errors.New("collabdb: projection schema already exists")

// BootstrapProjection installs the optional projection schema in an existing
// collaboration database. It never replaces a schema, even after a lost reply.
func BootstrapProjection(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, false, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		if err := schema.current(ctx, tx); err != nil {
			return err
		}
		installed, err := projectionInstalled(ctx, tx)
		if err != nil {
			return err
		}
		if installed {
			return ErrProjectionExists
		}
		if _, err := tx.ExecContext(ctx, projectionV1); err != nil {
			return fmt.Errorf("collabdb: create projection schema: %w", err)
		}
		return nil
	})
}

// A collaboration backup has its own migration history, independent of the index.
const projectionV1 = projectionTables + projectionOperator + projectionProgress

const projectionTables = `
SET LOCAL synchronous_commit = on;
CREATE SCHEMA margit_projection;
REVOKE ALL ON SCHEMA margit_projection FROM PUBLIC;
CREATE TABLE margit_projection.schema_version (
 version integer PRIMARY KEY CHECK (version = 1)
);
INSERT INTO margit_projection.schema_version VALUES (1);

CREATE DOMAIN margit_projection.ulid AS text COLLATE "C"
 CHECK (VALUE ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$');
CREATE DOMAIN margit_projection.seq AS numeric
 CHECK (VALUE BETWEEN 1 AND 18446744073709551615 AND scale(VALUE) = 0);
CREATE DOMAIN margit_projection.entry_id AS text COLLATE "C"
 CHECK (VALUE ~ '^v1:[0-9a-f]{96}$');

-- Keep used generations after removal so a stale worker cannot match a new enrollment.
CREATE TABLE margit_projection.generations (
 generation margit_projection.ulid PRIMARY KEY
);
CREATE TABLE margit_projection.control (
 repository_id margit_projection.ulid PRIMARY KEY,
 generation margit_projection.ulid NOT NULL UNIQUE REFERENCES margit_projection.generations,
 state text COLLATE "C" NOT NULL CHECK (state IN ('rebuilding','blocked','open')),
 target_seq margit_projection.seq,
 target_id margit_projection.entry_id,
 cursor_seq margit_projection.seq,
 cursor_id margit_projection.entry_id,
 CHECK ((target_seq IS NULL) = (target_id IS NULL)),
 CHECK ((cursor_seq IS NULL) = (cursor_id IS NULL)),
 CHECK (cursor_seq IS NULL OR (target_seq IS NOT NULL AND cursor_seq <= target_seq)),
 CHECK (cursor_seq <> target_seq OR cursor_id = target_id),
 CHECK (state <> 'open' OR cursor_seq IS NOT NULL)
);
CREATE DOMAIN margit_projection.oid_or_empty AS text COLLATE "C"
 CHECK (VALUE = '' OR (VALUE ~ '^[0-9a-f]{40}$' AND VALUE <> repeat('0',40)));
CREATE TABLE margit_projection.ref_updates (
 repository_id margit_projection.ulid REFERENCES margit_projection.control,
 seq margit_projection.seq,
 position integer CHECK (position >= 0),
 entry_id margit_projection.entry_id NOT NULL,
 ref_raw bytea NOT NULL CHECK (octet_length(ref_raw) > 5
   AND substring(ref_raw FROM 1 FOR 5) = 'refs/'::bytea
   AND position(decode('00','hex') IN ref_raw) = 0),
 old_oid margit_projection.oid_or_empty NOT NULL,
 new_oid margit_projection.oid_or_empty NOT NULL,
 CHECK (old_oid <> '' OR new_oid <> ''),
 PRIMARY KEY (repository_id, seq, position)
);
`

// Only forge_operator gets EXECUTE. Callers need no direct table writes.
const projectionOperator = `
CREATE FUNCTION margit_projection.operate(
 action text, repo text, expected_state text, expected_generation text,
 fresh_generation text, confirmed boolean
) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
 current_row margit_projection.control%ROWTYPE;
BEGIN
 SET LOCAL synchronous_commit = on;
 IF action IN ('enroll','block','rebuild') THEN
  INSERT INTO margit_projection.generations VALUES (fresh_generation);
 ELSIF fresh_generation IS NOT NULL THEN
  RAISE EXCEPTION 'unexpected generation';
 END IF;

 IF action = 'enroll' AND expected_state IS NULL AND expected_generation IS NULL THEN
  INSERT INTO margit_projection.control (repository_id,generation,state)
   VALUES (repo,fresh_generation,'rebuilding');
  RETURN;
 END IF;

 SELECT * INTO STRICT current_row FROM margit_projection.control
  WHERE repository_id = repo FOR UPDATE;
 IF current_row.state IS DISTINCT FROM expected_state
    OR current_row.generation IS DISTINCT FROM expected_generation THEN
  RAISE EXCEPTION 'projection state changed';
 END IF;

 CASE
 WHEN action = 'block' THEN
  UPDATE margit_projection.control SET generation = fresh_generation, state = 'blocked'
   WHERE repository_id = repo;
 WHEN action = 'rebuild' AND current_row.state = 'blocked' AND confirmed THEN
  DELETE FROM margit_projection.ref_updates WHERE repository_id = repo;
  UPDATE margit_projection.control SET generation = fresh_generation, state = 'rebuilding',
   target_seq = NULL, target_id = NULL, cursor_seq = NULL, cursor_id = NULL
   WHERE repository_id = repo;
 WHEN action = 'open' AND current_row.state = 'rebuilding' AND confirmed
    AND current_row.cursor_seq = current_row.target_seq AND current_row.cursor_id = current_row.target_id THEN
  UPDATE margit_projection.control SET state = 'open' WHERE repository_id = repo;
 WHEN action = 'remove' AND confirmed THEN
  DELETE FROM margit_projection.ref_updates WHERE repository_id = repo;
  DELETE FROM margit_projection.control WHERE repository_id = repo;
 ELSE
  RAISE EXCEPTION 'invalid or unconfirmed projection transition';
 END CASE;
END
$$;
REVOKE ALL ON FUNCTION margit_projection.operate FROM PUBLIC;
`
