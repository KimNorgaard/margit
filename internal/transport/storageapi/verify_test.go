package storageapi_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// compacting is a store where reading one key first runs replace, as if
// compaction and GC replaced and deleted that object during a verify.
type compacting struct {
	*fake.Store
	key     string
	replace func()
}

func (s *compacting) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if key == s.key && s.replace != nil {
		s.replace()
		s.replace = nil
	}
	return s.Store.Get(ctx, key, ifNoneMatch)
}

// verifyEnv is the repository of newWALEnv with two pushes that each add a
// pack, so it has eight entries, two checkpoints and two packs.
type verifyEnv struct {
	*walEnv
	st *compacting
}

func newVerifyEnv(t *testing.T) *verifyEnv {
	t.Helper()
	var st *compacting
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		fs, ok := c.Store.(*fake.Store)
		if !ok {
			t.Fatal("the env's store isn't a fake")
		}
		st = &compacting{Store: fs}
		c.Store = st
	})
	v := &verifyEnv{walEnv: walOn(t, e), st: st}
	src := e.source(v.id)
	src.push("refs/heads/p1", src.commit(src.tree("100644 blob "+src.blob("one")+"\tf")))
	src.push("refs/heads/p2", src.commit(src.tree("100644 blob "+src.blob("two")+"\tf")))
	return v
}

func (v *verifyEnv) report(t *testing.T) *storageapiv1.VerifyReport {
	t.Helper()
	var rep storageapiv1.VerifyReport
	v.do("POST", "/-/api/v1/repos/acme/app/verify", "admin", "").decode(t, http.StatusOK, &rep)
	return &rep
}

func (v *verifyEnv) overwrite(t *testing.T, key string, b []byte) {
	t.Helper()
	o, err := v.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := v.s.Put(t.Context(), key, strings.NewReader(string(b)), int64(len(b)), objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}
}

func (v *verifyEnv) putManifest(t *testing.T, m *margitv1.Manifest) {
	t.Helper()
	b, err := manifest.Encode(v.id, m)
	if err != nil {
		t.Fatal(err)
	}
	v.overwrite(t, manifest.Key(v.id), b)
}

func problems(rep *storageapiv1.VerifyReport) []string {
	out := make([]string, 0, len(rep.Problems))
	for _, p := range rep.Problems {
		out = append(out, p.Key)
	}
	slices.Sort(out)
	return out
}

func TestVerifyClean(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	var size uint64
	for _, p := range m.GetPacks() {
		size += p.GetData().GetSize() + p.GetIndex().GetSize()
	}
	rep := v.report(t)
	want := &storageapiv1.VerifyReport{Seq: 8, Entries: 8, Checkpoints: 2, Packs: 2, Bytes: size, Problems: []storageapiv1.Problem{}}
	if len(m.GetPacks()) != 2 || !reflect.DeepEqual(rep, want) {
		t.Errorf("report %v, want %v", rep, want)
	}
}

// TestVerifyDamage damages one object of each kind in one repository. Each
// is reported, so verify goes on past a problem.
func TestVerifyDamage(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	newer, err := checkpoint.Read(t.Context(), v.s, v.id, m.GetCheckpoint())
	if err != nil {
		t.Fatal(err)
	}
	entry7 := m.GetEntries()[len(m.GetEntries())-2].GetKey()
	v.overwrite(t, entry7, []byte("junk"))
	v.overwrite(t, newer.GetPrevious().GetKey(), []byte("junk"))
	data, index := m.GetPacks()[0].GetData(), m.GetPacks()[1].GetIndex()
	v.overwrite(t, data.GetKey(), make([]byte, data.GetSize()))
	if err := v.s.Delete(t.Context(), index.GetKey()); err != nil {
		t.Fatal(err)
	}
	// Verify reads one byte past the size, so a long object costs no more.
	long := m.GetPacks()[1].GetData()
	v.overwrite(t, long.GetKey(), make([]byte, long.GetSize()+100))
	// The manifest skips entry 6.
	m = proto.CloneOf(m)
	m.Entries = slices.Delete(m.GetEntries(), 1, 2)
	v.putManifest(t, m)

	rep := v.report(t)
	want := []string{data.GetKey(), index.GetKey(), long.GetKey(), entry7, manifest.Key(v.id), newer.GetPrevious().GetKey()}
	slices.Sort(want)
	if got := problems(rep); !slices.Equal(got, want) {
		t.Errorf("problems %q, want %q", got, want)
	}
	// Entries 8, 7, 5, 4 and 3 are read, and the damaged checkpoint hides 2
	// and 1.
	if rep.Entries != 5 || rep.Checkpoints != 1 || rep.Packs != 2 {
		t.Errorf("report %v", rep)
	}
	for _, p := range rep.Problems {
		if p.Key == long.GetKey() && p.Message != fmt.Sprintf("has %d bytes, want %d", long.GetSize()+1, long.GetSize()) {
			t.Errorf("long pack: %q", p.Message)
		}
	}
}

// TestVerifyZeroSeq has an entry key with sequence number 0 below entry 1.
func TestVerifyZeroSeq(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Checkpoint = nil
	zero := proto.CloneOf(m.GetEntries()[0])
	zero.Key = "repos/" + v.id + "/wal/00000000000000000000-" + strings.SplitN(zero.GetKey(), "-", 2)[1]
	m.Entries = append([]*margitv1.ObjectRef{zero}, m.GetEntries()...)
	v.putManifest(t, m)
	rep := v.report(t)
	for _, p := range rep.Problems {
		if strings.Contains(p.Message, "18446744073709551615") {
			t.Errorf("problem %v", p)
		}
	}
	if len(rep.Problems) != 2 {
		t.Errorf("problems %v, want the zero entry and the chain ending above entry 4", rep.Problems)
	}
}

// TestVerifyManifestGone deletes the manifest while verify reads the packs,
// with one pack missing. Both are reported.
func TestVerifyManifestGone(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	index := m.GetPacks()[1].GetIndex()
	if err := v.s.Delete(t.Context(), index.GetKey()); err != nil {
		t.Fatal(err)
	}
	v.st.key = index.GetKey()
	v.st.replace = func() {
		if err := v.s.Delete(t.Context(), manifest.Key(v.id)); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{index.GetKey(), manifest.Key(v.id)}
	slices.Sort(want)
	if got := problems(v.report(t)); !slices.Equal(got, want) {
		t.Errorf("problems %q, want %q", got, want)
	}
}

func TestVerifyChainEnds(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Checkpoint = nil
	v.putManifest(t, m)
	rep := v.report(t)
	if got := problems(rep); !slices.Equal(got, []string{manifest.Key(v.id)}) || !strings.Contains(rep.Problems[0].Message, "entry 4") {
		t.Errorf("problems %v, want the manifest's chain ending above entry 4", rep.Problems)
	}
}

func TestVerifyManifest(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	v.overwrite(t, manifest.Key(v.id), []byte{0xff})
	if got := problems(v.report(t)); !slices.Equal(got, []string{manifest.Key(v.id)}) {
		t.Errorf("undecodable manifest: problems %q", got)
	}

	// The tag of the first pack becomes that of an unknown field.
	b, err := manifest.Encode(v.id, m)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(b, append([]byte{0x2a}, protowire.AppendVarint(nil, uint64(proto.Size(m.GetPacks()[0])))...))
	if i < 0 {
		t.Fatal("no pack in the manifest")
	}
	b[i] ^= 0x40
	v.overwrite(t, manifest.Key(v.id), b)
	if got := problems(v.report(t)); !slices.Equal(got, []string{manifest.Key(v.id)}) {
		t.Errorf("manifest with a dropped pack: problems %q", got)
	}
	if err := v.s.Delete(t.Context(), manifest.Key(v.id)); err != nil {
		t.Fatal(err)
	}
	if got := problems(v.report(t)); !slices.Equal(got, []string{manifest.Key(v.id)}) {
		t.Errorf("missing manifest: problems %q", got)
	}
}

// TestVerifyReplacedPack has compaction replace a pack and GC delete it
// after verify read the manifest. The pack is skipped, not reported.
func TestVerifyReplacedPack(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	gone := m.GetPacks()[0]
	v.st.key = gone.GetData().GetKey()
	v.st.replace = func() {
		after := proto.CloneOf(m)
		after.Packs = after.GetPacks()[1:]
		v.putManifest(t, after)
		for _, ref := range []*margitv1.ObjectRef{gone.GetData(), gone.GetIndex()} {
			if err := v.s.Delete(t.Context(), ref.GetKey()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if rep := v.report(t); len(rep.Problems) != 0 || rep.Packs != 2 {
		t.Errorf("report %v, want no problems", rep)
	}
}

// TestVerifyStoreError fails reads of each kind of object. The request
// fails, and nothing is reported as damage.
func TestVerifyStoreError(t *testing.T) {
	v := newVerifyEnv(t)
	m := read(t, v.env, v.id).Manifest
	for _, key := range []string{
		manifest.Key(v.id),
		m.GetEntries()[0].GetKey(),
		m.GetCheckpoint().GetKey(),
		m.GetPacks()[1].GetIndex().GetKey(),
	} {
		v.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(errors.New("boom"))})
		if r := v.do("POST", "/-/api/v1/repos/acme/app/verify", "admin", ""); r.status != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500: %s", key, r.status, r.body)
		}
	}
}

func TestVerifyRefused(t *testing.T) {
	v := newVerifyEnv(t)
	for who, want := range map[string]int{"": http.StatusUnauthorized, "acmeadmin": http.StatusForbidden, "appadmin": http.StatusForbidden} {
		if r := v.do("POST", "/-/api/v1/repos/acme/app/verify", who, ""); r.status != want {
			t.Errorf("%q: status %d, want %d", who, r.status, want)
		}
	}
	if r := v.do("POST", "/-/api/v1/repos/acme/ghost/verify", "admin", ""); r.status != http.StatusNotFound {
		t.Errorf("missing repository: status %d, want 404", r.status)
	}
	if r := v.do("POST", "/-/api/v1/repos/acme/ghost/verify", "acmeadmin", ""); r.status != http.StatusForbidden {
		t.Errorf("missing repository without host:admin: status %d, want 403", r.status)
	}
}

// putEntry writes e signed under a new key for its seq and returns the key's
// descriptor.
func (v *verifyEnv) putEntry(t *testing.T, e *margitv1.Entry) *margitv1.ObjectRef {
	t.Helper()
	e.RepoId = v.id
	b, err := wal.Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	return v.putObject(t, e.GetSeq(), b)
}

// putSigned is putEntry for an encoded entry, which wal.Encode may refuse.
func (v *verifyEnv) putSigned(t *testing.T, seq uint64, entry []byte) *margitv1.ObjectRef {
	t.Helper()
	sigs, err := signingtest.Signer().Sign(wal.Message(entry))
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: entry, Signatures: sigs})
	if err != nil {
		t.Fatal(err)
	}
	return v.putObject(t, seq, b)
}

func (v *verifyEnv) putObject(t *testing.T, seq uint64, b []byte) *margitv1.ObjectRef {
	t.Helper()
	key := fmt.Sprintf("repos/%s/wal/%020d-01JF000000000000000000000Z", v.id, seq)
	if _, err := v.s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func stateHash(t *testing.T, m *margitv1.Manifest) []byte {
	t.Helper()
	h, err := wal.StateHash(m)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// TestVerifyReplay changes the state of newVerifyEnv's repository, at seq 8,
// in ways that no signed entry records, and checks what verify reports.
func TestVerifyReplay(t *testing.T) {
	const other = "2222222222222222222222222222222222222222"
	for name, tc := range map[string]struct {
		// change changes the manifest and returns the key of the entry
		// that the problem names, or "".
		change    func(t *testing.T, v *verifyEnv, m *margitv1.Manifest) string
		stoppedAt uint64
	}{
		"ref": {change: func(_ *testing.T, _ *verifyEnv, m *margitv1.Manifest) string {
			m.GetRefs()[0].Oid = other
			return m.GetEntries()[len(m.GetEntries())-1].GetKey()
		}},
		"visibility": {change: func(_ *testing.T, _ *verifyEnv, m *margitv1.Manifest) string {
			m.Visibility = margitv1.Visibility_VISIBILITY_PRIVATE
			return m.GetEntries()[len(m.GetEntries())-1].GetKey()
		}},
		"default branch": {change: func(_ *testing.T, _ *verifyEnv, m *margitv1.Manifest) string {
			m.DefaultBranch = []byte("refs/heads/main")
			return m.GetEntries()[len(m.GetEntries())-1].GetKey()
		}},
		// A losing writer's entry 7 moves p1 elsewhere. Entry 8 holds
		// across it, so only the replay finds it.
		"swapped entry": {change: func(t *testing.T, v *verifyEnv, m *margitv1.Manifest) string {
			t.Helper()
			lost := proto.CloneOf(m)
			lost.Refs = slices.DeleteFunc(slices.Clone(lost.GetRefs()), func(r *margitv1.Ref) bool { return string(r.GetName()) == "refs/heads/p2" })
			for _, r := range lost.GetRefs() {
				if string(r.GetName()) == "refs/heads/p1" {
					r.Oid = other
				}
			}
			d := v.putEntry(t, &margitv1.Entry{Seq: 7, StateSha384: stateHash(t, lost), Body: &margitv1.Entry_Push{Push: &margitv1.Push{
				Updates: []*margitv1.RefUpdate{{Ref: []byte("refs/heads/p1"), NewOid: other}},
			}}})
			m.GetEntries()[len(m.GetEntries())-2] = d
			return d.GetKey()
		}},
		"unknown type": {change: func(t *testing.T, v *verifyEnv, m *margitv1.Manifest) string {
			t.Helper()
			m.Seq = 9
			m.Entries = append(m.GetEntries(), v.putEntry(t, &margitv1.Entry{Seq: 9, StateSha384: stateHash(t, m)}))
			return ""
		}},
		"unknown type that changes the state": {stoppedAt: 9, change: func(t *testing.T, v *verifyEnv, m *margitv1.Manifest) string {
			t.Helper()
			m.Seq = 9
			m.Refs = append(m.GetRefs(), &margitv1.Ref{Name: []byte("refs/heads/zz"), Oid: other})
			m.Entries = append(m.GetEntries(), v.putEntry(t, &margitv1.Entry{Seq: 9, StateSha384: stateHash(t, m)}))
			return ""
		}},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			m := proto.CloneOf(read(t, v.env, v.id).Manifest)
			key := tc.change(t, v, m)
			v.putManifest(t, m)
			rep := v.report(t)
			var want []string
			if key != "" {
				want = []string{key}
			}
			if got := problems(rep); !slices.Equal(got, want) {
				t.Errorf("problems %v, want %q", rep.Problems, want)
			}
			for _, p := range rep.Problems {
				if !strings.HasPrefix(p.Message, "replay: ") {
					t.Errorf("problem %q isn't the replay's", p.Message)
				}
			}
			var stopped uint64
			if rep.ReplayStoppedAt != nil {
				stopped = *rep.ReplayStoppedAt
			}
			if stopped != tc.stoppedAt {
				t.Errorf("replay stopped at %d, want %d", stopped, tc.stoppedAt)
			}
		})
	}
}

// TestVerifyCreationSeq has signed entries with matching states, but a push at
// seq 1 or the creation above it. Verify reports the entry and reads the rest
// of the log.
func TestVerifyCreationSeq(t *testing.T) {
	const oid = "2222222222222222222222222222222222222222"
	main := []byte("refs/heads/main")
	create := &margitv1.Entry_CreateRepository{CreateRepository: &margitv1.CreateRepository{Org: "acme", Name: "app", DefaultBranch: main}}
	push := &margitv1.Entry_Push{Push: &margitv1.Push{Updates: []*margitv1.RefUpdate{{Ref: main, NewOid: oid}}}}
	empty := &margitv1.Manifest{DefaultBranch: main}
	withRef := &margitv1.Manifest{DefaultBranch: main, Refs: []*margitv1.Ref{{Name: main, Oid: oid}}}
	for name, tc := range map[string]struct {
		state   *margitv1.Manifest
		entries []*margitv1.Entry // Oldest first.
		bad     int               // The index of the entry with the problem.
		message string
	}{
		"push at 1": {state: withRef, entries: []*margitv1.Entry{
			{Seq: 1, StateSha384: stateHash(t, withRef), Body: push},
		}, message: "replay: entry 1 isn't the creation of the repository"},
		"creation at 2": {state: empty, bad: 1, entries: []*margitv1.Entry{
			{Seq: 1, StateSha384: stateHash(t, empty), Body: create},
			{Seq: 2, StateSha384: stateHash(t, empty), Body: create},
		}, message: "replay: the repository is created at entry 2, not at entry 1"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			m := proto.CloneOf(read(t, v.env, v.id).Manifest)
			m.Seq, m.Checkpoint, m.Packs, m.Entries = uint64(len(tc.entries)), nil, nil, nil
			m.Refs, m.DefaultBranch, m.Visibility = tc.state.GetRefs(), tc.state.GetDefaultBranch(), tc.state.GetVisibility()
			for _, e := range tc.entries {
				m.Entries = append(m.Entries, v.putEntry(t, e))
			}
			v.putManifest(t, m)
			rep := v.report(t)
			want := []storageapiv1.Problem{{Key: m.GetEntries()[tc.bad].GetKey(), Message: tc.message}}
			if !slices.Equal(rep.Problems, want) || rep.Entries != m.GetSeq() || rep.ReplayStoppedAt != nil {
				t.Errorf("report %v, want problems %v", rep, want)
			}
		})
	}
}

// TestVerifyManifestSeqZero has a valid manifest at seq 0, which no commit
// writes. The walk finds no gap in it, so verify reports the manifest itself.
func TestVerifyManifestSeqZero(t *testing.T) {
	for name, fold := range map[string]bool{"no entries": false, "empty checkpoint": true} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, DefaultBranch: []byte("refs/heads/main")}
			if fold {
				b, err := checkpoint.Encode(&margitv1.Checkpoint{SchemaVersion: checkpoint.SchemaVersion, RepoId: v.id})
				if err != nil {
					t.Fatal(err)
				}
				key := checkpoint.Key(v.id, ulid.New(time.UnixMilli(1)))
				if _, err := v.s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
					t.Fatal(err)
				}
				sum := sha512.Sum384(b)
				m.Checkpoint = &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
			}
			v.putManifest(t, m)
			rep := v.report(t)
			want := []storageapiv1.Problem{{Key: manifest.Key(v.id), Message: "seq is 0, and a repository starts at entry 1"}}
			if !slices.Equal(rep.Problems, want) || rep.Seq != 0 || rep.Entries != 0 || rep.ReplayStoppedAt != nil {
				t.Errorf("report %v, want problems %v", rep, want)
			}
		})
	}
}

// A signed EnableReview without a marker is damage in its own entry, and the
// replay stops there.
func TestVerifyEnableReviewCorrupt(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Seq++
	raw, err := proto.Marshal(&margitv1.Entry{
		Seq: m.GetSeq(), RepoId: v.id, StateSha384: stateHash(t, m),
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := v.putSigned(t, m.GetSeq(), raw)
	m.Entries = append(m.GetEntries(), d)
	v.putManifest(t, m)
	rep := v.report(t)
	if len(rep.Problems) != 1 || rep.Problems[0].Key != d.GetKey() || !strings.Contains(rep.Problems[0].Message, "marker isn't initial-<ulid>") {
		t.Errorf("problems %v, want the marker of %s", rep.Problems, d.GetKey())
	}
}

const (
	pullRequestID   = "01ARYZ6S41TSV4RRFFQ69G5FA1"
	firstVersionID  = "01ARYZ6S41TSV4RRFFQ69G5FA2"
	secondVersionID = "01ARYZ6S41TSV4RRFFQ69G5FA3"
)

// registrations returns entries without a sequence that register a pull request
// and a second version of it.
func registrations() (pullRequest, version *margitv1.Entry) {
	const account = "01ARYZ6S41TSV4RRFFQ69G5FA0"
	subject := authn.HumanSubject("https://issuer.example", "alice")
	v := &margitv1.ReviewVersion{
		AuthorAccountId: account, AuthorSubject: subject,
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
	pullRequest = &margitv1.Entry{Actor: subject, ActorAccountId: account, Body: &margitv1.Entry_RegisterPullRequest{
		RegisterPullRequest: &margitv1.RegisterPullRequest{
			PullRequestId: pullRequestID,
			PullRequest: &margitv1.ReviewPullRequest{
				OpenerAccountId: account, OpenerSubject: subject,
				SourceRef: []byte("refs/heads/\xff"), TargetRef: []byte("refs/heads/main"), FirstVersionId: firstVersionID,
			},
			FirstVersion: v,
		},
	}}
	version = &margitv1.Entry{Actor: subject, ActorAccountId: account, Body: &margitv1.Entry_RegisterVersion{
		RegisterVersion: &margitv1.RegisterVersion{PullRequestId: pullRequestID, VersionId: secondVersionID, Version: v},
	}}
	return pullRequest, version
}

// votes returns entries without a sequence that approve the first version of the
// pull request in registrations and withdraw that approval.
func votes() (approve, withdraw *margitv1.Entry) {
	const account, reviewerCredentialID = "01ARYZ6S41TSV4RRFFQ69G5FA4", "01ARYZ6S41TSV4RRFFQ69G5FA5"
	subject := authn.HumanSubject("https://issuer.example", "bob")
	digest := bytes.Repeat([]byte{1}, 48)
	approve = &margitv1.Entry{Actor: subject, ActorAccountId: account, ActorTokenId: reviewerCredentialID, Body: &margitv1.Entry_Approve{
		Approve: &margitv1.Approve{
			OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA6", RequestDigest: digest, PullRequestId: pullRequestID, VersionId: firstVersionID,
			SourceRef: []byte("refs/heads/\xff"), TargetRef: []byte("refs/heads/main"),
			SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
			Approval: &margitv1.ReviewApproval{
				ReviewerSubject: subject, TokenId: reviewerCredentialID, CredentialIssuedAt: timestamppb.New(ulid.Time(reviewerCredentialID)),
			},
		},
	}}
	withdraw = &margitv1.Entry{Actor: subject, ActorAccountId: account, ActorTokenId: reviewerCredentialID, Body: &margitv1.Entry_Withdraw{
		Withdraw: &margitv1.Withdraw{
			OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA7", RequestDigest: digest, PullRequestId: pullRequestID, VersionId: firstVersionID,
			ReviewerAccountId: account, Withdrawal: &margitv1.ReviewWithdrawal{WithdrawerAccountId: account, WithdrawerSubject: subject},
		},
	}}
	return approve, withdraw
}

// merges returns entries without a sequence or a repository ID that merge the
// first version of the pull request in registrations and cancel that merge.
func merges() (merge, cancel *margitv1.Entry) {
	const account = "01ARYZ6S41TSV4RRFFQ69G5FA8"
	subject := authn.HumanSubject("https://issuer.example", "carol")
	source, target := strings.Repeat("a", 40), strings.Repeat("b", 40)
	b := &margitv1.MergeBinding{
		OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA9", RequestDigest: bytes.Repeat([]byte{2}, 48),
		Marker: "initial-01ARYZ6S41TSV4RRFFQ69G5FAV", ForgeClientId: "client-7",
		PullRequestId: pullRequestID, VersionId: firstVersionID,
		SourceRef: []byte("refs/heads/\xff"), TargetRef: []byte("refs/heads/main"), SourceOid: source, TargetOid: target, MergeBase: target,
		ActorAccountId: account, ActorSubject: subject,
	}
	merge = &margitv1.Entry{Actor: subject, ActorAccountId: account, ActorTokenId: "token-2", Body: &margitv1.Entry_Push{Push: &margitv1.Push{
		Updates: []*margitv1.RefUpdate{{Ref: b.GetTargetRef(), OldOid: target, NewOid: source}}, Merge: b,
	}}}
	cancel = &margitv1.Entry{
		Actor: "forge:client-7", RequestId: "01ARYZ6S41TSV4RRFFQ69G5FB2",
		Body: &margitv1.Entry_CancelMerge{CancelMerge: &margitv1.CancelMerge{Merge: proto.CloneOf(b)}},
	}
	return merge, cancel
}

// checkNoBinding returns an error if text holds the forge client in b or any
// value of b but the repository ID.
func checkNoBinding(text string, b *margitv1.MergeBinding) error {
	for _, v := range []string{
		b.GetForgeClientId(), b.GetOperationId(), string(b.GetRequestDigest()), base64.StdEncoding.EncodeToString(b.GetRequestDigest()),
		b.GetMarker(), b.GetPullRequestId(), b.GetVersionId(), string(b.GetSourceRef()), base64.StdEncoding.EncodeToString(b.GetSourceRef()),
		string(b.GetTargetRef()), base64.StdEncoding.EncodeToString(b.GetTargetRef()),
		b.GetSourceOid(), b.GetTargetOid(), b.GetMergeBase(), b.GetActorAccountId(), b.GetActorSubject(),
	} {
		if v == "" || strings.Contains(text, v) {
			return fmt.Errorf("%q is in %s", v, text)
		}
	}
	return nil
}

func setBindingRepo(e *margitv1.Entry, repoID string) {
	for _, b := range []*margitv1.MergeBinding{e.GetPush().GetMerge(), e.GetCancelMerge().GetMerge()} {
		if b != nil {
			b.RepoId = repoID
		}
	}
}

// A signed registration, approval, withdrawal, merge or cancellation by someone
// other than the entry's actor is damage in its own entry.
func TestVerifyRegisterCorrupt(t *testing.T) {
	pr, ver := registrations()
	approve, withdraw := votes()
	merge, cancel := merges()
	for want, e := range map[string]*margitv1.Entry{
		"the opener isn't the entry's actor": pr, "the author isn't the entry's actor": ver,
		"the reviewer or token isn't the entry's": approve, "the withdrawer isn't the entry's actor": withdraw,
		"the person who merges isn't the entry's actor": merge, "a cancellation has neither": cancel,
	} {
		v := newVerifyEnv(t)
		setBindingRepo(e, v.id)
		m := proto.CloneOf(read(t, v.env, v.id).Manifest)
		m.Seq++
		e.Seq, e.RepoId, e.StateSha384, e.ActorAccountId = m.GetSeq(), v.id, stateHash(t, m), firstVersionID
		e.ActorTokenId = firstVersionID
		raw, err := proto.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		d := v.putSigned(t, m.GetSeq(), raw)
		m.Entries = append(m.GetEntries(), d)
		v.putManifest(t, m)
		rep := v.report(t)
		if len(rep.Problems) != 1 || rep.Problems[0].Key != d.GetKey() || !strings.Contains(rep.Problems[0].Message, want) {
			t.Errorf("problems %v, want %q for %s", rep.Problems, want, d.GetKey())
		}
		if e == cancel {
			if err := checkNoBinding(fmt.Sprint(rep.Problems), e.GetCancelMerge().GetMerge()); err != nil {
				t.Error(err)
			}
		}
	}
}

// checkReport returns an entry without a sequence that reports a check.
func checkReport() *margitv1.Entry {
	const subject, tokenID = "serviceaccount:ci", "01ARYZ6S41TSV4RRFFQ69G5FA5"
	return &margitv1.Entry{Actor: subject, ActorTokenId: tokenID, Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{
		Commit: strings.Repeat("d", 40),
		Result: &margitv1.ReviewCheckResult{
			Context: "ci/build", State: margitv1.CheckState_CHECK_STATE_SUCCESS, Id: "01ARYZ6S41TSV4RRFFQ69G5FA6",
			Description: "passed", TargetUrl: "https://ci.example/1", ReporterSubject: subject, TokenId: tokenID,
		},
	}}}
}

// reportCheck enables review, sets a ref policy if policy is true, and commits e
// for a commit that the repository has. It returns the stored manifest.
func (v *verifyEnv) reportCheck(t *testing.T, e *margitv1.Entry, policy bool) *margitv1.Manifest {
	t.Helper()
	m := waltest.EnableReview(t, v.s, signingtest.Signer(), v.id, "initial-01JF000000000000000000000M").Manifest
	if policy {
		waltest.SetRefPolicy(t, v.s, signingtest.Signer(), v.id, mainPolicy("01JF000000000000000000000P", 1))
	}
	i := slices.IndexFunc(m.GetRefs(), func(r *margitv1.Ref) bool { return string(r.GetName()) == "refs/heads/p1" })
	e.GetReportCheck().Commit = m.GetRefs()[i].GetOid()
	return waltest.ReportCheck(t, v.s, signingtest.Signer(), v.id, e).Manifest
}

// The verify route accepts what the production writer commits, before and after a ref
// policy.
func TestVerifyEnabledReview(t *testing.T) {
	const marker = "initial-01JF000000000000000000000M"
	for name, policy := range map[string]bool{"version 3": false, "version 4": true} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			if policy {
				waltest.SetRefPolicy(t, v.s, signingtest.Signer(), v.id, mainPolicy("01JF000000000000000000000P", 1))
			}
			g := wal.NewGuard(v.s, signingtest.Verifier(t, fake.New(time.Now)))
			w := wal.NewWriter(v.s, g, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{v.id: marker})
			snap, err := w.EnableReview(t.Context(), wal.Actor{Subject: "operator"}, v.id, read(t, v.env, v.id))
			if err != nil {
				t.Fatal(err)
			}
			if rep := v.report(t); len(rep.Problems) != 0 || snap.Manifest.GetReview().GetMarker() != marker {
				t.Errorf("problems %v with review state %v, want none", rep.Problems, snap.Manifest.GetReview())
			}
		})
	}
}

// A signed report that names another reporter than the entry's actor is damage
// in its own entry.
func TestVerifyReportCheckCorrupt(t *testing.T) {
	v := newVerifyEnv(t)
	m := proto.CloneOf(read(t, v.env, v.id).Manifest)
	m.Seq++
	e := checkReport()
	e.Seq, e.RepoId, e.StateSha384, e.Actor = m.GetSeq(), v.id, stateHash(t, m), "serviceaccount:other"
	raw, err := proto.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	d := v.putSigned(t, m.GetSeq(), raw)
	m.Entries = append(m.GetEntries(), d)
	v.putManifest(t, m)
	rep := v.report(t)
	if len(rep.Problems) != 1 || rep.Problems[0].Key != d.GetKey() || !strings.Contains(rep.Problems[0].Message, "the reporter isn't the entry's actor") {
		t.Errorf("problems %v, want the reporter of %s", rep.Problems, d.GetKey())
	}
}

// A log that starts with a signed review, ref policy or check entry has no
// creation. The entry is valid apart from its sequence, and its state hash
// matches the manifest.
func TestVerifyReviewWithoutCreation(t *testing.T) {
	pr, ver := registrations()
	approve, withdraw := votes()
	merge, cancel := merges()
	enable := &margitv1.Entry{Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"}}}
	policy := &margitv1.Entry{}
	setsPolicy(t, policy, nil, mainPolicy("01JF000000000000000000000P", 1))
	for name, e := range map[string]*margitv1.Entry{"enable review": enable, "pull request": pr, "version": ver, "approve": approve, "withdraw": withdraw, "merge": merge, "cancel": cancel, "set ref policy": policy, "report check": checkReport()} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			setBindingRepo(e, v.id)
			m := proto.CloneOf(read(t, v.env, v.id).Manifest)
			m.Seq, m.Checkpoint = 1, nil
			e.Seq, e.RepoId, e.StateSha384 = 1, v.id, stateHash(t, m)
			raw, err := proto.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			d := v.putSigned(t, 1, raw)
			m.Entries = []*margitv1.ObjectRef{d}
			v.putManifest(t, m)
			rep := v.report(t)
			if len(rep.Problems) != 1 || rep.Problems[0].Key != d.GetKey() || !strings.Contains(rep.Problems[0].Message, "sequence 1") {
				t.Errorf("problems %v, want the sequence of %s", rep.Problems, d.GetKey())
			}
		})
	}
}

// TestVerifyReviewHash puts a review hash in one signed entry of a repository
// whose manifest has no review state. Verify reports it only in the entry at
// the manifest's seq, and the replay goes on, so a wrong state hash one entry
// below is reported too.
func TestVerifyReviewHash(t *testing.T) {
	for name, tc := range map[string]struct {
		below      int // How far below the manifest's seq the entry is.
		noState    bool
		fold       bool
		wrongState bool // The entry below signs another state.
		want       bool
	}{
		"direct":                {want: true},
		"in a checkpoint":       {fold: true, want: true},
		"no state hash":         {noState: true, want: true},
		"below the head":        {below: 1},
		"wrong state one below": {wrongState: true, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVerifyEnv(t)
			m := proto.CloneOf(read(t, v.env, v.id).Manifest)
			resign := func(i int, edit func(e *margitv1.Entry)) string {
				t.Helper()
				_, e, err := wal.Read(t.Context(), v.s, signingtest.Verifier(t, fake.New(time.Now)), v.id, m.GetEntries()[i])
				if err != nil {
					t.Fatal(err)
				}
				edit(e)
				m.Entries[i] = v.putEntry(t, e)
				return m.GetEntries()[i].GetKey()
			}
			i := len(m.GetEntries()) - 1 - tc.below
			key := resign(i, func(e *margitv1.Entry) {
				e.ReviewSha384 = bytes.Repeat([]byte{8}, 48)
				if tc.noState {
					e.StateSha384 = nil
				}
			})
			var wrongKey string
			if tc.wrongState {
				wrongKey = resign(i-1, func(e *margitv1.Entry) { e.StateSha384 = bytes.Repeat([]byte{9}, 48) })
			}
			v.putManifest(t, m)
			if tc.fold {
				if _, err := compact.New(v.s, gitexectest.Runner(), t.TempDir(), time.Now).Compact(t.Context(), v.id, m.GetSeq(), true); err != nil {
					t.Fatal(err)
				}
				if n := len(read(t, v.env, v.id).Manifest.GetEntries()); n != 0 {
					t.Fatalf("%d entries left in the manifest, want none", n)
				}
			}

			rep := v.report(t)
			var want []storageapiv1.Problem
			if tc.want {
				want = []storageapiv1.Problem{{Key: key, Message: "the entry signs review state, and the manifest has none"}}
			}
			if tc.wrongState {
				want = append(want, storageapiv1.Problem{Key: wrongKey, Message: "replay: the state differs from the one the entry signs"})
			}
			if !slices.Equal(rep.Problems, want) || rep.Entries != m.GetSeq() || rep.ReplayStoppedAt != nil {
				t.Errorf("report %v, want problems %v", rep, want)
			}
		})
	}
}
