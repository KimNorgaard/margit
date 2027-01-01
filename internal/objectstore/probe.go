package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// probeTimeout bounds a whole probe. A pod that can't finish these small
	// requests in this time can't serve pushes either.
	probeTimeout = 30 * time.Second

	// probeRaces is how many races step 9 runs.
	probeRaces = 3

	// probeWriters holds the body letter of each writer in a race. More writers
	// could outlast probeTimeout on a versioned SeaweedFS bucket, which runs
	// them about one per second. None is A, the created body: on a store that
	// derives versions from content, repeating it would bring the created
	// version back, and a second writer would rightly win.
	probeWriters = "BCDE"
)

// probeMissing is the version step 1 sends. No store produces it, so the
// condition can't hold.
const probeMissing Version = `"margit-probe-missing"`

// Outcomes that several probe steps report. Every outcome is a fixed string, so
// DescribeProbeFailure can't repeat anything the store sent.
const (
	gotStoreError   = "a store error"
	gotEmptyVersion = "an empty version"
)

// probeError adds a safe description to an error from Probe. It keeps the
// error's text and what it unwraps to.
type probeError struct {
	error
	description string
}

func (e *probeError) Unwrap() error { return errors.Unwrap(e.error) }

// DescribeProbeFailure returns the step that failed in Probe, what it wanted and
// what it got, or "" if err doesn't come from Probe. The text never holds keys,
// versions, bodies or store errors, so it is safe to show where err isn't.
// Callers can classify a store error further with errors.Is on err.
func DescribeProbeFailure(err error) string {
	if p, ok := errors.AsType[*probeError](err); ok {
		return p.description
	}
	return ""
}

// Probe checks that s supports the conditional writes and reads margit relies
// on, and returns an error naming the first step that fails. It writes four
// objects under probe/ and never deletes them. It doesn't retry: the caller
// exits, and the next start probes fresh keys. See docs/adr/0007-cas-probe.md,
// docs/adr/0062-probe-concurrent-writers.md and
// docs/adr/0063-missing-buckets-and-probe-gaps.md.
func Probe(ctx context.Context, s interface {
	Getter
	Putter
},
) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	key, body := probeObject()
	put := func(b []byte, cond Condition) (Version, error) {
		return s.Put(ctx, key, bytes.NewReader(b), int64(len(b)), cond)
	}
	// want and got end up in the description, so both must be fixed strings. A
	// nil err means that a call succeeded that had to fail.
	fail := func(step int, want, got string, err error) error {
		if err == nil {
			got = "success"
			err = fmt.Errorf("objectstore: cas probe %s: step %d: want %s, got success", key, step, want)
		} else {
			err = fmt.Errorf("objectstore: cas probe %s: step %d: want %s: %w", key, step, want, err)
		}
		return &probeError{err, fmt.Sprintf("step %d: want %s, got %s", step, want, got)}
	}

	if _, err := put(body('A'), IfMatch(probeMissing)); !errors.Is(err, ErrPreconditionFailed) {
		return fail(1, "If-Match on a missing key to fail", gotStoreError, err)
	}
	vA, err := put(body('A'), CreateOnly())
	if err != nil {
		return fail(2, "create-only on a new key to succeed", gotStoreError, err)
	}
	if vA == "" {
		return fail(2, "a version from create-only", gotEmptyVersion, errors.New("empty version"))
	}
	if _, err := put(body('B'), CreateOnly()); !errors.Is(err, ErrPreconditionFailed) {
		return fail(3, "create-only on an existing key to fail", gotStoreError, err)
	}
	c := body('C')
	vC, err := put(c, IfMatch(vA))
	if err != nil {
		return fail(4, "If-Match with the current version to succeed", gotStoreError, err)
	}
	if vC == "" || vC == vA {
		got := gotEmptyVersion
		if vC != "" {
			got = "the previous version again"
		}
		return fail(4, "a new version from If-Match", got, fmt.Errorf("got %q after %q", vC, vA))
	}
	if _, err := put(body('D'), IfMatch(vA)); !errors.Is(err, ErrPreconditionFailed) {
		return fail(5, "If-Match with a stale version to fail", gotStoreError, err)
	}

	isC := wantObject(c, vC)
	if got, err := isC(s.Get(ctx, key, "")); err != nil {
		return fail(6, "the If-Match write", got, err)
	}
	if o, err := s.Get(ctx, key, vC); !errors.Is(err, ErrNotModified) {
		if err == nil {
			_ = o.Body.Close()
		}
		return fail(7, "a conditional Get with the current version to be not modified", gotStoreError, err)
	}
	if got, err := isC(s.Get(ctx, key, vA)); err != nil {
		return fail(8, "a conditional Get with a stale version to return the object", got, err)
	}

	if got, err := probeConcurrent(ctx, s); err != nil {
		return fail(9, "exactly one of several concurrent If-Match writers to succeed", got, err)
	}

	// Step 1 sends no request on GCS, because its version isn't a generation.
	// The store returned vC itself, so it accepts the form.
	key, body = probeObject()
	if _, err := put(body('A'), IfMatch(vC)); !errors.Is(err, ErrPreconditionFailed) {
		return fail(10, "If-Match with a real version on a missing key to fail", gotStoreError, err)
	}
	if o, err := s.Get(ctx, key, ""); !errors.Is(err, ErrNotFound) {
		if err == nil {
			_ = o.Body.Close()
		}
		return fail(11, "the refused write to create nothing", gotStoreError, err)
	}
	return nil
}

// wantObject returns a check that the result of a Get holds body at version v.
// The check returns the outcome for the description with each error.
func wantObject(body []byte, v Version) func(*Object, error) (got string, err error) {
	return func(o *Object, err error) (string, error) {
		if err != nil {
			return gotStoreError, err
		}
		defer func() { _ = o.Body.Close() }()

		// One extra byte shows a body that is too long without reading all of it.
		got, err := io.ReadAll(io.LimitReader(o.Body, int64(len(body))+1))
		if err != nil {
			return "an unreadable body", fmt.Errorf("read body: %w", err)
		}
		sameBody, sameVersion := bytes.Equal(got, body), o.Version == v
		if sameBody && sameVersion {
			return "", nil
		}
		outcome := "the wrong body and version"
		switch {
		case sameVersion:
			outcome = "the wrong body"
		case sameBody:
			outcome = "the wrong version"
		}
		return outcome, fmt.Errorf("got body %q version %q, want %q version %q", got, o.Version, body, v)
	}
}

// probeObject returns a fresh probe key and the bodies to write to it. The
// bodies have equal lengths, so a store that derives versions from size or time
// alone repeats a version and fails step 4 or 8.
func probeObject() (key string, body func(c byte) []byte) {
	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails, see crypto/rand.Read
	return "probe/" + hex.EncodeToString(id), func(c byte) []byte {
		return fmt.Appendf(nil, "margit cas probe %x %c\n", id, c)
	}
}

type probeStore interface {
	Getter
	Putter
}

// probeConcurrent runs the races of step 9 in parallel. With an error it returns
// each different outcome of the failed races, because one race can show a broken
// store while another hits a store error.
func probeConcurrent(ctx context.Context, s probeStore) (got string, err error) {
	gots := make([]string, probeRaces)
	errs := make([]error, probeRaces)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { gots[i], errs[i] = probeRace(ctx, s) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		var failed []string
		for i, got := range gots {
			if errs[i] != nil && !slices.Contains(failed, got) {
				failed = append(failed, got)
			}
		}
		return strings.Join(failed, "; "), err
	}
	// Writers that the deadline cut off count as losers, so the races alone
	// don't show that the store refused them.
	return "a timeout or cancellation during the races", ctx.Err()
}

// probeRace lets several writers replace one version of a fresh object at the
// same time, and returns an error unless the store let exactly one of them win
// and kept its write. With an error it returns the outcome for the description.
func probeRace(ctx context.Context, s probeStore) (got string, err error) {
	key, body := probeObject()
	put := func(c byte, cond Condition) (Version, error) {
		b := body(c)
		return s.Put(ctx, key, bytes.NewReader(b), int64(len(b)), cond)
	}
	v, err := put('A', CreateOnly())
	if err != nil {
		return "a store error while creating the object", fmt.Errorf("%s: create: %w", key, err)
	}

	versions := make([]Version, len(probeWriters))
	errs := make([]error, len(probeWriters))
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { versions[i], errs[i] = put(probeWriters[i], IfMatch(v)) })
	}
	wg.Wait()

	won, refused, winner := 0, 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			won++
			winner = i
		case errors.Is(err, ErrPreconditionFailed):
			refused++
		}
	}
	switch {
	case won > 1:
		return "several winners", fmt.Errorf("%s: the store let %d of %d concurrent writers win, so it would lose pushes", key, won, len(errs))
	case won == 0 || refused == 0:
		got := "no winner"
		if won > 0 {
			got = "one winner but no failed precondition"
		}
		// Other errors are fine next to these two. GCS throttles some losers.
		return got, fmt.Errorf("%s: %d of %d concurrent writers won and %d failed the precondition: %w", key, won, len(errs), refused, errors.Join(errs...))
	}
	isWinner := wantObject(body(probeWriters[winner]), versions[winner])
	if got, err := isWinner(s.Get(ctx, key, "")); err != nil {
		return got + " on reading the winner's write", fmt.Errorf("%s: read the winner's write: %w", key, err)
	}
	return "", nil
}
