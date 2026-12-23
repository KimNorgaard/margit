// Package createonly writes objects that are created once, such as
// organizations and name claims, and recognizes the caller's own write after
// a lost reply. See docs/adr/0013-orgs-and-repositories.md.
package createonly

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

var (
	// ErrExists means another writer created the object.
	ErrExists = errors.New("createonly: object exists")

	// ErrUnknownOutcome means Put sent the write and couldn't find out whether
	// it landed. Put returns no other error after a write was sent, except
	// ErrExists.
	ErrUnknownOutcome = errors.New("createonly: outcome unknown")
)

const (
	// requestTimeout bounds each request, so a hung one leaves time for the
	// read-back.
	requestTimeout = 10 * time.Second

	// resends is how often Put sends the write again while the object is
	// missing.
	resends = 3

	maxBackoff = 2 * time.Second

	// resendWait is the longest wait before the first resend. It doubles for
	// each later one.
	resendWait = 500 * time.Millisecond
)

type store interface {
	objectstore.Getter
	objectstore.Putter
}

// Mine reports whether a stored body is the caller's own write, by a field
// that no later rewrite changes. An error means the body can't be judged.
type Mine func(body []byte) (bool, error)

// Put writes body to key with CreateOnly. On a 412 or a lost reply it reads
// the object back and asks mine whether it is this write. It resends the write
// while the object is missing, and gives up with ErrUnknownOutcome when ctx
// ends. The caller sets ctx's deadline.
func Put(ctx context.Context, s store, key string, body []byte, mine Mine) error {
	for sent := 0; ; sent++ {
		// A context that is already done sends no write, so the first write
		// creates nothing when it is done.
		if err := done(ctx); err != nil {
			if sent > 0 {
				return fmt.Errorf("%w: %s: %w", ErrUnknownOutcome, key, err)
			}
			return fmt.Errorf("createonly: put %s: %w", key, err)
		}
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		_, err := s.Put(rctx, key, bytes.NewReader(body), int64(len(body)), objectstore.CreateOnly())
		cancel()
		if err == nil {
			return nil
		}
		if !errors.Is(err, objectstore.ErrPreconditionFailed) && !errors.Is(err, objectstore.ErrUnknownOutcome) {
			// The store sent no request, such as for an invalid key. An earlier
			// write may still land, though.
			if sent > 0 {
				return fmt.Errorf("%w: %s: %w", ErrUnknownOutcome, key, err)
			}
			return fmt.Errorf("createonly: put %s: %w", key, err)
		}

		stored, err := readBack(ctx, s, key)
		switch {
		case err != nil:
			return err
		case stored == nil:
			if sent == resends {
				return fmt.Errorf("%w: %s still missing after %d resends", ErrUnknownOutcome, key, resends)
			}
			// Without a wait, a short burst of throttling fails every resend. A
			// context that ends during it is caught before the next write.
			half := resendWait << sent / 2
			select {
			case <-ctx.Done():
			case <-time.After(half + rand.N(half)): // #nosec G404 -- Jitter needs no secure randomness.
			}
			continue
		}
		ok, err := mine(stored)
		switch {
		case err != nil:
			return fmt.Errorf("%w: %s: %w", ErrUnknownOutcome, key, err)
		case !ok:
			return fmt.Errorf("%w: %s", ErrExists, key)
		}
		return nil
	}
}

// readBack reads key, retrying failed reads with backoff until ctx ends. It
// returns nil for a missing object. Every error it returns wraps
// ErrUnknownOutcome.
func readBack(ctx context.Context, g objectstore.Getter, key string) ([]byte, error) {
	backoff := 50 * time.Millisecond
	for {
		b, err := get(ctx, g, key)
		switch {
		case err == nil:
			return b, nil
		case errors.Is(err, objectstore.ErrNotFound):
			return nil, nil
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("%w: read back %s: %w", ErrUnknownOutcome, key, err)
		case <-t.C:
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

func get(ctx context.Context, g objectstore.Getter, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	o, err := g.Get(ctx, key, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = o.Body.Close() }()
	return io.ReadAll(o.Body)
}

// done returns ctx's error, or context.DeadlineExceeded once its deadline has
// passed on the wall clock. A context's timer runs on the monotonic clock,
// which stops while a VM is suspended.
func done(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d, ok := ctx.Deadline(); ok && !time.Now().Round(0).Before(d.Round(0)) {
		return context.DeadlineExceeded
	}
	return nil
}
