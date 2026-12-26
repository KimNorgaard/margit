package storageapi_test

import (
	"bytes"
	"crypto/sha512"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
)

// walEnv is acme/app, public, with six entries: entries 1 and 2 in the first
// checkpoint, 3 and 4 in the second, and 5 and 6 in the manifest.
type walEnv struct {
	*env
	id string
}

func newWALEnv(t *testing.T) *walEnv {
	t.Helper()
	return walOn(t, newEnv(t, builtin.New()))
}

// walOn builds the repository of newWALEnv in e.
func walOn(t *testing.T, e *env) *walEnv {
	t.Helper()
	e.org("acme")
	id := e.repo("acme", "app", true) // 1 create, 2 visibility
	c := compact.New(e.s, gitexectest.Runner(), t.TempDir(), time.Now)
	if _, err := c.Compact(t.Context(), id, 2, true); err != nil {
		t.Fatal(err)
	}
	pushRefs(t, e, id, "refs/heads/main", "refs/heads/x\xff") // 3
	snap := read(t, e, id)
	actor := wal.Actor{Subject: "serviceaccount:ci", TokenID: "01JF0000000000000000000009", RequestID: "01JF000000000000000000000R"}
	if _, err := e.w.SetDefaultBranch(t.Context(), actor, id, snap, []byte("refs/heads/x\xff")); err != nil { // 4
		t.Fatal(err)
	}
	if _, err := c.Compact(t.Context(), id, 4, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, id, read(t, e, id), margitv1.Visibility_VISIBILITY_PRIVATE); err != nil { // 5
		t.Fatal(err)
	}
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, id, read(t, e, id), margitv1.Visibility_VISIBILITY_PUBLIC); err != nil { // 6
		t.Fatal(err)
	}
	snap = read(t, e, id)
	if n := len(snap.Manifest.GetEntries()); n != 2 || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest holds %d entries and checkpoint %v, want 2 and one", n, snap.Manifest.GetCheckpoint())
	}
	return &walEnv{env: e, id: id}
}

func read(t *testing.T, e *env, id string) manifest.Snapshot {
	t.Helper()
	snap, err := manifest.Read(t.Context(), e.s, id)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestListWAL(t *testing.T) {
	e := newWALEnv(t)
	var got []storageapiv1.WALEntry
	var sizes []int
	path := "/-/api/v1/repos/acme/app/wal?limit=2"
	for path != "" {
		if len(sizes) == 4 {
			t.Fatal("too many pages")
		}
		r := e.do("GET", path, "appreader", "")
		var list storageapiv1.WALEntryList
		r.decode(t, http.StatusOK, &list)
		got = append(got, list.Entries...)
		sizes = append(sizes, len(list.Entries))
		path = nextLink(t, r)
	}
	seqs := make([]uint64, 0, len(got))
	for _, en := range got {
		seqs = append(seqs, en.Seq)
	}
	if !slices.Equal(seqs, []uint64{6, 5, 4, 3, 2, 1}) || !slices.Equal(sizes, []int{2, 2, 2}) {
		t.Fatalf("seqs %v in pages %v, want 6 to 1 in pages of 2", seqs, sizes)
	}

	if b := got[5].CreateRepository; b.Org != "acme" || b.Name != "app" || b.DefaultBranch != "refs/heads/main" {
		t.Errorf("entry 1 = %v", got[5])
	}
	if b := got[4].SetVisibility; b.Old != "private" || b.New != "public" {
		t.Errorf("entry 2 = %v", got[4])
	}
	u := got[3].Push.Updates
	if len(u) != 2 || u[1].Ref != "refs/heads/x�" || string(u[1].RefRaw) != "refs/heads/x\xff" || u[1].OldOid != "" || u[1].NewOid != strings.Repeat("b", 40) {
		t.Errorf("entry 3 = %v", got[3])
	}
	en := got[2]
	if b := en.SetDefaultBranch; b.Old != "refs/heads/main" || b.New != "refs/heads/x�" ||
		en.Actor != "serviceaccount:ci" || en.ActorTokenId != "01JF0000000000000000000009" || en.RequestId != "01JF000000000000000000000R" {
		t.Errorf("entry 4 = %v", en)
	}
	for _, en := range got {
		if len(en.KeyIds) != 2 || en.Time == nil || apiTime(t, en.Time).IsZero() {
			t.Errorf("entry %d has keys %v and time %v", en.Seq, en.KeyIds, en.Time)
		}
	}

	var one storageapiv1.WALEntry
	e.do("GET", "/-/api/v1/repos/acme/app/wal/3", "appreader", "").decode(t, http.StatusOK, &one)
	if one.Seq != 3 || one.Push == nil {
		t.Errorf("entry 3 = %v", &one)
	}
}

func TestWALRefused(t *testing.T) {
	e := newWALEnv(t)
	for path, want := range map[string]int{
		"/wal/0":        http.StatusNotFound,
		"/wal/7":        http.StatusNotFound,
		"/wal/x":        http.StatusNotFound,
		"/wal?cursor=0": http.StatusUnprocessableEntity,
		"/wal?cursor=7": http.StatusUnprocessableEntity,
		"/wal?cursor=x": http.StatusUnprocessableEntity,
		"/wal?limit=0":  http.StatusUnprocessableEntity,
		"/wal?cursor=1": http.StatusOK,
		"/wal?cursor=4": http.StatusOK,
	} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != want {
			t.Errorf("%s: status %d, want %d: %s", path, r.status, want, r.body)
		}
	}
	// The repository is public, but entries name who acted.
	for _, path := range []string{"/wal", "/wal/1", "/wal/99"} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "", ""); r.status != http.StatusUnauthorized {
			t.Errorf("anonymous %s: status %d, want 401", path, r.status)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/ghost/wal", "", ""); r.status != http.StatusUnauthorized {
		t.Errorf("anonymous on a missing repository: status %d, want 401", r.status)
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app/wal", "other", ""); r.status != http.StatusOK {
		// other may read a public repository like anyone signed in.
		t.Errorf("other: status %d, want 200", r.status)
	}
	e.repo("acme", "secret", false)
	for _, path := range []string{"/wal", "/wal/1"} {
		if r := e.do("GET", "/-/api/v1/repos/acme/secret"+path, "other", ""); r.status != http.StatusForbidden {
			t.Errorf("other on a private repository %s: status %d, want 403", path, r.status)
		}
	}
}

// TestWALDamage has a WAL entry that doesn't match its descriptor, and a
// manifest whose chain stops short. Both fail the request.
func TestWALDamage(t *testing.T) {
	e := newWALEnv(t)
	snap := read(t, e.env, e.id)
	key := snap.Manifest.GetEntries()[0].GetKey()
	o, err := e.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.s.Put(t.Context(), key, strings.NewReader("junk"), 4, objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/wal", "/wal/5"} {
		if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != http.StatusInternalServerError {
			t.Errorf("%s with a damaged entry: status %d, want 500", path, r.status)
		}
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app/wal/6", "appreader", ""); r.status != http.StatusOK {
		t.Errorf("an undamaged entry: status %d, want 200", r.status)
	}

	newer, err := checkpoint.Read(t.Context(), e.s, e.id, snap.Manifest.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	version := snap.Version
	for name, c := range map[string]struct {
		damage func(m *margitv1.Manifest)
		paths  []string
	}{
		// Pages that start below the gap and above it both fail.
		"a chain without entries 3 and 4": {
			func(m *margitv1.Manifest) { m.Checkpoint = newer.GetPrevious() },
			[]string{"/wal?cursor=5&limit=1", "/wal/4", "/wal/2", "/wal?cursor=3"},
		},
		"a chain without entries 1 to 4": {
			func(m *margitv1.Manifest) { m.Checkpoint = nil },
			[]string{"/wal/4"},
		},
		"a manifest listing entry 6 twice": {
			func(m *margitv1.Manifest) { m.Entries = append(m.Entries, m.GetEntries()[1]) },
			[]string{"/wal", "/wal/1"},
		},
	} {
		m := proto.CloneOf(snap.Manifest)
		c.damage(m)
		b, err := manifest.Encode(e.id, m)
		if err != nil {
			t.Fatal(err)
		}
		version, err = e.s.Put(t.Context(), manifest.Key(e.id), strings.NewReader(string(b)), int64(len(b)), objectstore.IfMatch(version))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range c.paths {
			if r := e.do("GET", "/-/api/v1/repos/acme/app"+path, "appreader", ""); r.status != http.StatusInternalServerError {
				t.Errorf("%s on %s: status %d, want 500: %s", path, name, r.status, r.body)
			}
		}
	}
}

func TestWALEnableReview(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Seq++
	const marker = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	m.Entries = append(m.GetEntries(), v.putEntry(t, &margitv1.Entry{
		Seq: m.GetSeq(), StateSha384: stateHash(t, m), Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: marker}},
	}))
	v.putManifest(t, m)

	var en storageapiv1.WALEntry
	v.do("GET", fmt.Sprintf("/-/api/v1/repos/acme/app/wal/%d", m.GetSeq()), "appreader", "").decode(t, http.StatusOK, &en)
	if en.EnableReview == nil || en.EnableReview.Marker != marker || en.Push != nil || en.CreateRepository != nil || en.SetDefaultBranch != nil || en.SetVisibility != nil {
		t.Errorf("entry = %v, want only enable_review with %s", en, marker)
	}
	if rep := v.report(t); len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		t.Errorf("verify = %v, stopped at %v, want no problem and a whole replay", rep.Problems, rep.ReplayStoppedAt)
	}
}

// A reader sees that a registration was committed and by whom, but not what it
// registered, because the forge may never have published it.
func TestWALRegister(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	pr, ver := registrations()
	const tokenID, requestID = "token-1", "request-1"
	for _, e := range []*margitv1.Entry{pr, ver} {
		m.Seq++
		e.Seq, e.StateSha384, e.ActorTokenId, e.RequestId = m.GetSeq(), stateHash(t, m), tokenID, requestID
		m.Entries = append(m.GetEntries(), v.putEntry(t, e))
	}
	v.putManifest(t, m)

	path := "/-/api/v1/repos/acme/app/wal"
	var list struct {
		Entries []map[string]any `json:"entries"`
	}
	v.do("GET", path+"?limit=2", "appreader", "").decode(t, http.StatusOK, &list)
	if len(list.Entries) != 2 {
		t.Fatalf("%d entries, want 2", len(list.Entries))
	}
	for i, listed := range list.Entries {
		seq := m.GetSeq() - uint64(i)
		var one map[string]any
		v.do("GET", fmt.Sprintf("%s/%d", path, seq), "appreader", "").decode(t, http.StatusOK, &one)
		for route, got := range map[string]map[string]any{"list": listed, "single": one} {
			if got["seq"] != float64(seq) || got["actor"] != pr.GetActor() || got["actor_token_id"] != tokenID || got["request_id"] != requestID {
				t.Errorf("%s: entry %d = %v, want its metadata", route, seq, got)
			}

			// An exact set of fields, so a new one can't carry the registration.
			if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{"actor", "actor_token_id", "key_ids", "request_id", "seq", "time"}) {
				t.Errorf("%s: entry %d has fields %v, want no body", route, seq, keys)
			}
		}
	}
	if rep := v.report(t); len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		t.Errorf("verify = %v, stopped at %v, want no problem and a whole replay", rep.Problems, rep.ReplayStoppedAt)
	}
}

// A reader sees who reported a check and when, but not the commit or the result.
func TestWALReportCheck(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Seq++
	e := checkReport()
	e.Seq, e.StateSha384, e.RequestId = m.GetSeq(), stateHash(t, m), "request-1"
	m.Entries = append(m.GetEntries(), v.putEntry(t, e))
	v.putManifest(t, m)

	path := "/-/api/v1/repos/acme/app/wal"
	var list struct {
		Entries []map[string]any `json:"entries"`
	}
	v.do("GET", path+"?limit=1", "appreader", "").decode(t, http.StatusOK, &list)
	if len(list.Entries) != 1 {
		t.Fatalf("%d entries, want 1", len(list.Entries))
	}
	var one map[string]any
	v.do("GET", fmt.Sprintf("%s/%d", path, m.GetSeq()), "appreader", "").decode(t, http.StatusOK, &one)
	for route, got := range map[string]map[string]any{"list": list.Entries[0], "single": one} {
		if got["seq"] != float64(m.GetSeq()) || got["actor"] != e.GetActor() || got["actor_token_id"] != e.GetActorTokenId() || got["request_id"] != "request-1" {
			t.Errorf("%s: entry = %v, want its metadata", route, got)
		}

		// An exact set of fields, so a new one can't carry the report.
		if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{"actor", "actor_token_id", "key_ids", "request_id", "seq", "time"}) {
			t.Errorf("%s: entry has fields %v, want no body", route, keys)
		}
	}
	if rep := v.report(t); len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		t.Errorf("verify = %v, stopped at %v, want no problem and a whole replay", rep.Problems, rep.ReplayStoppedAt)
	}
}

// An entry whose body is a case no release defines is listed with none of
// the body fields set, and the entries below it still list.
func TestListWALUnknownBody(t *testing.T) {
	e := newWALEnv(t)
	snap := read(t, e.env, e.id)
	next := proto.CloneOf(snap.Manifest)
	next.Seq++
	raw, err := proto.Marshal(&margitv1.Entry{Seq: next.GetSeq(), RepoId: e.id, Time: timestamppb.Now()})
	if err != nil {
		t.Fatal(err)
	}
	raw = protowire.AppendBytes(protowire.AppendTag(raw, 97, protowire.BytesType), []byte("from a newer release"))
	var bare margitv1.Entry
	if err := proto.Unmarshal(raw, &bare); err != nil {
		t.Fatal(err)
	}
	eb, err := wal.Encode(&bare, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("repos/%s/wal/%020d-%s", e.id, next.GetSeq(), ulid.New(time.Now()))
	if _, err := e.s.Put(t.Context(), key, bytes.NewReader(eb), int64(len(eb)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	h := sha512.Sum384(eb)
	next.Entries = append(next.Entries, &margitv1.ObjectRef{Key: key, Size: uint64(len(eb)), Sha384: h[:]})
	mb, err := manifest.Encode(e.id, next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.id), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}

	var list storageapiv1.WALEntryList
	e.do("GET", "/-/api/v1/repos/acme/app/wal?limit=2", "appreader", "").decode(t, http.StatusOK, &list)
	if len(list.Entries) != 2 || list.Entries[0].Seq != 7 || list.Entries[1].Seq != 6 || list.Entries[1].SetVisibility == nil {
		t.Fatalf("entries = %v, want 7 and 6", list.Entries)
	}
	if en := list.Entries[0]; en.Push != nil || en.CreateRepository != nil || en.SetDefaultBranch != nil || en.SetVisibility != nil || en.EnableReview != nil || len(en.KeyIds) != 2 {
		t.Errorf("entry 7 = %v, want no body and two keys", en)
	}
	var one storageapiv1.WALEntry
	e.do("GET", "/-/api/v1/repos/acme/app/wal/7", "appreader", "").decode(t, http.StatusOK, &one)
	if one.Seq != 7 {
		t.Errorf("entry 7 = %v", &one)
	}
}
