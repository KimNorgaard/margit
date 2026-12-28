package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
)

func reviewCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "enable" {
		return enableReview(ctx, args[1:], stdout, stderr)
	}
	_, _ = fmt.Fprintln(stderr, "usage: margit-store review enable [flags]")
	return errUsage
}

// reviewEnableConfig embeds the configuration of account add for its account and
// store flags, and leaves its mode and subject file empty.
type reviewEnableConfig struct {
	accountAddConfig
	org, repo string

	// markersFile is a path, and markers is what it holds.
	markersFile string
	markers     map[string]string
}

// investigateDirectory is in the error of a failed load of the account directory, for
// the reason that investigateAdvice gives.
const investigateDirectory = "don't run review enable again until you have checked both buckets against evidence kept outside them, because another run can hide a lost record or a rollback"

// enableReview turns on review storage for one repository. See
// docs/adr/0087-review-storage.md.
func enableReview(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	c, err := parseReviewEnable(args, stderr)
	if err != nil {
		return err
	}
	if err := c.load(); err != nil {
		return err
	}
	signer, err := loadAccountSigner(c.accountInitConfig)
	if err != nil {
		return err
	}
	b, err := newAccountBootstrap(ctx, c.accountInitConfig)
	if err != nil {
		return err
	}
	b.signer = signer
	return b.enableReview(ctx, c, stdout)
}

// parseReviewEnable parses the flags of review enable. load replaces the generated
// IDs and reads the marker file.
func parseReviewEnable(args []string, stderr io.Writer) (reviewEnableConfig, error) {
	now := time.Now()
	var c reviewEnableConfig
	c.accounts = accounts.Config{DirectoryID: ulid.New(now), Epoch: ulid.New(now), StartGeneration: 1}
	var name string
	var neverRestored bool

	fs := flag.NewFlagSet("margit-store review enable", flag.ContinueOnError)
	fs.SetOutput(stderr)
	check := addAccountFlags(fs, &c.accountInitConfig)
	fs.StringVar(&name, "repo", "", "`org/name` of the repository (required)")
	fs.StringVar(&c.keyDir, "signing-key-dir", "", "`directory` with the signing private keys (required)")
	fs.StringVar(&c.pinFile, "pin-file", "", "the pods' -account-pin-file, a `file` with the unchanged current pin of the version 2 account directory (required)")
	fs.StringVar(&c.markersFile, "review-markers-file", "", "the pods' -review-markers-file, a JSON `file` with an initial- marker for the repository (required)")
	fs.BoolVar(&neverRestored, "confirm-never-restored", false, "confirm that the repository was never restored, on its own or with the whole bucket, which margit can't detect (required)")
	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	fail := func(msg string) (reviewEnableConfig, error) {
		_, _ = fmt.Fprintln(stderr, msg)
		fs.Usage()
		return c, errUsage
	}

	if fs.NArg() > 0 {
		return fail(fmt.Sprintf("unexpected argument %q", fs.Arg(0)))
	}
	if msg := check(); msg != "" {
		return fail(msg)
	}
	if c.keyDir == "" || c.pinFile == "" || c.markersFile == "" {
		return fail("-signing-key-dir, -pin-file and -review-markers-file are required")
	}
	c.org, c.repo, _ = strings.Cut(name, "/")
	if err := errors.Join(names.CheckOrg(c.org), names.CheckRepo(c.repo)); err != nil {
		return fail("-repo must be org/name")
	}
	if !neverRestored {
		return fail("-confirm-never-restored is required")
	}
	return c, nil
}

// load reads the pin and the marker file.
func (c *reviewEnableConfig) load() (err error) {
	if err := c.loadPin(); err != nil {
		return err
	}
	c.markers, err = loadReviewMarkers(c.markersFile)
	return err
}

// enableReview commits the EnableReview entry of the repository in c. The entry, the
// index and the manifest become live with one CAS or not at all.
//
// Loading the account directory proves that the pin names a live, archived one, as
// approvals need. It can write to the archive bucket, which a pod does too. So the
// marker and the review state are checked before it, and a run that follows an unknown
// outcome finds review enabled even if the archive is down. The manifest is read again
// after it, because a replay can take long enough for a push to change that.
func (b accountBootstrap) enableReview(ctx context.Context, c reviewEnableConfig, stdout io.Writer) error {
	name := c.org + "/" + c.repo
	claim, err := names.Read(ctx, b.live, c.org, c.repo)
	if err != nil {
		return err
	}
	id := claim.GetRepoId()
	if marker := c.markers[id]; !strings.HasPrefix(marker, "initial-") {
		return fmt.Errorf("-review-markers-file needs an initial- marker for %s, repository ID %s, and has %q; a restored- marker can never enable review", name, id, marker)
	}

	guard := wal.NewGuard(b.live, b.verifier)
	w := wal.NewWriter(b.live, guard, b.signer, time.Now).WithReviewMarkers(c.markers)
	snap, err := guard.Read(ctx, id)
	if err != nil {
		return fmt.Errorf("this run of review enable changed nothing in %s, and can't tell whether review is enabled: %w", name, err)
	}
	if snap.Manifest.GetReview() != nil {
		return fmt.Errorf("this run of review enable changed nothing in %s: %w", name, reviewEnabled(w, id, snap))
	}

	if err := b.preflightRecovery(ctx); err != nil {
		return fmt.Errorf("review enable stopped before it accessed the account directory: %w", err)
	}
	directory, err := b.directory()
	if err != nil {
		return err
	}
	live, err := directory.Load(ctx)
	if err != nil {
		return fmt.Errorf("this run of review enable changed nothing in %s, because it needs a sound account directory; %s: %w", name, investigateDirectory, err)
	}

	// Only this process knows which generation it confirmed, and another run could
	// export its record again after a loss.
	ev := live.Evidence()
	evidence := fmt.Sprintf("the account directory it confirmed, epoch=%s generation=%d sha384=%x", ev.GetEpoch(), ev.GetGeneration(), ev.GetSha384())
	confirmed := "before you run it again, check that both buckets still hold " + evidence

	snap, err = guard.Read(ctx, id)
	if err != nil {
		return fmt.Errorf("this run of review enable changed nothing in %s; %s: %w", name, confirmed, err)
	}
	if snap.Manifest.GetReview() != nil {
		return fmt.Errorf("this run of review enable changed nothing in %s; %s: %w", name, confirmed, reviewEnabled(w, id, snap))
	}
	snap, err = w.EnableReview(ctx, wal.Actor{Subject: operator}, id, snap)
	switch {
	case errors.Is(err, wal.ErrUnknownOutcome):
		return fmt.Errorf("review may be enabled in %s, and another run of review enable settles it; %s: %w", name, confirmed, err)
	case err != nil:
		return fmt.Errorf("this run of review enable changed nothing in %s; %s: %w", name, confirmed, err)
	}

	// The snapshot can be a later one, if a push landed before a read-back.
	marker := snap.Manifest.GetReview().GetMarker()
	if _, err := fmt.Fprintf(stdout, "repository_id=%s\nmarker=%s\n", id, marker); err != nil {
		return fmt.Errorf("review is enabled in %s, repository_id=%s marker=%s, but review enable couldn't print that; save this message with %s: %w", name, id, marker, evidence, err)
	}
	return nil
}

// reviewEnabled returns ErrReviewEnabled for snap, which has review state, and says
// whether a pod with the markers of w accepts review operations on it.
func reviewEnabled(w *wal.Writer, id string, snap manifest.Snapshot) error {
	marker := snap.Manifest.GetReview().GetMarker()
	if err := w.CheckReview(id, snap.Manifest, marker); err != nil {
		return fmt.Errorf("%w with marker %s, but a pod with this -review-markers-file refuses review operations: %w", wal.ErrReviewEnabled, marker, err)
	}
	return fmt.Errorf("%w with marker %s, which this -review-markers-file has too, and the index is complete", wal.ErrReviewEnabled, marker)
}
