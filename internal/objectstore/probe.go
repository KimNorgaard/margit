package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

// Probe checks that s supports the conditional writes and reads margit relies
// on, and returns an error naming the first step that fails. It writes four
// objects under probe/ and never deletes them. It doesn't retry: the caller
// exits, and the next start probes fresh keys. See docs/adr/0007-cas-probe.md
// and docs/adr/0062-probe-concurrent-writers.md.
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
	fail := func(step int, want string, err error) error {
		if err == nil {
			return fmt.Errorf("objectstore: cas probe %s: step %d: want %s, got success", key, step, want)
		}
		return fmt.Errorf("objectstore: cas probe %s: step %d: want %s: %w", key, step, want, err)
	}

	if _, err := put(body('A'), IfMatch(probeMissing)); !errors.Is(err, ErrPreconditionFailed) {
		return fail(1, "If-Match on a missing key to fail", err)
	}
	vA, err := put(body('A'), CreateOnly())
	if err != nil {
		return fail(2, "create-only on a new key to succeed", err)
	}
	if vA == "" {
		return fail(2, "a version from create-only", errors.New("empty version"))
	}
	if _, err := put(body('B'), CreateOnly()); !errors.Is(err, ErrPreconditionFailed) {
		return fail(3, "create-only on an existing key to fail", err)
	}
	c := body('C')
	vC, err := put(c, IfMatch(vA))
	if err != nil {
		return fail(4, "If-Match with the current version to succeed", err)
	}
	if vC == "" || vC == vA {
		return fail(4, "a new version from If-Match", fmt.Errorf("got %q after %q", vC, vA))
	}
	if _, err := put(body('D'), IfMatch(vA)); !errors.Is(err, ErrPreconditionFailed) {
		return fail(5, "If-Match with a stale version to fail", err)
	}

	// read gets the probe object and checks that it holds the write from step 4.
	read := func(ifNoneMatch Version) error {
		o, err := s.Get(ctx, key, ifNoneMatch)
		if err != nil {
			return err
		}
		defer func() { _ = o.Body.Close() }()

		// One extra byte shows a body that is too long without reading all of it.
		got, err := io.ReadAll(io.LimitReader(o.Body, int64(len(c))+1))
		if err != nil {
			return fmt.Errorf("read body: %w", err)
		}
		if !bytes.Equal(got, c) || o.Version != vC {
			return fmt.Errorf("got body %q version %q, want %q version %q", got, o.Version, c, vC)
		}
		return nil
	}
	if err := read(""); err != nil {
		return fail(6, "the If-Match write", err)
	}
	if o, err := s.Get(ctx, key, vC); !errors.Is(err, ErrNotModified) {
		if err == nil {
			_ = o.Body.Close()
		}
		return fail(7, "a conditional Get with the current version to be not modified", err)
	}
	if err := read(vA); err != nil {
		return fail(8, "a conditional Get with a stale version to return the object", err)
	}

	if err := probeConcurrent(ctx, s); err != nil {
		return fail(9, "exactly one of several concurrent If-Match writers to succeed", err)
	}
	return nil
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

// probeConcurrent runs the races of step 9 in parallel.
func probeConcurrent(ctx context.Context, s Putter) error {
	errs := make([]error, probeRaces)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = probeRace(ctx, s) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	// Writers that the deadline cut off count as losers, so the races alone
	// don't show that the store refused them.
	return ctx.Err()
}

// probeRace lets several writers replace one version of a fresh object at the
// same time, and returns an error unless the store let exactly one of them win.
func probeRace(ctx context.Context, s Putter) error {
	key, body := probeObject()
	put := func(c byte, cond Condition) (Version, error) {
		b := body(c)
		return s.Put(ctx, key, bytes.NewReader(b), int64(len(b)), cond)
	}
	v, err := put('A', CreateOnly())
	if err != nil {
		return fmt.Errorf("%s: create: %w", key, err)
	}

	errs := make([]error, len(probeWriters))
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = put(probeWriters[i], IfMatch(v)) })
	}
	wg.Wait()

	won, refused := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case errors.Is(err, ErrPreconditionFailed):
			refused++
		}
	}
	switch {
	case won > 1:
		return fmt.Errorf("%s: the store let %d of %d concurrent writers win, so it would lose pushes", key, won, len(errs))
	case won == 0 || refused == 0:
		// Other errors are fine next to these two. GCS throttles some losers.
		return fmt.Errorf("%s: %d of %d concurrent writers won and %d failed the precondition: %w", key, won, len(errs), refused, errors.Join(errs...))
	}
	return nil
}
