package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/projector"
	"github.com/KimNorgaard/margit/pkg/client"
)

// project runs to one captured target. Long replays need a per-request timeout.
func project(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("margit-forge project", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // Flag errors can quote credentials.
	url := fs.String("storage-url", "", "HTTPS origin of the Storage API")
	id := fs.String("repository-id", "", "expected repository ID")
	tokenFile := fs.String("token-file", "", "file holding a repository-scoped read token")
	dsn := fs.String("database-dsn-file", "", "file holding the projector's PostgreSQL URL")
	err := fs.Parse(args)
	org, repo, _ := strings.Cut(fs.Arg(0), "/")
	if err != nil || checkURL("storage-url", *url) != "" || !collabdb.ValidRepositoryID(*id) || *tokenFile == "" || *dsn == "" || fs.NArg() != 1 || org == "" || repo == "" || strings.Contains(repo, "/") {
		fs.SetOutput(stderr)
		_, _ = fmt.Fprintln(stderr, "usage: margit-forge project -storage-url URL -repository-id ID -token-file file -database-dsn-file file org/repo")
		fs.PrintDefaults()
		return errUsage
	}
	cfg, err := readDSN(*dsn)
	if err != nil {
		return err
	}
	token, err := projectToken(*tokenFile)
	if err != nil {
		return err
	}
	db := stdlib.OpenDB(*cfg)
	defer func() { _ = db.Close() }()
	if err := connectDatabase(ctx, db); err != nil {
		return err
	}
	p := projector.Projector{
		DB: db, Storage: client.New(*url, nil, &http.Client{Timeout: 30 * time.Second}).WithToken(token),
		Log: slog.New(slog.NewJSONHandler(stderr, nil)),
	}
	// Never quote driver or storage errors. Both can include credentials.
	err = p.Run(ctx, org, repo, *id)
	switch {
	case err == nil:
		_, err = fmt.Fprintln(stdout, "projection reached its captured target")
		return err
	case errors.Is(err, projector.ErrBlocked):
		return projector.ErrBlocked
	case errors.Is(err, projector.ErrChanged):
		return projector.ErrChanged
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		return errors.New("projection failed, check enrollment, database and storage access before retrying")
	}
}

func projectToken(file string) (string, error) {
	f, err := os.Open(file) // #nosec G304 -- The operator supplies the token file path.
	if err != nil {
		return "", errors.New("cannot open projector token file")
	}
	defer func() { _ = f.Close() }()
	const maxToken = 4096
	b, err := io.ReadAll(io.LimitReader(f, maxToken+3))
	token := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	value, ok := strings.CutPrefix(token, "mgt_")
	_, decodeErr := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(token) > maxToken || !ok || value == "" || strings.ContainsAny(value, "\r\n") || decodeErr != nil {
		return "", errors.New("invalid projector token file")
	}
	return token, nil
}
