package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

// probeTimeout bounds a whole probe. A pod that can't finish eight small
// requests in this time can't serve pushes either.
const probeTimeout = 30 * time.Second

// probeMissing is the version step 1 sends. No store produces it, so the
// condition can't hold.
const probeMissing Version = `"margit-probe-missing"`

// Probe checks that s supports the conditional writes and reads margit relies
// on, and returns an error naming the first step that fails. It writes one
// object under probe/ and never deletes it. It doesn't retry: the caller exits,
// and the next start probes a fresh key. See docs/adr/0007-cas-probe.md.
func Probe(ctx context.Context, s interface {
	Getter
	Putter
},
) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	id := make([]byte, 16)
	_, _ = rand.Read(id) // never fails, see crypto/rand.Read
	key := "probe/" + hex.EncodeToString(id)

	// Equal lengths, so a store that derives versions from size or time alone
	// repeats a version and fails step 4 or 8.
	body := func(c byte) []byte { return fmt.Appendf(nil, "margit cas probe %x %c\n", id, c) }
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
	return nil
}
