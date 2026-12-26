package gc_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const sessionLifetime = 8 * time.Hour

// testExpiry reads the records that session writes. It refuses a record under
// another session's key.
func testExpiry(id string, record []byte) (time.Time, error) {
	owner, expires, ok := strings.Cut(string(record), " ")
	if !ok || owner != id {
		return time.Time{}, errors.New("bad record")
	}
	return time.Parse(time.RFC3339Nano, expires)
}

func newSessions(t *testing.T) *old {
	t.Helper()
	e := newEnv(t)
	return &old{env: e, g: gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler)).WithSessionExpiry(testExpiry)}
}

func recordBody(id string, expires time.Time) []byte {
	return []byte(id + " " + expires.Format(time.RFC3339Nano))
}

// session writes a session's record and returns the keys of its two objects.
func (e *env) session() (record, ended string) {
	e.t.Helper()
	id := e.id()
	record, ended = "sessions/"+id+"/record", "sessions/"+id+"/ended"
	e.put(record, recordBody(id, ulid.Time(id).Add(sessionLifetime)))
	return record, ended
}

// kept fails unless every key is in the bucket.
func (e *env) kept(keys ...string) {
	e.t.Helper()
	got := e.keys()
	for _, k := range keys {
		if !got[k] {
			e.t.Errorf("GC deleted %s", k)
		}
	}
}

// TestSessions checks that GC deletes a session only when each object is older
// than the window, and the record only once no marker is left.
func TestSessions(t *testing.T) {
	o := newSessions(t)
	record, ended := o.session()
	unended, _ := o.session()
	o.clock.add(time.Hour)
	o.put(ended, nil)

	o.clock.add(gc.Retention - time.Hour)
	o.sweep()
	o.clock.add(time.Nanosecond)
	o.sweep(unended)
	o.clock.add(time.Hour - time.Nanosecond)
	o.sweep()
	o.clock.add(time.Nanosecond)
	o.sweep(ended, record)
}

// TestSessionsOff checks that a GC without WithSessionExpiry leaves sessions
// alone.
func TestSessionsOff(t *testing.T) {
	e := newEnv(t)
	e.session()
	e.clock.add(2 * gc.Retention)
	e.s.onList = func(prefix string) {
		if strings.HasPrefix(prefix, "sessions/") {
			t.Errorf("GC listed %s", prefix)
		}
	}
	e.check()
}

// TestSessionUnknownKeys checks that GC leaves alone every key under sessions/
// that isn't a record or a marker.
func TestSessionUnknownKeys(t *testing.T) {
	o := newSessions(t)
	record, _ := o.session()
	id := o.id()
	for _, k := range []string{
		"sessions/" + id + "/other",
		"sessions/" + id + "/record/x",
		"sessions/" + id + "/x/ended",
		"sessions/" + id,
		"sessions/not-a-ulid/record",
		"sessions/" + strings.ToLower(id) + "/record",
		"sessions//ended",
	} {
		o.put(k, recordBody(id, o.clock.now()))
	}
	o.clock.add(2 * gc.Retention)
	o.sweep(record)
}

// TestSessionNotExpired checks that old objects stay until both the record's
// expiry and the lifetime counted from the ULID have passed.
func TestSessionNotExpired(t *testing.T) {
	const ahead = gc.Retention + time.Hour
	for _, tc := range []struct {
		name           string
		issued, expiry time.Duration // from now
		end            time.Duration
	}{
		{"record expires later", 0, ahead, ahead},
		{"ULID is ahead", ahead - sessionLifetime, 0, ahead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newSessions(t)

			// A ULID keeps milliseconds only.
			start := o.clock.now().Truncate(time.Millisecond)
			o.clock.add(start.Sub(o.clock.now()))
			id := ulid.New(start.Add(tc.issued))
			record, ended := "sessions/"+id+"/record", "sessions/"+id+"/ended"
			o.put(record, recordBody(id, start.Add(tc.expiry)))
			o.put(ended, nil)

			o.clock.add(tc.end)
			o.sweep()
			o.clock.add(time.Nanosecond)
			o.sweep(ended, record)
		})
	}
}

// TestSessionFailsClosed checks that GC keeps what it can't judge, and deletes
// it once it can.
func TestSessionFailsClosed(t *testing.T) {
	boom := fake.Fail(errors.New("boom"))
	for _, tc := range []struct {
		name string
		rule func(record, ended string) fake.Rule

		// gone is set when the marker may go although the run failed.
		gone bool
	}{
		{"first listing", func(string, string) fake.Rule {
			return fake.Rule{Op: fake.OpList, Key: "sessions/", Fault: boom}
		}, false},
		{"second listing", func(record, _ string) fake.Rule {
			return fake.Rule{Op: fake.OpList, Key: strings.TrimSuffix(record, "record"), Fault: boom}
		}, false},
		{"record read", func(record, _ string) fake.Rule {
			return fake.Rule{Op: fake.OpGet, Key: record, Fault: boom}
		}, false},
		{"marker delete", func(_, ended string) fake.Rule {
			return fake.Rule{Op: fake.OpDelete, Key: ended, Fault: boom}
		}, false},
		{"marker delete reply", func(_, ended string) fake.Rule {
			return fake.Rule{Op: fake.OpDelete, Key: ended, Fault: fake.DropResponse()}
		}, true},
		{"marker read", func(_, ended string) fake.Rule {
			return fake.Rule{Op: fake.OpGet, Key: ended, Fault: boom}
		}, true},
		{"record delete", func(record, _ string) fake.Rule {
			return fake.Rule{Op: fake.OpDelete, Key: record, Fault: boom}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newSessions(t)
			record, ended := o.session()
			o.put(ended, nil)
			o.clock.add(gc.Retention + time.Second)

			r := tc.rule(record, ended)
			r.Times = 1
			o.s.Add(r)
			if err := o.g.Run(t.Context()); err == nil {
				t.Error("Run succeeded")
			}
			o.kept(record)
			if gone := !o.keys()[ended]; gone != tc.gone {
				t.Errorf("marker deleted = %v, want %v", gone, tc.gone)
			}

			want := []string{record}
			if !tc.gone {
				want = append(want, ended)
			}
			o.sweep(want...)
		})
	}
}

// TestSessionBadRecord checks that a record whose expiry can't be read keeps
// its session, is logged without its content, and stops no other deletion.
func TestSessionBadRecord(t *testing.T) {
	e := newEnv(t)
	id := e.id()
	record, ended := "sessions/"+id+"/record", "sessions/"+id+"/ended"
	e.put(record, []byte("damaged"))
	e.put(ended, nil)
	other, _ := e.session()
	e.clock.add(gc.Retention + time.Second)

	var log bytes.Buffer
	g := gc.New(e.s, e.clock.now, slog.New(slog.NewTextHandler(&log, nil))).WithSessionExpiry(testExpiry)
	o := &old{env: e, g: g}
	o.sweep(other)
	if !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), id) {
		t.Errorf("the log doesn't report session %s:\n%s", id, log.String())
	}
	if strings.Contains(log.String(), "damaged") {
		t.Errorf("the log holds the record:\n%s", log.String())
	}
}

// TestSessionKeyRotatedOut checks that GC deletes a session whose record it can
// no longer authenticate only when the record names the fixed lifetime.
func TestSessionKeyRotatedOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(s *margitv1.BrowserSession)
		gone   bool
	}{
		{"intact", func(*margitv1.BrowserSession) {}, true},
		{"unknown schema version", func(s *margitv1.BrowserSession) { s.SchemaVersion = 2 }, false},
		{"another session", func(s *margitv1.BrowserSession) { s.Id = ulid.New(time.Now()) }, false},
		{"another lifetime", func(s *margitv1.BrowserSession) {
			s.ExpiresAt = timestamppb.New(s.GetExpiresAt().AsTime().Add(time.Second))
		}, false},
		{"no expiry", func(s *margitv1.BrowserSession) { s.ExpiresAt = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			id := e.id()
			s := &margitv1.BrowserSession{SchemaVersion: 1, Id: id, ExpiresAt: timestamppb.New(ulid.Time(id).Add(sessionLifetime))}
			tc.change(s)
			body, err := proto.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			b, err := proto.Marshal(&margitv1.SignedToken{Token: body})
			if err != nil {
				t.Fatal(err)
			}
			record, ended := "sessions/"+id+"/record", "sessions/"+id+"/ended"
			e.put(record, b)
			e.put(ended, nil)

			g := gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler)).WithSessionExpiry(func(string, []byte) (time.Time, error) {
				return time.Time{}, errors.New("unknown key ID")
			})
			o := &old{env: e, g: g}
			e.clock.add(gc.Retention)
			o.sweep()
			e.clock.add(time.Nanosecond)
			if tc.gone {
				o.sweep(record, ended)
			} else {
				o.sweep()
			}
		})
	}
}

// TestSessionMarkerMissingFromListing checks that the record stays while a GET
// finds a marker that the listing leaves out.
func TestSessionMarkerMissingFromListing(t *testing.T) {
	o := newSessions(t)
	record, ended := o.session()
	o.put(ended, nil)
	o.clock.add(gc.Retention + time.Second)
	o.s.hide[ended] = true
	o.sweep()
	delete(o.s.hide, ended)
	o.sweep(record, ended)
}

// TestSessionMarkerAlone checks that a marker without a record is deleted once
// it is old.
func TestSessionMarkerAlone(t *testing.T) {
	o := newSessions(t)
	ended := "sessions/" + o.id() + "/ended"
	o.put(ended, nil)
	o.clock.add(gc.Retention)
	o.sweep()
	o.clock.add(time.Nanosecond)
	o.sweep(ended)
}

// TestSessionRestored checks that an object an operator restores stays for the
// whole window, also when the restore lands during the run.
func TestSessionRestored(t *testing.T) {
	t.Run("record before the run", func(t *testing.T) {
		o := newSessions(t)
		record, ended := o.session()
		o.put(ended, nil)
		o.clock.add(gc.Retention + time.Second)
		o.overwrite(record, o.content(record))
		o.sweep(ended)
		o.clock.add(gc.Retention + time.Second)
		o.sweep(record)
	})
	t.Run("both during the run", func(t *testing.T) {
		o := newSessions(t)
		record, ended := o.session()
		o.put(ended, nil)
		o.clock.add(gc.Retention + time.Second)
		restored := false
		o.s.onGet = func(key string) {
			if key != record || restored {
				return
			}
			restored = true
			o.overwrite(record, o.content(record))
			o.overwrite(ended, nil)
		}
		o.sweep()
		if !restored {
			t.Fatal("GC never read the record")
		}
	})
}

// TestSessionStopped stops a run at each delete. The marker must go first, and
// the next run must delete the rest.
func TestSessionStopped(t *testing.T) {
	for n := 1; n <= 2; n++ {
		for _, applied := range []bool{false, true} {
			e := newEnv(t)
			record, ended := e.session()
			e.put(ended, nil)
			e.clock.add(gc.Retention + time.Second)

			s := &stopping{hidden: e.s, n: n, applied: applied}
			g := gc.New(s, e.clock.now, slog.New(slog.DiscardHandler)).WithSessionExpiry(testExpiry)
			if err := g.Run(t.Context()); !errors.Is(err, errStopped) {
				t.Fatalf("Run = %v, want the stop", err)
			}
			deleted := n - 1
			if applied {
				deleted = n
			}
			got := e.keys()
			if got[ended] != (deleted < 1) || got[record] != (deleted < 2) {
				t.Errorf("after %d deletes the bucket holds %v", deleted, got)
			}

			want := make([]string, 0, len(got))
			for k := range got {
				want = append(want, k)
			}
			o := &old{env: e, g: gc.New(e.s, e.clock.now, slog.New(slog.DiscardHandler)).WithSessionExpiry(testExpiry)}
			o.sweep(want...)
		}
	}
}

// TestSessionCanceled checks that a canceled run deletes nothing more and
// blames no session.
func TestSessionCanceled(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		_, ended := e.session()
		e.put(ended, nil)
	}
	e.clock.add(gc.Retention + time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes := 0
	e.s.onDelete = func(string) {
		deletes++
		cancel()
	}
	var log bytes.Buffer
	g := gc.New(e.s, e.clock.now, slog.New(slog.NewTextHandler(&log, nil))).WithSessionExpiry(testExpiry)
	if err := g.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
	if deletes != 1 || strings.Contains(log.String(), "level=ERROR") {
		t.Errorf("%d deletes, log %s, want one delete and no ERROR", deletes, log.String())
	}
}
