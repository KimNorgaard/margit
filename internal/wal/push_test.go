package wal_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	repo = "01JF0000000000000000000000"
	oidA = "1111111111111111111111111111111111111111"
	oidB = "2222222222222222222222222222222222222222"
	oidC = "3333333333333333333333333333333333333333"
)

var clock = func() time.Time { return time.Unix(1_800_000_000, 0) }

// setup stores a manifest at seq 1 with refs/heads/main at oidA and a signed
// entry for that state, and returns its snapshot.
func setup(t *testing.T, s writerStore) manifest.Snapshot {
	t.Helper()
	m := &margitv1.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		WriterToken:   []byte("initial"),
		DefaultBranch: []byte("refs/heads/main"),
		Seq:           1,
		Refs:          []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: oidA}},
	}
	b, err := wal.Encode(&margitv1.Entry{
		Seq: 1, RepoId: repo, StateSha384: stateHash(t, m),
		Body: &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{DefaultBranch: m.GetDefaultBranch()}},
	}, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	m.Entries = []*margitv1.ObjectRef{putEntry(t, s, 1, b)}
	put(t, s, m, objectstore.CreateOnly())
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// put writes m as the manifest, as another writer would. A schema version that
// this release doesn't know is kept.
func put(t *testing.T, s objectstore.Putter, m *margitv1.Manifest, cond objectstore.Condition) {
	t.Helper()
	encode := manifest.Encode
	if m.GetSchemaVersion() > manifest.AutomaticSchemaVersion {
		encode = func(_ string, m *margitv1.Manifest) ([]byte, error) { return proto.Marshal(m) }
	}
	b, err := encode(repo, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), manifest.Key(repo), bytes.NewReader(b), int64(len(b)), cond); err != nil {
		t.Fatal(err)
	}
}

func move(old, next string) []*margitv1.RefUpdate {
	return []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), OldOid: old, NewOid: next}}
}

// keys lists every key in the store.
func keys(t *testing.T, s *fake.Store) []string {
	t.Helper()
	var ks []string
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		ks = append(ks, e.Key)
	}
	return ks
}

// mainAt reads the manifest and returns where refs/heads/main points.
func mainAt(t *testing.T, s objectstore.Getter) string {
	t.Helper()
	snap, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range snap.Manifest.GetRefs() {
		if string(r.GetName()) == "refs/heads/main" {
			return r.GetOid()
		}
	}
	return ""
}

func TestPush(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	g := guard(t, s)
	w := wal.NewWriter(s, g, signingtest.Signer(), clock)

	pack := fakePack("")
	got, err := w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), pack, nil)
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if g.HighWater(repo) != 2 {
		t.Errorf("high-water seq %d after the commit, want 2", g.HighWater(repo))
	}

	stored, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != stored.Version || !proto.Equal(got.Manifest, stored.Manifest) {
		t.Fatalf("returned snapshot %v differs from the stored one %v", got, stored)
	}
	m := stored.Manifest
	if m.GetSeq() != 2 || mainAt(t, s) != oidB {
		t.Fatalf("manifest = %v, want seq 2 and main at oidB", m)
	}
	if bytes.Equal(m.GetWriterToken(), snap.Manifest.GetWriterToken()) || len(m.GetWriterToken()) != 16 {
		t.Errorf("writer token = %x, want 16 new bytes", m.GetWriterToken())
	}

	if len(m.GetEntries()) != 2 {
		t.Fatalf("entries = %v, want setup's and the push's", m.GetEntries())
	}
	key := m.GetEntries()[1].GetKey()
	if !regexp.MustCompile(`^repos/` + repo + `/wal/00000000000000000002-[0-9A-Z]{26}$`).MatchString(key) {
		t.Errorf("entry key = %s", key)
	}
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, m.GetEntries()[1])
	if err != nil {
		t.Fatalf("wal.Read: %v", err)
	}
	if e.GetSeq() != 2 || e.GetRepoId() != repo || !e.GetTime().AsTime().Equal(clock()) {
		t.Errorf("entry = %v", e)
	}
	if !proto.Equal(e.GetPush().GetUpdates()[0], move(oidA, oidB)[0]) {
		t.Errorf("entry updates = %v", e.GetPush().GetUpdates())
	}

	if len(m.GetPacks()) != 1 || !proto.Equal(m.GetPacks()[0], e.GetPush().GetPack()) {
		t.Fatalf("packs = %v, entry pack = %v", m.GetPacks(), e.GetPush().GetPack())
	}
	p := m.GetPacks()[0]
	data, index := p.GetData().GetKey(), p.GetIndex().GetKey()
	if !strings.HasSuffix(data, ".pack") || strings.TrimSuffix(data, ".pack")+".idx" != index {
		t.Errorf("pack keys = %s, %s, want one ULID", data, index)
	}
	packData, packIndex := fakeFiles("")
	for body, ref := range map[string]*margitv1.ObjectRef{packData: p.GetData(), packIndex: p.GetIndex()} {
		sum := sha512.Sum384([]byte(body))
		if ref.GetSize() != uint64(len(body)) || !bytes.Equal(ref.GetSha384(), sum[:]) {
			t.Errorf("%q descriptor = %v", body, ref)
		}
	}

	again, err := w.Push(t.Context(), wal.Actor{}, repo, got, move(oidB, oidA), nil, nil)
	if err != nil {
		t.Fatalf("second Push: %v", err)
	}
	if bytes.Equal(again.Manifest.GetWriterToken(), m.GetWriterToken()) {
		t.Error("second push reused the writer token")
	}
}

func TestPushRefChanges(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)

	updates := []*margitv1.RefUpdate{
		{Ref: []byte("refs/heads/main"), OldOid: oidA},
		{Ref: []byte("refs/tags/v1"), NewOid: oidB},
		{Ref: []byte("refs/heads/a"), NewOid: oidA},
	}
	got, err := w.Push(t.Context(), wal.Actor{}, repo, snap, updates, nil, nil)
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	want := []*margitv1.Ref{
		{Name: []byte("refs/heads/a"), Oid: oidA},
		{Name: []byte("refs/tags/v1"), Oid: oidB},
	}
	if len(got.Manifest.GetRefs()) != len(want) {
		t.Fatalf("refs = %v, want %v", got.Manifest.GetRefs(), want)
	}
	for i := range want {
		if !proto.Equal(got.Manifest.GetRefs()[i], want[i]) {
			t.Fatalf("refs = %v, want %v", got.Manifest.GetRefs(), want)
		}
	}
	if len(got.Manifest.GetPacks()) != 0 {
		t.Errorf("packs = %v, want none for a push without objects", got.Manifest.GetPacks())
	}
}

func TestPushKeepsUnknownFields(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	unknown := protowire.AppendBytes(protowire.AppendTag(nil, 99, protowire.BytesType), []byte("newer"))
	m := proto.CloneOf(snap.Manifest)
	m.ProtoReflect().SetUnknown(unknown)
	put(t, s, m, objectstore.IfMatch(snap.Version))
	snap = read(t, s)

	got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	out, err := proto.Marshal(got.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, unknown) {
		t.Fatal("unknown manifest field lost by Push")
	}
}

// A push keeps the unknown fields of the refs it moves and of those it leaves
// alone, and doesn't change the snapshot it builds on.
func TestPushKeepsUnknownRefFields(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	m := proto.CloneOf(snap.Manifest)
	m.Refs = append(m.Refs, &margitv1.Ref{Name: []byte("refs/heads/other"), Oid: oidA})
	want := map[string]string{}
	for _, r := range m.GetRefs() {
		name := string(r.GetName())
		want[name] = string(protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), name))
		r.ProtoReflect().SetUnknown([]byte(want[name]))
	}
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock)
	snap.Manifest = m
	before := proto.CloneOf(m)

	updates := append(move(oidA, oidB), &margitv1.RefUpdate{Ref: []byte("refs/heads/new"), NewOid: oidB})
	got, err := w.Push(t.Context(), wal.Actor{}, repo, snap, updates, nil, nil)
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	want["refs/heads/new"] = ""
	if len(got.Manifest.GetRefs()) != len(want) {
		t.Fatalf("refs %v, want %d", got.Manifest.GetRefs(), len(want))
	}
	for _, r := range got.Manifest.GetRefs() {
		if u := string(r.ProtoReflect().GetUnknown()); u != want[string(r.GetName())] {
			t.Errorf("%s has unknown fields %q, want %q", r.GetName(), u, want[string(r.GetName())])
		}
	}
	if !proto.Equal(snap.Manifest, before) {
		t.Errorf("Push changed its snapshot to %v, want %v", snap.Manifest, before)
	}
}

func TestPushStale(t *testing.T) {
	tests := map[string][]*margitv1.RefUpdate{
		"wrong old OID":   move(oidB, oidA),
		"create existing": move("", oidB),
		"delete missing":  {{Ref: []byte("refs/heads/gone"), OldOid: oidA}},
		"duplicate ref":   append(move(oidA, oidB), move(oidB, oidA)...),
		"no updates":      nil,
	}
	for name, updates := range tests {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			before := keys(t, s)
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, updates, fakePack(""), nil)
			if !errors.Is(err, wal.ErrStale) {
				t.Fatalf("got %v, want ErrStale", err)
			}
			if after := keys(t, s); len(after) != len(before) {
				t.Fatalf("Push wrote %v before returning ErrStale", after)
			}
		})
	}
}

// A push whose result breaks the manifest checks fails before it uploads the
// pack, so it leaves no orphans.
func TestPushInvalidRefs(t *testing.T) {
	tests := map[string][]*margitv1.RefUpdate{
		"invalid name":       {{Ref: []byte("refs/heads/a..b"), NewOid: oidB}},
		"invalid OID":        {{Ref: []byte("refs/heads/b"), NewOid: "B"}},
		"file and directory": {{Ref: []byte("refs/heads/main/x"), NewOid: oidB}},
	}
	for name, updates := range tests {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			before := keys(t, s)
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, updates, fakePack(""), nil)
			if !errors.Is(err, manifest.ErrRefs) {
				t.Fatalf("got %v, want manifest.ErrRefs", err)
			}
			if after := keys(t, s); len(after) != len(before) {
				t.Fatalf("Push wrote %v before returning ErrRefs", after)
			}
		})
	}
}

// Upload failures happen before the CAS, so they are definite failures,
// never wal.ErrUnknownOutcome, and leave the manifest alone.
func TestPushUploadFails(t *testing.T) {
	for _, key := range []string{"repos/*/packs/*.pack", "repos/*/packs/*.idx", "repos/*/wal/*"} {
		for name, f := range map[string]fake.Fault{
			"lost reply": fake.DropResponse(),
			"error":      fake.Fail(objectstore.ErrUnknownOutcome),
		} {
			t.Run(key+" "+name, func(t *testing.T) {
				s := fake.New(nil)
				snap := setup(t, s)
				s.Add(fake.Rule{Op: fake.OpPut, Key: key, Fault: f})
				_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB),
					fakePack(""), nil)
				if err == nil || errors.Is(err, wal.ErrUnknownOutcome) {
					t.Fatalf("got %v, want a definite error", err)
				}
				if got := mainAt(t, s); got != oidA {
					t.Fatalf("main at %s after a failed upload", got)
				}
			})
		}
	}
}

// TestPushIndexAfterData checks that a failed pack data upload leaves no
// index, because the index goes up only after its pack data.
func TestPushIndexAfterData(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/packs/*.pack", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB),
		fakePack(""), nil); err == nil {
		t.Fatal("Push succeeded with a failed pack data upload")
	}
	for _, k := range keys(t, s) {
		if strings.HasSuffix(k, ".idx") {
			t.Fatalf("index %s stored without its pack data", k)
		}
	}
}

type failingSigner struct{}

func (failingSigner) Sign([]byte) ([]*margitv1.Signature, error) {
	return nil, errors.New("key unavailable")
}

func TestPushSignFails(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	_, err := wal.NewWriter(s, guard(t, s), failingSigner{}, clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if err == nil || errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("got %v, want a definite error", err)
	}
	if got := keys(t, s); len(got) != 2 {
		t.Fatalf("keys = %q, want only setup's manifest and entry", got)
	}
}

// A 412 or a lost reply on a CAS that landed resolves to success through the
// read-back.
func TestPushCASLanded(t *testing.T) {
	for name, f := range map[string]fake.Fault{
		"lost reply":          fake.DropResponse(),
		"412 after the write": fake.FailAfter(objectstore.ErrPreconditionFailed),
		"5xx after the write": fake.FailAfter(objectstore.ErrUnknownOutcome),
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: f})
			got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
			if err != nil {
				t.Fatalf("Push: %v", err)
			}
			if got.Manifest.GetSeq() != 2 || mainAt(t, s) != oidB {
				t.Fatalf("snapshot %v, main at %s", got.Manifest, mainAt(t, s))
			}
		})
	}
}

// beforeGet runs hook once, before the first Get of key.
type beforeGet struct {
	*fake.Store
	key  string
	hook func()
}

func (b *beforeGet) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == b.key && b.hook != nil {
		h := b.hook
		b.hook = nil
		h()
	}
	return b.Store.Get(ctx, key, v)
}

// The read-back returns the manifest it read, even when another push has
// committed on top, with the version that manifest was read at. With review
// state, that manifest has the newer root, which records both introducers. A ref
// policy stays as it was.
func TestPushReadBackSnapshot(t *testing.T) {
	const (
		marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
		alice  = "01ARYZ6S41TSV4RRFFQ69G5FA1"
		bob    = "01ARYZ6S41TSV4RRFFQ69G5FA2"
	)
	for name, tt := range map[string]struct {
		version uint32
		last    string // Where the second push moves main.
	}{
		// The ref is back at its old value, so only the entry's key shows that
		// the first push committed.
		"version 2, ref restored":   {manifest.SchemaVersion, oidA},
		"version 3":                 {manifest.ReviewSchemaVersion, oidC},
		"version 4, review enabled": {manifest.RefPolicySchemaVersion, oidC},
		"version 5":                 {manifest.AutomaticSchemaVersion, oidC},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			if tt.version >= manifest.ReviewSchemaVersion {
				snap = waltest.EnableReview(t, s, signingtest.Signer(), repo, marker)
			}
			if tt.version == manifest.RefPolicySchemaVersion {
				snap = waltest.SetRefPolicy(t, s, signingtest.Signer(), repo, threeRules())
			}
			if tt.version == manifest.AutomaticSchemaVersion {
				snap = waltest.RaiseVersion(t, s, signingtest.Signer(), repo)
			}
			push := func(s writerStore, account string, snap manifest.Snapshot, old, next string) (manifest.Snapshot, error) {
				w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).WithReviewMarkers(map[string]string{repo: marker})
				return w.PushReview(t.Context(), wal.Actor{AccountID: account}, repo, snap, move(old, next), nil, nil, wal.Review{
					Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
						return []wal.IntroducedCommit{{OID: next}}, nil
					},
				})
			}
			s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()})

			// The first push's CAS landed. Before its read-back, a second push
			// commits.
			var first, second manifest.Snapshot
			var secondErr error
			bg := &beforeGet{Store: s, key: manifest.Key(repo), hook: func() {
				if first, secondErr = manifest.Read(t.Context(), s, repo); secondErr == nil {
					second, secondErr = push(s, bob, first, oidB, tt.last)
				}
			}}

			got, err := push(bg, alice, snap, oidA, oidB)
			if err != nil || secondErr != nil {
				t.Fatalf("Push: %v, second push: %v", err, secondErr)
			}
			stored, err := guard(t, s).Read(t.Context(), repo)
			if err != nil {
				t.Fatal(err)
			}
			m, seq := stored.Manifest, snap.Manifest.GetSeq()
			if m.GetSchemaVersion() != tt.version || m.GetSeq() != seq+2 || mainAt(t, s) != tt.last {
				t.Fatalf("store has %v, want version %d at seq %d with main at %s", m, tt.version, seq+2, tt.last)
			}
			if got.Version != stored.Version || got.Version != second.Version || !proto.Equal(got.Manifest, m) {
				t.Fatalf("returned %v at %q, store has %v at %q", got.Manifest, got.Version, m, stored.Version)
			}
			if !proto.Equal(m.GetRefPolicy(), snap.Manifest.GetRefPolicy()) {
				t.Errorf("ref policy %v, want %v", m.GetRefPolicy(), snap.Manifest.GetRefPolicy())
			}
			if tt.version < manifest.ReviewSchemaVersion {
				return
			}

			r := got.Manifest.GetReview()
			if r.GetThroughSeq() != seq+2 || r.GetRoot().GetKey() == first.Manifest.GetReview().GetRoot().GetKey() {
				t.Errorf("review state %v, want the second push's root", r)
			}
			for _, want := range []struct {
				oid, account string
				seq          uint64
			}{{oidB, alice, seq + 1}, {tt.last, bob, seq + 2}} {
				key, err := reviewindex.IntroducerKey(want.oid, want.account)
				if err != nil {
					t.Fatal(err)
				}
				if rec, found, err := reviewindex.Lookup(t.Context(), s, reviewindex.Tree{RepoID: repo, ManifestVersion: m.GetSchemaVersion(), Review: r}, key); err != nil || !found || rec.Seq != want.seq {
					t.Errorf("introducer %s of %.7s: seq %d, %t, %v, want seq %d", want.account, want.oid, rec.Seq, found, err, want.seq)
				}
			}
		})
	}
}

// A 5xx before the write leaves the version unchanged, so Push sends the same
// CAS again.
func TestPushResends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 3, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil); err != nil {
			t.Fatalf("Push: %v", err)
		}
		if got := mainAt(t, s); got != oidB {
			t.Fatalf("main at %s", got)
		}
	})
}

// throttled refuses a manifest write within a second of the last accepted one,
// as GCS does.
type throttled struct {
	*fake.Store
	last time.Time
}

func (s *throttled) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != manifest.Key(repo) {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	if time.Since(s.last) < time.Second {
		return "", objectstore.ErrUnknownOutcome
	}
	s.last = time.Now()
	return s.Store.Put(ctx, key, body, size, cond)
}

// TestPushThrottled checks that the resends wait long enough for a store that
// takes one write per second to one object.
func TestPushThrottled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := fake.New(nil)
		snap := setup(t, f)
		s := &throttled{Store: f, last: time.Now()}
		if _, err := wal.NewWriter(s, guard(t, f), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})
}

func TestWaitResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for resends, most := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second} {
			start := time.Now()
			if err := wal.WaitResend(t.Context(), resends); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d < most/2 || d > most {
				t.Errorf("wait after %d resends took %v, want %v to %v", resends, d, most/2, most)
			}
		}
	})
}

// A push whose context ends while it waits to resend has sent a CAS, so its
// outcome is unknown.
func TestPushDeadlineDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
		if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want ErrUnknownOutcome and DeadlineExceeded", err)
		}
		if got := mainAt(t, s); got != oidA {
			t.Fatalf("main at %s, want no resend", got)
		}
	})
}

func TestPushResendsExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 4, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
		if !errors.Is(err, wal.ErrUnknownOutcome) {
			t.Fatalf("got %v, want ErrUnknownOutcome", err)
		}
		// The fifth CAS would have succeeded, so a fourth resend would show here.
		if got := mainAt(t, s); got != oidA {
			t.Fatalf("main at %s, want no fourth resend", got)
		}
	})
}

func TestPushConflict(t *testing.T) {
	tests := map[string]func(t *testing.T, s *fake.Store, snap manifest.Snapshot){
		// Another push committed seq 2.
		"other entry at seq": func(t *testing.T, s *fake.Store, snap manifest.Snapshot) {
			t.Helper()
			if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidA), nil, nil); err != nil {
				t.Fatal(err)
			}
		},
		// A rewrite that kept seq 1, such as compaction.
		"same seq": func(t *testing.T, s *fake.Store, snap manifest.Snapshot) {
			t.Helper()
			m := proto.CloneOf(snap.Manifest)
			m.WriterToken = []byte("compaction")
			put(t, s, m, objectstore.IfMatch(snap.Version))
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			change(t, s, snap)
			before := keys(t, s)
			pack := fakePack("")
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), pack, nil)
			if !errors.Is(err, wal.ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}

			// The pack, its index and the entry stay in the bucket.
			if after := keys(t, s); len(after) != len(before)+3 {
				t.Fatalf("keys after the conflict = %v, want %v and three more", after, before)
			}
		})
	}
}

// When the manifest moved past this push's seq and names no entry at it, the
// entry may have been folded already, so the outcome is unknown.
func TestPushFoldedEntry(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	m := proto.CloneOf(snap.Manifest)
	m.Seq = 5
	m.WriterToken = []byte("checkpoint")
	b, err := wal.Encode(&margitv1.Entry{Seq: 5, RepoId: repo, StateSha384: stateHash(t, m)}, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	m.Entries = []*margitv1.ObjectRef{putEntry(t, s, 5, b)}
	put(t, s, m, objectstore.IfMatch(snap.Version))

	_, err = wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if !errors.Is(err, wal.ErrUnknownOutcome) || errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("got %v, want ErrUnknownOutcome without a refusal", err)
	}
}

func TestPushReadBackErrors(t *testing.T) {
	t.Run("retried", func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()})
		s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Times: 2, Fault: fake.Fail(errors.New("store down"))})
		if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})

	t.Run("until the deadline", func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		errDown := errors.New("store down")
		s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.DropResponse()})
		s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Fail(errDown)})
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
		if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, errDown) {
			t.Fatalf("got %v, want ErrUnknownOutcome wrapping the read error", err)
		}
	})

	t.Run("schema version", func(t *testing.T) {
		s := fake.New(nil)
		snap := setup(t, s)
		m := proto.CloneOf(snap.Manifest)
		m.SchemaVersion = manifest.AutomaticSchemaVersion + 1
		put(t, s, m, objectstore.IfMatch(snap.Version))

		start := time.Now()
		_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
		if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, manifest.ErrSchemaVersion) {
			t.Fatalf("got %v, want ErrUnknownOutcome wrapping ErrSchemaVersion", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Push took %v, want no retries", d)
		}
	})
}

// A canceled context during the CAS is an unknown outcome, because the
// request may have reached the store.
func TestPushDeadlineDuringCAS(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.DelayReply(time.Hour)})
	s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Fault: fake.Delay(time.Hour)})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if !errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}

// A resend that fails without reaching the store leaves the outcome unknown,
// because the first CAS may still land.
func TestPushResendFailsDefinitely(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.Fail(objectstore.ErrInvalidCondition)})
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if !errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("got %v, want ErrUnknownOutcome", err)
	}
}

// Five conflicts and a resend in the sixth round are one publication and
// six CAS spans, even though seven CAS requests reach the store.
func TestTracePush(t *testing.T) {
	rec, next := tracingtest.Collector(t)
	s := fake.New(nil)
	snap := setup(t, s)
	r := &rival{writerStore: s, s: s, t: t, times: 5, write: rewrite}
	w := wal.NewWriter(r, guard(t, r), signingtest.Signer(), clock)
	recheck := func(context.Context, *margitv1.Manifest, *margitv1.Manifest) error {
		if r.cas == 5 {
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(repo), Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
		}
		return nil
	}
	tr := rec.Start("push")
	_, err := w.Push(tracing.WithTrace(t.Context(), tr), wal.Actor{}, repo, snap, move(oidA, oidB), fakePack(""), recheck)
	if err != nil || r.cas != 7 || mainAt(t, s) != oidB {
		t.Fatalf("push: %v after %d requests, want a commit after seven", err, r.cas)
	}
	tr.End("committed", false)
	b := string(next())
	if strings.Count(b, "wal.publish") != 1 || strings.Count(b, "manifest.cas") != 6 || rec.Drops() != (tracing.DropCounts{}) {
		t.Errorf("want one publication and six CAS spans without drops, got drops %+v", rec.Drops())
	}
}

// A context that ends before the CAS is sent is a definite failure.
func TestPushDoneBeforeCAS(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	rec, next := tracingtest.Collector(t)
	tr := rec.Start("push")
	ctx, cancel := context.WithCancel(tracing.WithTrace(t.Context(), tr))
	bg := &beforeGet{Store: s}
	cs := &cancelAfterEntry{beforeGet: bg, cancel: cancel}
	_, err := wal.NewWriter(cs, guard(t, cs), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if err == nil || errors.Is(err, wal.ErrUnknownOutcome) {
		t.Fatalf("got %v, want a definite error", err)
	}
	if got := mainAt(t, s); got != oidA {
		t.Fatalf("main at %s", got)
	}
	tr.End("canceled", true)
	if b := string(next()); strings.Count(b, "wal.publish") != 1 || strings.Contains(b, "manifest.cas") {
		t.Error("want only the publication when canceled after the entry upload")
	}
}

// cancelAfterEntry cancels the push's context once the WAL entry is stored.
type cancelAfterEntry struct {
	*beforeGet
	cancel func()
}

func (c *cancelAfterEntry) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := c.beforeGet.Put(ctx, key, body, size, cond)
	if strings.Contains(key, "/wal/") {
		c.cancel()
	}
	return v, err
}

// Pack bodies are read from the start, whatever their position.
func TestPushPackAtEnd(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	packData, packIndex := fakeFiles("")
	data, index := strings.NewReader(packData), strings.NewReader(packIndex)
	for _, r := range []*strings.Reader{data, index} {
		if _, err := r.Seek(0, io.SeekEnd); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), &wal.Pack{Data: data, Index: index}, nil); err != nil {
		t.Fatalf("Push: %v", err)
	}
	m, err := manifest.Read(t.Context(), s, repo)
	if err != nil {
		t.Fatal(err)
	}
	ref := m.Manifest.GetPacks()[0].GetData()
	o, err := s.Get(t.Context(), ref.GetKey(), "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	if string(b) != packData || ref.GetSize() != uint64(len(b)) || !bytes.Equal(ref.GetSha384(), sum[:]) {
		t.Fatalf("stored %q with descriptor %v", b, ref)
	}
}

// stepClock returns a clock that moves step forward on every call after the
// first.
func stepClock(step time.Duration) func() time.Time {
	t := clock()
	return func() time.Time {
		now := t
		t = t.Add(step)
		return now
	}
}

// TestCommitDelay checks that each writer sends no CAS once MaxCommitDelay
// has passed since its first upload, and still commits just before.
func TestCommitDelay(t *testing.T) {
	for name, write := range map[string]func(*wal.Writer, manifest.Snapshot) (manifest.Snapshot, error){
		"push": func(w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), fakePack(""), nil)
		},
		"default branch": func(w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetDefaultBranch(t.Context(), wal.Actor{}, repo, snap, []byte("refs/heads/dev"))
		},
		"visibility": func(w *wal.Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
			return w.SetVisibility(t.Context(), wal.Actor{}, repo, snap, margitv1.Visibility_VISIBILITY_PUBLIC)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				step   time.Duration
				commit bool
			}{
				{wal.MaxCommitDelay - time.Nanosecond, true},
				{wal.MaxCommitDelay, false},
			} {
				// A push also reads the clock before its entry upload.
				if name == "push" {
					tc.step /= 2
				}
				s := fake.New(nil)
				snap := setup(t, s)
				m := proto.CloneOf(snap.Manifest)
				m.Refs = append([]*margitv1.Ref{{Name: []byte("refs/heads/dev"), Oid: oidA}}, m.GetRefs()...)
				put(t, s, m, objectstore.IfMatch(snap.Version))
				snap, err := manifest.Read(t.Context(), s, repo)
				if err != nil {
					t.Fatal(err)
				}
				got, err := write(wal.NewWriter(s, guard(t, s), signingtest.Signer(), stepClock(tc.step)), snap)
				if tc.commit {
					if err != nil {
						t.Fatalf("step %v: %v", tc.step, err)
					}
					continue
				}
				if !errors.Is(err, wal.ErrCommitDelay) || errors.Is(err, wal.ErrUnknownOutcome) {
					t.Fatalf("step %v: got %v, %v, want ErrCommitDelay alone", tc.step, got, err)
				}
				back, err := manifest.Read(t.Context(), s, repo)
				if err != nil {
					t.Fatal(err)
				}
				if back.Version != snap.Version {
					t.Fatalf("step %v: the manifest changed", tc.step)
				}
			}
		})
	}
}

func TestElapsed(t *testing.T) {
	start := time.Now()
	for name, tc := range map[string]struct {
		now  time.Time
		want time.Duration
	}{
		"both clocks":           {start.Add(time.Hour), time.Hour},
		"suspend":               {clocktest.Suspend(start.Add(time.Hour), 2*wal.MaxCommitDelay), 2*wal.MaxCommitDelay + time.Hour},
		"wall clock steps back": {clocktest.Suspend(start.Add(time.Hour), -2*time.Hour), time.Hour},
		"no monotonic readings": {start.Round(0).Add(time.Hour), time.Hour},
	} {
		if got := wal.Elapsed(start, tc.now); got != tc.want {
			t.Errorf("%s: Elapsed = %v, want %v", name, got, tc.want)
		}
	}
}

// TestCommitDelayWallClock checks that a writer sends no CAS once
// MaxCommitDelay has passed on the wall clock while the monotonic clock stood
// still, as it does while a VM is suspended.
func TestCommitDelayWallClock(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	start := time.Now()
	readings := 0
	w := wal.NewWriter(s, guard(t, s), signingtest.Signer(), func() time.Time {
		readings++
		if readings == 1 {
			return start
		}
		return clocktest.Suspend(start, wal.MaxCommitDelay)
	})
	if _, err := w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil); !errors.Is(err, wal.ErrCommitDelay) {
		t.Fatalf("got %v, want ErrCommitDelay", err)
	}
	if got := mainAt(t, s); got != oidA {
		t.Fatalf("main at %s, want no commit", got)
	}
}

// TestCommitDelayOnResend checks that a resend after MaxCommitDelay is not
// sent, and the outcome of the CAS already sent stays unknown.
func TestCommitDelayOnResend(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})

	// The clock steps before the entry upload, the CAS and the resend.
	_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), stepClock(wal.MaxCommitDelay/3)).Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
	if !errors.Is(err, wal.ErrUnknownOutcome) || !errors.Is(err, wal.ErrCommitDelay) {
		t.Fatalf("got %v, want ErrUnknownOutcome and ErrCommitDelay", err)
	}
	if got := mainAt(t, s); got != oidA {
		t.Fatalf("main at %s, want no resend", got)
	}
}

// slowPacks is a store whose clock moves on during each pack upload.
type slowPacks struct {
	*fake.Store
	now *time.Time
	d   time.Duration
}

func (s slowPacks) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if strings.Contains(key, "/packs/") {
		*s.now = s.now.Add(s.d)
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

// TestCommitDelayCountsPackUpload checks that the bound counts from the pack
// upload, which comes before the entry.
func TestCommitDelayCountsPackUpload(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	now := clock()
	slow := slowPacks{Store: s, now: &now, d: wal.MaxCommitDelay / 2}
	w := wal.NewWriter(slow, guard(t, slow), signingtest.Signer(), func() time.Time { return now })
	_, err := w.Push(t.Context(), wal.Actor{}, repo, snap, move(oidA, oidB), fakePack(""), nil)
	if !errors.Is(err, wal.ErrCommitDelay) {
		t.Fatalf("got %v, want ErrCommitDelay", err)
	}
	if got := mainAt(t, s); got != oidA {
		t.Fatalf("main at %s, want no commit", got)
	}
}

func TestWriterNow(t *testing.T) {
	if got := wal.NewWriter(fake.New(nil), guard(t, fake.New(nil)), signingtest.Signer(), clock).Now(); !got.Equal(clock()) {
		t.Fatalf("Now = %v, want the writer's clock at %v", got, clock())
	}
}

// TestCommitBounds runs commits against a store that hangs, on fake time.
// Each entry PUT, manifest PUT and manifest GET gives up after 10 seconds,
// and the entry upload, CAS and read-back together after 60, though the
// caller allows an hour.
func TestCommitBounds(t *testing.T) {
	hang := fake.Delay(time.Hour)
	for _, tc := range []struct {
		name  string
		rules []fake.Rule
		took  time.Duration
		ok    bool
	}{
		{"entry PUT", []fake.Rule{{Op: fake.OpPut, Key: "repos/*/wal/*", Fault: hang}}, 10 * time.Second, false},
		{"manifest PUT", []fake.Rule{{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: hang}}, 10 * time.Second, true},
		{"manifest GET", []fake.Rule{
			{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)},
			{Op: fake.OpGet, Key: "repos/*/manifest", Times: 1, Fault: hang},
		}, 10*time.Second + 50*time.Millisecond, true},
		// The slow entry upload counts against the 60 seconds.
		{"commit", []fake.Rule{
			{Op: fake.OpPut, Key: "repos/*/wal/*", Fault: fake.Delay(5 * time.Second)},
			{Op: fake.OpPut, Key: "repos/*/manifest", Fault: fake.Fail(objectstore.ErrUnknownOutcome)},
			{Op: fake.OpGet, Key: "repos/*/manifest", Fault: hang},
		}, 60 * time.Second, false},
	} {
		for op, commit := range map[string]func(context.Context, *wal.Writer, manifest.Snapshot) error{
			"Push": func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) error {
				_, err := w.Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB), nil, nil)
				return err
			},
			"SetVisibility": func(ctx context.Context, w *wal.Writer, snap manifest.Snapshot) error {
				_, err := w.SetVisibility(ctx, wal.Actor{}, repo, snap, margitv1.Visibility_VISIBILITY_PUBLIC)
				return err
			},
		} {
			t.Run(op+" "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s := fake.New(nil)
					snap := setup(t, s)
					for _, r := range tc.rules {
						s.Add(r)
					}
					ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
					defer cancel()
					start := time.Now()
					err := commit(ctx, wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock), snap)
					if (err == nil) != tc.ok {
						t.Fatalf("got %v, want success %v", err, tc.ok)
					}
					// A commit that succeeds here sent its CAS twice, after a
					// wait of up to half a second.
					var wait time.Duration
					if tc.ok {
						wait = 500 * time.Millisecond
					}
					if d := time.Since(start); d < tc.took || d > tc.took+wait {
						t.Fatalf("took %v, want %v and a wait of at most %v", d, tc.took, wait)
					}
				})
			})
		}
	}
}

// TestPushPackDeadline checks that pack uploads run under the caller's
// deadline alone, on fake time. Two pack uploads that outlast CommitTimeout
// still commit, and the caller's deadline stops one.
func TestPushPackDeadline(t *testing.T) {
	const upload = 3 * time.Minute
	for _, tc := range []struct {
		deadline, took time.Duration
		ok             bool
	}{
		{time.Hour, 2 * upload, true},
		{upload - time.Minute, upload - time.Minute, false},
	} {
		synctest.Test(t, func(t *testing.T) {
			s := fake.New(nil)
			snap := setup(t, s)
			s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/packs/*", Fault: fake.Delay(upload)})
			ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
			defer cancel()
			start := time.Now()
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(ctx, wal.Actor{}, repo, snap, move(oidA, oidB),
				fakePack(""), nil)
			if (err == nil) != tc.ok {
				t.Fatalf("deadline %v: got %v, want success %v", tc.deadline, err, tc.ok)
			}
			if d := time.Since(start); d != tc.took {
				t.Fatalf("deadline %v: took %v, want %v", tc.deadline, d, tc.took)
			}
		})
	}
}
