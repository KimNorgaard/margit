package storageapi_test

import (
	"bytes"
	"crypto/sha512"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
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
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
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

// A reader sees that a registration, approval or withdrawal was committed and by
// whom, but not what it names, because the forge may never have published it.
func TestWALRegister(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	pr, ver := registrations()
	pr.ActorTokenId, ver.ActorTokenId = "token-1", "token-1"
	approve, withdraw := votes()
	const requestID = "request-1"
	entries := []*margitv1.Entry{pr, ver, approve, withdraw}
	for _, e := range entries {
		m.Seq++
		e.Seq, e.StateSha384, e.RequestId = m.GetSeq(), stateHash(t, m), requestID
		m.Entries = append(m.GetEntries(), v.putEntry(t, e))
	}
	v.putManifest(t, m)

	path := "/-/api/v1/repos/acme/app/wal"
	var list struct {
		Entries []map[string]any `json:"entries"`
	}
	v.do("GET", path+"?limit=4", "appreader", "").decode(t, http.StatusOK, &list)
	if len(list.Entries) != 4 {
		t.Fatalf("%d entries, want 4", len(list.Entries))
	}
	for i, listed := range list.Entries {
		seq, want := m.GetSeq()-uint64(i), entries[len(entries)-1-i]
		var one map[string]any
		v.do("GET", fmt.Sprintf("%s/%d", path, seq), "appreader", "").decode(t, http.StatusOK, &one)
		for route, got := range map[string]map[string]any{"list": listed, "single": one} {
			if got["seq"] != float64(seq) || got["actor"] != want.GetActor() || got["actor_token_id"] != want.GetActorTokenId() || got["request_id"] != requestID {
				t.Errorf("%s: entry %d = %v, want its metadata", route, seq, got)
			}

			// An exact set of fields, so a new one can't carry the body.
			if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{"actor", "actor_token_id", "entry_id", "key_ids", "repository_id", "request_id", "seq", "time"}) {
				t.Errorf("%s: entry %d has fields %v, want no body", route, seq, keys)
			}
		}
	}
	if rep := v.report(t); len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		t.Errorf("verify = %v, stopped at %v, want no problem and a whole replay", rep.Problems, rep.ReplayStoppedAt)
	}
}

// Every caller sees a merge as a push of its ref update by the person who merged,
// and a cancellation without a body and by "forge", without the client ID. Neither
// shows the binding. Verify replays both.
func TestWALMerge(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	merge, cancel := merges()
	i := slices.IndexFunc(m.GetRefs(), func(r *margitv1.Ref) bool { return string(r.GetName()) == "refs/heads/main" })
	if i < 0 {
		t.Fatal("no refs/heads/main")
	}
	b, target := merge.GetPush().GetMerge(), m.GetRefs()[i].GetOid()
	b.TargetOid, b.MergeBase, merge.GetPush().Updates[0].OldOid = target, target, target
	b.SourceOid = strings.Repeat("d", 40)
	merge.GetPush().Updates[0].NewOid = b.GetSourceOid()
	for _, e := range []*margitv1.Entry{cancel, merge} {
		m.Seq++
		if e == merge {
			m.Refs[i].Oid = b.GetSourceOid()
		}
		setBindingRepo(e, v.id)
		e.Seq, e.StateSha384 = m.GetSeq(), stateHash(t, m)
		m.Entries = append(m.GetEntries(), v.putEntry(t, e))
	}
	v.putManifest(t, m)

	path := "/-/api/v1/repos/acme/app/wal"
	routes := map[string][]map[string]any{}
	for _, caller := range []string{"appreader", "admin"} {
		var list struct {
			Entries []map[string]any `json:"entries"`
		}
		v.do("GET", path+"?limit=2", caller, "").decode(t, http.StatusOK, &list)
		var single [2]map[string]any
		for i := range single {
			v.do("GET", fmt.Sprintf("%s/%d", path, m.GetSeq()-uint64(i)), caller, "").decode(t, http.StatusOK, &single[i])
		}
		routes[caller+", list"], routes[caller+", single"] = list.Entries, single[:]
	}
	meta := []string{"actor", "actor_token_id", "entry_id", "key_ids", "repository_id", "request_id", "seq", "time"}
	push := map[string]any{"updates": []any{map[string]any{
		"ref": "refs/heads/main", "ref_raw": "cmVmcy9oZWFkcy9tYWlu", "old_oid": target, "new_oid": b.GetSourceOid(),
	}}}
	for route, got := range routes {
		if len(got) != 2 {
			t.Fatalf("%s: %d entries, want 2", route, len(got))
		}

		// Exact sets of fields, so a new one can't carry the binding.
		if keys := slices.Sorted(maps.Keys(got[0])); !slices.Equal(keys, slices.Sorted(slices.Values(append(slices.Clone(meta), "push")))) {
			t.Errorf("%s: merge has fields %v", route, keys)
		}
		if !reflect.DeepEqual(got[0]["push"], push) || got[0]["actor"] != merge.GetActor() {
			t.Errorf("%s: merge = %v, want push %v by %s", route, got[0], push, merge.GetActor())
		}
		if keys := slices.Sorted(maps.Keys(got[1])); !slices.Equal(keys, meta) {
			t.Errorf("%s: cancellation has fields %v, want no body", route, keys)
		}
		if got[1]["actor"] != "forge" || got[1]["actor_token_id"] != "" || got[1]["request_id"] != cancel.GetRequestId() {
			t.Errorf("%s: cancellation = %v, want its request ID and the actor forge", route, got[1])
		}
		if err := checkNoBinding(fmt.Sprint(got[1]), cancel.GetCancelMerge().GetMerge()); err != nil {
			t.Errorf("%s: cancellation: %v", route, err)
		}
	}
	if rep := v.report(t); len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
		t.Errorf("verify = %v, stopped at %v, want no problem and a whole replay", rep.Problems, rep.ReplayStoppedAt)
	}
}

// refuseBelowHead commits raw, an encoded entry at m's seq that wal.Read refuses,
// and a valid entry above it. The guard reads only the newest entry, so a request
// for raw reaches the WAL handlers. It checks that both routes answer 500 for raw
// and still serve the entry above it. It returns raw's descriptor and the bodies
// of the 500s.
func (v *verifyEnv) refuseBelowHead(t *testing.T, m *margitv1.Manifest, raw []byte) (*margitv1.ObjectRef, map[string]string) {
	t.Helper()
	refused := v.putSigned(t, m.GetSeq(), raw)
	m.Seq++
	m.Entries = append(m.GetEntries(), refused, v.putEntry(t, &margitv1.Entry{
		Seq: m.GetSeq(), StateSha384: stateHash(t, m),
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"}},
	}))
	v.putManifest(t, m)

	const path = "/-/api/v1/repos/acme/app/wal"
	for _, p := range []string{path + "?limit=1", fmt.Sprintf("%s/%d", path, m.GetSeq())} {
		if r := v.do("GET", p, "appreader", ""); r.status != http.StatusOK {
			t.Fatalf("%s, above the refused entry: status %d, want 200: %s", p, r.status, r.body)
		}
	}
	bodies := map[string]string{}
	for name, p := range map[string]string{"list": path, "single": fmt.Sprintf("%s/%d", path, m.GetSeq()-1)} {
		r := v.do("GET", p, "appreader", "")
		if r.status != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", name, r.status)
		}
		bodies[name] = string(r.body)
	}
	return refused, bodies
}

// A signed cancellation that breaks a rule fails the read. Neither the response
// nor the log says which client or merge it was.
func TestWALCancelMergeCorrupt(t *testing.T) {
	var log lockedBuffer
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	v := &verifyEnv{walEnv: walOn(t, e)}
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	_, cancel := merges()
	setBindingRepo(cancel, v.id)
	m.Seq++
	cancel.Seq, cancel.RepoId, cancel.StateSha384, cancel.Actor = m.GetSeq(), v.id, stateHash(t, m), "forge:client-8"
	raw, err := proto.Marshal(cancel)
	if err != nil {
		t.Fatal(err)
	}

	_, texts := v.refuseBelowHead(t, m, raw)
	texts["log"] = log.String()
	if !strings.Contains(texts["log"], "cancel merge: ") {
		t.Errorf("log %q, want the reason", texts["log"])
	}
	for name, text := range texts {
		if err := checkNoBinding(text, cancel.GetCancelMerge().GetMerge()); err != nil || strings.Contains(text, "client-8") {
			t.Errorf("%s: %q names the client or the merge: %v", name, text, err)
		}
	}
}

// A valid signed automatic version in the log of a manifest below version 5 is
// damage. Both WAL routes fail and verify reports it, and neither names the client or
// the version.
func TestWALAutomaticVersionRefused(t *testing.T) {
	var log lockedBuffer
	env := newEnvWith(t, builtin.New(), func(c *storageapi.Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	v := &verifyEnv{walEnv: walOn(t, env)}
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Seq++
	const previousID, versionID = "01ARYZ6S41TSV4RRFFQ69G5FC1", "01ARYZ6S41TSV4RRFFQ69G5FC3"
	source, target := strings.Repeat("c", 40), strings.Repeat("d", 40)
	raw, err := proto.Marshal(&margitv1.Entry{
		Seq: m.GetSeq(), RepoId: v.id, Actor: "forge:client-7", RequestId: "01ARYZ6S41TSV4RRFFQ69G5FB2", StateSha384: stateHash(t, m),
		Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: &margitv1.RegisterAutomaticVersion{
			PullRequestId: pullRequestID, VersionId: versionID,
			Version: &margitv1.ReviewAutomaticVersion{
				ForgeClientId: "client-7", PreviousVersionId: previousID, SourceSeq: m.GetSeq() - 1,
				SourceOid: source, TargetOid: target, MergeBase: target,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	d, texts := v.refuseBelowHead(t, m, raw)
	const reason = "registers an automatic version, and manifest version 2"
	if !strings.Contains(log.String(), reason) {
		t.Errorf("log %q, want the reason", log.String())
	}

	// The replay goes on to creation, so the entry is the only problem.
	rep := v.report(t)
	if len(rep.Problems) != 1 || rep.Problems[0].Key != d.GetKey() || !strings.Contains(rep.Problems[0].Message, reason) || rep.ReplayStoppedAt != nil {
		t.Errorf("problems %v, replay stopped at %v, want only %q for %s", rep.Problems, rep.ReplayStoppedAt, reason, d.GetKey())
	}
	texts["verify"], texts["log"] = fmt.Sprint(rep.Problems), log.String()
	for name, text := range texts {
		for _, hidden := range []string{"client-7", pullRequestID, versionID, previousID, source, target} {
			if strings.Contains(text, hidden) {
				t.Errorf("%s: %q shows %q", name, text, hidden)
			}
		}
	}
}

// A reader sees who reported a check and when, but not the commit or the result.
// The stored manifest of either version has a complete index with the result.
func TestWALReportCheck(t *testing.T) {
	for name, version := range map[string]uint32{"review": manifest.ReviewSchemaVersion, "review and ref policy": manifest.RefPolicySchemaVersion} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			e := checkReport()
			e.RequestId = "request-1"
			m := v.reportCheck(t, e, version == manifest.RefPolicySchemaVersion)
			if m.GetSchemaVersion() != version || m.GetReview().GetThroughSeq() != m.GetSeq() {
				t.Fatalf("version %d with an index through %d at seq %d, want version %d and a complete index", m.GetSchemaVersion(), m.GetReview().GetThroughSeq(), m.GetSeq(), version)
			}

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
				if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{"actor", "actor_token_id", "entry_id", "key_ids", "repository_id", "request_id", "seq", "time"}) {
					t.Errorf("%s: entry has fields %v, want no body", route, keys)
				}
			}
			if rep := v.report(t); rep.Entries != m.GetSeq() || len(rep.Problems) != 0 || rep.ReplayStoppedAt != nil {
				t.Errorf("verify = %d entries, %v, stopped at %v, want %d, no problem and a whole replay", rep.Entries, rep.Problems, rep.ReplayStoppedAt, m.GetSeq())
			}
		})
	}
}

// A reader sees who changed the ref policy, but not the policy.
func TestWALSetRefPolicy(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Seq++
	m.SchemaVersion, m.RefPolicy = manifest.RefPolicySchemaVersion, mainPolicy("01JF000000000000000000000P", 1)
	policy := &margitv1.Entry{Actor: "serviceaccount:admin", Seq: m.GetSeq(), StateSha384: stateHash(t, m)}
	setsPolicy(t, policy, nil, m.GetRefPolicy())
	m.Entries = append(m.GetEntries(), v.putEntry(t, policy))
	v.putManifest(t, m)

	var got map[string]any
	v.do("GET", fmt.Sprintf("/-/api/v1/repos/acme/app/wal/%d", policy.GetSeq()), "appreader", "").decode(t, http.StatusOK, &got)
	if keys := slices.Sorted(maps.Keys(got)); got["actor"] != policy.GetActor() || !slices.Equal(keys, []string{"actor", "actor_token_id", "entry_id", "key_ids", "repository_id", "request_id", "seq", "time"}) {
		t.Errorf("entry = %v, want its metadata and no body", got)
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
