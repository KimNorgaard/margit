package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// runDatabase returns all text a command shows, with the error main logs.
func runDatabase(t *testing.T, args ...string) (output string, err error) {
	t.Helper()
	var out strings.Builder
	err = run(t.Context(), append([]string{"database"}, args...), &out, &out)
	if err != nil {
		out.WriteString(err.Error())
	}
	return out.String(), err
}

func TestDatabaseUsage(t *testing.T) {
	const dsn = "postgres://sentinel:sentinel@sentinel.example/sentinel"
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"no command":      {nil, databaseUsage},
		"unknown command": {[]string{dsn}, databaseUsage},
		"no file":         {[]string{"check"}, "-database-dsn-file is required"},
		"empty file name": {[]string{"check", "-database-dsn-file="}, "-database-dsn-file is required"},
		"DSN argument":    {[]string{"bootstrap", dsn}, "unexpected argument"},
		"extra argument":  {[]string{"migrate", "-database-dsn-file=x", dsn}, "unexpected argument"},
		"DSN as flag":     {[]string{"check", "-" + dsn}, "invalid flags"},
		"bad flag syntax": {[]string{"check", "-=" + dsn}, "invalid flags"},
		"help":            {[]string{"check", "-h"}, "-database-dsn-file"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runDatabase(t, tt.args...)
			if !errors.Is(err, errUsage) || !strings.Contains(out, tt.want) {
				t.Errorf("err %v, want errUsage and %q in %q", err, tt.want, out)
			}
			if strings.Contains(out, "sentinel") {
				t.Errorf("the output shows an argument: %s", out)
			}
		})
	}
}

func TestDatabaseFileErrors(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	for name, tt := range map[string]struct{ file, want string }{
		"missing":     {filepath.Join(t.TempDir(), "sentinel"), "no such file"},
		"DSN as file": {"postgres://sentinel:sentinel@127.0.0.1/sentinel", "no such file"},
		"empty":       {writeFile(t, " \n"), "the file is empty"},
		"bad DSN":     {writeFile(t, "sentinel"), "not a valid postgres:// URL"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+tt.file)
			if err == nil || !strings.Contains(out, tt.want) || strings.Contains(out, "sentinel") {
				t.Errorf("got %q, want %q and no sentinel", out, tt.want)
			}
		})
	}
}

func TestParseDSN(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	for _, dsn := range []string{
		"postgres://sentinel:p@127.0.0.1/forge?sslmode=disable",
		"postgresql://sentinel:p@[::1]:5433/forge?sslmode=disable",
		"postgres://sentinel@127.0.0.1/forge?sslmode=verify-full",
		"postgres://sentinel:p@db.example.com/forge?sslmode=verify-full",
	} {
		cfg, err := parseDSN(dsn)
		if err != nil {
			t.Errorf("%s: %v", dsn, err)
			continue
		}
		if len(cfg.Fallbacks) != 0 {
			t.Errorf("%s: %d fallbacks", dsn, len(cfg.Fallbacks))
		}
		if strings.Contains(dsn, "verify-full") && (cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != cfg.Host) {
			t.Errorf("%s: the server's certificate isn't checked against its name", dsn)
		}
	}

	const remote = "postgres://sentinel:sentinel@db.example.com/sentinel"
	for _, dsn := range []string{
		"",
		"postgres://",
		"host=127.0.0.1 user=sentinel dbname=sentinel sslmode=disable",
		"mysql://sentinel:sentinel@127.0.0.1/sentinel?sslmode=disable",
		"postgres:///sentinel?sslmode=disable",
		"postgres://sentinel:sentinel@/sentinel?sslmode=disable",
		"postgres://127.0.0.1/sentinel?sslmode=disable",
		"postgres://:sentinel@127.0.0.1/sentinel?sslmode=disable",
		"postgres://sentinel:sentinel@127.0.0.1?sslmode=disable",
		"postgres://sentinel:sentinel@127.0.0.1/?sslmode=disable",
		"postgres://sentinel:sentinel@127.0.0.1/sentinel?sslmode=disable#",
		"postgres://sentinel:sentinel@127.0.0.1:0/sentinel?sslmode=disable",
		"postgres://sentinel:sentinel@127.0.0.1:sentinel/sentinel?sslmode=disable",
		"postgres://sentinel:sentinel%00@127.0.0.1/sentinel?sslmode=disable",
		"postgres://sentinel:sentinel@%2Ftmp/sentinel?sslmode=disable",
		"postgres://sentinel:sentinel@a.example.com:1,b.example.com:2/sentinel?sslmode=verify-full",
		"postgres://sentinel:sentinel@127.0.0.1/sentinel",
		"postgres://sentinel:sentinel@127.0.0.1/sentinel?sslmode=prefer",
		"postgres://sentinel:sentinel@localhost/sentinel?sslmode=disable",
		remote,
		remote + "?sslmode=disable",
		remote + "?sslmode=prefer",
		remote + "?sslmode=require",
		remote + "?sslmode=verify-ca",
		remote + "?sslmode=",
		remote + "?sslmode=verify-full&sslmode=disable",
		remote + "?sslmode=verify-full&host=127.0.0.1",
		remote + "?sslmode=verify-full&service=sentinel",
		remote + "?sslmode=verify-full&options=sentinel",
		remote + "?sslmode=verify-full&sslrootcert=/sentinel/missing",
		remote + "?sslmode=verify-full&%zz",
	} {
		_, err := parseDSN(dsn)
		if err == nil {
			t.Errorf("%q is accepted", dsn)
		} else if strings.Contains(err.Error(), "sentinel") {
			t.Errorf("%q: the error shows the DSN: %v", dsn, err)
		}
	}
}

// The driver's error can hold the password, so it must not be in the returned one.
func TestReadDSNDropsDriverError(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	const tlsDSN = "postgres://sentinel:sentinel@db.example.com/sentinel?sslmode=verify-full&sslrootcert="
	for name, tt := range map[string]struct {
		dsn        string
		unreadable bool
	}{
		"invalid port":      {"postgres://sentinel:sentinel@127.0.0.1:0/sentinel?sslmode=disable", false},
		"invalid character": {"postgres://sentinel:sentinel%00@127.0.0.1/sentinel?sslmode=disable", false},
		"malformed CA":      {tlsDSN + writeFile(t, "sentinel"), false},
		"missing CA":        {tlsDSN + filepath.Join(t.TempDir(), "sentinel"), true},
		"directory as CA":   {tlsDSN + t.TempDir(), true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readDSN(writeFile(t, tt.dsn))
			var last any = err
			for {
				wrapper, ok := last.(interface{ Unwrap() error })
				if !ok {
					break
				}
				last = wrapper.Unwrap()
			}
			refused, ok := last.(*dsnError)
			if !ok {
				t.Fatalf("the error chain ends in %T, want *dsnError", last)
			}

			// Comparing the whole struct also fails if it gains a field that holds the cause.
			if want := (dsnError{unreadable: tt.unreadable}); *refused != want {
				t.Errorf("unreadable is %v, want %v and no cause", refused.unreadable, tt.unreadable)
			}
			if strings.Contains(err.Error(), "sentinel") {
				t.Errorf("the error shows the DSN: %v", err)
			}
		})
	}
}

func TestParseDSNEscapes(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	cfg, err := parseDSN(`postgres://a%20b:%27%5C%20x%3D+@127.0.0.1:5433/d%27b?sslmode=disable`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.User != "a b" || cfg.Password != `'\ x=+` || cfg.Database != "d'b" || cfg.Host != "127.0.0.1" || cfg.Port != 5433 {
		t.Errorf("user %q, password %q, database %q, host %q, port %d", cfg.User, cfg.Password, cfg.Database, cfg.Host, cfg.Port)
	}
}

// TestParseDSNIgnoresEnvironment sets everything pgx reads besides the DSN.
func TestParseDSNIgnoresEnvironment(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".postgresql"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		".pgpass":                    "*:*:*:*:ambient\n",
		".postgresql/root.crt":       "ambient",
		".postgresql/postgresql.crt": "ambient",
		".postgresql/postgresql.key": "ambient",
	} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		"PGHOST", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE", "PGAPPNAME", "PGCONNECT_TIMEOUT", "PGSSLMODE", "PGSSLKEY",
		"PGSSLCERT", "PGSSLCERTMODE", "PGSSLSNI", "PGSSLROOTCERT", "PGSSLPASSWORD", "PGSSLNEGOTIATION", "PGTARGETSESSIONATTRS",
		"PGSERVICEFILE", "PGTZ", "PGOPTIONS", "PGMINPROTOCOLVERSION", "PGMAXPROTOCOLVERSION", "PGCHANNELBINDING", "PGREQUIREAUTH",
	} {
		t.Setenv(name, "ambient")
	}

	cfg, err := parseDSN("postgres://forge@db.example.com/collab?sslmode=verify-full")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "db.example.com" || cfg.Port != 5432 || cfg.User != "forge" || cfg.Database != "collab" || cfg.Password != "" {
		t.Errorf("host %q, port %d, user %q, database %q, password %q", cfg.Host, cfg.Port, cfg.User, cfg.Database, cfg.Password)
	}
	if len(cfg.RuntimeParams) != 1 || cfg.RuntimeParams["application_name"] != "margit-forge" {
		t.Errorf("runtime parameters %v", cfg.RuntimeParams)
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.RootCAs != nil {
		t.Error("TLS doesn't use the system's root certificates")
	}
	if _, err := parseDSN(""); err == nil {
		t.Error("an empty DSN selects the ambient database")
	}

	t.Setenv("PGSERVICE", "ambient")
	if _, err := parseDSN("postgres://forge@db.example.com/collab?sslmode=verify-full"); err == nil || !strings.Contains(err.Error(), "PGSERVICE") {
		t.Errorf("PGSERVICE: %v", err)
	}
}

// TestDatabaseHidesServerError uses a server that refuses the sign-in with a
// text of its own.
func TestDatabaseHidesServerError(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := make(chan struct{}, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			refuseSignIn(conn)
			select {
			case refused <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })

	dsn := "postgres://sentinel:sentinel@" + ln.Addr().String() + "/sentinel?sslmode=disable"
	out, err := runDatabase(t, "check", "-database-dsn-file="+writeFile(t, dsn))
	if err == nil || !strings.Contains(out, "can't connect") {
		t.Errorf("got %q, want a connection error", out)
	}
	if strings.Contains(out, "sentinel") || strings.Contains(out, "127.0.0.1") {
		t.Errorf("the output shows the DSN or the server's error: %s", out)
	}
	select {
	case <-refused:
	case <-time.After(10 * time.Second):
		t.Error("the command never reached the server")
	}
}

// refuseSignIn reads a startup message and answers with an ErrorResponse.
func refuseSignIn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	var size [4]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return
	}
	if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint32(size[:]))-4); err != nil {
		return
	}
	body := "SFATAL\x00VFATAL\x00C28P01\x00Msentinel\x00\x00"
	msg := binary.BigEndian.AppendUint32([]byte{'E'}, uint32(len(body)+4))
	_, _ = conn.Write(append(msg, body...))
}

func TestDatabaseError(t *testing.T) {
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	stopped, stop := context.WithCancel(t.Context())
	stop()
	for name, tt := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"failed":      {t.Context(), "failed"},
		"timed out":   {expired, "timed out"},
		"interrupted": {stopped, "interrupted"},
	} {
		if msg := databaseError(tt.ctx, errors.New("sentinel")).Error(); !strings.Contains(msg, tt.want) || strings.Contains(msg, "sentinel") {
			t.Errorf("%s: %q", name, msg)
		}
	}
}

// newTestDatabase creates an empty database on the server that
// MARGIT_TEST_POSTGRES_DSN names and drops it after the test. It returns the
// database and a DSN file for it.
func newTestDatabase(t *testing.T) (db *sql.DB, file string) {
	t.Helper()
	dsn := os.Getenv("MARGIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	host := cfg.Host
	// The administrative connection must never retry on another server.
	if len(cfg.Fallbacks) != 0 {
		t.Fatal("use a single PostgreSQL address and explicit sslmode=disable on loopback")
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no server on a loopback address")
	}

	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	name := "margit_test_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	own := cfg.Copy()
	own.Database = name
	db = stdlib.OpenDB(*own)
	t.Cleanup(func() { _ = db.Close() })
	u := url.URL{
		Scheme: "postgres", User: url.UserPassword(cfg.User, cfg.Password),
		Host: net.JoinHostPort(host, strconv.Itoa(int(cfg.Port))), Path: "/" + name, RawQuery: "sslmode=disable",
	}
	return db, writeFile(t, u.String()+"\n")
}

func TestDatabaseLifecycle(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)

	// Comparing the whole output also shows that nothing else is printed.
	step := func(command, want string) {
		t.Helper()
		if out, _ := runDatabase(t, command, "-database-dsn-file="+file); out != want {
			t.Errorf("%s: got %q, want %q", command, out, want)
		}
	}
	step("check", collabdb.ErrMissing.Error())
	step("bootstrap-projection", collabdb.ErrMissing.Error())
	step("migrate", collabdb.ErrMissing.Error())
	step("bootstrap", "collaboration schema created\n")
	step("bootstrap", collabdb.ErrExists.Error())
	step("bootstrap-projection", "projection schema created\n")
	step("bootstrap-projection", collabdb.ErrProjectionExists.Error())
	step("migrate", "collaboration schema is up to date\n")
	step("check", "collaboration schema matches this build\n")

	if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.schema_migrations SET name = 'sentinel'`); err != nil {
		t.Fatal(err)
	}
	step("check", collabdb.ErrIncompatible.Error())
	step("migrate", collabdb.ErrIncompatible.Error())
}
