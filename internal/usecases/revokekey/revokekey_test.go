package revokekey_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/createonly"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/usecases/revokekey"
	"github.com/KimNorgaard/margit/internal/usecases/setvisibility"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// env is a bucket where old signed a repository and an organization before
// the cut-off and one entry after it, and cur signed an entry after the
// rotation. The repository's first entry is folded into a checkpoint.
type env struct {
	st       *fake.Store
	now      time.Time
	old, cur *signing.Signer
	repoID   string
	early    *margitv1.ObjectRef // by old, before the cut-off, in the checkpoint
	late     *margitv1.ObjectRef // by old, after the cut-off
	rotated  *margitv1.ObjectRef // by cur
	before   time.Time
}

func ids(s *signing.Signer) []string {
	out := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		out = append(out, signing.KeyID(k))
	}
	return out
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{now: t0, old: signingtest.NewSigner(t), cur: signingtest.NewSigner(t), before: t0.Add(time.Hour)}
	e.st = fake.New(func() time.Time { return e.now })
	clock := func() time.Time { return e.now }
	for _, s := range []*signing.Signer{e.old, e.cur} {
		if _, err := signing.Publish(t.Context(), e.st, s.PublicKeys()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := createorg.Create(t.Context(), e.st, audit.NewWriter(e.st, e.old, clock), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	var err error
	if e.repoID, err = createrepo.Create(t.Context(), e.st, wal.NewWriter(e.st, e.guard(), e.old, clock), wal.Actor{}, "acme", "app", nil); err != nil {
		t.Fatal(err)
	}
	e.early = e.fold(t)

	e.now = t0.Add(2 * time.Hour)
	e.late = e.setVisibility(t, e.old, margitv1.Visibility_VISIBILITY_PUBLIC)
	e.now = t0.Add(3 * time.Hour)
	e.rotated = e.setVisibility(t, e.cur, margitv1.Visibility_VISIBILITY_PRIVATE)
	return e
}

func (e *env) setVisibility(t *testing.T, s *signing.Signer, v margitv1.Visibility) *margitv1.ObjectRef {
	t.Helper()
	w := wal.NewWriter(e.st, e.guard(), s, func() time.Time { return e.now })
	if _, err := setvisibility.Set(t.Context(), e.st, e.guard(), w, wal.Actor{}, "acme", "app", v); err != nil {
		t.Fatal(err)
	}
	entries := e.manifest(t).Manifest.GetEntries()
	return entries[len(entries)-1]
}

func (e *env) manifest(t *testing.T) manifest.Snapshot {
	t.Helper()
	snap, err := manifest.Read(t.Context(), e.st, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// fold moves the manifest's entries into a checkpoint, as compaction does, and
// returns the first.
func (e *env) fold(t *testing.T) *margitv1.ObjectRef {
	t.Helper()
	snap := e.manifest(t)
	b, err := checkpoint.Encode(&margitv1.Checkpoint{SchemaVersion: 1, RepoId: e.repoID, Entries: snap.Manifest.GetEntries()})
	if err != nil {
		t.Fatal(err)
	}
	key := checkpoint.Key(e.repoID, ulid.New(e.now))
	put(t, e.st, key, b, objectstore.CreateOnly())
	sum := sha512.Sum384(b)
	m := proto.CloneOf(snap.Manifest)
	m.Entries = nil
	m.Checkpoint = &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
	mb, err := manifest.Encode(e.repoID, m)
	if err != nil {
		t.Fatal(err)
	}
	put(t, e.st, manifest.Key(e.repoID), mb, objectstore.IfMatch(snap.Version))
	return snap.Manifest.GetEntries()[0]
}

func put(t *testing.T, st *fake.Store, key string, b []byte, cond objectstore.Condition) {
	t.Helper()
	if _, err := st.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		t.Fatal(err)
	}
}

func (e *env) config() revokekey.Config {
	return revokekey.Config{KeyIDs: ids(e.old), Before: e.before, Trusted: slices.Concat(ids(e.old), ids(e.cur))}
}

func (e *env) find(t *testing.T, c revokekey.Config) *revokekey.Plan {
	t.Helper()
	p, err := revokekey.Find(t.Context(), e.st, c)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	return p
}

func (e *env) write(t *testing.T, p *revokekey.Plan, s *signing.Signer) error {
	t.Helper()
	return p.Write(t.Context(), s, audit.NewWriter(e.st, s, func() time.Time { return e.now }), "operator")
}

// afterRevocation returns a verifier configured as pods are after the
// revocation.
func (e *env) afterRevocation() *signing.Verifier {
	return signing.NewVerifier(e.st, ids(e.cur), ids(e.old))
}

func keys(t *testing.T, st *fake.Store, prefix string) []string {
	t.Helper()
	var out []string
	for e, err := range st.List(t.Context(), prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Key)
	}
	return out
}

func TestRevoke(t *testing.T) {
	e := newEnv(t)
	p := e.find(t, e.config())
	if n := len(p.Endorse[e.repoID]); n != 1 {
		t.Errorf("repository: %d messages before the cut-off, want the create entry", n)
	}
	if n := len(p.Endorse[signing.ScopeAudit]); n != 1 {
		t.Errorf("audit: %d messages before the cut-off, want the organization event", n)
	}
	if len(p.Later) != 1 || p.Later[0].Key != e.late.GetKey() || !p.Later[0].LastModified.Equal(t0.Add(2*time.Hour)) || p.Later[0].Newest {
		t.Errorf("later = %+v, want only %s", p.Later, e.late.GetKey())
	}
	if got := keys(t, e.st, "auth/endorsements/"); len(got) != 0 {
		t.Fatalf("Find wrote %v", got)
	}

	if err := e.write(t, p, e.cur); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := keys(t, e.st, "auth/endorsements/"); len(got) != 4 {
		t.Errorf("endorsements = %v, want two scopes for each of two keys", got)
	}
	v := e.afterRevocation()
	for name, ref := range map[string]*margitv1.ObjectRef{"early": e.early, "rotated": e.rotated} {
		if _, _, err := wal.Read(t.Context(), e.st, v, e.repoID, ref); err != nil {
			t.Errorf("%s entry after the revocation: %v", name, err)
		}
	}
	if _, _, err := wal.Read(t.Context(), e.st, v, e.repoID, e.late); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("late entry after the revocation: got %v, want ErrSignature", err)
	}
	var revoked int
	for _, key := range keys(t, e.st, audit.Prefix) {
		_, ev, err := audit.Read(t.Context(), e.st, v, key)
		if err != nil {
			t.Errorf("audit event %s after the revocation: %v", key, err)
		}
		if r := ev.GetSigningKeyRevoked(); r != nil {
			revoked++
			if !slices.Equal(r.GetKeyIds(), slices.Sorted(slices.Values(ids(e.old)))) || !r.GetBefore().AsTime().Equal(e.before) || ev.GetActor() != "operator" {
				t.Errorf("SigningKeyRevoked event = %v", ev)
			}
		}
	}
	if revoked != 1 {
		t.Errorf("%d SigningKeyRevoked events, want 1", revoked)
	}
}

// A later message that is its repository's newest entry is marked, because
// pods refuse the repository once the key is revoked.
func TestFindMarksNewest(t *testing.T) {
	for _, folded := range []bool{false, true} {
		e := newEnv(t)
		e.now = t0.Add(4 * time.Hour)
		head := e.setVisibility(t, e.old, margitv1.Visibility_VISIBILITY_PUBLIC)
		if folded {
			e.fold(t)
		}
		p := e.find(t, e.config())
		var newest []string
		for _, m := range p.Later {
			if m.Newest {
				newest = append(newest, m.Key)
			}
		}
		if len(p.Later) != 2 || !slices.Equal(newest, []string{head.GetKey()}) {
			t.Errorf("folded %v: later = %+v, want two with only %s newest", folded, p.Later, head.GetKey())
		}
	}
}

// An endorsement another run wrote after Find is never overwritten.
func TestRevokeKeepsOtherEndorsement(t *testing.T) {
	e := newEnv(t)
	p := e.find(t, e.config())
	key := signing.EndorsementKey(ids(e.old)[0], e.repoID)
	other, err := signing.Endorse(e.cur, ids(e.old)[0], e.repoID, [][]byte{signing.Digest([]byte("other"))})
	if err != nil {
		t.Fatal(err)
	}
	put(t, e.st, key, other, objectstore.CreateOnly())

	if err := e.write(t, p, e.cur); !errors.Is(err, createonly.ErrExists) {
		t.Fatalf("Write = %v, want ErrExists", err)
	}
	o, err := e.st.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(o.Body); err != nil || !bytes.Equal(b, other) {
		t.Fatalf("endorsement at %s was replaced: %v", key, err)
	}
}

// A run that stopped between endorsements continues where it stopped.
func TestRevokeResumes(t *testing.T) {
	e := newEnv(t)
	e.st.Add(fake.Rule{Op: fake.OpPut, Key: "auth/endorsements/*/*", Skip: 1, Times: 1, Fault: fake.Fail(errors.New("crash"))})
	if err := e.write(t, e.find(t, e.config()), e.cur); err == nil {
		t.Fatal("Write succeeded through a failed write")
	}
	first := keys(t, e.st, "auth/endorsements/")
	if len(first) != 1 {
		t.Fatalf("endorsements after the crash = %v, want one", first)
	}

	p := e.find(t, e.config())
	if len(p.Errors) != 0 || !p.Done[first[0]] {
		t.Fatalf("rerun: errors %v, done %v, want %s done", p.Errors, p.Done, first[0])
	}
	if err := e.write(t, p, e.cur); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if _, _, err := wal.Read(t.Context(), e.st, e.afterRevocation(), e.repoID, e.early); err != nil {
		t.Errorf("early entry after the rerun: %v", err)
	}
}

func TestRevokeRefuses(t *testing.T) {
	tests := map[string]func(t *testing.T, e *env){
		"planted by the revoked key": func(t *testing.T, e *env) {
			t.Helper()
			e.endorse(t, e.old, e.repoID, nil)
		},
		"different digests": func(t *testing.T, e *env) {
			t.Helper()
			e.endorse(t, e.cur, e.repoID, [][]byte{signing.Digest([]byte("x"))})
		},
		"another scope's endorsement at this key": func(t *testing.T, e *env) {
			t.Helper()
			digests := e.find(t, e.config()).Endorse[e.repoID]
			for _, id := range ids(e.old) {
				b, err := signing.Endorse(e.cur, id, "other", digests)
				if err != nil {
					t.Fatal(err)
				}
				put(t, e.st, signing.EndorsementKey(id, e.repoID), b, objectstore.CreateOnly())
			}
		},
		"also signed by the key it endorses": func(t *testing.T, e *env) {
			t.Helper()
			digests := e.find(t, e.config()).Endorse[e.repoID]
			for _, id := range ids(e.old) {
				b, err := signing.Endorse(e.cur, id, e.repoID, digests)
				if err != nil {
					t.Fatal(err)
				}
				se := &margitv1.SignedEndorsement{}
				if err := proto.Unmarshal(b, se); err != nil {
					t.Fatal(err)
				}
				se.Signatures = append(se.Signatures, &margitv1.Signature{Algorithm: "unknown", KeyId: id})
				if b, err = proto.Marshal(se); err != nil {
					t.Fatal(err)
				}
				put(t, e.st, signing.EndorsementKey(id, e.repoID), b, objectstore.CreateOnly())
			}
		},
		"a scope with no messages": func(t *testing.T, e *env) {
			t.Helper()
			e.endorse(t, e.cur, ulid.New(t0), [][]byte{signing.Digest([]byte("x"))})
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			setup(t, e)
			before := keys(t, e.st, "")
			p := e.find(t, e.config())
			if len(p.Errors) == 0 {
				t.Fatal("no errors")
			}
			if err := e.write(t, p, e.cur); !errors.Is(err, revokekey.ErrNotClean) {
				t.Fatalf("Write = %v, want ErrNotClean", err)
			}
			if after := keys(t, e.st, ""); !slices.Equal(before, after) {
				t.Errorf("Write changed the bucket: %v", after)
			}
		})
	}
}

// endorse writes, for each key of old, an endorsement by s in scope. A nil
// digests endorses what Find would.
func (e *env) endorse(t *testing.T, s *signing.Signer, scope string, digests [][]byte) {
	t.Helper()
	if digests == nil {
		digests = e.find(t, e.config()).Endorse[scope]
	}
	for _, id := range ids(e.old) {
		b, err := signing.Endorse(s, id, scope, digests)
		if err != nil {
			t.Fatal(err)
		}
		put(t, e.st, signing.EndorsementKey(id, scope), b, objectstore.CreateOnly())
	}
}

// Revoking the key that signed an earlier revocation's endorsements endorses
// those endorsements, so the first revocation's messages still verify. The
// entry the first revocation left unendorsed doesn't stop the second.
func TestRevokeTwice(t *testing.T) {
	e := newEnv(t)
	if err := e.write(t, e.find(t, e.config()), e.cur); err != nil {
		t.Fatal(err)
	}
	next := signingtest.NewSigner(t)
	if _, err := signing.Publish(t.Context(), e.st, next.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	e.now = t0.Add(4 * time.Hour)
	// Listing a key ID twice changes nothing.
	p := e.find(t, revokekey.Config{
		KeyIDs: slices.Concat(ids(e.cur), ids(e.cur)), Before: e.now,
		Trusted: slices.Concat(ids(e.cur), ids(next)), Revoked: slices.Concat(ids(e.old), ids(e.old)),
	})
	if n := len(p.Endorse[signing.ScopeEndorsements]); n != 4 {
		t.Errorf("%d endorsements to endorse, want the four of the first revocation", n)
	}
	if err := e.write(t, p, next); err != nil {
		t.Fatal(err)
	}
	v := signing.NewVerifier(e.st, ids(next), slices.Concat(ids(e.old), ids(e.cur)))
	for name, ref := range map[string]*margitv1.ObjectRef{"first revocation": e.early, "second revocation": e.rotated} {
		if _, _, err := wal.Read(t.Context(), e.st, v, e.repoID, ref); err != nil {
			t.Errorf("entry endorsed by the %s: %v", name, err)
		}
	}
}

// A message that can't be read fails Find, because its time can't be judged.
// A failed read fails Find, and isn't reported as an endorsement to delete.
func TestFindReadError(t *testing.T) {
	for _, key := range []string{"repos/*/wal/*", "auth/endorsements/*/*"} {
		t.Run(key, func(t *testing.T) {
			e := newEnv(t)
			e.endorse(t, e.cur, e.repoID, nil)
			e.st.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(errors.New("503"))})
			if _, err := revokekey.Find(t.Context(), e.st, e.config()); err == nil {
				t.Fatal("Find succeeded")
			}
		})
	}
}

// An automatic version in the log of a manifest below version 5 is damage, so Find
// fails and endorses nothing, whichever pair signed it.
func TestFindAutomaticVersion(t *testing.T) {
	for _, folded := range []bool{false, true} {
		e := newEnv(t)
		snap := e.manifest(t)
		m := proto.CloneOf(snap.Manifest)
		const id = "01ARYZ6S41TSV4RRFFQ69G5FC1"
		oid := strings.Repeat("a", 40)
		msg := marshal(t, &margitv1.Entry{
			Seq: m.GetSeq(), RepoId: e.repoID, Actor: "forge:client-7", RequestId: id,
			Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: &margitv1.RegisterAutomaticVersion{
				PullRequestId: id, VersionId: "01ARYZ6S41TSV4RRFFQ69G5FC3",
				Version: &margitv1.ReviewAutomaticVersion{
					ForgeClientId: "client-7", PreviousVersionId: id, SourceSeq: m.GetSeq() - 1, SourceOid: oid, TargetOid: oid, MergeBase: oid,
				},
			}},
		})
		b := marshal(t, &margitv1.SignedEntry{Entry: msg, Signatures: e.resign(t, wal.Message(msg))})
		key := e.rotated.GetKey()[:len(e.rotated.GetKey())-len(id)] + id
		put(t, e.st, key, b, objectstore.CreateOnly())
		sum := sha512.Sum384(b)
		m.Entries[len(m.GetEntries())-1] = &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
		mb, err := manifest.Encode(e.repoID, m)
		if err != nil {
			t.Fatal(err)
		}
		put(t, e.st, manifest.Key(e.repoID), mb, objectstore.IfMatch(snap.Version))
		if folded {
			e.fold(t)
		}

		p, err := revokekey.Find(t.Context(), e.st, e.config())
		if p != nil || err == nil || !strings.Contains(err.Error(), key+" registers an automatic version") || strings.Contains(err.Error(), "client-7") {
			t.Errorf("folded %t: Find = %v, %v, want an error for %s", folded, p, err, key)
		}
	}
}

// An endorsement that a later revocation left unendorsed fails readers of its
// scope, and doesn't stop a revocation of another pair.
func TestFindSkipsOtherEndorsements(t *testing.T) {
	e := newEnv(t)
	other := signingtest.NewSigner(t)
	if _, err := signing.Publish(t.Context(), e.st, other.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	e.endorse(t, other, "unendorsed", [][]byte{signing.Digest([]byte("x"))})
	_, err := revokekey.Find(t.Context(), e.st, revokekey.Config{
		KeyIDs: ids(e.cur), Before: e.now, Trusted: ids(e.cur), Revoked: slices.Concat(ids(e.old), ids(other)),
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An earlier revocation's endorsements are read as readers read them, so one
// stored at another scope's key fails Find.
func TestFindMisplacedEndorsement(t *testing.T) {
	e := newEnv(t)
	if err := e.write(t, e.find(t, e.config()), e.cur); err != nil {
		t.Fatal(err)
	}
	id := ids(e.old)[0]
	o, err := e.st.Get(t.Context(), signing.EndorsementKey(id, e.repoID), "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(o.Body)
	_ = o.Body.Close()
	put(t, e.st, signing.EndorsementKey(id, "copy"), b, objectstore.CreateOnly())

	next := signingtest.NewSigner(t)
	_, err = revokekey.Find(t.Context(), e.st, revokekey.Config{
		KeyIDs: ids(e.cur), Before: e.now, Trusted: slices.Concat(ids(e.cur), ids(next)), Revoked: ids(e.old),
	})
	if !errors.Is(err, signing.ErrSignature) {
		t.Fatalf("Find = %v, want ErrSignature", err)
	}
}

// onFirstGet is a store that calls hook before the first Get of each key that
// matches pattern. When hook returns bytes, that Get returns them instead of
// the stored object's, with the stored object's version, as no real store can.
type onFirstGet struct {
	*fake.Store
	pattern string
	hook    func(key string) []byte
	seen    map[string]bool
}

func (s *onFirstGet) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if ok, _ := path.Match(s.pattern, key); ok && !s.seen[key] {
		s.seen[key] = true
		if b := s.hook(key); b != nil {
			o, err := s.Store.Get(ctx, key, ifNoneMatch)
			if err != nil {
				return nil, err
			}
			_ = o.Body.Close()
			return &objectstore.Object{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b)), Version: o.Version}, nil
		}
	}
	return s.Store.Get(ctx, key, ifNoneMatch)
}

func get(t *testing.T, st *fake.Store, key string) ([]byte, objectstore.Version) {
	t.Helper()
	o, err := st.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b, o.Version
}

// A message replaced between the LIST that dates it and its read fails Find,
// because the LIST's LastModified belongs to the old bytes. Each replacement
// is the same message, signed again by the pair, so it verifies.
func TestFindChanged(t *testing.T) {
	tests := map[string]func(t *testing.T, e *env, key string){
		// The entry and the unsigned manifest that describes it change before
		// Find reads the manifest.
		manifest.Key("*"): func(t *testing.T, e *env, _ string) {
			t.Helper()
			key := e.rotated.GetKey()
			b, v := get(t, e.st, key)
			se := &margitv1.SignedEntry{}
			if err := proto.Unmarshal(b, se); err != nil {
				t.Fatal(err)
			}
			se.Signatures = e.resign(t, wal.Message(se.GetEntry()))
			b = marshal(t, se)
			put(t, e.st, key, b, objectstore.IfMatch(v))
			snap := e.manifest(t)
			m := proto.CloneOf(snap.Manifest)
			sum := sha512.Sum384(b)
			for _, ref := range m.GetEntries() {
				if ref.GetKey() == key {
					ref.Size, ref.Sha384 = uint64(len(b)), sum[:]
				}
			}
			mb, err := manifest.Encode(e.repoID, m)
			if err != nil {
				t.Fatal(err)
			}
			put(t, e.st, manifest.Key(e.repoID), mb, objectstore.IfMatch(snap.Version))
		},
		"audit/*": func(t *testing.T, e *env, key string) {
			t.Helper()
			b, v := get(t, e.st, key)
			se := &margitv1.SignedAuditEvent{}
			if err := proto.Unmarshal(b, se); err != nil {
				t.Fatal(err)
			}
			se.Signatures = e.resign(t, audit.Message(se.GetEvent()))
			put(t, e.st, key, marshal(t, se), objectstore.IfMatch(v))
		},
		"auth/endorsements/*/*": func(t *testing.T, e *env, key string) {
			t.Helper()
			b, v := get(t, e.st, key)
			se := &margitv1.SignedEndorsement{}
			if err := proto.Unmarshal(b, se); err != nil {
				t.Fatal(err)
			}
			se.Signatures = e.resign(t, signing.EndorsementMessage(se.GetEndorsement()))
			put(t, e.st, key, marshal(t, se), objectstore.IfMatch(v))
		},
	}
	for pattern, replace := range tests {
		t.Run(pattern, func(t *testing.T) {
			e := newEnv(t)
			if err := e.write(t, e.find(t, e.config()), e.cur); err != nil {
				t.Fatal(err)
			}
			e.now = t0.Add(5 * time.Hour)
			st := &onFirstGet{Store: e.st, pattern: pattern, seen: map[string]bool{}, hook: func(key string) []byte {
				replace(t, e, key)
				return nil
			}}
			_, err := revokekey.Find(t.Context(), st, revokekey.Config{
				KeyIDs: ids(e.cur), Before: e.now, Trusted: ids(e.cur), Revoked: ids(e.old),
			})
			if !errors.Is(err, revokekey.ErrChanged) {
				t.Fatalf("Find = %v, want ErrChanged", err)
			}
		})
	}
}

// resign signs msg again with cur. The signatures are randomized, so they
// differ from the stored ones.
func (e *env) resign(t *testing.T, msg []byte) []*margitv1.Signature {
	t.Helper()
	sigs, err := e.cur.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	return sigs
}

func marshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Find endorses the copy of an earlier endorsement that it verified, not the
// copy it read first to see who signed it, even if both reads returned the
// listed version.
func TestFindEndorsesVerifiedCopy(t *testing.T) {
	e := newEnv(t)
	if err := e.write(t, e.find(t, e.config()), e.cur); err != nil {
		t.Fatal(err)
	}
	c := revokekey.Config{KeyIDs: ids(e.cur), Before: e.now.Add(time.Hour), Trusted: ids(e.cur), Revoked: ids(e.old)}
	want := e.find(t, c).Endorse[signing.ScopeEndorsements]

	st := &onFirstGet{Store: e.st, pattern: "auth/endorsements/*/*", seen: map[string]bool{}, hook: func(key string) []byte {
		id, scope := path.Split(strings.TrimPrefix(key, "auth/endorsements/"))
		b, err := signing.Endorse(e.cur, strings.TrimSuffix(id, "/"), scope, [][]byte{signing.Digest([]byte("forged"))})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}}
	p, err := revokekey.Find(t.Context(), st, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Endorse[signing.ScopeEndorsements]; !slices.EqualFunc(got, want, bytes.Equal) {
		t.Errorf("endorsed %d endorsements other than the %d stored", len(got), len(want))
	}
}

// A signature by the pair that the verifier skips doesn't make a message the
// pair's. A bucket writer adds one, of an unknown algorithm, to an event that
// cur signed.
func TestFindSkippedSignature(t *testing.T) {
	e := newEnv(t)
	if err := audit.NewWriter(e.st, e.cur, func() time.Time { return e.now }).Write(t.Context(), &margitv1.AuditEvent{Actor: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys(t, e.st, audit.Prefix) {
		b, v := get(t, e.st, key)
		se := &margitv1.SignedAuditEvent{}
		if err := proto.Unmarshal(b, se); err != nil {
			t.Fatal(err)
		}
		if hasKey(se.GetSignatures(), ids(e.old)) {
			continue
		}
		se.Signatures = append(se.Signatures, &margitv1.Signature{Algorithm: "X", KeyId: ids(e.old)[0]})
		put(t, e.st, key, marshal(t, se), objectstore.IfMatch(v))
	}
	p := e.find(t, e.config())
	if len(p.Later) != 1 || p.Later[0].Key != e.late.GetKey() {
		t.Errorf("later = %+v, want only %s", p.Later, e.late.GetKey())
	}
}

func hasKey(sigs []*margitv1.Signature, ids []string) bool {
	return slices.ContainsFunc(sigs, func(s *margitv1.Signature) bool { return slices.Contains(ids, s.GetKeyId()) })
}

// guard returns a WAL guard that trusts the old and the current key.
func (e *env) guard() *wal.Guard {
	var ids []string
	for _, s := range []*signing.Signer{e.old, e.cur} {
		for _, k := range s.PublicKeys() {
			ids = append(ids, signing.KeyID(k))
		}
	}
	return wal.NewGuard(e.st, signing.NewVerifier(e.st, ids, nil))
}
