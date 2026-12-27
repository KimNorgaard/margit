package push_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	aliceAccount = "01ARYZ6S41TSV4RRFFQ69G5FA1"
	bobAccount   = "01ARYZ6S41TSV4RRFFQ69G5FA2"
)

// pod returns another pod on e's bucket, with its own cache, guard and writer.
// Its pushes through pushOn come from account.
func (e *env) pod(account string) *env {
	e.t.Helper()
	guard := wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now)))
	p := *e
	p.c = cache.New(e.t.TempDir(), e.s, guard, cache.Options{})
	p.w = wal.NewWriter(e.s, guard, signingtest.Signer(), time.Now)
	p.account = account
	p.addPacks = func(ctx context.Context, m *margitv1.Manifest) error { return p.c.AddPacks(ctx, e.id, m) }
	return &p
}

// race is alice's push of mine, whose parent is shared, while bob pushes through
// another pod. Every commit starts at base, which main is at.
type race struct {
	*env
	alice, bob                     *env
	base, old, shared, mine, their string
	seq                            uint64
	retried                        int
}

func newRace(t *testing.T) *race {
	t.Helper()
	e := newEnv(t)
	r := &race{env: e, base: e.commit()}
	r.old = e.chain(r.base, 1700000000)[0]
	r.shared = e.chain(r.base, 1700000001)[0]
	r.mine = e.chain(r.shared, 1700000002)[0]
	r.their = e.chain(r.base, 1700000003)[0]
	e.mustPush(line(zero, r.base, "refs/heads/main")+line(zero, r.old, "refs/heads/old"), []string{r.old})
	r.seq = waltest.EnableReview(t, e.s, signingtest.Signer(), e.id, reviewMarker).Manifest.GetSeq()
	r.alice, r.bob = e.pod(aliceAccount), e.pod(bobAccount)
	r.alice.retried = func() { r.retried++ }
	return r
}

// push sends alice's push. Bob's pushes run once alice's pod has read the manifest
// and before its first CAS, so that CAS loses.
func (r *race) push(lines string, revs []string, bob func() error) error {
	r.t.Helper()
	admitAll := r.alice.admit
	r.alice.admit = func(context.Context, *margitv1.AdmissionRequest) error { return bob() }
	defer func() { r.alice.admit = admitAll }()
	return r.alice.pushOn(manifest.Snapshot{}, lines, revs)
}

// A push that loses the CAS to another pod's push downloads that pod's pack and
// commits. Its introducers are those on the newer manifest.
func TestRetryAddsPacks(t *testing.T) {
	const mineRef, theirRef, oldRef = "refs/heads/mine", "refs/heads/theirs", "refs/heads/old"
	for name, tc := range map[string]struct {
		lines func(r *race) string
		revs  func(r *race) []string
		bob   func(r *race) error

		// bobs is how many commits bob makes. Alice's seq follows them.
		bobs uint64
		want func(r *race, bob, alice uint64) []introducer
	}{
		"other commits": {
			lines: func(r *race) string { return line(zero, r.mine, mineRef) },
			revs:  func(r *race) []string { return []string{r.mine, "^" + r.base} },
			bob: func(r *race) error {
				return r.bob.pushOn(manifest.Snapshot{}, line(zero, r.their, theirRef), []string{r.their, "^" + r.base})
			},
			bobs: 1,
			want: func(r *race, bob, alice uint64) []introducer {
				return []introducer{
					{r.their, bobAccount, bob},
					{r.their, aliceAccount, 0},
					{r.shared, aliceAccount, alice},
					{r.mine, aliceAccount, alice},
					{r.mine, reviewindex.Unattributed, 0},
				}
			},
		},

		// Alice's first attempt introduces the shared commit, and her retry doesn't.
		"shared commit": {
			lines: func(r *race) string { return line(zero, r.mine, mineRef) },
			revs:  func(r *race) []string { return []string{r.mine, "^" + r.base} },
			bob: func(r *race) error {
				return r.bob.pushOn(manifest.Snapshot{}, line(zero, r.shared, theirRef), []string{r.shared, "^" + r.base})
			},
			bobs: 1,
			want: func(r *race, bob, alice uint64) []introducer {
				return []introducer{{r.shared, bobAccount, bob}, {r.shared, aliceAccount, 0}, {r.mine, aliceAccount, alice}}
			},
		},

		// No ref reaches the shared commit any more, so both introduced it.
		"shared commit on a deleted branch": {
			lines: func(r *race) string { return line(zero, r.mine, mineRef) },
			revs:  func(r *race) []string { return []string{r.mine, "^" + r.base} },
			bob: func(r *race) error {
				if err := r.bob.pushOn(manifest.Snapshot{}, line(zero, r.shared, theirRef), []string{r.shared, "^" + r.base}); err != nil {
					return err
				}
				return r.bob.pushOn(manifest.Snapshot{}, line(r.shared, zero, theirRef), nil)
			},
			bobs: 2,
			want: func(r *race, bob, alice uint64) []introducer {
				return []introducer{
					{r.shared, bobAccount, bob - 1},
					{r.shared, aliceAccount, alice},
					{r.shared, reviewindex.Unattributed, 0},
					{r.mine, aliceAccount, alice},
				}
			},
		},

		// Alice's first attempt introduces nothing. The commit is older than the
		// index, so its first introducer is unknown.
		"deleted branch": {
			lines: func(r *race) string { return line(zero, r.old, mineRef) },
			revs:  func(*race) []string { return nil },
			bob: func(r *race) error {
				return r.bob.pushOn(manifest.Snapshot{}, line(r.old, zero, oldRef)+line(zero, r.their, theirRef), []string{r.their, "^" + r.base})
			},
			bobs: 1,
			want: func(r *race, bob, alice uint64) []introducer {
				return []introducer{{r.their, bobAccount, bob}, {r.old, aliceAccount, alice}, {r.old, reviewindex.Unattributed, alice}}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRace(t)
			if err := r.push(tc.lines(r), tc.revs(r), func() error { return tc.bob(r) }); err != nil || r.retried != 1 {
				t.Fatalf("Commit = %v after %d retries, want nil and 1", err, r.retried)
			}

			snap, err := wal.NewGuard(r.s, signingtest.Verifier(t, fake.New(time.Now))).Read(t.Context(), r.id)
			if err != nil {
				t.Fatal(err)
			}
			seq := r.seq + tc.bobs + 1
			if m := snap.Manifest; m.GetSeq() != seq || m.GetReview().GetThroughSeq() != seq {
				t.Fatalf("seq %d with an index through %d, want both at %d", m.GetSeq(), m.GetReview().GetThroughSeq(), seq)
			}
			r.checkIntroducers(snap.Manifest, tc.want(r, seq-1, seq))

			if err := r.alice.c.Read(t.Context(), r.id, snap, func(_ context.Context, gitDir string, _ manifest.Snapshot) error {
				git(t, "", "", "--git-dir="+gitDir, "fsck", "--full", "--strict")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A push whose retry can't get the other pod's pack is a conflict, and leaves the
// manifest as the other pod wrote it. Sent again, it goes through.
func TestRetryAddPacksFails(t *testing.T) {
	fault := func(ext string, f fake.Fault) *fake.Rule {
		return &fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*" + ext, Times: 1, Fault: f}
	}
	for name, tc := range map[string]struct {
		rule *fake.Rule
		// add replaces the download.
		add  func(context.Context, *margitv1.Manifest) error
		text string
	}{
		"damaged pack":  {rule: fault(".pack", fake.Corrupt()), text: cache.ErrCorrupt.Error()},
		"damaged index": {rule: fault(".idx", fake.Corrupt()), text: cache.ErrCorrupt.Error()},
		"short pack":    {rule: fault(".pack", fake.Truncate(10)), text: cache.ErrCorrupt.Error()},
		"missing pack":  {rule: fault(".pack", fake.Fail(objectstore.ErrNotFound)), text: objectstore.ErrNotFound.Error()},
		"full disk":     {rule: fault(".idx", fake.Fail(syscall.ENOSPC)), text: syscall.ENOSPC.Error()},
		"too large": {
			add:  func(context.Context, *margitv1.Manifest) error { return cache.ErrPackSize },
			text: cache.ErrPackSize.Error(),
		},

		// The check of the packs doesn't rely on the download.
		"nothing added": {
			add:  func(context.Context, *margitv1.Manifest) error { return nil },
			text: "pack of the manifest",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRace(t)
			addPacks := r.alice.addPacks
			if tc.add != nil {
				r.alice.addPacks = tc.add
			}
			lines, revs := line(zero, r.mine, "refs/heads/mine"), []string{r.mine, "^" + r.base}
			var won manifest.Snapshot
			err := r.push(lines, revs, func() error {
				err := r.bob.pushOn(manifest.Snapshot{}, line(zero, r.their, "refs/heads/theirs"), []string{r.their, "^" + r.base})
				won = r.manifest()
				if tc.rule != nil {
					r.s.Add(*tc.rule)
				}
				return err
			})
			if !errors.Is(err, wal.ErrConflict) || !strings.Contains(err.Error(), tc.text) || r.retried != 1 {
				t.Fatalf("Commit = %v after %d retries, want ErrConflict with %q after 1", err, r.retried, tc.text)
			}
			if got := r.manifest(); got.Version != won.Version {
				t.Fatalf("the manifest is at seq %d, want bob's at %d", got.Manifest.GetSeq(), won.Manifest.GetSeq())
			}

			r.alice.addPacks = addPacks
			if err := r.alice.pushOn(manifest.Snapshot{}, lines, revs); err != nil {
				t.Fatalf("the push again: %v", err)
			}
			r.checkIntroducers(r.manifest().Manifest, []introducer{{r.their, bobAccount, r.seq + 1}, {r.mine, aliceAccount, r.seq + 2}})
		})
	}
}

// A push that can't mean the same on the newer manifest downloads nothing.
func TestRetryRefusedBeforeDownload(t *testing.T) {
	r := newRace(t)
	calls := 0
	addPacks := r.alice.addPacks
	r.alice.addPacks = func(ctx context.Context, m *margitv1.Manifest) error {
		calls++
		return addPacks(ctx, m)
	}
	err := r.push(line(zero, r.mine, "refs/heads/mine"), []string{r.mine, "^" + r.base}, func() error {
		return r.bob.pushOn(manifest.Snapshot{}, line(zero, r.their, "refs/heads/mine"), []string{r.their, "^" + r.base})
	})

	if !errors.Is(err, wal.ErrConflict) || calls != 0 {
		t.Errorf("Commit = %v after %d calls of AddPacks, want ErrConflict and 0", err, calls)
	}
}

// Only a retry adds packs, so a push that wins its first CAS never asks for any.
func TestFirstAttemptAddsNoPacks(t *testing.T) {
	r := newRace(t)
	r.alice.addPacks = func(context.Context, *margitv1.Manifest) error {
		t.Error("the first attempt called AddPacks")
		return nil
	}
	if err := r.alice.pushOn(manifest.Snapshot{}, line(zero, r.mine, "refs/heads/mine"), []string{r.mine, "^" + r.base}); err != nil || r.retried != 0 {
		t.Errorf("Commit = %v after %d retries, want nil and 0", err, r.retried)
	}
}

// A second retry adds the packs of the pushes since the first one. If a compaction
// replaced the pack that the first retry added, the push is a conflict.
func TestSecondRetry(t *testing.T) {
	for name, compact := range map[string]bool{"another push": false, "compaction": true} {
		t.Run(name, func(t *testing.T) {
			r := newRace(t)
			bob := func(ref, oid string) error {
				return r.bob.pushOn(manifest.Snapshot{}, line(zero, oid, ref), []string{oid, "^" + r.base})
			}
			calls := 0
			addPacks := r.alice.addPacks
			r.alice.addPacks = func(ctx context.Context, m *margitv1.Manifest) error {
				err := addPacks(ctx, m)
				if calls++; calls == 1 {
					// Before the CAS of the first retry.
					if err != nil {
						t.Errorf("the first retry's AddPacks: %v", err)
					}
					if err := bob("refs/heads/second", r.shared); err != nil {
						t.Error(err)
					}
					if compact {
						r.compact(len(m.GetPacks()) - 1)
					}
				}
				return err
			}
			err := r.push(line(zero, r.mine, "refs/heads/mine"), []string{r.mine, "^" + r.base}, func() error { return bob("refs/heads/first", r.their) })
			if calls != 2 || r.retried != 2 {
				t.Errorf("%d calls of AddPacks and %d retries, want 2 and 2", calls, r.retried)
			}
			if !compact {
				if err != nil {
					t.Fatal(err)
				}
				r.checkIntroducers(r.manifest().Manifest, []introducer{{r.their, bobAccount, r.seq + 1}, {r.shared, bobAccount, r.seq + 2}, {r.shared, aliceAccount, 0}, {r.mine, aliceAccount, r.seq + 3}})
				return
			}
			if !errors.Is(err, wal.ErrConflict) || !strings.Contains(err.Error(), cache.ErrAddPacks.Error()) || r.refs()["refs/heads/mine"] != "" {
				t.Errorf("Commit = %v with refs %v, want ErrConflict with ErrAddPacks and no ref", err, r.refs())
			}
		})
	}
}

// compact copies the pack at index i to a new key and commits a manifest that names
// the copy in its place, as a compaction does.
func (r *race) compact(i int) {
	r.t.Helper()
	snap := r.manifest()
	p := snap.Manifest.GetPacks()[i]
	key := "repos/" + r.id + "/packs/" + ulid.New(time.Now())
	for ext, ref := range map[string]*margitv1.ObjectRef{".pack": p.GetData(), ".idx": p.GetIndex()} {
		o, err := r.s.Get(r.t.Context(), ref.GetKey(), "")
		if err != nil {
			r.t.Fatal(err)
		}
		b, err := io.ReadAll(o.Body)
		if err != nil {
			r.t.Fatal(err)
		}
		ref.Key = key + ext
		if _, err := r.s.Put(r.t.Context(), ref.GetKey(), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			r.t.Fatal(err)
		}
	}
	snap.Manifest.WriterToken = []byte(ulid.New(time.Now()))
	b, err := manifest.Encode(r.id, snap.Manifest)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.s.Put(r.t.Context(), manifest.Key(r.id), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		r.t.Fatal(err)
	}
}
