package register_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	automaticRequestID = "01ARYZ6S41TSV4RRFFQ69G5FR1"
	v3                 = "01ARYZ6S41TSV4RRFFQ69G5FV3"
)

// newMoved is newEnv with a registered pull request whose source then moves by one
// commit. It returns the request for that move and the commits that it registers.
func newMoved(t *testing.T) (*env, register.AutomaticRequest, register.Comparison) {
	t.Helper()
	e, c := newEnv(t)
	e.open(alice, c)
	next := e.chain(c.SourceOID, 1)[0]
	e.move(bob, []string{next}, devRef, c.SourceOID, next)
	c.SourceOID = next
	return e, register.AutomaticRequest{ClientID: "forge", ID: id(pr1, v2), PreviousVersionID: v1, SourceSeq: e.snapshot().Manifest.GetSeq()}, c
}

func automatic(ctx context.Context, r register.Registrar, req register.AutomaticRequest) (register.Comparison, error) {
	return r.Automatic(ctx, automaticRequestID, repoID, req)
}

// One commit registers the version for the forge client, and the same request gets the
// first answer without git after the branches have moved or gone.
func TestAutomatic(t *testing.T) {
	e, req, want := newMoved(t)
	gets := &countedGets{Getter: e.s, gets: map[string]int{}}
	r := e.pod(marker, nil)
	r.Guard = wal.NewGuard(gets, signingtest.Verifier(t, fake.New(time.Now)))
	r.WAL = wal.NewWriter(e.s, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	r.Cache = cache.New(t.TempDir(), e.s, r.Guard, cache.Options{})
	before := e.snapshot().Manifest
	if got, err := automatic(t.Context(), r, req); err != nil || got != want {
		t.Fatalf("Automatic = %+v, %v, want %+v", got, err, want)
	}
	if len(gets.gets) == 0 {
		t.Error("read no review node")
	}
	for key, n := range gets.gets {
		if n != 1 {
			t.Errorf("read %s %d times, want once", key, n)
		}
	}

	m := e.snapshot().Manifest
	if m.GetSeq() != before.GetSeq()+1 || m.GetReview().GetThroughSeq() != m.GetSeq() || m.GetReview().GetMarker() != marker {
		t.Errorf("manifest %v, want one more commit and a complete index", m)
	}
	value := &margitv1.ReviewAutomaticVersion{
		ForgeClientId: "forge", PreviousVersionId: v1, SourceSeq: req.SourceSeq,
		SourceOid: want.SourceOID, TargetOid: want.TargetOID, MergeBase: want.MergeBase,
	}
	if got, err := r.Get(t.Context(), repoID, m, req.ID); err != nil || !proto.Equal(got.Automatic, value) {
		t.Errorf("Get = %+v, %v, want %v", got, err, value)
	}
	_, entry, err := wal.Read(t.Context(), e.s, signingtest.Verifier(t, fake.New(time.Now)), repoID, m.GetEntries()[len(m.GetEntries())-1])
	if err != nil {
		t.Fatal(err)
	}
	if entry.GetActor() != "forge:forge" || entry.GetRequestId() != automaticRequestID || !proto.Equal(entry.GetRegisterAutomaticVersion().GetVersion(), value) {
		t.Errorf("entry %v, want the version by the forge client", entry)
	}

	e.move(bob, nil, devRef, want.SourceOID, want.MergeBase)
	e.move(bob, nil, mainRef, want.TargetOID, "")
	reader := e.pod(marker, nil)
	reader.Git, reader.Cache = nil, nil // Using either panics.
	e.unchanged("replay", func() {
		if got, err := automatic(t.Context(), reader, req); err != nil || got != want {
			t.Errorf("Automatic again = %+v, %v, want %+v", got, err, want)
		}
		other := req
		other.VersionID = v3
		if got, err := automatic(t.Context(), reader, other); !errors.Is(err, register.ErrSuperseded) || got != (register.Comparison{}) {
			t.Errorf("another version for the move: Automatic = %+v, %v, want ErrSuperseded", got, err)
		}
	})
}

// A malformed or misdirected request is refused before any read. The Registrar has
// nothing to read with, so a read panics.
func TestAutomaticInvalid(t *testing.T) {
	good := register.AutomaticRequest{ClientID: "forge", ID: id(pr1, v2), PreviousVersionID: v1, SourceSeq: 9}
	noClient, otherRepo := good, good
	noClient.ClientID = ""
	otherRepo.RepositoryID = "01JF0000000000000000000009"
	for name, tc := range map[string]struct {
		req  register.AutomaticRequest
		want error
	}{
		"no client":        {noClient, register.ErrInvalid},
		"other repository": {otherRepo, register.ErrRefused},
	} {
		if got, err := automatic(t.Context(), register.Registrar{}, tc.req); !errors.Is(err, tc.want) || got != (register.Comparison{}) {
			t.Errorf("%s: Automatic = %+v, %v, want %v", name, got, err, tc.want)
		}
	}
	if _, err := (register.Registrar{}).Automatic(t.Context(), "1", repoID, good); err == nil || errors.Is(err, register.ErrInvalid) {
		t.Errorf("malformed request ID: Automatic = %v, want an error that doesn't blame the request", err)
	}
}

// A write that wins the CAS ends the call, and the next call judges the newer manifest.
func TestAutomaticLostCAS(t *testing.T) {
	for name, tc := range map[string]struct {
		rival func(e *env, req register.AutomaticRequest, c *register.Comparison)
		again error
	}{
		"source pushed": {func(e *env, _ register.AutomaticRequest, c *register.Comparison) {
			e.move(bob, nil, devRef, c.SourceOID, c.MergeBase)
		}, register.ErrSuperseded},
		"source gone": {func(e *env, _ register.AutomaticRequest, c *register.Comparison) {
			e.move(bob, nil, devRef, c.SourceOID, "")
		}, register.ErrSuperseded},
		"target gone": {func(e *env, _ register.AutomaticRequest, c *register.Comparison) {
			e.move(bob, nil, mainRef, c.TargetOID, "")
		}, register.ErrRefused},

		// The second call registers the new target tip.
		"target pushed": {func(e *env, _ register.AutomaticRequest, c *register.Comparison) {
			e.move(bob, nil, mainRef, c.TargetOID, c.MergeBase)
			c.TargetOID = c.MergeBase
		}, nil},
		"same request": {func(e *env, req register.AutomaticRequest, _ *register.Comparison) {
			if _, err := automatic(e.t.Context(), e.pod(marker, nil), req); err != nil {
				e.t.Fatal(err)
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e, req, want := newMoved(t)
			cas := 0
			r := e.pod(marker, func() {
				if cas++; cas == 1 {
					tc.rival(e, req, &want)
				}
			})
			start := e.snapshot().Manifest.GetSeq()
			if got, err := automatic(t.Context(), r, req); !errors.Is(err, wal.ErrConflict) || got != (register.Comparison{}) || cas != 1 {
				t.Fatalf("Automatic = %+v, %v after %d CASes, want ErrConflict after 1", got, err, cas)
			}
			if seq := e.snapshot().Manifest.GetSeq(); seq != start+1 {
				t.Errorf("seq %d, want %d, only the rival's commit", seq, start+1)
			}
			if tc.again != nil {
				want = register.Comparison{}
			}
			if got, err := automatic(t.Context(), r, req); !errors.Is(err, tc.again) || got != want {
				t.Errorf("Automatic again = %+v, %v, want %+v, %v", got, err, want, tc.again)
			}
		})
	}
}

// The CAS lands and its reply is lost, and the request ends before the read-back. The
// same request then finds the version.
func TestAutomaticLostReply(t *testing.T) {
	e, req, want := newMoved(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := e.pod(marker, nil)
	r.WAL = wal.NewWriter(&canceledPut{e.s, cancel}, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repoID), Times: 1, Fault: fake.DropResponse()})
	if got, err := automatic(ctx, r, req); !errors.Is(err, wal.ErrUnknownOutcome) || got != (register.Comparison{}) {
		t.Fatalf("Automatic = %+v, %v, want ErrUnknownOutcome", got, err)
	}
	e.unchanged("retry", func() {
		if got, err := automatic(t.Context(), e.pod(marker, nil), req); err != nil || got != want {
			t.Errorf("retry: Automatic = %+v, %v, want %+v", got, err, want)
		}
	})
}

// A full manifest refuses the version before any upload, and the same request works once
// there is room.
func TestAutomaticManifestCap(t *testing.T) {
	e, req, want := newMoved(t)
	e.fill(want.MergeBase, 50)
	r := e.pod(marker, nil)
	e.unchanged("full manifest", func() {
		if got, err := automatic(t.Context(), r, req); !errors.Is(err, wal.ErrManifestTooLarge) || got != (register.Comparison{}) {
			t.Errorf("Automatic = %+v, %v, want ErrManifestTooLarge", got, err)
		}
	})
	e.makeRoom()
	if got, err := automatic(t.Context(), r, req); err != nil || got != want {
		t.Errorf("with room: Automatic = %+v, %v, want %+v", got, err, want)
	}
}

// Inspect the write deadline without advancing the fake clock during a CAS.
type deadlineStore struct {
	*fake.Store
	t *testing.T
}

func (s deadlineStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == manifest.Key(repoID) {
		if end, ok := ctx.Deadline(); !ok || time.Until(end) <= time.Nanosecond {
			s.t.Error("manifest write needs its own deadline beyond the last nanosecond of preparation")
		}
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

// Checks that take 60 seconds commit nothing, even if the timer runs late. The commit has
// 60 seconds of its own.
func TestAutomaticPrepareDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		took time.Duration
		late bool // No timer runs at 60 seconds.
		want error
	}{
		"just inside": {time.Minute - time.Nanosecond, false, nil},
		"at the end":  {time.Minute, false, context.DeadlineExceeded},
		"late timer":  {time.Minute, true, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.late {
				// As in TestPrepareDeadline.
				defer register.SetPrepareTimeout(time.Minute + time.Nanosecond)()
			}
			synctest.Test(t, func(t *testing.T) {
				e, req, want := newMoved(t)
				ctx := t.Context()
				if tc.late {
					ctx = lateContext{ctx, time.Now().Add(time.Minute)}
				}
				r := e.pod(marker, nil)
				r.WAL = wal.NewWriter(deadlineStore{e.s, t}, r.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
				r.Slot = func(_ context.Context, fn func() error) error {
					err := fn()
					time.Sleep(tc.took)
					return err
				}
				if tc.want == nil {
					if got, err := automatic(ctx, r, req); err != nil || got != want {
						t.Errorf("Automatic = %+v, %v, want %+v", got, err, want)
					}
					return
				}
				e.unchanged("late checks", func() {
					if got, err := automatic(ctx, r, req); !errors.Is(err, tc.want) || got != (register.Comparison{}) {
						t.Errorf("Automatic = %+v, %v, want %v", got, err, tc.want)
					}
				})
			})
		})
	}
}
