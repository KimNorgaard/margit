package compact_test

import (
	"bytes"
	"context"
	"crypto/fips140"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

func TestMain(m *testing.M) { gitexectest.Main(m) }

const repoID = "01JF8ZQ3V5X6Y7Z8A9B0C1D2E3"

// git runs git in dir with the host's configuration switched off.
func git(t *testing.T, dir string, stdin io.Reader, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(out.String())
}

// hooked is the fake store with hooks that run before each Put and Get. The data and
// the index of a pack are read at the same time, so beforeGet can run twice at once.
// It runs on a download goroutine for them, where t.Fatal must not be called.
type hooked struct {
	*fake.Store
	before    func(key string)
	beforeGet func(key string)
}

func (h *hooked) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if h.beforeGet != nil {
		h.beforeGet(key)
	}
	return h.Store.Get(ctx, key, v)
}

func (h *hooked) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if h.before != nil {
		h.before(key)
	}
	return h.Store.Put(ctx, key, body, size, cond)
}

// env is a repository in the fake store and a git working repository that
// produces its commits and packs.
type env struct {
	t    *testing.T
	s    *fake.Store
	h    *hooked
	w    *wal.Writer
	src  string
	head string
	n    int
	now  time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := fake.New(nil)
	e := &env{t: t, s: s, h: &hooked{Store: s}, src: t.TempDir(), now: time.Now()}
	e.w = wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	if _, err := e.w.Create(t.Context(), wal.Actor{}, repoID, "org", "repo", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	git(t, e.src, nil, "init", "-q", "-b", "main")
	return e
}

func (e *env) compactor() *compact.Compactor {
	return compact.New(e.h, gitexectest.Runner(), e.t.TempDir(), func() time.Time { return e.now })
}

func (e *env) snap() manifest.Snapshot {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

// pack returns a pack and index of the objects read from stdin by
// pack-objects with args.
func (e *env) pack(stdin string, args ...string) *wal.Pack {
	e.t.Helper()
	base := filepath.Join(e.t.TempDir(), "p")
	hash := git(e.t, e.src, strings.NewReader(stdin), append([]string{"pack-objects", "-q"}, append(args, base)...)...)
	data, err := os.ReadFile(base + "-" + hash + ".pack")
	if err != nil {
		e.t.Fatal(err)
	}
	index, err := os.ReadFile(base + "-" + hash + ".idx")
	if err != nil {
		e.t.Fatal(err)
	}
	return &wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}
}

// push commits a new file and pushes main to it with a pack of the new
// objects.
func (e *env) push() {
	e.t.Helper()
	e.pushData(nil)
}

// pushData is push with data as the file's content, or its name when data
// is nil.
func (e *env) pushData(data []byte) {
	e.t.Helper()
	if err := e.preparePush(data)(); err != nil {
		e.t.Fatal(err)
	}
}

// preparePush is pushData up to the push itself, which the returned func does.
// That func never calls e.t.Fatal, so any goroutine can run it.
func (e *env) preparePush(data []byte) func() error {
	e.t.Helper()
	e.n++
	name := fmt.Sprintf("f%d", e.n)
	if data == nil {
		data = []byte(name)
	}
	if err := os.WriteFile(filepath.Join(e.src, name), data, 0o600); err != nil {
		e.t.Fatal(err)
	}
	git(e.t, e.src, nil, "add", name)
	git(e.t, e.src, nil, "commit", "-q", "-m", name)
	next := git(e.t, e.src, nil, "rev-parse", "HEAD")
	revs := next + "\n"
	if e.head != "" {
		revs += "^" + e.head + "\n"
	}
	updates, p := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), OldOid: e.head, NewOid: next}}, e.pack(revs, "--revs")
	return func() error {
		snap, err := manifest.Read(e.t.Context(), e.s, repoID)
		if err != nil {
			return err
		}
		if _, err := e.w.Push(e.t.Context(), wal.Actor{}, repoID, snap, updates, p, nil); err != nil {
			return err
		}
		e.head = next
		return nil
	}
}

func (e *env) write(updates []*margitv1.RefUpdate, p *wal.Pack) {
	e.t.Helper()
	if _, err := e.w.Push(e.t.Context(), wal.Actor{}, repoID, e.snap(), updates, p, nil); err != nil {
		e.t.Fatal(err)
	}
}

// dangling pushes a pack with a blob that no ref reaches, and a tag ref so
// the push has an update. It returns the blob's ID.
func (e *env) dangling() string {
	e.t.Helper()
	blob := git(e.t, e.src, strings.NewReader("dangling"), "hash-object", "-w", "--stdin")
	e.write([]*margitv1.RefUpdate{{Ref: []byte("refs/tags/d" + blob[:8]), NewOid: e.head}}, e.pack(blob+"\n"))
	return blob
}

// clone reconciles a fresh cache from the manifest, checks it with git fsck
// and returns its git directory.
func (e *env) clone() string {
	e.t.Helper()
	var dir string
	target, err := manifest.Read(e.t.Context(), e.s, repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	err = cache.New(e.t.TempDir(), e.s, wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now))), cache.Options{}).Read(e.t.Context(), repoID, target, func(_ context.Context, gitDir string, _ manifest.Snapshot) error {
		dir = gitDir
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	git(e.t, dir, nil, "fsck", "--full", "--strict")
	return dir
}

func seqs(t *testing.T, refs []*margitv1.ObjectRef) []string {
	t.Helper()
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, strings.SplitN(strings.TrimPrefix(r.GetKey(), "repos/"+repoID+"/wal/"), "-", 2)[0][17:])
	}
	return out
}

func TestRepack(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt - 1 {
		e.push()
	}
	blob := e.dangling()
	before := e.snap()

	got, err := e.compactor().Compact(t.Context(), repoID, 0, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if n := len(got.Manifest.GetPacks()); n != 1 {
		t.Fatalf("%d packs after repack, want 1", n)
	}
	gotState, err := wal.StateHash(got.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	beforeState, err := wal.StateHash(before.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if got.Manifest.GetSeq() != before.Manifest.GetSeq() || !bytes.Equal(gotState, beforeState) {
		t.Fatalf("repack changed seq or state: %v", got.Manifest)
	}
	c, err := checkpoint.Read(t.Context(), e.s, repoID, got.Manifest.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.GetReplaced()) != compact.RepackAt || len(c.GetEntries()) != 0 || c.GetPrevious() != nil {
		t.Fatalf("checkpoint = %v, want the %d old packs and nothing else", c, compact.RepackAt)
	}

	dir := e.clone()
	git(t, dir, nil, "cat-file", "-e", blob)
	if got := git(t, dir, nil, "rev-parse", "refs/heads/main"); got != e.head {
		t.Fatalf("main at %s, want %s", got, e.head)
	}
}

// TestRepackPatternInPath checks that a run directory whose path reads as a
// file name pattern loses no objects.
func TestRepackPatternInPath(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt {
		e.push()
	}
	c := compact.New(e.s, gitexectest.Runner(), filepath.Join(t.TempDir(), "run[1]"), time.Now)
	got, err := c.Compact(t.Context(), repoID, 0, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if n := len(got.Manifest.GetPacks()); n != 1 {
		t.Fatalf("%d packs after repack, want 1", n)
	}
	e.clone()
}

func TestFold(t *testing.T) {
	e := newEnv(t)
	e.push()
	e.push()

	before := e.snap()
	got, err := e.compactor().Compact(t.Context(), repoID, 2, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if bytes.Equal(got.Manifest.GetWriterToken(), before.Manifest.GetWriterToken()) {
		t.Fatal("the writer token didn't change")
	}
	if s := seqs(t, got.Manifest.GetEntries()); len(s) != 1 || s[0] != "003" {
		t.Fatalf("entries after folding to 2 = %v, want 003", s)
	}
	if n := len(got.Manifest.GetPacks()); n != 2 {
		t.Fatalf("%d packs, want 2 without a repack", n)
	}
	firstRef := got.Manifest.GetCheckpoint()
	first, err := checkpoint.Read(t.Context(), e.s, repoID, firstRef)
	if err != nil {
		t.Fatal(err)
	}
	if s := seqs(t, first.GetEntries()); len(s) != 2 || s[0] != "001" || s[1] != "002" || first.GetPrevious() != nil || len(first.GetReplaced()) != 0 {
		t.Fatalf("first checkpoint = %v", first)
	}

	got, err = e.compactor().Compact(t.Context(), repoID, 3, true)
	if err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	if len(got.Manifest.GetEntries()) != 0 {
		t.Fatalf("entries = %v, want none", got.Manifest.GetEntries())
	}
	second, err := checkpoint.Read(t.Context(), e.s, repoID, got.Manifest.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	if s := seqs(t, second.GetEntries()); len(s) != 1 || s[0] != "003" || second.GetPrevious().GetKey() != firstRef.GetKey() {
		t.Fatalf("second checkpoint = %v, want 003 and the first as previous", second)
	}
	e.clone()
}

func TestNothingToDo(t *testing.T) {
	e := newEnv(t)
	e.push()
	before := e.snap()
	got, err := e.compactor().Compact(t.Context(), repoID, 0, true)
	if err != nil || got.Version != before.Version {
		t.Fatalf("Compact = %v, %v, want the manifest unchanged", got.Version, err)
	}
	for o, err := range e.s.List(t.Context(), "repos/"+repoID+"/checkpoints/", "") {
		t.Fatalf("checkpoint %s written with nothing to do (%v)", o.Key, err)
	}
}

// TestCrash stops compaction at each upload and checks that a clone of the
// manifest is whole. A crashed pack upload still folds, and leaves the packs.
// A later crash leaves the old manifest.
func TestCrash(t *testing.T) {
	errCrash := errors.New("crash")
	for name, key := range map[string]string{
		"pack":       "repos/*/packs/*.pack",
		"index":      "repos/*/packs/*.idx",
		"checkpoint": "repos/*/checkpoints/*",
		"manifest":   "repos/*/manifest",
	} {
		folds := strings.Contains(key, "packs")
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			for range compact.RepackAt {
				e.push()
			}
			before := e.snap()
			// Pushes uploaded packs before the rule, so only compaction's
			// uploads match it.
			e.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Fault: fake.Fail(errCrash)})
			_, err := e.compactor().Compact(t.Context(), repoID, before.Manifest.GetSeq(), true)
			if !errors.Is(err, errCrash) || errors.Is(err, compact.ErrUnknownOutcome) || errors.Is(err, compact.ErrRepack) != folds ||
				folds && !strings.HasPrefix(err.Error(), "compact: repack failed: ") {
				t.Fatalf("Compact = %v, want the crash and a definite failure, of the repack: %v", err, folds)
			}
			after := e.snap().Manifest
			if folds && (after.GetCheckpoint() == nil || len(after.GetEntries()) != 0 || len(after.GetPacks()) != compact.RepackAt) {
				t.Fatalf("checkpoint %v, %d entries and %d packs, want a fold that kept the packs", after.GetCheckpoint(), len(after.GetEntries()), len(after.GetPacks()))
			}
			if !folds && e.snap().Version != before.Version {
				t.Fatal("the manifest changed")
			}
			e.clone()
		})
	}
}

// TestLostReply checks that a CAS whose reply is lost is found by the
// read-back, and one that didn't land is sent again.
func TestLostReply(t *testing.T) {
	for name, fault := range map[string]fake.Fault{
		"landed":     fake.DropResponse(),
		"not landed": fake.Fail(objectstore.ErrUnknownOutcome),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.push()
			e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fault})
			got, err := e.compactor().Compact(t.Context(), repoID, 2, true)
			if err != nil {
				t.Fatalf("Compact: %v", err)
			}
			now := e.snap()
			if now.Version != got.Version || now.Manifest.GetCheckpoint().GetKey() == "" || len(now.Manifest.GetEntries()) != 0 {
				t.Fatalf("manifest = %v, want the compaction", now.Manifest)
			}
		})
	}
}

// throttled refuses a manifest write within a second of the last accepted one,
// as GCS does.
type throttled struct {
	*fake.Store
	last time.Time
}

func (s *throttled) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != manifest.Key(repoID) {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	if time.Since(s.last) < time.Second {
		return "", objectstore.ErrUnknownOutcome
	}
	s.last = time.Now()
	return s.Store.Put(ctx, key, body, size, cond)
}

// TestThrottled checks that the resends wait long enough for a store that takes
// one write per second to one object.
func TestThrottled(t *testing.T) {
	e := newEnv(t)
	e.push()
	synctest.Test(t, func(t *testing.T) {
		s := &throttled{Store: e.s, last: time.Now()}
		if _, err := compact.New(s, gitexectest.Runner(), t.TempDir(), func() time.Time { return e.now }).Compact(t.Context(), repoID, 2, true); err != nil {
			t.Fatalf("Compact: %v", err)
		}
	})
}

func TestUnknownOutcome(t *testing.T) {
	e := newEnv(t)
	e.push()
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Skip: 1, Fault: fake.Fail(errors.New("down"))})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := e.compactor().Compact(ctx, repoID, 2, true); !errors.Is(err, compact.ErrUnknownOutcome) {
		t.Fatalf("Compact = %v, want ErrUnknownOutcome", err)
	}
}

// TestUnreadableOnReadBack checks that a read-back that finds a manifest of a
// newer release, or a corrupt one, gives up with an unknown outcome.
func TestUnreadableOnReadBack(t *testing.T) {
	for name, tail := range map[string][]byte{
		// Field 1, schema version 99, appended last wins on decode.
		"newer schema": {0x08, 99},

		// Field 3, seq, after the checksum.
		"corrupt": {0x18, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.push()
			e.h.before = func(key string) {
				if key != manifest.Key(repoID) {
					return
				}
				e.h.before = nil
				snap := e.snap()
				b, err := manifest.Encode(repoID, snap.Manifest)
				if err != nil {
					t.Fatal(err)
				}
				b = append(b, tail...)
				if _, err := e.s.Put(t.Context(), manifest.Key(repoID), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			if _, err := e.compactor().Compact(t.Context(), repoID, 2, true); !errors.Is(err, compact.ErrUnknownOutcome) {
				t.Fatalf("Compact = %v, want ErrUnknownOutcome", err)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("Compact took %v, want no read-back retries", d)
			}
		})
	}
}

// TestPushWinsFirst checks that a push that commits between the checkpoint
// upload and the CAS is merged: the push and the compaction both land.
func TestPushWinsFirst(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt {
		e.push()
	}
	e.h.before = func(key string) {
		if strings.Contains(key, "/checkpoints/") {
			e.h.before = nil
			e.push()
		}
	}
	got, err := e.compactor().Compact(t.Context(), repoID, 3, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	m := got.Manifest
	if s := seqs(t, m.GetEntries()); len(s) == 0 || s[0] != "004" || s[len(s)-1] != fmt.Sprintf("%03d", compact.RepackAt+2) {
		t.Fatalf("entries = %v, want 004 to the push", s)
	}
	if n := len(m.GetPacks()); n != 2 {
		t.Fatalf("%d packs, want the new one and the push's", n)
	}
	if got := git(t, e.clone(), nil, "rev-parse", "refs/heads/main"); got != e.head {
		t.Fatalf("main at %s, want the push at %s", got, e.head)
	}
}

// TestCompactionWinsFirst checks that a compaction that loses to another
// compaction returns ErrConflict and changes nothing.
func TestCompactionWinsFirst(t *testing.T) {
	e := newEnv(t)
	e.push()
	var won manifest.Snapshot
	e.h.before = func(key string) {
		if strings.Contains(key, "/checkpoints/") {
			e.h.before = nil
			var err error
			if won, err = e.compactor().Compact(t.Context(), repoID, 1, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := e.compactor().Compact(t.Context(), repoID, 2, true); !errors.Is(err, compact.ErrConflict) {
		t.Fatalf("Compact = %v, want ErrConflict", err)
	}
	if e.snap().Version != won.Version {
		t.Fatal("the losing compaction changed the manifest")
	}
}

// TestCommitDelay checks that compaction sends no CAS once MaxCommitDelay has
// passed since its first upload, on both clocks or on the wall clock alone, as
// after a VM suspend.
func TestCommitDelay(t *testing.T) {
	for name, stall := range map[string]func(time.Time) time.Time{
		"both clocks": func(t time.Time) time.Time { return t.Add(wal.MaxCommitDelay) },
		"wall clock":  func(t time.Time) time.Time { return clocktest.Suspend(t, wal.MaxCommitDelay) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			for range compact.RepackAt {
				e.push()
			}
			before := e.snap()
			e.h.before = func(key string) {
				if strings.HasSuffix(key, ".pack") {
					e.now = stall(e.now)
				}
			}
			_, err := e.compactor().Compact(t.Context(), repoID, 2, true)
			if !errors.Is(err, wal.ErrCommitDelay) || errors.Is(err, compact.ErrUnknownOutcome) {
				t.Fatalf("Compact = %v, want ErrCommitDelay alone", err)
			}
			if e.snap().Version != before.Version {
				t.Fatal("the manifest changed")
			}
		})
	}
}

// TestFoldWinsFirst checks that a repack that loses to a fold returns
// ErrConflict. Merging it would replace the fold's checkpoint and drop the
// folded entries from the chain.
func TestFoldWinsFirst(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt {
		e.push()
	}
	e.h.before = func(key string) {
		if !strings.Contains(key, "/checkpoints/") {
			return
		}
		e.h.before = nil
		snap := e.snap()
		b, err := checkpoint.Encode(&margitv1.Checkpoint{SchemaVersion: checkpoint.SchemaVersion, RepoId: repoID, Entries: snap.Manifest.GetEntries()[:1]})
		if err != nil {
			t.Fatal(err)
		}
		ck := checkpoint.Key(repoID, "01JF8ZQ3V5X6Y7Z8A9B0C1D2E4")
		if _, err := e.s.Put(t.Context(), ck, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		sum := sha512.Sum384(b)
		next := proto.CloneOf(snap.Manifest)
		next.Checkpoint = &margitv1.ObjectRef{Key: ck, Size: uint64(len(b)), Sha384: sum[:]}
		next.Entries = next.GetEntries()[1:]
		mb, err := manifest.Encode(repoID, next)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.Put(t.Context(), manifest.Key(repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.compactor().Compact(t.Context(), repoID, 0, true); !errors.Is(err, compact.ErrConflict) {
		t.Fatalf("Compact = %v, want ErrConflict", err)
	}
	if k := e.snap().Manifest.GetCheckpoint().GetKey(); !strings.HasSuffix(k, "E4") {
		t.Fatalf("manifest checkpoint = %s, want the fold's", k)
	}
}

// TestPushDuringRepack checks that a push that commits while the rollup
// downloads keeps its pack next to the merged one.
func TestPushDuringRepack(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt {
		e.push()
	}
	push := e.preparePush(nil)
	var ran atomic.Bool
	e.h.beforeGet = func(key string) {
		if strings.HasSuffix(key, ".pack") && ran.CompareAndSwap(false, true) {
			if err := push(); err != nil {
				t.Error(err)
			}
		}
	}
	got, err := e.compactor().Compact(t.Context(), repoID, 0, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if n := len(got.Manifest.GetPacks()); n != 2 {
		t.Fatalf("%d packs, want the merged one and the push's", n)
	}
	if got := git(t, e.clone(), nil, "rev-parse", "refs/heads/main"); got != e.head {
		t.Fatalf("main at %s, want %s", got, e.head)
	}
}

// TestCheckpointCommitTimeout checks that CommitTimeout covers the checkpoint
// upload as well as the CAS, so the checkpoint lands at most CommitTimeout
// before the CAS. A slow checkpoint upload and a stall before the CAS add up
// to more than CommitTimeout, and no CAS is sent.
func TestCheckpointCommitTimeout(t *testing.T) {
	e := newEnv(t)
	e.push()
	e.push()
	before := e.snap()
	synctest.Test(t, func(t *testing.T) {
		uploaded := false
		e.h.before = func(key string) {
			if strings.Contains(key, "/checkpoints/") {
				time.Sleep(9 * time.Second)
				uploaded = true
			}
		}
		clock := func() time.Time {
			if uploaded {
				uploaded = false
				time.Sleep(wal.CommitTimeout - 5*time.Second)
			}
			return e.now
		}
		_, err := compact.New(e.h, gitexectest.Runner(), t.TempDir(), clock).Compact(t.Context(), repoID, 2, true)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, compact.ErrUnknownOutcome) {
			t.Fatalf("Compact = %v, want a definite DeadlineExceeded", err)
		}
	})
	if e.snap().Version != before.Version {
		t.Fatal("the manifest changed")
	}
	n := 0
	for _, err := range e.s.List(t.Context(), "repos/"+repoID+"/checkpoints/", "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 1 {
		t.Fatalf("%d checkpoints uploaded, want 1", n)
	}
}

// TestCommitDelayAfterLostRace checks that a compaction whose first CAS lost
// to a push, and whose bound then passed, reports a definite failure: the
// first CAS can never land.
func TestCommitDelayAfterLostRace(t *testing.T) {
	e := newEnv(t)
	e.push()
	e.h.before = func(key string) {
		if key == manifest.Key(repoID) {
			e.h.before = nil
			e.push()
			e.now = e.now.Add(wal.MaxCommitDelay)
		}
	}
	_, err := e.compactor().Compact(t.Context(), repoID, 2, true)
	if !errors.Is(err, wal.ErrCommitDelay) || errors.Is(err, compact.ErrUnknownOutcome) {
		t.Fatalf("Compact = %v, want ErrCommitDelay alone", err)
	}
}

// TestRepackAfterOtherCompaction checks that a compaction whose rollup
// another compaction replaced while it downloaded returns ErrConflict and
// leaves the other's manifest.
func TestRepackAfterOtherCompaction(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt {
		e.push()
	}
	other := e.compactor()
	var won manifest.Snapshot
	var ran atomic.Bool
	e.h.beforeGet = func(key string) {
		if strings.HasSuffix(key, ".pack") && ran.CompareAndSwap(false, true) {
			var err error
			if won, err = other.Compact(t.Context(), repoID, 0, true); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := e.compactor().Compact(t.Context(), repoID, 0, true); !errors.Is(err, compact.ErrConflict) {
		t.Fatalf("Compact = %v, want ErrConflict", err)
	}
	if e.snap().Version != won.Version {
		t.Fatal("the second compaction wrote a manifest")
	}
}

// TestRepackGeometric checks that compaction merges only the small packs
// and never downloads the large one.
func TestRepackGeometric(t *testing.T) {
	e := newEnv(t)
	big := make([]byte, 64<<10)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	e.pushData(big)
	large := e.snap().Manifest.GetPacks()[0]
	for range compact.RepackAt {
		e.push()
	}
	var mu sync.Mutex
	var got []string
	e.h.beforeGet = func(key string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, key)
	}

	snap, err := e.compactor().Compact(t.Context(), repoID, 0, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	for _, key := range got {
		if key == large.GetData().GetKey() || key == large.GetIndex().GetKey() {
			t.Fatalf("downloaded the large pack %s", key)
		}
	}
	packs := snap.Manifest.GetPacks()
	if len(packs) != 2 || !proto.Equal(packs[0], large) {
		t.Fatalf("packs = %v, want the large pack and the merged one", packs)
	}
	c, err := checkpoint.Read(t.Context(), e.s, repoID, snap.Manifest.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.GetReplaced()) != compact.RepackAt {
		t.Fatalf("%d packs replaced, want %d", len(c.GetReplaced()), compact.RepackAt)
	}
	if got := git(t, e.clone(), nil, "rev-parse", "refs/heads/main"); got != e.head {
		t.Fatalf("main at %s, want %s", got, e.head)
	}
}

// TestDamagedPack checks that compaction refuses a new pack that the disk
// damaged after git wrote it. git here damages the pack it made.
func TestDamagedPack(t *testing.T) {
	e := newEnv(t)
	for range compact.RepackAt {
		e.push()
	}
	before := e.snap().Version
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ "$1" = pack-objects ] || exec ` + git + ` "$@"
for base; do :; done
hash=$(` + git + ` "$@") || exit 1
chmod u+w "$base-$hash.pack"
printf XXXX | dd of="$base-$hash.pack" bs=1 seek=12 conv=notrunc 2>/dev/null
echo "$hash"
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := compact.New(e.h, gitexectest.PassThrough(t), t.TempDir(), time.Now).Compact(t.Context(), repoID, 0, true); !errors.Is(err, wal.ErrDamagedPack) {
		t.Errorf("Compact = %v, want ErrDamagedPack", err)
	}
	if e.snap().Version != before {
		t.Error("a damaged pack changed the manifest")
	}
}

// zeroPack returns a pack of n zero bytes with valid checksums.
func zeroPack(n int) *wal.Pack {
	var sum, index [sha1.Size]byte
	fips140.WithoutEnforcement(func() {
		sum = sha1.Sum(make([]byte, n-sha1.Size))
		index = sha1.Sum(sum[:])
	})
	data := append(make([]byte, n-sha1.Size), sum[:]...)
	return &wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(append(sum[:], index[:]...))}
}

// TestRepackProgression checks that 16 packs that already form a
// progression are left alone, and only the fold is written. Compaction never
// downloads them, so they need only valid checksums.
func TestRepackProgression(t *testing.T) {
	e := newEnv(t)
	e.push()
	for i := range compact.RepackAt - 1 {
		updates := []*margitv1.RefUpdate{{Ref: fmt.Appendf(nil, "refs/tags/t%d", i), NewOid: e.head}}
		e.write(updates, zeroPack(1<<(i+10)))
	}
	before := e.snap().Manifest.GetPacks()
	if compact.Rollup(before) != nil {
		t.Fatal("the packs don't form a progression")
	}
	snap, err := e.compactor().Compact(t.Context(), repoID, 2, true)
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !slices.EqualFunc(snap.Manifest.GetPacks(), before, func(a, b *margitv1.Pack) bool { return proto.Equal(a, b) }) {
		t.Fatal("the packs changed")
	}
	if snap.Manifest.GetCheckpoint() == nil {
		t.Fatal("no fold")
	}
}

const (
	mib = 1 << 20
	gib = 1 << 30
)

func TestRollup(t *testing.T) {
	packs := func(sizes ...uint64) []*margitv1.Pack {
		out := make([]*margitv1.Pack, len(sizes))
		for i, n := range sizes {
			out[i] = &margitv1.Pack{Data: &margitv1.ObjectRef{Key: fmt.Sprintf("k%02d", len(sizes)-i), Size: n}}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		sizes []uint64
		want  []uint64
	}{
		{"none", nil, nil},
		{"one", []uint64{5}, nil},
		{"progression", []uint64{8, 1, 4, 2}, nil},
		{"two small", []uint64{16, 1, 4, 1}, []uint64{1, 1}},
		{"cascade", []uint64{100, 3, 1, 1, 1}, []uint64{1, 1, 1, 3}},
		{"absorbs the largest", []uint64{8, 3, 3, 3}, []uint64{3, 3, 3, 8}},
		{"equal", []uint64{7, 7}, []uint64{7, 7}},
		{"large packs left out", []uint64{gib * 3, gib * 5 / 2, mib, mib}, []uint64{mib, mib}},
		{"half the limit still merges", []uint64{gib * 2, gib * 2, mib}, []uint64{mib, gib * 2}},
		{"largest removed to fit", []uint64{gib * 2, gib * 2, gib + 1, mib}, []uint64{mib, gib + 1, gib * 2}},
		{"one left after fitting", []uint64{gib * 2, gib*2 + 1, mib}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := packs(tc.sizes...)
			orig := slices.Clone(in)
			got := make([]uint64, 0, len(tc.sizes))
			for _, p := range compact.Rollup(in) {
				got = append(got, p.GetData().GetSize())
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("Rollup(%v) = %v, want %v", tc.sizes, got, tc.want)
			}
			if !slices.Equal(in, orig) {
				t.Fatal("Rollup reordered its argument")
			}
		})
	}

	// Ties sort by key.
	got := compact.Rollup([]*margitv1.Pack{
		{Data: &margitv1.ObjectRef{Key: "b", Size: 1}},
		{Data: &margitv1.ObjectRef{Key: "a", Size: 1}},
	})
	if len(got) != 2 || got[0].GetData().GetKey() != "a" {
		t.Fatalf("Rollup = %v, want a then b", got)
	}
}

// TestRollupLargeRepository simulates a repository of large packs that gets a
// small pack per push. No pack over half of MaxRollup is rewritten, and no
// rollup is over MaxRollup.
func TestRollupLargeRepository(t *testing.T) {
	live := []*margitv1.Pack{
		{Data: &margitv1.ObjectRef{Key: "a", Size: gib * 3}},
		{Data: &margitv1.ObjectRef{Key: "b", Size: gib * 5 / 2}},
	}
	for i := range 1000 {
		live = append(live, &margitv1.Pack{Data: &margitv1.ObjectRef{Key: fmt.Sprintf("p%04d", i), Size: 10 * mib}})
		if len(live) < compact.RepackAt {
			continue
		}
		rollup := compact.Rollup(live)
		var total uint64
		for _, p := range rollup {
			if p.GetData().GetSize() > compact.MaxRollup/2 {
				t.Fatalf("push %d: the rollup rewrites a pack of %d bytes", i, p.GetData().GetSize())
			}
			total += p.GetData().GetSize()
		}
		if total > compact.MaxRollup {
			t.Fatalf("push %d: rollup of %d bytes", i, total)
		}
		if rollup == nil {
			continue
		}
		live = slices.DeleteFunc(live, func(p *margitv1.Pack) bool { return slices.Contains(rollup, p) })
		live = append(live, &margitv1.Pack{Data: &margitv1.ObjectRef{Key: fmt.Sprintf("m%04d", i), Size: total}})
	}
}

// Each CAS of a compaction counts with the store's answer.
func TestCASCounted(t *testing.T) {
	for name, tc := range map[string]struct {
		rule fake.Rule
		push bool
		want map[string]float64
	}{
		"committed":  {want: map[string]float64{"committed": 1}},
		"lost CAS":   {push: true, want: map[string]float64{"committed": 1, "conflict": 1}},
		"lost reply": {rule: fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()}, want: map[string]float64{"unknown_outcome": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.push()
			if tc.rule.Op == fake.OpPut {
				e.s.Add(tc.rule)
			}
			if tc.push {
				e.h.before = func(key string) {
					if strings.Contains(key, "/checkpoints/") {
						e.h.before = nil
						e.push()
					}
				}
			}
			cas := metrics.NewRegistry().Counter("cas", "CAS.", "operation", "result")
			if _, err := e.compactor().WithMetrics(cas).Compact(t.Context(), repoID, 2, true); err != nil {
				t.Fatal(err)
			}
			for _, r := range []string{"committed", "conflict", "unknown_outcome", "error"} {
				if got := cas.Value("compaction", r); got != tc.want[r] {
					t.Errorf("%v CASes with %s, want %v", got, r, tc.want[r])
				}
			}
		})
	}
}
