package compact_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestResendsUnchanged checks that a CAS whose outcome stays unknown, on a
// manifest that never changes, ends as an unknown outcome after the resends.
// The last CAS may still land.
func TestResendsUnchanged(t *testing.T) {
	e := newEnv(t)
	e.push()
	before := e.snap()
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	_, err := e.compactor().Compact(t.Context(), repoID, 2, true)
	if !errors.Is(err, compact.ErrUnknownOutcome) || !strings.Contains(err.Error(), "unchanged") {
		t.Fatalf("Compact = %v, want ErrUnknownOutcome for an unchanged manifest", err)
	}
	if e.snap().Version != before.Version {
		t.Fatal("the manifest changed")
	}
}

// TestMergesExhausted checks that a compaction that loses every CAS to a push
// gives up with ErrConflict and leaves the pushes.
func TestMergesExhausted(t *testing.T) {
	e := newEnv(t)
	e.push()
	e.h.before = func(key string) {
		if key == manifest.Key(repoID) {
			e.push()
		}
	}
	if _, err := e.compactor().Compact(t.Context(), repoID, 2, true); !errors.Is(err, compact.ErrConflict) {
		t.Fatalf("Compact = %v, want ErrConflict", err)
	}
	if e.snap().Manifest.GetCheckpoint() != nil {
		t.Fatal("the compaction landed")
	}
}

// Once a CAS may have landed, every later failure is an unknown outcome.
func TestFailureAfterSend(t *testing.T) {
	for name, tc := range map[string]struct {
		second fake.Fault
		hook   func(e *env, cancel context.CancelFunc)
		want   error
	}{
		"resend fails": {second: fake.Fail(errors.New("down"))},
		"bound passes": {hook: func(e *env, _ context.CancelFunc) { e.now = e.now.Add(wal.MaxCommitDelay) }, want: wal.ErrCommitDelay},
		"canceled":     {hook: func(_ *env, cancel context.CancelFunc) { cancel() }, want: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.push()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
			if tc.second != (fake.Fault{}) {
				e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Fault: tc.second})
			}
			if tc.hook != nil {
				// The second read of the manifest is the read-back after the
				// first CAS.
				reads := 0
				e.h.beforeGet = func(key string) {
					if key == manifest.Key(repoID) {
						if reads++; reads == 2 {
							tc.hook(e, cancel)
						}
					}
				}
			}
			_, err := e.compactor().Compact(ctx, repoID, 2, true)
			if !errors.Is(err, compact.ErrUnknownOutcome) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("Compact = %v, want ErrUnknownOutcome with %v", err, tc.want)
			}
		})
	}
}

// TestPlanNoLongerApplies checks that compaction refuses to rebuild on a
// manifest whose folded entries or replaced packs changed under the same
// checkpoint, which only a bucket writer can cause.
func TestPlanNoLongerApplies(t *testing.T) {
	for name, edit := range map[string]func(m *margitv1.Manifest){
		"entries reordered": func(m *margitv1.Manifest) {
			e := m.GetEntries()
			e[0], e[1] = e[1], e[0]
		},
		"replaced pack gone": func(m *margitv1.Manifest) {
			m.Packs = m.GetPacks()[1:]
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			for range compact.RepackAt {
				e.push()
			}
			e.h.before = func(key string) {
				if key != manifest.Key(repoID) {
					return
				}
				e.h.before = nil
				snap := e.snap()
				m := snap.Manifest
				edit(m)
				m.WriterToken = []byte("forged")
				b, err := manifest.Encode(repoID, m)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.compactor().Compact(t.Context(), repoID, 2, true); !errors.Is(err, compact.ErrConflict) {
				t.Fatalf("Compact = %v, want ErrConflict", err)
			}
			if string(e.snap().Manifest.GetWriterToken()) != "forged" {
				t.Fatal("the compaction replaced the manifest")
			}
		})
	}
}

// TestLandedCheckUnreadable checks that a read-back whose checkpoint chain
// can't be read ends as an unknown outcome, because the plan's checkpoint may
// be on it.
func TestLandedCheckUnreadable(t *testing.T) {
	e := newEnv(t)
	e.push()
	e.h.before = func(key string) {
		if strings.Contains(key, "/checkpoints/") {
			e.h.before = nil
			if _, err := e.compactor().Compact(t.Context(), repoID, 1, true); err != nil {
				t.Fatal(err)
			}
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/checkpoints/*", Fault: fake.Fail(errors.New("down"))})
		}
	}
	if _, err := e.compactor().Compact(t.Context(), repoID, 2, true); !errors.Is(err, compact.ErrUnknownOutcome) {
		t.Fatalf("Compact = %v, want ErrUnknownOutcome", err)
	}
}

// A failure before any upload is returned and writes nothing. A failed
// repack doesn't stop a fold, so the pack download fails with nothing to fold.
func TestFailsBeforeUpload(t *testing.T) {
	errStore := errors.New("down")
	for name, tc := range map[string]struct {
		rule   fake.Rule
		foldTo uint64
	}{
		"manifest read": {fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(errStore)}, 2},
		"pack download": {fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Fault: fake.Fail(errStore)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			for range compact.RepackAt {
				e.push()
			}
			before := e.snap().Version
			e.s.Add(tc.rule)
			if _, err := e.compactor().Compact(t.Context(), repoID, tc.foldTo, true); !errors.Is(err, errStore) {
				t.Fatalf("Compact = %v, want the store error", err)
			}
			if e.snap().Version != before {
				t.Fatal("the manifest changed")
			}
			for o, err := range e.s.List(t.Context(), "repos/"+repoID+"/checkpoints/", "") {
				if err != nil {
					t.Fatal(err)
				}
				t.Fatalf("checkpoint %s uploaded", o.Key)
			}
		})
	}
}
