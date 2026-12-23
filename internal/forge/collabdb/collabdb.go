// Package collabdb creates, upgrades and checks the PostgreSQL schema that
// holds forge collaboration data.
// See docs/adr/0078-forge-persistence.md.
package collabdb

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
)

var (
	// ErrMissing means the database has no collaboration schema. The data may be
	// lost, so only an operator decides between Bootstrap and a restore.
	ErrMissing = errors.New("collabdb: no collaboration schema")

	// ErrExists means Bootstrap found a collaboration schema.
	ErrExists = errors.New("collabdb: collaboration schema already exists")

	// ErrOutdated means the schema is valid and Migrate can upgrade it.
	ErrOutdated = errors.New("collabdb: collaboration schema needs a migration")

	// ErrIncompatible means the schema is newer than this build, was made by
	// other migrations or has a damaged ledger.
	ErrIncompatible = errors.New("collabdb: incompatible collaboration schema")
)

// lockKey is the advisory lock that every migrator of a database takes
// exclusively, and that Read and Write share. Changing it lets a migrator run
// at once with the migrators, reads and writes of another release.
const lockKey int64 = 0x6d61726769740001

type migration struct {
	name string
	sql  string
}

// migrations are the steps to the current schema. The step at index i produces
// version i+1.
type migrations []migration

// schema is append-only, because the ledger holds a checksum of each applied
// step. Steps run with only pg_catalog in search_path, so they qualify every
// name, and they never end the transaction they run in.
var schema = migrations{
	{name: "create migration ledger", sql: `
CREATE SCHEMA margit_collaboration;
CREATE TABLE margit_collaboration.schema_migrations (
	version    integer     PRIMARY KEY CHECK (version > 0),
	name       text        NOT NULL,
	checksum   text        NOT NULL,
	applied_at timestamptz NOT NULL DEFAULT now()
);
`},

	// See docs/adr/0082-forge-profiles.md. account_id is a canonical ULID. A
	// handle from a claim has no hyphen, so it can't take a default handle, which
	// is user- and 16 base32 characters. Collation C compares bytes and keeps the
	// unique indexes valid when the server's locale library changes.
	{name: "create profiles", sql: `
CREATE TABLE margit_collaboration.profiles (
	account_id text        COLLATE "C" PRIMARY KEY
		CHECK (account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	handle     text        COLLATE "C" NOT NULL UNIQUE
		CHECK (length(handle) <= 64 AND handle ~ '^([a-z0-9]+(_[a-z0-9]+)*|user-[a-z2-7]{16})$'),
	created_at timestamptz NOT NULL DEFAULT now()
);
`},
}

// Bootstrap creates the current schema in a database that has none, in one
// transaction. It returns ErrExists if the schema is there, and ErrIncompatible
// if the schema is there without its ledger. Call it only when an operator asks
// for a new database, never because Check returned ErrMissing.
//
// After an error from the commit, the schema may exist. Check tells.
func Bootstrap(ctx context.Context, db *sql.DB) error {
	return schema.create(ctx, db)
}

// Migrate upgrades an existing schema to the current version, one transaction
// per step. Each step checks the ledger under the lock before changing it.
// Earlier commits stand on any error. Another build can advance the schema
// between steps, so check the version again before retrying.
func Migrate(ctx context.Context, db *sql.DB) error {
	return schema.upgrade(ctx, db)
}

// Check returns nil only if the ledger records exactly the migrations of this
// build. It returns ErrMissing, ErrOutdated or ErrIncompatible otherwise, and
// other errors when the database can't answer. It writes nothing.
func Check(ctx context.Context, db *sql.DB) error {
	return schema.verify(ctx, db)
}

// Read runs f in a read-only transaction. It returns the errors of Check
// without calling f if the schema doesn't match this build. No migration runs
// until the transaction ends, and other Read and Write calls run alongside it.
//
// The isolation level is READ COMMITTED, so each statement of f sees what was
// committed before it. The search_path holds only pg_catalog, so f qualifies
// every name.
func Read(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	return schema.run(ctx, db, true, f)
}

// Write is Read for a transaction that changes data. It commits if f returns
// nil and rolls back otherwise. A nil error means the commit is durable,
// whatever synchronous_commit the server, database or role defaults to. After
// an error from the commit, the changes may exist.
func Write(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	return schema.run(ctx, db, false, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL synchronous_commit = on`); err != nil {
			return fmt.Errorf("collabdb: set synchronous_commit: %w", err)
		}
		return f(tx)
	})
}

func (m migrations) create(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, false, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		_, err := readLedger(ctx, tx)
		if err == nil {
			return ErrExists
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		for i := range m {
			if err := m.apply(ctx, tx, i); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m migrations) upgrade(ctx context.Context, db *sql.DB) error {
	for {
		done, err := m.step(ctx, db)
		if err != nil || done {
			return err
		}
	}
}

// step applies the next migration, or reports that none is left. It reads the
// ledger under the lock, because another migrator can run between two steps.
func (m migrations) step(ctx context.Context, db *sql.DB) (done bool, err error) {
	err = inTx(ctx, db, false, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		applied, err := readLedger(ctx, tx)
		if err != nil {
			return err
		}
		if err := m.match(applied); err != nil {
			return err
		}
		if len(applied) == len(m) {
			done = true
			return nil
		}
		return m.apply(ctx, tx, len(applied))
	})
	return done, err
}

func (m migrations) verify(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, true, func(tx *sql.Tx) error {
		return m.current(ctx, tx)
	})
}

// run calls f if the ledger records exactly m. It reads the ledger under the
// shared lock, so the answer holds until the transaction ends.
func (m migrations) run(ctx context.Context, db *sql.DB, readOnly bool, f func(*sql.Tx) error) error {
	return inTx(ctx, db, readOnly, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock_shared($1)`, lockKey); err != nil {
			return fmt.Errorf("collabdb: share migrator lock: %w", err)
		}
		if err := m.current(ctx, tx); err != nil {
			return err
		}
		return f(tx)
	})
}

// current returns nil only if the ledger records exactly m.
func (m migrations) current(ctx context.Context, tx *sql.Tx) error {
	applied, err := readLedger(ctx, tx)
	if err != nil {
		return err
	}
	if err := m.match(applied); err != nil {
		return err
	}
	if len(applied) < len(m) {
		return fmt.Errorf("%w from version %d to %d", ErrOutdated, len(applied), len(m))
	}
	return nil
}

// apply runs the step at index i and records it in the same transaction.
func (m migrations) apply(ctx context.Context, tx *sql.Tx, i int) error {
	r := m.record(i)
	if _, err := tx.ExecContext(ctx, m[i].sql); err != nil {
		return fmt.Errorf("collabdb: migration %d (%s): %w", r.version, r.name, err)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO margit_collaboration.schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
		r.version, r.name, r.checksum)
	if err != nil {
		return fmt.Errorf("collabdb: record migration %d: %w", r.version, err)
	}
	return nil
}

// record is one ledger row.
type record struct {
	version  int
	name     string
	checksum string
}

func (m migrations) record(i int) record {
	sum := sha512.Sum384([]byte(m[i].sql))
	return record{version: i + 1, name: m[i].name, checksum: hex.EncodeToString(sum[:])}
}

// match returns ErrIncompatible unless applied, in version order, is a
// non-empty prefix of m.
func (m migrations) match(applied []record) error {
	if len(applied) == 0 {
		return fmt.Errorf("%w: empty ledger", ErrIncompatible)
	}
	for i, r := range applied {
		if r.version != i+1 {
			return fmt.Errorf("%w: ledger has version %d in place of %d", ErrIncompatible, r.version, i+1)
		}
		if i >= len(m) {
			return fmt.Errorf("%w: version %d is newer than %d, the newest this build knows", ErrIncompatible, applied[len(applied)-1].version, len(m))
		}
		if r != m.record(i) {
			return fmt.Errorf("%w: version %d (%s) came from a different migration", ErrIncompatible, r.version, r.name)
		}
	}
	return nil
}

func readLedger(ctx context.Context, tx *sql.Tx) ([]record, error) {
	var hasSchema, hasLedger bool
	err := tx.QueryRowContext(ctx, `
SELECT
	EXISTS (SELECT FROM pg_catalog.pg_namespace WHERE nspname = 'margit_collaboration'),
	EXISTS (
		SELECT FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'margit_collaboration' AND c.relname = 'schema_migrations' AND c.relkind = 'r'
	)`).Scan(&hasSchema, &hasLedger)
	if err != nil {
		return nil, fmt.Errorf("collabdb: look up schema: %w", err)
	}
	if !hasSchema {
		return nil, ErrMissing
	}
	if !hasLedger {
		return nil, fmt.Errorf("%w: no ledger", ErrIncompatible)
	}

	rows, err := tx.QueryContext(ctx, `SELECT version, name, checksum FROM margit_collaboration.schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("collabdb: read ledger: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var applied []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.version, &r.name, &r.checksum); err != nil {
			return nil, fmt.Errorf("collabdb: read ledger: %w", err)
		}
		applied = append(applied, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("collabdb: read ledger: %w", err)
	}
	return applied, nil
}

// lock waits for the migrator lock, which PostgreSQL releases when tx or its
// connection ends.
func lock(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock($1)`, lockKey); err != nil {
		return fmt.Errorf("collabdb: take migrator lock: %w", err)
	}
	return nil
}

// inTx commits if f returns nil and rolls back otherwise.
func inTx(ctx context.Context, db *sql.DB, readOnly bool, f func(*sql.Tx) error) error {
	// At a stricter isolation level, the snapshot would predate the wait for the
	// lock and hide what the previous migrator committed.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: readOnly})
	if err != nil {
		return fmt.Errorf("collabdb: begin: %w", err)
	}

	// It does nothing after a commit.
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog`); err != nil {
		return fmt.Errorf("collabdb: set search_path: %w", err)
	}
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("collabdb: commit: %w", err)
	}
	return nil
}
