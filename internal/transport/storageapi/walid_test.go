package storageapi_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/forge/projector"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const walPath = "/-/api/v1/repos/acme/app/wal"

// restart returns e's bucket behind a new pod that verifies with v and signs with
// s.
func restart(t *testing.T, e *walEnv, v *signing.Verifier, s *signing.Signer) *walEnv {
	t.Helper()
	next := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.Store, c.Verifier, c.Guard = e.s, v, wal.NewGuard(e.s, v)
	})
	next.s, next.w = e.s, wal.NewWriter(e.s, wal.NewGuard(e.s, v), s, time.Now)
	return &walEnv{env: next, id: e.id}
}

// entryIDs reads the log from head down to 1 on both routes and returns the ID of
// each entry by its seq. Both routes must give the same entry, with e's repository
// ID, and no two entries may share an ID.
func (e *walEnv) entryIDs(t *testing.T, head uint64) map[uint64]string {
	t.Helper()
	ids, seen := map[uint64]string{}, map[string]bool{}
	want := head
	for path := walPath + "?limit=3"; path != ""; {
		r := e.do("GET", path, "appreader", "")
		var list storageapiv1.WALEntryList
		r.decode(t, http.StatusOK, &list)
		for _, en := range list.Entries {
			if en.Seq != want {
				t.Fatalf("seq %d where %d belongs", en.Seq, want)
			}
			var one storageapiv1.WALEntry
			e.do("GET", fmt.Sprintf("%s/%d", walPath, en.Seq), "appreader", "").decode(t, http.StatusOK, &one)
			if !reflect.DeepEqual(one, en) {
				t.Errorf("entry %d: list has %+v, single has %+v", en.Seq, en, one)
			}
			if en.RepositoryId != e.id || !strings.HasPrefix(en.EntryId, "v1:") || seen[en.EntryId] {
				t.Errorf("entry %d has repository ID %q and entry ID %q, want %q and a new v1 ID", en.Seq, en.RepositoryId, en.EntryId, e.id)
			}
			ids[en.Seq], seen[en.EntryId] = en.EntryId, true
			want--
		}
		path = nextLink(t, r)
	}
	if want != 0 {
		t.Fatalf("the log ends above entry %d", want)
	}
	return ids
}

// setVisibility commits the next entry.
func (e *walEnv) setVisibility(t *testing.T, v margitv1.Visibility) {
	t.Helper()
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.id, read(t, e.env, e.id), v); err != nil {
		t.Fatal(err)
	}
}

// An entry keeps its ID when compaction moves it into a checkpoint, when the
// signing keys rotate, and when its key is revoked and it is endorsed.
func TestWALEntryIDStable(t *testing.T) {
	e := newWALEnv(t)
	want := e.entryIDs(t, 6)
	check := func(name string, got map[uint64]string) {
		t.Helper()
		if !maps.Equal(got, want) {
			t.Errorf("%s: IDs %v, want %v", name, got, want)
		}
	}

	if _, err := compact.New(e.s, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), e.id, 6, true); err != nil {
		t.Fatal(err)
	}
	if n := len(read(t, e.env, e.id).Manifest.GetEntries()); n != 0 {
		t.Fatalf("the manifest still lists %d entries", n)
	}
	check("compaction", e.entryIDs(t, 6))

	old, cur := signingtest.Signer(), signingtest.NewSigner(t)
	ks := fake.New(nil)
	keyIDs := func(s *signing.Signer) []string {
		if _, err := signing.Publish(t.Context(), ks, s.PublicKeys()); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, 2)
		for _, k := range s.PublicKeys() {
			ids = append(ids, signing.KeyID(k))
		}
		return ids
	}
	oldIDs, curIDs := keyIDs(old), keyIDs(cur)
	e = restart(t, e, signing.NewVerifier(ks, slices.Concat(oldIDs, curIDs), nil), cur)
	check("rotation", e.entryIDs(t, 6))
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
	got := e.entryIDs(t, 7)
	want[7] = got[7]
	check("an entry by the new keys", got)

	// The old keys are revoked, so their entries need an endorsement.
	e = restart(t, e, signing.NewVerifier(ks, curIDs, oldIDs), cur)
	if r := e.do("GET", walPath+"/6", "appreader", ""); r.status != http.StatusInternalServerError {
		t.Fatalf("an entry by a revoked key: status %d, want 500", r.status)
	}
	var digests [][]byte
	for o, err := range e.s.List(t.Context(), "repos/"+e.id+"/wal/", "") {
		if err != nil {
			t.Fatal(err)
		}
		digests = append(digests, signing.Digest(wal.Message(stored(t, e, o.Key).GetEntry())))
	}
	for _, id := range oldIDs {
		b, err := signing.Endorse(cur, id, e.id, digests)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ks.Put(t.Context(), signing.EndorsementKey(id, e.id), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
	}
	e = restart(t, e, signing.NewVerifier(ks, curIDs, oldIDs), cur)
	check("endorsed revocation", e.entryIDs(t, 7))
}

// stored returns the signed entry at key.
func stored(t *testing.T, e *walEnv, key string) *margitv1.SignedEntry {
	t.Helper()
	o, err := e.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	var b bytes.Buffer
	if _, err := b.ReadFrom(o.Body); err != nil {
		t.Fatal(err)
	}
	se := &margitv1.SignedEntry{}
	if err := proto.Unmarshal(b.Bytes(), se); err != nil {
		t.Fatal(err)
	}
	return se
}

// Every change to the signatures of an entry gives it another ID, also a change
// that verification skips, and a reader still gets past the entry. No answer holds
// a signature, and neither does the log when one is wrong.
func TestWALEntryIDSignatures(t *testing.T) {
	var log lockedBuffer
	e := walOn(t, newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) }))
	v := &verifyEnv{walEnv: e}
	before := e.entryIDs(t, 6)
	base := proto.CloneOf(read(t, e.env, e.id).Manifest)

	base.Seq = 8
	above := v.putEntry(t, &margitv1.Entry{
		Seq: 8, StateSha384: stateHash(t, base),
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"}},
	})
	payload, err := proto.Marshal(&margitv1.Entry{
		Seq: 7, RepoId: e.id, StateSha384: stateHash(t, base),
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sigs, err := signingtest.Signer().Sign(wal.Message(payload))
	if err != nil {
		t.Fatal(err)
	}

	commit := func(sigs []*margitv1.Signature) {
		t.Helper()
		b, err := proto.Marshal(&margitv1.SignedEntry{Entry: payload, Signatures: sigs})
		if err != nil {
			t.Fatal(err)
		}
		key := fmt.Sprintf("repos/%s/wal/%020d-%s", e.id, 7, ulid.New(time.Now()))
		if _, err := e.s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
			t.Fatal(err)
		}
		sum := sha512.Sum384(b)
		m := proto.CloneOf(base)
		m.Entries = append(m.GetEntries(), &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}, above)
		v.putManifest(t, m)
	}

	const skipped = "a signature that verification skips"
	unknownKey := strings.Repeat("0", 96)
	seen := map[string]string{}
	for name, sigs := range map[string][]*margitv1.Signature{
		"as signed":         sigs,
		"reordered":         {sigs[1], sigs[0]},
		"unknown algorithm": {sigs[0], sigs[1], {Algorithm: "SLH-DSA", KeyId: sigs[0].GetKeyId(), Value: []byte(skipped)}},
		"untrusted key":     {{Algorithm: signing.MLDSA87, KeyId: unknownKey, Value: []byte(skipped)}, sigs[0], sigs[1]},
	} {
		commit(sigs)
		ids := e.entryIDs(t, 8)
		if other, ok := seen[ids[7]]; ok {
			t.Errorf("%s: same ID as %s", name, other)
		}
		seen[ids[7]] = name
		for seq, id := range before {
			if ids[seq] != id {
				t.Errorf("%s: entry %d has ID %s, want %s", name, seq, ids[seq], id)
			}
		}

		var one storageapiv1.WALEntry
		r := e.do("GET", walPath+"/7", "appreader", "")
		r.decode(t, http.StatusOK, &one)
		if len(one.KeyIds) != len(sigs) {
			t.Errorf("%s: key IDs %v, want %d", name, one.KeyIds, len(sigs))
		}
		for _, s := range sigs {
			if v := s.GetValue(); bytes.Contains(r.body, v) || bytes.Contains(r.body, []byte(base64.StdEncoding.EncodeToString(v))) {
				t.Errorf("%s: the answer holds a signature: %s", name, r.body)
			}
		}
	}

	const wrong = "a wrong signature by a trusted key"
	commit([]*margitv1.Signature{{Algorithm: sigs[0].GetAlgorithm(), KeyId: sigs[0].GetKeyId(), Value: []byte(wrong)}, sigs[1]})
	r := e.do("GET", walPath+"/7", "appreader", "")
	if r.status != http.StatusInternalServerError || !strings.Contains(log.String(), sigs[0].GetKeyId()) {
		t.Fatalf("wrong signature: status %d and log %q, want 500 and the key ID", r.status, log.String())
	}
	for _, form := range []string{wrong, base64.StdEncoding.EncodeToString([]byte(wrong)), hex.EncodeToString([]byte(wrong))} {
		if strings.Contains(log.String(), form) || strings.Contains(string(r.body), form) {
			t.Errorf("the log or the answer holds a signature: %s %s", log.String(), r.body)
		}
	}
}

// The answers that a projector compares with its cursor after a restore, one for
// each row of the table in docs/adr/0115-wal-entry-id.md that depends on storage.
func TestWALEntryIDRestore(t *testing.T) {
	e := newWALEnv(t)
	restored := read(t, e.env, e.id)
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
	before := e.entryIDs(t, 7)

	b, err := manifest.Encode(e.id, restored.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	(&verifyEnv{walEnv: e}).overwrite(t, manifest.Key(e.id), b)
	e = restart(t, e, signingtest.Verifier(t, fake.New(nil)), signingtest.Signer())

	// A rewind: the entry at the cursor is gone and the head is below it.
	head := func(path string) storageapiv1.WALEntry {
		t.Helper()
		var list storageapiv1.WALEntryList
		e.do("GET", path+"?limit=1", "reader", "").decode(t, http.StatusOK, &list)
		if len(list.Entries) != 1 {
			t.Fatalf("%d entries, want 1", len(list.Entries))
		}
		return list.Entries[0]
	}
	if r := e.do("GET", walPath+"/7", "appreader", ""); r.status != http.StatusNotFound {
		t.Errorf("the entry at the cursor: status %d, want 404", r.status)
	}
	if h := head(walPath); h.Seq != 6 || h.RepositoryId != e.id || h.EntryId != before[6] {
		t.Errorf("head = %+v, want entry 6 of %s with ID %s", h, e.id, before[6])
	}

	// The same change again is another entry at the same seq. Entries below it stay.
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
	after := e.entryIDs(t, 7)
	if after[7] == before[7] {
		t.Errorf("entry 7 still has ID %s", after[7])
	}
	delete(before, 7)
	delete(after, 7)
	if !maps.Equal(after, before) {
		t.Errorf("IDs %v, want %v", after, before)
	}

	// A missing repository gives 404 on both routes, and another repository its own ID.
	const missing = "/-/api/v1/repos/acme/ghost/wal"
	for _, path := range []string{missing + "/7", missing + "?limit=1"} {
		if r := e.do("GET", path, "reader", ""); r.status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, r.status)
		}
	}
	other := e.repo("acme", "other", false)
	if h := head("/-/api/v1/repos/acme/other/wal"); h.RepositoryId != other || other == e.id {
		t.Errorf("another repository: head = %+v, want repository ID %s", h, other)
	}
}

// The forge's check of a cursor gives the right result with the answers of the real
// routes, before and after a restore.
func TestProjectorCursorRestore(t *testing.T) {
	e := newWALEnv(t)
	restored := read(t, e.env, e.id)
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
	storage := func() *client.Client {
		return client.New(e.srv.URL, func(context.Context) (string, error) { return "reader", nil }, e.srv.Client())
	}
	cursor, err := storage().GetWALHead(t.Context(), "acme", "app")
	if err != nil || cursor.Seq != 7 || cursor.RepositoryID != e.id {
		t.Fatalf("head = %+v, %v, want entry 7 of %s", cursor, err, e.id)
	}
	check := func(name, repo string, want projector.Status) {
		t.Helper()
		got, err := projector.CheckCursor(t.Context(), storage(), "acme", repo, *cursor)
		if got != want || (err != nil) != (want == projector.Undecided) {
			t.Errorf("%s: got %d, %v, want %d", name, got, err, want)
		}
	}
	check("no restore", "app", projector.Continue)
	check("missing repository", "ghost", projector.Undecided)
	e.repo("acme", "other", false)
	check("another repository", "other", projector.Undecided)

	b, err := manifest.Encode(e.id, restored.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	(&verifyEnv{walEnv: e}).overwrite(t, manifest.Key(e.id), b)
	e = restart(t, e, signingtest.Verifier(t, fake.New(nil)), signingtest.Signer())
	check("restored", "app", projector.Rewind)

	// The same change again is another entry at the cursor's seq.
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PRIVATE)
	check("same seq after the restore", "app", projector.Mismatch)
	e.setVisibility(t, margitv1.Visibility_VISIBILITY_PUBLIC)
	check("newer entries after the restore", "app", projector.Mismatch)
}

// The list straddles both checkpoints. The head comes from the single-entry
// route because a list cursor cannot be greater than the head.
func TestProjectorWALWindow(t *testing.T) {
	e := newWALEnv(t)
	storage := client.New(e.srv.URL, func(context.Context) (string, error) { return "reader", nil }, e.srv.Client())
	changes, err := storage.GetWALWindow(t.Context(), "acme", "app", client.WALWindow{RepositoryID: e.id, End: 5, Limit: 5})
	if err != nil || len(changes) != 5 {
		t.Fatalf("got %d entries, %v", len(changes), err)
	}
	for i, change := range changes {
		if change.Seq != uint64(i+1) || change.RepositoryID != e.id || !change.Valid() {
			t.Fatalf("entry %d: %+v", i+1, change)
		}
		if change.Seq != 3 && len(change.Updates) != 0 {
			t.Errorf("unexpected ref updates at %d", change.Seq)
		}
	}
	u := changes[2].Updates
	if len(u) != 2 || string(u[0].RefRaw) != "refs/heads/main" || string(u[1].RefRaw) != "refs/heads/x\xff" {
		t.Errorf("ref updates: %+v", u)
	}
	head, err := storage.GetWALHead(t.Context(), "acme", "app")
	if err != nil {
		t.Fatal(err)
	}
	last, err := storage.GetWALWindow(t.Context(), "acme", "app", client.WALWindow{RepositoryID: e.id, End: 6, Limit: 1})
	if err != nil || len(last) != 1 || last[0].WALPosition != *head {
		t.Errorf("last entry: %+v, %v, want %+v", last, err, head)
	}
}

func TestProjectorReplay(t *testing.T) {
	e := newWALEnv(t)
	storage := client.New(e.srv.URL, func(context.Context) (string, error) { return "reader", nil }, e.srv.Client())
	head, err := storage.GetWALHead(t.Context(), "acme", "app")
	if err != nil {
		t.Fatal(err)
	}
	replay := projector.Replay{RepositoryID: e.id, Target: *head}
	for _, want := range []int{5, 1, 0} {
		batch, status, err := replay.Next(t.Context(), storage, "acme", "app")
		if status != projector.Continue || err != nil || len(batch) != want {
			t.Fatalf("got %d, %v, %v, want %d", len(batch), status, err, want)
		}
		for _, change := range batch {
			if change.Seq != replay.Cursor.Seq+1 {
				t.Fatalf("gap after %d", replay.Cursor.Seq)
			}
			replay.Cursor = change.WALPosition
		}
	}
	if replay.Cursor != *head {
		t.Fatalf("stopped at %+v, want %+v", replay.Cursor, *head)
	}
}
