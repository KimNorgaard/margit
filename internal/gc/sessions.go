package gc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/proto"
)

const (
	sessionPrefix = "sessions/"
	recordName    = "/record"
	endedName     = "/ended"

	// sessionLifetime is how long a session of sessionSchemaVersion lasts from
	// the time in its ULID. GC never takes a session for expired before then.
	sessionLifetime      = 8 * time.Hour
	sessionSchemaVersion = 1
)

// WithSessionExpiry makes g delete expired browser sessions, and returns g.
// expiry checks the record of session id and returns when the session expires.
// GC keeps a session whose record expiry refuses, unless the record names the
// fixed lifetime, as one does whose key was rotated out.
func (g *GC) WithSessionExpiry(expiry func(id string, record []byte) (time.Time, error)) *GC {
	g.sessionExpiry = expiry
	return g
}

// sessions deletes the old objects of expired browser sessions.
func (g *GC) sessions(ctx context.Context) error {
	if g.sessionExpiry == nil {
		return nil
	}
	keys, err := g.stillOld(ctx, sessionPrefix, func(key string) bool { return sessionID(key) != "" })
	errs := []error{err}
	last := ""
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, fmt.Errorf("gc: sessions: %w", err))...)
		}
		id := sessionID(k)
		if id == last {
			continue
		}
		last = id
		errs = append(errs, g.session(ctx, id))
	}
	return errors.Join(errs...)
}

// session deletes the logout marker of session id and then its record, each
// only if it is old. The record goes last, so a marker never loses the record
// that says when its session expires.
func (g *GC) session(ctx context.Context, id string) error {
	now := g.cutoff.Add(Retention)
	if !ulid.Time(id).Add(sessionLifetime).Before(now) {
		return nil
	}
	record, ended := sessionPrefix+id+recordName, sessionPrefix+id+endedName

	// Without a record no pod accepts the session, so the time in the ULID is
	// enough to judge a marker that is alone.
	b, found, err := g.read(ctx, record)
	if err != nil {
		return err
	}
	if found {
		expires, err := g.sessionExpiry(id, b)
		if err != nil && !fixedLifetime(id, b) {
			g.log.ErrorContext(ctx, "gc: skip browser session", "session", id, "error", err)
			return nil
		}
		if err == nil && !expires.Before(now) {
			return nil
		}
	}

	// An operator may have restored either object since the first listing.
	old, err := g.stillOld(ctx, sessionPrefix+id+"/", func(key string) bool { return key == record || key == ended })
	if err != nil {
		return err
	}
	if slices.Contains(old, ended) {
		if err := g.delete(ctx, ended); err != nil {
			return err
		}
	}
	if !found || !slices.Contains(old, record) {
		return nil
	}

	// A listing can miss a marker, so only a GET shows that it is gone.
	if _, marked, err := g.read(ctx, ended); err != nil || marked {
		return err
	}
	return g.delete(ctx, record)
}

// fixedLifetime reports whether record is session id's and names the expiry that
// its ULID gives. It checks no MAC, because the key may have been rotated out,
// and no pod accepts such a session after that expiry whatever the MAC says.
func fixedLifetime(id string, record []byte) bool {
	var signed margitv1.SignedToken
	var s margitv1.BrowserSession
	return proto.Unmarshal(record, &signed) == nil &&
		proto.Unmarshal(signed.GetToken(), &s) == nil &&
		s.GetSchemaVersion() == sessionSchemaVersion &&
		s.GetId() == id &&
		s.GetExpiresAt().AsTime().Equal(ulid.Time(id).Add(sessionLifetime))
}

// read returns the object at key. found is false only when the store says that
// the object doesn't exist.
func (g *GC) read(ctx context.Context, key string) (b []byte, found bool, err error) {
	return g.readMax(ctx, key, math.MaxInt64)
}

// readMax is read for at most the first limit bytes of the object.
func (g *GC) readMax(ctx context.Context, key string, limit int64) (b []byte, found bool, err error) {
	o, err := g.s.Get(ctx, key, "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("gc: read %s: %w", key, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err = io.ReadAll(io.LimitReader(o.Body, limit))
	if err != nil {
		return nil, false, fmt.Errorf("gc: read %s: %w", key, err)
	}
	return b, true, nil
}

// sessionID returns the ID of the browser session that key belongs to, or ""
// for a key that isn't a session's record or logout marker.
func sessionID(key string) string {
	rest, ok := strings.CutPrefix(key, sessionPrefix)
	if !ok {
		return ""
	}
	id, ok := strings.CutSuffix(rest, recordName)
	if !ok {
		id, ok = strings.CutSuffix(rest, endedName)
	}
	if !ok || !ulid.Valid(id) {
		return ""
	}
	return id
}
