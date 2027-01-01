package projector_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/projector"
	"github.com/KimNorgaard/margit/pkg/client"
)

func database(t *testing.T, lost *atomic.Bool) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MARGIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	name := "margit_test_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	own := cfg.Copy()
	own.Database = name
	db := sql.OpenDB(dropConnector{stdlib.GetConnector(*own), lost})
	t.Cleanup(func() { _ = db.Close() })
	if err := collabdb.Bootstrap(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `SELECT margit_projection.operate('enroll',$1,NULL,NULL,$2,false)`, repo, otherRepo); err != nil {
		t.Fatal(err)
	}
	return db
}

// Discard the first committed block result before database/sql can see it.
type dropConnector struct {
	driver.Connector
	lost *atomic.Bool
}

type dropConn struct {
	*stdlib.Conn
	lost *atomic.Bool
}

func (c dropConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	pg, ok := conn.(*stdlib.Conn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("expected pgx connection")
	}
	return dropConn{pg, c.lost}, nil
}

func (c dropConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.QueryContext(ctx, q, args)
	if err == nil && c.lost != nil && strings.Contains(q, "block_if_current") && !c.lost.Swap(true) {
		if err := rows.Close(); err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	}
	return rows, err
}

type cancelLog struct {
	strings.Builder
	cancel context.CancelFunc
}

func (l *cancelLog) Write(b []byte) (int, error) {
	l.cancel()
	return l.Builder.Write(b)
}

func TestRun(t *testing.T) {
	for _, scenario := range []string{"replacement", "rewind", "during page", "before startup", "superseded", "lost reply"} {
		t.Run(scenario, func(t *testing.T) { exerciseReplay(t, scenario) })
	}
}

func exerciseReplay(t *testing.T, scenario string) {
	t.Helper()
	var lost *atomic.Bool
	if scenario == "lost reply" {
		lost = new(atomic.Bool)
	}
	db := database(t, lost)
	ctx := t.Context()
	var head atomic.Uint64
	head.Store(3)
	var unavailable, changed, restore atomic.Bool
	unavailable.Store(true)
	item := func(n uint64) string {
		id := applied
		if changed.Load() && n == 5 {
			id = another
		}
		return fmt.Sprintf(`{"repository_id":%q,"seq":%d,"entry_id":%q,"push":{"updates":[{"ref_raw":"cmVmcy94","old_oid":"","new_oid":"%040x"}]}}`, repo, n, id, n)
	}
	mux := http.NewServeMux()
	const path = "GET /-/api/v1/repos/acme/app/wal"
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("cursor") == "" {
			if restore.Load() {
				switch scenario {
				case "replacement":
					_, _ = io.WriteString(w, list(strings.Replace(item(5), applied, another, 1)))
					return
				case "rewind":
					_, _ = io.WriteString(w, list(item(4)))
					return
				}
			}
			_, _ = io.WriteString(w, list(item(head.Load())))
			return
		}
		if restore.Load() && scenario == "superseded" {
			if _, err := db.ExecContext(ctx, `SELECT margit_projection.operate('block',$1,'open',$2,'01JF0000000000000000000003',false)`, repo, otherRepo); err != nil {
				t.Error(err)
			}
		}
		if restore.Load() && scenario == "during page" {
			changed.Store(true)
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		n, _ := strconv.ParseUint(q.Get("cursor"), 10, 64)
		var entries []string
		for range limit {
			n--
			entries = append(entries, item(n))
		}
		_, _ = io.WriteString(w, list(entries...))
	})
	mux.HandleFunc(path+"/{seq}", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.ParseUint(r.PathValue("seq"), 10, 64)
		if unavailable.Load() && n == 3 {
			w.WriteHeader(503)
			return
		}
		if n > head.Load() {
			w.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(w, item(n))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	storage := client.New(srv.URL, nil, srv.Client())
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	log := &cancelLog{cancel: cancel}
	worker := projector.Projector{DB: db, Storage: storage, Log: slog.New(slog.NewTextHandler(log, nil))}
	run := func() error { return worker.Run(runCtx, "acme", "app", repo) }
	check := func(state string, target, cursor int) {
		t.Helper()
		var ok bool
		if err := db.QueryRowContext(ctx, `SELECT state=$1 AND target_seq=$2 AND coalesce(cursor_seq,0)=$3
 AND (SELECT count(*) FROM margit_projection.ref_updates)=$3 FROM margit_projection.control`, state, target, cursor).Scan(&ok); err != nil || !ok {
			t.Fatalf("want %s %d/%d: %v", state, cursor, target, err)
		}
	}
	if err := run(); err == nil {
		t.Fatal("accepted ambiguous read")
	}
	check("rebuilding", 3, 0)
	unavailable.Store(false)
	head.Store(5)
	if err := run(); err != nil {
		t.Fatal(err)
	}
	check("rebuilding", 3, 3)
	if _, err := db.ExecContext(ctx, `SELECT margit_projection.operate('open',$1,'rebuilding',$2,NULL,true)`, repo, otherRepo); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	check("open", 5, 5)
	if err := run(); err != nil {
		t.Fatal(err)
	}
	check("open", 5, 5)
	target := 5
	switch scenario {
	case "during page", "superseded":
		head.Store(8)
		target = 8
	case "before startup", "lost reply":
		head.Store(4)
	case "replacement":
		// A sequence survives rollback, so the first block fails and the retry commits.
		if _, err := db.ExecContext(ctx, `CREATE SEQUENCE public.attempt;
 CREATE FUNCTION public.fail_once() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
 IF nextval('public.attempt')=1 THEN RAISE EXCEPTION 'first attempt'; END IF;
 RETURN NEW;
 END $$;
 CREATE TRIGGER fail_once BEFORE UPDATE ON margit_projection.control
 FOR EACH ROW EXECUTE FUNCTION public.fail_once()`); err != nil {
			t.Fatal(err)
		}
	}
	restore.Store(true)
	want := projector.ErrBlocked
	if scenario == "superseded" {
		want = projector.ErrChanged
	}
	if err := run(); !errors.Is(err, want) {
		t.Fatalf("changed cursor: %v", err)
	}
	check("blocked", target, 5)
	if lost != nil {
		var generations int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM margit_projection.generations").Scan(&generations); err != nil || generations != 2 || !lost.Load() {
			t.Fatalf("lost=%v, generations=%d, %v", lost.Load(), generations, err)
		}
	}
	if scenario == "replacement" && (runCtx.Err() == nil || !strings.Contains(log.String(), "P0001") || strings.Contains(log.String(), "first attempt")) {
		t.Fatalf("expected cancellation on redacted retry log: %s", log.String())
	}
	runCtx = ctx
	if err := run(); !errors.Is(err, projector.ErrBlocked) {
		t.Fatalf("blocked restart: %v", err)
	}
}
