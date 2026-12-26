package signerkeys_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signerkeys"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/sshsig"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	directory = "01JF000000000000000000000D"
	alice     = "01JF000000000000000000000A"
	bob       = "01JF000000000000000000000B"
)

var actor = wal.Actor{Subject: "oidc-0123456789abcdef0123456789abcdef:alice", TokenID: "01JF000000000000000000000T", RequestID: "01JF000000000000000000000R"}

func options(tb testing.TB, st *fake.Store) signerkeys.Options {
	tb.Helper()
	return signerkeys.Options{
		Store: st, Signer: signingtest.Signer(), Verifier: signingtest.Verifier(tb, fake.New(nil)),
		Audit: audit.NewWriter(st, signingtest.Signer(), time.Now), DirectoryID: directory, Now: time.Now,
	}
}

// newKeys returns a pod's repository on a bucket with an empty object.
func newKeys(t *testing.T) (*signerkeys.Repository, *fake.Store) {
	t.Helper()
	st := fake.New(nil)
	r := signerkeys.New(options(t, st))
	if err := r.Initialize(t.Context(), wal.Actor{Subject: "operator"}); err != nil {
		t.Fatal(err)
	}
	return r, st
}

func key(n int) sshsig.Key {
	return sshsig.Key{Fingerprint: sha256.Sum256(fmt.Append(nil, n)), Algorithm: "ssh-ed25519"}
}

func add(t *testing.T, r *signerkeys.Repository, account string, n int) *margitv1.SignerKey {
	t.Helper()
	k, _, err := r.Add(t.Context(), actor, account, key(n), fmt.Sprint("key ", n))
	if err != nil {
		t.Fatalf("add key %d: %v", n, err)
	}
	return k
}

func owner(string) (bool, error) { return false, nil }
func admin(string) (bool, error) { return true, nil }

func object(tb testing.TB, st *fake.Store) []byte {
	tb.Helper()
	o, err := st.Get(tb.Context(), signerkeys.Key, "")
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func parse(tb testing.TB, b []byte) *margitv1.SignerKeys {
	tb.Helper()
	signed, keys := &margitv1.SignedSignerKeys{}, &margitv1.SignerKeys{}
	if err := proto.Unmarshal(b, signed); err != nil {
		tb.Fatal(err)
	}
	if err := proto.Unmarshal(signed.GetSignerKeys(), keys); err != nil {
		tb.Fatal(err)
	}
	return keys
}

// sign returns the object that holds keys, signed as a pod does.
func sign(tb testing.TB, keys *margitv1.SignerKeys) []byte {
	tb.Helper()
	kb, err := proto.Marshal(keys)
	if err != nil {
		tb.Fatal(err)
	}
	sigs, err := signingtest.Signer().Sign(signerkeys.Message(kb))
	if err != nil {
		tb.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedSignerKeys{SignerKeys: kb, Signatures: sigs})
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func overwrite(tb testing.TB, st *fake.Store, b []byte) {
	tb.Helper()
	o, err := st.Get(tb.Context(), signerkeys.Key, "")
	cond := objectstore.CreateOnly()
	if err == nil {
		_ = o.Body.Close()
		cond = objectstore.IfMatch(o.Version)
	}
	if _, err := st.Put(tb.Context(), signerkeys.Key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		tb.Fatal(err)
	}
}

// events returns the audit events in the order they were written.
func events(t *testing.T, st *fake.Store) []*margitv1.AuditEvent {
	t.Helper()
	var out []*margitv1.AuditEvent
	for o, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		_, e, err := audit.Read(t.Context(), st, signingtest.Verifier(t, fake.New(nil)), o.Key)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func TestAddAndRemove(t *testing.T) {
	r, st := newKeys(t)
	k, added, err := r.Add(t.Context(), actor, alice, key(1), "laptop")
	if err != nil || !added || k.GetTitle() != "laptop" || k.GetAccountId() != alice || k.GetAddedAt() == nil || k.GetRemovedAt() != nil {
		t.Fatalf("add: got %v, %v, %v", k, added, err)
	}
	before := object(t, st)

	// Adding it again changes nothing, not even the title.
	k, added, err = r.Add(t.Context(), actor, alice, key(1), "other")
	if err != nil || added || k.GetTitle() != "laptop" {
		t.Errorf("add again: got %v, %v, %v", k, added, err)
	}
	if _, _, err := r.Add(t.Context(), actor, bob, key(1), ""); !errors.Is(err, signerkeys.ErrOwned) {
		t.Errorf("add by another account: %v, want ErrOwned", err)
	}
	refused := errors.New("refused")
	if _, _, err := r.Remove(t.Context(), actor, key(1).Fingerprint, func(id string) (bool, error) {
		if id != alice {
			t.Errorf("asked about account %q, want alice", id)
		}
		return false, refused
	}); !errors.Is(err, refused) {
		t.Errorf("remove without permission: %v", err)
	}
	if _, _, err := r.Remove(t.Context(), actor, key(2).Fingerprint, owner); !errors.Is(err, signerkeys.ErrNotFound) {
		t.Errorf("remove an unknown key: %v, want ErrNotFound", err)
	}
	if !bytes.Equal(object(t, st), before) {
		t.Fatal("a request that changes nothing wrote the object")
	}

	k, removed, err := r.Remove(t.Context(), actor, key(1).Fingerprint, owner)
	if err != nil || !removed || k.GetRemovedAt() == nil || k.GetRemovedByAdmin() {
		t.Fatalf("remove: got %v, %v, %v", k, removed, err)
	}
	before = object(t, st)
	if _, removed, err := r.Remove(t.Context(), actor, key(1).Fingerprint, owner); err != nil || removed || !bytes.Equal(object(t, st), before) {
		t.Errorf("remove again: got %v, %v", removed, err)
	}

	// A removed key still belongs to its account, which alone can add it again.
	if _, _, err := r.Add(t.Context(), actor, bob, key(1), ""); !errors.Is(err, signerkeys.ErrOwned) {
		t.Errorf("add another account's removed key: %v, want ErrOwned", err)
	}
	if k, added, err := r.Add(t.Context(), actor, alice, key(1), "again"); err != nil || !added || k.GetRemovedAt() != nil || k.GetTitle() != "again" {
		t.Errorf("add a removed key again: got %v, %v, %v", k, added, err)
	}
	add(t, r, bob, 2)
	if got, err := r.ByAccount(t.Context(), alice); err != nil || len(got) != 1 || !bytes.Equal(got[0].GetFingerprint(), k.GetFingerprint()) {
		t.Errorf("alice's keys: %v, %v", got, err)
	}

	// One event for each write, and the object names the last one of each key.
	es := events(t, st)
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, strings.TrimPrefix(fmt.Sprintf("%T", e.GetBody()), "*margitv1.AuditEvent_"))
	}
	if want := []string{"SignerKeysInitialized", "SignerKeyAdded", "SignerKeyRemoved", "SignerKeyAdded", "SignerKeyAdded"}; !slices.Equal(names, want) {
		t.Fatalf("events %v, want %v", names, want)
	}
	keys := parse(t, object(t, st))
	if keys.GetGeneration() != 5 || keys.GetKeys()[0].GetEventId() != es[3].GetId() {
		t.Errorf("generation %d with event %s", keys.GetGeneration(), keys.GetKeys()[0].GetEventId())
	}
	e, b := es[3], es[3].GetSignerKeyAdded()
	f := key(1).Fingerprint
	if e.GetActor() != actor.Subject || e.GetActorTokenId() != actor.TokenID || e.GetRequestId() != actor.RequestID ||
		!bytes.Equal(b.GetFingerprint(), f[:]) || b.GetAccountId() != alice || b.GetDirectoryId() != directory || b.GetGeneration() != 4 || b.GetAlgorithm() != "ssh-ed25519" {
		t.Errorf("event %v", e)
	}
}

func TestLimits(t *testing.T) {
	r, st := newKeys(t)

	// fill gives alice active keys, and removed ones that she or an admin removed.
	fill := func(active, removed, byAdmin int) {
		keys := parse(t, object(t, st))
		keys.Keys = nil
		for n := range active + removed + byAdmin {
			f := key(n).Fingerprint
			k := &margitv1.SignerKey{Fingerprint: f[:], Algorithm: "ssh-ed25519", AccountId: alice, EventId: directory}
			if n >= active {
				k.RemovedAt = events(t, st)[0].GetTime()
			}
			k.RemovedByAdmin = n >= active+removed
			keys.Keys = append(keys.Keys, k)
		}
		overwrite(t, st, sign(t, keys))
	}
	for name, tc := range map[string]struct {
		active, removed, byAdmin int
		want                     error
	}{
		"last active":         {49, 0, 0, nil},
		"too many active":     {50, 0, 0, signerkeys.ErrLimit},
		"last ever":           {10, 189, 0, nil},
		"too many ever":       {10, 190, 0, signerkeys.ErrLimit},
		"admin doesn't count": {10, 0, 300, nil},
	} {
		fill(tc.active, tc.removed, tc.byAdmin)
		if _, _, err := r.Add(t.Context(), actor, alice, key(1000), ""); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
		if _, _, err := r.Add(t.Context(), actor, bob, key(1001), ""); err != nil {
			t.Errorf("%s: bob: %v", name, err)
		}
	}

	// A full object takes no more keys, but lets go of the ones it has.
	keys := parse(t, object(t, st))
	keys.Keys = nil
	for n := range 100 {
		f := key(n).Fingerprint
		keys.Keys = append(keys.Keys, &margitv1.SignerKey{
			Fingerprint: f[:], Algorithm: "ssh-ed25519", AccountId: bob, EventId: directory, Title: strings.Repeat("a", 42000),
		})
	}
	overwrite(t, st, sign(t, keys))
	if _, _, err := r.Add(t.Context(), actor, alice, key(1000), ""); !errors.Is(err, signerkeys.ErrLimit) {
		t.Errorf("full object: %v, want ErrLimit", err)
	}
	if _, removed, err := r.Remove(t.Context(), actor, key(1).Fingerprint, owner); err != nil || !removed {
		t.Errorf("remove from a full object: %v, %v", removed, err)
	}
}

// A pod answers nothing from an object that it can't trust, and never replaces it.
func TestUnavailable(t *testing.T) {
	r, st := newKeys(t)
	add(t, r, alice, 1)
	good := parse(t, object(t, st))
	change := func(f func(*margitv1.SignerKeys)) []byte {
		keys := proto.CloneOf(good)
		f(keys)
		return sign(t, keys)
	}
	forged := &margitv1.SignedSignerKeys{}
	if err := proto.Unmarshal(object(t, st), forged); err != nil {
		t.Fatal(err)
	}
	other, err := signingtest.NewSigner(t).Sign(signerkeys.Message(forged.GetSignerKeys()))
	if err != nil {
		t.Fatal(err)
	}
	forged.Signatures = other
	untrusted, err := proto.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{
		"empty":             {},
		"garbage":           []byte("\xff\xff"),
		"untrusted signer":  untrusted,
		"unknown schema":    change(func(k *margitv1.SignerKeys) { k.SchemaVersion = 2 }),
		"another directory": change(func(k *margitv1.SignerKeys) { k.DirectoryId = bob }),
		"older generation":  change(func(k *margitv1.SignerKeys) { k.Generation = 1 }),
		"no generation": func() []byte {
			keys := proto.CloneOf(good)
			keys.Generation = 0
			return sign(t, keys)
		}(),
		"no writer token":   change(func(k *margitv1.SignerKeys) { k.WriterToken = nil }),
		"no algorithm":      change(func(k *margitv1.SignerKeys) { k.Keys[0].Algorithm = "" }),
		"short fingerprint": change(func(k *margitv1.SignerKeys) { k.Keys[0].Fingerprint = []byte("a") }),
		"no owner":          change(func(k *margitv1.SignerKeys) { k.Keys[0].AccountId = "" }),
		"no event":          change(func(k *margitv1.SignerKeys) { k.Keys[0].EventId = "" }),
		"two owners": change(func(k *margitv1.SignerKeys) {
			second := proto.CloneOf(k.GetKeys()[0])
			second.AccountId = bob
			k.Keys = append(k.Keys, second)
		}),
		"too large": make([]byte, 8<<20+1),
	} {
		overwrite(t, st, b)
		if _, err := r.ByAccount(t.Context(), alice); !errors.Is(err, signerkeys.ErrUnavailable) || !errors.Is(err, signerkeys.ErrCorrupt) && name != "untrusted signer" && name != "empty" {
			t.Errorf("%s: read: %v", name, err)
		}
		for what, call := range map[string]func() error{
			"add":    func() error { _, _, err := r.Add(t.Context(), actor, alice, key(2), ""); return err },
			"remove": func() error { _, _, err := r.Remove(t.Context(), actor, key(1).Fingerprint, owner); return err },
			"sign":   func() error { return r.Sign(t.Context(), actor) },
			"init":   func() error { return r.Initialize(t.Context(), actor) },
		} {
			if err := call(); err == nil || (what != "init" && !errors.Is(err, signerkeys.ErrUnavailable)) {
				t.Errorf("%s: %s: %v", name, what, err)
			}
		}
		if !bytes.Equal(object(t, st), b) {
			t.Fatalf("%s: the object was replaced", name)
		}
	}
	if n := len(events(t, st)); n != 2 {
		t.Errorf("%d events, want the two from before", n)
	}

	missing := signerkeys.New(options(t, fake.New(nil)))
	if _, _, err := missing.Add(t.Context(), actor, alice, key(1), ""); !errors.Is(err, signerkeys.ErrUnavailable) || !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing object: %v", err)
	}
}

// A stolen signing key that the operator has revoked makes no object that counts,
// even if an endorsement lists it.
func TestRevokedSigner(t *testing.T) {
	r, st := newKeys(t)
	add(t, r, alice, 1)
	ks := fake.New(nil)
	fresh := signingtest.NewSigner(t)
	var trusted, revoked []string
	for s, ids := range map[*signing.Signer]*[]string{signingtest.Signer(): &revoked, fresh: &trusted} {
		if _, err := signing.Publish(t.Context(), ks, s.PublicKeys()); err != nil {
			t.Fatal(err)
		}
		for _, k := range s.PublicKeys() {
			*ids = append(*ids, signing.KeyID(k))
		}
	}
	o := options(t, st)
	o.Signer, o.Verifier = fresh, signing.NewVerifier(ks, trusted, revoked)
	if _, err := signerkeys.New(o).ByAccount(t.Context(), alice); !errors.Is(err, signerkeys.ErrUnavailable) {
		t.Errorf("signed by a revoked key: %v, want ErrUnavailable", err)
	}

	// A copy with a known digest is trusted anyway.
	backup := object(t, st)
	if _, err := signerkeys.New(o).Restore(t.Context(), actor, backup, sha256.Sum256(backup), nil); err != nil {
		t.Fatal(err)
	}
	if got, err := signerkeys.New(o).ByAccount(t.Context(), alice); err != nil || len(got) != 1 {
		t.Errorf("after the restore: %v, %v", got, err)
	}
}

func TestLostReplies(t *testing.T) {
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		fault   fake.Fault
		times   int
		want    error
		changed bool // the object holds the key afterwards
	}{
		"reply lost":             {fake.DropResponse(), 1, nil, true},
		"write lost":             {fake.Fail(objectstore.ErrUnknownOutcome), 1, nil, true},
		"proxy sent it twice":    {fake.FailAfter(objectstore.ErrPreconditionFailed), 1, nil, true},
		"another write won":      {fake.Fail(objectstore.ErrPreconditionFailed), 1, nil, true},
		"refused for good":       {fake.Fail(refused), 1, refused, false},
		"reply lost, twice over": {fake.FailAfter(objectstore.ErrUnknownOutcome), 2, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			r, st := newKeys(t)
			st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Cond: fake.CondIfMatch, Times: tc.times, Fault: tc.fault})
			_, added, err := r.Add(t.Context(), actor, alice, key(1), "")
			if !errors.Is(err, tc.want) || added != tc.changed {
				t.Errorf("got %v, %v, want %v, %v", added, err, tc.changed, tc.want)
			}
			if got := len(parse(t, object(t, st)).GetKeys()) == 1; got != tc.changed {
				t.Errorf("the object holds the key: %v, want %v", got, tc.changed)
			}
		})
	}

	// The write landed and nothing can be read afterwards, so the caller must not
	// hear that it failed.
	r, st := newKeys(t)
	st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.DropResponse()})
	st.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Skip: 1, Fault: fake.Fail(refused)})
	if _, _, err := r.Add(t.Context(), actor, alice, key(1), ""); !errors.Is(err, signerkeys.ErrUnknownOutcome) {
		t.Errorf("no read after a lost reply: %v, want ErrUnknownOutcome", err)
	}

	// A second attempt that fails for good says nothing about the first.
	r, st = newKeys(t)
	st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Cond: fake.CondIfMatch, Times: 1, Fault: fake.Fail(refused)})
	if _, _, err := r.Add(t.Context(), actor, alice, key(1), ""); !errors.Is(err, signerkeys.ErrUnknownOutcome) || !errors.Is(err, refused) {
		t.Errorf("refused after an unknown outcome: %v, want ErrUnknownOutcome", err)
	}

	// Without its event a change isn't made.
	r, st = newKeys(t)
	before := object(t, st)
	st.Add(fake.Rule{Op: fake.OpPut, Key: audit.Prefix + "*", Fault: fake.Fail(refused)})
	st.Add(fake.Rule{Op: fake.OpPut, Key: audit.Prefix + "*/*", Fault: fake.Fail(refused)})
	if _, _, err := r.Add(t.Context(), actor, alice, key(1), ""); !errors.Is(err, refused) || errors.Is(err, signerkeys.ErrUnknownOutcome) {
		t.Errorf("no audit log: %v", err)
	}
	if !bytes.Equal(object(t, st), before) {
		t.Error("the object changed without an event")
	}
}

// overtaken runs next once, right after the first conditional write of the object
// lands, and loses the reply of that write.
type overtaken struct {
	*fake.Store
	once sync.Once
	next func()
}

func (o *overtaken) Put(ctx context.Context, k string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := o.Store.Put(ctx, k, body, size, cond)
	if k == signerkeys.Key && err == nil {
		o.once.Do(func() {
			o.next()
			err = objectstore.ErrUnknownOutcome
		})
	}
	return v, err
}

// Another pod writes between a lost reply and the read that looks for it.
func TestOvertakenWrite(t *testing.T) {
	r, st := newKeys(t)
	o := options(t, st)
	o.Store = &overtaken{Store: st, next: func() { add(t, r, bob, 2) }}
	if _, added, err := signerkeys.New(o).Add(t.Context(), actor, alice, key(1), "mine"); err != nil || !added {
		t.Fatalf("got %v, %v", added, err)
	}
	if keys := parse(t, object(t, st)); len(keys.GetKeys()) != 2 || keys.GetGeneration() != 3 {
		t.Errorf("%d keys at generation %d, want one write each", len(keys.GetKeys()), keys.GetGeneration())
	}

	// The other pod removes the very key that was added, and it stays removed.
	r, st = newKeys(t)
	o = options(t, st)
	o.Store = &overtaken{Store: st, next: func() {
		if _, _, err := r.Remove(t.Context(), actor, key(1).Fingerprint, admin); err != nil {
			t.Error(err)
		}
	}}
	k, _, err := signerkeys.New(o).Add(t.Context(), actor, alice, key(1), "")
	if err != nil || k.GetRemovedAt() == nil {
		t.Errorf("add: got %v, %v, want the removed key", k, err)
	}
	if k := parse(t, object(t, st)).GetKeys()[0]; k.GetRemovedAt() == nil {
		t.Error("the retried add undid a later removal")
	}
}

// TestOvertakenRemove has the owner add the key again before the removal lands.
func TestOvertakenRemove(t *testing.T) {
	r, st := newKeys(t)
	add(t, r, alice, 1)
	o := options(t, st)
	o.Store = &overtaken{Store: st, next: func() {
		if _, _, err := r.Remove(t.Context(), actor, key(1).Fingerprint, owner); err != nil {
			t.Error(err)
		}
		add(t, r, alice, 1)
	}}
	if k, _, err := signerkeys.New(o).Remove(t.Context(), actor, key(1).Fingerprint, admin); !errors.Is(err, signerkeys.ErrUnknownOutcome) {
		t.Errorf("got %v, %v, want ErrUnknownOutcome, because the key is active", k, err)
	}
}

// TestRemovedByAdmin frees an account that a thief filled with removed keys.
func TestRemovedByAdmin(t *testing.T) {
	r, st := newKeys(t)
	keys := parse(t, object(t, st))
	for n := range 200 {
		f := key(n).Fingerprint
		keys.Keys = append(keys.Keys, &margitv1.SignerKey{Fingerprint: f[:], Algorithm: "ssh-ed25519", AccountId: alice, EventId: directory, RemovedAt: timestamppb.Now()})
	}
	overwrite(t, st, sign(t, keys))
	if _, _, err := r.Add(t.Context(), actor, alice, key(200), ""); !errors.Is(err, signerkeys.ErrLimit) {
		t.Fatalf("add to a full account: %v, want ErrLimit", err)
	}
	for i, want := range []bool{true, false} {
		if k, changed, err := r.Remove(t.Context(), actor, key(1).Fingerprint, admin); err != nil || changed != want || !k.GetRemovedByAdmin() {
			t.Fatalf("removal %d by an admin: got %v, %v, %v", i, k, changed, err)
		}
	}
	add(t, r, alice, 200)
}

func TestTwoPods(t *testing.T) {
	a, st := newKeys(t)
	b := signerkeys.New(options(t, st))
	const each = 5
	var wg sync.WaitGroup
	for i, r := range []*signerkeys.Repository{a, b} {
		wg.Go(func() {
			for n := range each {
				k := key(i*100 + n)
				if _, added, err := r.Add(t.Context(), actor, alice, k, ""); err != nil || !added {
					t.Errorf("pod %d: add: %v, %v", i, added, err)
				}
				if n%2 == 0 {
					continue
				}
				if _, removed, err := r.Remove(t.Context(), actor, k.Fingerprint, owner); err != nil || !removed {
					t.Errorf("pod %d: remove: %v, %v", i, removed, err)
				}
			}
		})
	}
	wg.Wait()
	keys := parse(t, object(t, st))
	active := 0
	for _, k := range keys.GetKeys() {
		if k.GetRemovedAt() == nil {
			active++
		}
	}
	if len(keys.GetKeys()) != 2*each || active != 6 || keys.GetGeneration() != 1+10+4 {
		t.Errorf("%d keys, %d active, generation %d, want 10, 6 and 15", len(keys.GetKeys()), active, keys.GetGeneration())
	}
}

// A change by this version keeps what a later one wrote.
func TestKeepsUnknownFields(t *testing.T) {
	r, st := newKeys(t)
	add(t, r, alice, 1)
	keys := parse(t, object(t, st))
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 1000, protowire.VarintType), 7)
	keys.ProtoReflect().SetUnknown(unknown)
	keys.GetKeys()[0].ProtoReflect().SetUnknown(unknown)
	overwrite(t, st, sign(t, keys))
	add(t, r, alice, 2)
	keys = parse(t, object(t, st))
	if !bytes.Equal(keys.ProtoReflect().GetUnknown(), unknown) || !bytes.Equal(keys.GetKeys()[0].ProtoReflect().GetUnknown(), unknown) {
		t.Error("the change dropped an unknown field")
	}
}

func TestInitializeAndSign(t *testing.T) {
	r, st := newKeys(t)
	before := object(t, st)
	if err := r.Initialize(t.Context(), actor); !errors.Is(err, signerkeys.ErrExists) {
		t.Errorf("second init: %v, want ErrExists", err)
	}
	if !bytes.Equal(object(t, st), before) {
		t.Error("the second init wrote the object")
	}
	add(t, r, alice, 1)
	if err := r.Sign(t.Context(), actor); err != nil {
		t.Fatal(err)
	}
	keys := parse(t, object(t, st))
	if es := events(t, st); keys.GetGeneration() != 3 || len(keys.GetKeys()) != 1 || es[len(es)-1].GetSignerKeysSigned().GetGeneration() != 3 {
		t.Errorf("after signing again: %v", keys)
	}

	// The reply of the create gets lost.
	st = fake.New(nil)
	st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Times: 1, Fault: fake.DropResponse()})
	if err := signerkeys.New(options(t, st)).Initialize(t.Context(), actor); err != nil {
		t.Errorf("init with a lost reply: %v", err)
	}
	st = fake.New(nil)
	down := errors.New("down")
	st.Add(fake.Rule{Op: fake.OpGet, Key: signerkeys.Key, Fault: fake.Fail(down)})
	if err := signerkeys.New(options(t, st)).Initialize(t.Context(), actor); !errors.Is(err, down) {
		t.Errorf("init without a read: %v", err)
	}
}

func TestRestore(t *testing.T) {
	r, st := newKeys(t)
	add(t, r, alice, 1)
	add(t, r, alice, 2)
	backup := object(t, st)
	sum := sha256.Sum256(backup)
	if _, _, err := r.Remove(t.Context(), actor, key(2).Fingerprint, owner); err != nil {
		t.Fatal(err)
	}
	add(t, r, bob, 3)
	highest := parse(t, backup)
	highest.Generation = 1<<64 - 1
	highest.Keys = nil

	for name, live := range map[string][]byte{"lost": nil, "forged": sign(t, highest), "garbage": []byte("x")} {
		t.Run(name, func(t *testing.T) {
			st := fake.New(nil)
			if live != nil {
				overwrite(t, st, live)
			}
			if name == "forged" {
				st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Times: 1, Fault: fake.DropResponse()})
			}
			missing, err := signerkeys.New(options(t, st)).Restore(t.Context(), actor, backup, sum, []sshsig.Fingerprint{key(2).Fingerprint, key(9).Fingerprint})
			if err != nil || !slices.Equal(missing, []sshsig.Fingerprint{key(9).Fingerprint}) {
				t.Fatalf("got %v, %v", missing, err)
			}

			// A pod that starts afterwards accepts it.
			pod := signerkeys.New(options(t, st))
			keys, err := pod.ByAccount(t.Context(), alice)
			if err != nil || len(keys) != 2 || keys[0].GetRemovedAt() != nil || keys[1].GetRemovedAt() == nil || !keys[1].GetRemovedByAdmin() {
				t.Fatalf("alice's keys: %v, %v", keys, err)
			}
			es := events(t, st)
			e := es[len(es)-1]
			if got := parse(t, object(t, st)).GetGeneration(); got != 4 || e.GetSignerKeysRestored().GetGeneration() != 4 || !bytes.Equal(e.GetSignerKeysRestored().GetCopySha256(), sum[:]) || len(e.GetSignerKeysRestored().GetRemovedFingerprints()) != 2 {
				t.Errorf("generation %d, event %v", got, e)
			}
			if keys[1].GetEventId() != e.GetId() {
				t.Error("the marked key doesn't name the restore")
			}
		})
	}

	before := object(t, st)
	if _, err := r.Restore(t.Context(), actor, backup, [32]byte{}, nil); !errors.Is(err, signerkeys.ErrCorrupt) {
		t.Errorf("wrong digest: %v, want ErrCorrupt", err)
	}
	foreign := parse(t, backup)
	foreign.DirectoryId = bob
	b := sign(t, foreign)
	if _, err := r.Restore(t.Context(), actor, b, sha256.Sum256(b), nil); !errors.Is(err, signerkeys.ErrCorrupt) {
		t.Errorf("copy of another directory: %v, want ErrCorrupt", err)
	}
	st.Add(fake.Rule{Op: fake.OpPut, Key: signerkeys.Key, Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)})
	if _, err := r.Restore(t.Context(), actor, backup, sum, nil); !errors.Is(err, signerkeys.ErrUnknownOutcome) {
		t.Errorf("a write that lost: %v, want ErrUnknownOutcome", err)
	}
	if !bytes.Equal(object(t, st), before) {
		t.Error("a refused restore wrote the object")
	}
}

// FuzzLoad checks that no object makes a pod panic, or accept a key with no owner.
func FuzzLoad(f *testing.F) {
	st := fake.New(nil)
	r := signerkeys.New(options(f, st))
	keys := &margitv1.SignerKeys{SchemaVersion: 1, WriterToken: make([]byte, 16), DirectoryId: directory, Generation: 1}
	f.Add(mustMarshal(f, keys))
	fp := key(1).Fingerprint
	keys.Keys = []*margitv1.SignerKey{{Fingerprint: fp[:], Algorithm: "ssh-ed25519", AccountId: alice, EventId: bob}}
	f.Add(mustMarshal(f, keys))
	f.Add([]byte("\xff"))
	f.Fuzz(func(t *testing.T, kb []byte) {
		sigs, err := signingtest.Signer().Sign(signerkeys.Message(kb))
		if err != nil {
			t.Fatal(err)
		}
		overwrite(t, st, mustMarshal(t, &margitv1.SignedSignerKeys{SignerKeys: kb, Signatures: sigs}))
		if got, err := r.ByAccount(t.Context(), ""); err == nil && len(got) > 0 {
			t.Errorf("%d keys without an owner", len(got))
		}
	})
}

func mustMarshal(tb testing.TB, m proto.Message) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}
