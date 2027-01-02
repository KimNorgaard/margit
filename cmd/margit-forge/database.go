package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

const (
	databaseConnectTimeout = 15 * time.Second

	databaseTimeout = 5 * time.Minute

	databaseUsage = "usage: margit-forge database bootstrap|migrate|check|bootstrap-projection -database-dsn-file file"
)

// database runs one command on the collaboration schema. Nothing it prints or
// returns holds text from the arguments, the DSN, the driver or the server,
// because each of them can hold a credential.
func database(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	var command func(context.Context, *sql.DB) error
	var done string
	switch name {
	case "bootstrap":
		command, done = collabdb.Bootstrap, "collaboration schema created"
	case "bootstrap-projection":
		command, done = collabdb.BootstrapProjection, "projection schema created"
	case "migrate":
		command, done = collabdb.Migrate, "collaboration schema is up to date"
	case "check":
		command, done = collabdb.Check, "collaboration schema matches this build"
	default:
		_, _ = fmt.Fprintln(stderr, databaseUsage)
		return errUsage
	}

	file, err := databaseFlags(name, args[1:], stderr) // #nosec G602 -- Without arguments, name is empty and the switch has returned.
	if err != nil {
		return err
	}
	cfg, err := readDSN(file)
	if err != nil {
		return err
	}
	db := stdlib.OpenDB(*cfg)
	defer func() { _ = db.Close() }()

	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	if err := connectDatabase(ctx, db); err != nil {
		return err
	}
	if err := command(ctx, db); err != nil {
		return commandError(ctx, err, name)
	}
	_, err = fmt.Fprintln(stdout, done)
	return err
}

func databaseFlags(name string, args []string, stderr io.Writer) (file string, err error) {
	flags := flag.NewFlagSet("margit-forge database "+name, flag.ContinueOnError)
	flags.StringVar(&file, "database-dsn-file", "", "`file` with the PostgreSQL URL, postgres://user:password@host[:port]/database?sslmode=verify-full (required)")

	// The flag package's own errors quote the argument.
	flags.SetOutput(io.Discard)
	err = flags.Parse(args)
	flags.SetOutput(stderr)

	msg := ""
	switch {
	case errors.Is(err, flag.ErrHelp):
	case err != nil:
		msg = "invalid flags"
	case flags.NArg() > 0:
		msg = "unexpected argument"
	case file == "":
		msg = "-database-dsn-file is required"
	default:
		return file, nil
	}
	if msg != "" {
		_, _ = fmt.Fprintln(stderr, msg)
	}
	flags.Usage()
	return "", errUsage
}

func readDSN(file string) (*pgx.ConnConfig, error) {
	b, err := os.ReadFile(file) // #nosec G304 -- The path comes only from the operator's -database-dsn-file flag.
	if err != nil {
		return nil, fileError("database-dsn-file", err)
	}
	dsn := strings.TrimRight(string(b), " \t\r\n")
	if dsn == "" {
		return nil, errors.New("-database-dsn-file: the file is empty")
	}
	cfg, err := parseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("-database-dsn-file: %w", err)
	}
	return cfg, nil
}

// parseDSN accepts only a URL that names one host, a user and a database. pgx
// fills gaps from PG* variables, ~/.pgpass and ~/.postgresql, so every setting
// it would look up there gets a value here.
func parseDSN(dsn string) (*pgx.ConnConfig, error) {
	// An empty service in the DSN doesn't turn this one off.
	if os.Getenv("PGSERVICE") != "" {
		return nil, errors.New("unset PGSERVICE, because it can change the connection")
	}

	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || strings.Contains(dsn, "#") {
		return nil, errors.New("not a valid postgres:// URL, special characters in it need percent-encoding")
	}
	host, name := u.Hostname(), strings.TrimPrefix(u.Path, "/")
	if host == "" || strings.ContainsAny(host, ",/") || u.User.Username() == "" || name == "" {
		return nil, errors.New("the URL must name one host, a user and a database")
	}

	// PostgreSQL URLs, unlike forms, have no + for a space.
	q, err := url.ParseQuery(strings.ReplaceAll(u.RawQuery, "+", "%2B"))
	if err != nil {
		return nil, errors.New("the URL has an invalid query")
	}
	tlsKeys := []string{"sslmode", "sslrootcert", "sslcert", "sslkey"}
	for k, v := range q {
		if !slices.Contains(tlsKeys, k) || len(v) != 1 || v[0] == "" {
			return nil, errors.New("the URL's query may only set sslmode, sslrootcert, sslcert and sslkey, once each")
		}
	}

	// A name such as localhost can resolve to another machine.
	addr, err := netip.ParseAddr(host)
	loopback := err == nil && addr.IsLoopback()
	if mode := q.Get("sslmode"); mode != "verify-full" && (mode != "disable" || !loopback) {
		return nil, errors.New("the URL must set sslmode=verify-full, or sslmode=disable with a loopback IP address")
	}

	port := u.Port()
	if port == "" {
		port = "5432"
	}
	password, _ := u.User.Password()
	settings := map[string]string{
		"host":     host,
		"port":     port,
		"user":     u.User.Username(),
		"password": password,
		"dbname":   name,

		"passfile":             "",
		"sslpassword":          "",
		"sslcertmode":          "allow",
		"sslsni":               "1",
		"sslnegotiation":       "postgres",
		"channel_binding":      "prefer",
		"require_auth":         "",
		"connect_timeout":      "10",
		"target_session_attrs": "any",
		"min_protocol_version": "3.0",
		"max_protocol_version": "3.0",
	}
	for _, k := range tlsKeys {
		settings[k] = q.Get(k)
	}
	cfg, err := pgx.ParseConfig(keywordValues(settings))
	if err != nil {
		var file *fs.PathError
		return nil, &dsnError{unreadable: errors.As(err, &file)}
	}

	// This drops PGOPTIONS, which can set a role.
	cfg.RuntimeParams = map[string]string{"application_name": "margit-forge"}
	return cfg, nil
}

// dsnError is a refusal by pgx. It drops the cause, which can hold the password.
// unreadable means that a TLS file can't be read, which config check tells from an
// invalid setting.
type dsnError struct{ unreadable bool }

func (e *dsnError) Error() string {
	return "the URL has an invalid port or character, or names a TLS file that can't be used"
}

// keywordValues writes settings in PostgreSQL's keyword/value format.
func keywordValues(settings map[string]string) string {
	escape := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	var b strings.Builder
	for k, v := range settings {
		b.WriteString(k + "='" + escape.Replace(v) + "' ")
	}
	return b.String()
}

func connectDatabase(ctx context.Context, db *sql.DB) error {
	pingCtx, cancel := context.WithTimeout(ctx, databaseConnectTimeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		if ctx.Err() != nil {
			return databaseError(ctx, err)
		}
		return errors.New("can't connect to the database, check the network, TLS, the credentials and that the database exists")
	}
	return nil
}

// databaseError replaces err with a fixed text. The schema states lose their
// details too, because those quote the ledger.
func databaseError(ctx context.Context, err error) error {
	return commandError(ctx, err, "")
}

func commandError(ctx context.Context, err error, name string) error {
	for _, state := range []error{collabdb.ErrMissing, collabdb.ErrExists, collabdb.ErrOutdated, collabdb.ErrIncompatible, collabdb.ErrProjectionExists} {
		if errors.Is(err, state) {
			return state
		}
	}
	what := "the database command failed"
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		what = "the database command timed out"
	case ctx.Err() != nil:
		what = "the database command was interrupted"
	}

	// A lost reply to a commit looks like any other failure.
	if name == "bootstrap-projection" {
		return errors.New(what + ", inspect margit_projection before retrying")
	}
	return errors.New(what + ", run margit-forge database check to see the state of the schema")
}
