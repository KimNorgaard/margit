package profiles_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/profiles"
)

const (
	alice = "01JF0000000000000000000000"
	bob   = "01JF0000000000000000000001"
)

// newDatabase creates a database with the collaboration schema on the server
// that MARGIT_TEST_POSTGRES_DSN names, and drops it after the test. It returns
// the database and the configuration to open it again.
func newDatabase(t *testing.T) (*sql.DB, *pgx.ConnConfig) {
	t.Helper()
	dsn := os.Getenv("MARGIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := open(t, cfg)
	name := "margit_test_" + strings.ToLower(rand.Text())
	exec(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	own := cfg.Copy()
	own.Database = name

	// Assign must not depend on the server's default isolation level.
	own.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	db := open(t, own)
	if err := collabdb.Bootstrap(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db, own
}

func open(t *testing.T, cfg *pgx.ConnConfig) *sql.DB {
	t.Helper()
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

const insertProfile = `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2)`

func newHandles(t *testing.T, claim string) *profiles.Handles {
	t.Helper()
	h, err := profiles.NewHandles(claim, profiles.Full, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func email(address string) map[string]any {
	return map[string]any{"email": address, "email_verified": true}
}

type assignment struct {
	db *sql.DB
	h  *profiles.Handles
}

func (a assignment) wantAssign(t *testing.T, account string, claims map[string]any, want string) {
	t.Helper()
	got, err := a.h.Assign(t.Context(), a.db, account, claims)
	if err != nil || got != want {
		t.Errorf("Assign: got %q, %v, want %q", got, err, want)
	}
}

func wantLookup(t *testing.T, db *sql.DB, account, want string) {
	t.Helper()
	got, err := profiles.Lookup(t.Context(), db, account)
	if err != nil || got != want {
		t.Errorf("Lookup: got %q, %v, want %q", got, err, want)
	}
}

func wantNoProfile(t *testing.T, db *sql.DB, account string) {
	t.Helper()
	if got, err := profiles.Lookup(t.Context(), db, account); !errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("Lookup: got %q, %v, want ErrNotFound", got, err)
	}
}

func wantProfiles(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.profiles`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%d profiles, want %d", got, want)
	}
}

func TestAssignKeepsHandle(t *testing.T) {
	db, _ := newDatabase(t)
	h := newHandles(t, "email")

	wantNoProfile(t, db, alice)
	assignment{db, h}.wantAssign(t, alice, email("kn@netic.dk"), "kn_netic_dk")
	wantLookup(t, db, alice, "kn_netic_dk")

	assignment{db, h}.wantAssign(t, alice, email("new@example.com"), "kn_netic_dk")
	assignment{db, h}.wantAssign(t, alice, nil, "kn_netic_dk")
	assignment{db, newHandles(t, "name")}.wantAssign(t, alice, map[string]any{"name": "kim"}, "kn_netic_dk")
	assignment{db, newHandles(t, "")}.wantAssign(t, alice, nil, "kn_netic_dk")
	wantLookup(t, db, alice, "kn_netic_dk")

	// The later claims reserved nothing.
	assignment{db, h}.wantAssign(t, bob, email("new@example.com"), "new_example_com")
	wantProfiles(t, db, 2)
}

func TestAssignCollision(t *testing.T) {
	db, _ := newDatabase(t)
	h := newHandles(t, "email")

	assignment{db, h}.wantAssign(t, alice, email("kn@netic.dk"), "kn_netic_dk")
	assignment{db, h}.wantAssign(t, bob, email("kn@netic.dk"), profiles.DefaultHandle(bob))

	// A default handle is as permanent as a claimed one.
	assignment{db, h}.wantAssign(t, bob, email("free@example.com"), profiles.DefaultHandle(bob))
	wantLookup(t, db, alice, "kn_netic_dk")
}

func TestAssignDefaultTaken(t *testing.T) {
	db, _ := newDatabase(t)
	h := newHandles(t, "")
	exec(t, db, insertProfile, alice, profiles.DefaultHandle(bob))

	got, err := h.Assign(t.Context(), db, bob, nil)
	if err == nil || errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("got %q, %v, want an error other than ErrNotFound", got, err)
	}
	wantNoProfile(t, db, bob)
	wantLookup(t, db, alice, profiles.DefaultHandle(bob))
}

func TestAssignRefusesInvalidAccount(t *testing.T) {
	db, _ := newDatabase(t)
	h := newHandles(t, "email")
	for _, account := range []string{"", strings.ToLower(alice)} {
		if got, err := h.Assign(t.Context(), db, account, email("kn@netic.dk")); err == nil {
			t.Errorf("account %q got handle %q", account, got)
		}
	}
	wantProfiles(t, db, 0)
}

func TestRefusesOtherSchema(t *testing.T) {
	for name, tc := range map[string]struct {
		damage string
		want   error
	}{
		"missing":  {`DROP SCHEMA margit_collaboration CASCADE`, collabdb.ErrMissing},
		"outdated": {`DELETE FROM margit_collaboration.schema_migrations WHERE version = (SELECT max(version) FROM margit_collaboration.schema_migrations)`, collabdb.ErrOutdated},
		"newer":    {`INSERT INTO margit_collaboration.schema_migrations SELECT max(version) + 1, 'later', 'x' FROM margit_collaboration.schema_migrations`, collabdb.ErrIncompatible},
		"edited":   {`UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`, collabdb.ErrIncompatible},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			h := newHandles(t, "email")
			assignment{db, h}.wantAssign(t, alice, email("kn@netic.dk"), "kn_netic_dk")
			exec(t, db, tc.damage)

			for _, account := range []string{alice, bob} {
				if got, err := h.Assign(t.Context(), db, account, nil); !errors.Is(err, tc.want) {
					t.Errorf("Assign: got %q, %v, want %v", got, err, tc.want)
				}
				if got, err := profiles.Lookup(t.Context(), db, account); !errors.Is(err, tc.want) {
					t.Errorf("Lookup: got %q, %v, want %v", got, err, tc.want)
				}
			}
			if name != "missing" {
				wantProfiles(t, db, 1)
			}
		})
	}
}

func TestAssignCommitsSynchronously(t *testing.T) {
	db, cfg := newDatabase(t)
	exec(t, db, `ALTER ROLE CURRENT_USER IN DATABASE `+cfg.Database+` SET synchronous_commit = off`)

	// The deferred trigger reads the setting that the commit uses.
	exec(t, db, `
CREATE FUNCTION public.require_synchronous_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF current_setting('synchronous_commit') <> 'on' THEN
		RAISE EXCEPTION 'asynchronous commit';
	END IF;
	RETURN NULL;
END $$`)
	exec(t, db, `
CREATE CONSTRAINT TRIGGER require_synchronous_commit AFTER INSERT ON margit_collaboration.profiles
DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.require_synchronous_commit()`)

	// A role default applies only to new connections.
	db = open(t, cfg)
	if _, err := db.ExecContext(t.Context(), insertProfile, bob, "bob"); err == nil || !strings.Contains(err.Error(), "asynchronous commit") {
		t.Fatalf("insert with the role default: got %v, want an asynchronous commit", err)
	}
	assignment{db, newHandles(t, "email")}.wantAssign(t, alice, email("kn@netic.dk"), "kn_netic_dk")
	wantLookup(t, db, alice, "kn_netic_dk")
}

func TestLookupAll(t *testing.T) {
	db, _ := newDatabase(t)
	a := assignment{db, newHandles(t, "")}
	first, second := profiles.DefaultHandle(alice), profiles.DefaultHandle(bob)
	a.wantAssign(t, alice, nil, first)
	a.wantAssign(t, bob, nil, second)
	for name, tt := range map[string]struct {
		ids  []string
		want map[string]string
	}{
		"both and a missing one": {[]string{alice, bob, "01JF000000000000000000000Z"}, map[string]string{alice: first, bob: second}},
		"one":                    {[]string{bob}, map[string]string{bob: second}},
		"none":                   {nil, nil},
	} {
		if got, err := profiles.LookupAll(t.Context(), db, tt.ids); err != nil || !maps.Equal(got, tt.want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, tt.want)
		}
	}
}

// An outage must not look like an account without a profile.
func TestUnavailableIsNotMissing(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=margit dbname=margit sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := newHandles(t, "").Assign(t.Context(), db, alice, nil); err == nil || errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("Assign: got %v, want an error other than ErrNotFound", err)
	}
	if _, err := profiles.Lookup(t.Context(), db, alice); err == nil || errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("Lookup: got %v, want an error other than ErrNotFound", err)
	}
	if got, err := profiles.LookupAll(t.Context(), db, []string{alice}); err == nil || got != nil {
		t.Errorf("LookupAll: got %v, %v, want an error", got, err)
	}
}

type result struct {
	handle string
	err    error
}

// race runs f(0) to f(7) at once and returns their results in that order.
func race(f func(i int) (string, error)) []result {
	const n = 8
	start, results := make(chan struct{}), make([]chan result, n)
	for i := range n {
		results[i] = make(chan result, 1)
		go func() {
			<-start
			handle, err := f(i)
			results[i] <- result{handle, err}
		}()
	}
	close(start)
	got := make([]result, n)
	for i := range got {
		got[i] = <-results[i]
	}
	return got
}

func TestConcurrentLoginsOfOneAccount(t *testing.T) {
	db, _ := newDatabase(t)
	h := newHandles(t, "email")

	got := race(func(i int) (string, error) {
		return h.Assign(t.Context(), db, alice, email(fmt.Sprintf("kn%d@netic.dk", i)))
	})
	for i, r := range got {
		if r.err != nil || r.handle != got[0].handle {
			t.Errorf("login %d: got %q, %v, want %q", i, r.handle, r.err, got[0].handle)
		}
	}
	wantLookup(t, db, alice, got[0].handle)
	wantProfiles(t, db, 1)
}

func TestConcurrentLoginsForOneHandle(t *testing.T) {
	db, _ := newDatabase(t)
	h := newHandles(t, "email")
	account := func(i int) string { return fmt.Sprintf("01JF%022d", i) }

	got := race(func(i int) (string, error) {
		return h.Assign(t.Context(), db, account(i), email("kn@netic.dk"))
	})
	winners := 0
	for i, r := range got {
		switch {
		case r.err != nil:
			t.Errorf("account %d: %v", i, r.err)
			continue
		case r.handle == "kn_netic_dk":
			winners++
		case r.handle != profiles.DefaultHandle(account(i)):
			t.Errorf("account %d: got %q, want its default handle", i, r.handle)
		}
		wantLookup(t, db, account(i), r.handle)
	}
	if winners != 1 {
		t.Errorf("%d accounts got the claimed handle, want 1", winners)
	}
	wantProfiles(t, db, len(got))
}

// TestAssignWaits holds a conflicting insert open until Assign waits for it, so
// each order of the race runs every time.
func TestAssignWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		account, handle string // of the insert held open
		commit          bool
		want            string
	}{
		"same account commits":    {alice, "first", true, "first"},
		"same account rolls back": {alice, "first", false, "kn_netic_dk"},
		"same handle commits":     {bob, "kn_netic_dk", true, profiles.DefaultHandle(alice)},
		"same handle rolls back":  {bob, "kn_netic_dk", false, "kn_netic_dk"},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			h := newHandles(t, "email")
			holder, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback() }()
			if _, err := holder.ExecContext(t.Context(), insertProfile, tc.account, tc.handle); err != nil {
				t.Fatal(err)
			}

			done := make(chan result, 1)
			go func() {
				handle, err := h.Assign(t.Context(), db, alice, email("kn@netic.dk"))
				done <- result{handle, err}
			}()
			waitForLock(t, db)

			end := holder.Rollback
			if tc.commit {
				end = holder.Commit
			}
			if err := end(); err != nil {
				t.Fatal(err)
			}
			if r := <-done; r.err != nil || r.handle != tc.want {
				t.Errorf("got %q, %v, want %q", r.handle, r.err, tc.want)
			}
			wantLookup(t, db, alice, tc.want)
		})
	}
}

// waitForLock returns once a session of the test's database waits for a lock.
func waitForLock(t *testing.T, db *sql.DB) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var waiting bool
		if err := db.QueryRowContext(t.Context(), `
SELECT EXISTS (
	SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'
)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
	}
	t.Fatal("Assign never waited for the open insert")
}

// lostCommit drops the connection when the reply to a commit arrives, so the
// commit is durable and the client can't know. It reads the wire protocol, so
// it works only without TLS.
type lostCommit struct {
	net.Conn
	sent atomic.Bool
	lost *atomic.Bool
}

func (c *lostCommit) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("commit\x00")) {
		c.sent.Store(true)
	}
	return c.Conn.Write(b)
}

func (c *lostCommit) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 && c.sent.Load() {
		c.lost.Store(true)
		_ = c.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestAssignLostReply(t *testing.T) {
	db, cfg := newDatabase(t)
	if cfg.TLSConfig != nil {
		t.Skip("the fault needs a DSN with sslmode=disable")
	}
	h := newHandles(t, "email")

	var lost atomic.Bool
	faulty := cfg.Copy()
	dial := faulty.DialFunc
	faulty.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lostCommit{Conn: conn, lost: &lost}, nil
	}

	if got, err := h.Assign(t.Context(), open(t, faulty), alice, email("kn@netic.dk")); err == nil {
		t.Errorf("got %q without a reply to the commit", got)
	}
	if !lost.Load() {
		t.Fatal("no reply to a commit was dropped")
	}
	wantLookup(t, db, alice, "kn_netic_dk")

	// The retry returns the committed profile, even with other claims.
	assignment{db, h}.wantAssign(t, alice, email("new@example.com"), "kn_netic_dk")
	wantProfiles(t, db, 1)
}
