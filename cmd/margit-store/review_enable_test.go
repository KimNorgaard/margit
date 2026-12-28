package main

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const enableMarker = "initial-" + markerULID

// enableArgs returns valid flags of review enable for acme/app, with extra appended.
// The store and the archive that they name can't be reached.
func enableArgs(t *testing.T, pin, markers string, extra ...string) []string {
	t.Helper()
	args := slices.DeleteFunc(accountInitArgs(t)[2:], func(a string) bool { return strings.HasPrefix(a, "-confirm-") })
	return slices.Concat(args, []string{
		"-repo=acme/app", "-pin-file=" + pinFile(t, pin), "-review-markers-file=" + writeFile(t, "markers.json", markers), "-confirm-never-restored",
	}, extra)
}

// enableHost is a deployment with accounts and the repository acme/app, whose main
// branch exists.
type enableHost struct {
	t             *testing.T
	b             accountBootstrap
	live, archive *fake.Store
	repo          string
}

func newEnableHost(t *testing.T) *enableHost {
	t.Helper()
	h := &enableHost{t: t, live: fake.New(time.Now)}
	h.b, h.archive = newBootstrap(t, h.live)
	if err := h.b.run(t.Context(), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	w := wal.NewWriter(h.live, h.guard(), h.b.signer, time.Now)
	if _, err := createorg.Create(t.Context(), h.live, audit.NewWriter(h.live, h.b.signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	id, err := createrepo.Create(t.Context(), h.live, w, wal.Actor{}, "acme", "app", nil)
	if err != nil {
		t.Fatal(err)
	}
	h.repo = id
	h.push("refs/heads/main", nil)
	return h
}

// guard returns the guard of a new pod.
func (h *enableHost) guard() *wal.Guard { return wal.NewGuard(h.live, h.b.verifier) }

func (h *enableHost) read() manifest.Snapshot {
	h.t.Helper()
	snap, err := h.guard().Read(h.t.Context(), h.repo)
	if err != nil {
		h.t.Fatal(err)
	}
	return snap
}

// push creates ref through a new pod with markers.
func (h *enableHost) push(ref string, markers map[string]string) {
	h.t.Helper()
	w := wal.NewWriter(h.live, h.guard(), h.b.signer, time.Now).WithReviewMarkers(markers)
	_, err := w.PushReview(h.t.Context(), wal.Actor{}, h.repo, h.read(), []*margitv1.RefUpdate{{Ref: []byte(ref), NewOid: strings.Repeat("1", 40)}}, nil, nil, wal.Review{
		Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
			return nil, nil
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

// enable runs review enable with marker, or with one for another repository if marker
// is empty. Only the two buckets are not those that the flags name.
func (h *enableHost) enable(marker string) (string, error) {
	h.t.Helper()
	var stdout strings.Builder
	err := h.enableTo(marker, &stdout)
	return stdout.String(), err
}

// enableTo is enable with another stdout.
func (h *enableHost) enableTo(marker string, stdout io.Writer) error {
	h.t.Helper()
	c, err := parseReviewEnable(enableArgs(h.t, formatPin(h.b.config), h.markers(marker)), io.Discard)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := c.load(); err != nil {
		h.t.Fatal(err)
	}
	b := h.b
	b.config = c.accounts
	return b.enableReview(h.t.Context(), c, stdout)
}

func (h *enableHost) markers(marker string) string {
	if marker == "" {
		return `{"` + markerRepo2 + `": "` + enableMarker + `"}`
	}
	return `{"` + h.repo + `": "` + marker + `"}`
}

// list returns the keys of the repository under dir.
func (h *enableHost) list(dir string) []string {
	h.t.Helper()
	var keys []string
	for e, err := range h.live.List(h.t.Context(), "repos/"+h.repo+"/"+dir, "") {
		if err != nil {
			h.t.Fatal(err)
		}
		keys = append(keys, e.Key)
	}
	slices.Sort(keys)
	return keys
}

// tree returns the nodes of the live index and fails if one is missing.
func (h *enableHost) tree() []string {
	h.t.Helper()
	m := h.read().Manifest
	var keys []string
	if err := reviewindex.Walk(h.t.Context(), h.live, reviewindex.Tree{RepoID: h.repo, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, func(key string) error {
		keys = append(keys, key)
		return nil
	}); err != nil {
		h.t.Fatal(err)
	}
	slices.Sort(keys)
	return keys
}

// gc runs one GC pass as the maintenance of a pod with marker does. read, if set,
// runs after each read of the repository's manifest with the number of that read.
func (h *enableHost) gc(marker string, read func(n int)) error {
	h.t.Helper()
	c := reviewGCConfig(h.t, "", "-review-markers-file="+writeFile(h.t, "markers.json", h.markers(marker)), "-token-issue-key-id="+tokenKeyID(h.t))
	_, keys, _, _, err := loadLocal(c)
	if err != nil {
		h.t.Fatal(err)
	}
	guard, _ := newWAL(h.live, h.b.signer, c, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	o := reviewObservations(c, guard, keys)
	next, n := o.Read, 0
	o.Read = func(ctx context.Context, id string) (manifest.Snapshot, error) {
		snap, err := next(ctx, id)
		if n++; read != nil {
			read(n)
		}
		return snap, err
	}
	return gc.New(h.live, time.Now, slog.New(slog.DiscardHandler)).WithObservations(o).Run(h.t.Context())
}

func TestReviewEnable(t *testing.T) {
	h := newEnableHost(t)
	archived := countKeys(t, h.archive, "")
	out, err := h.enable(enableMarker)
	if err != nil {
		t.Fatal(err)
	}
	if want := "repository_id=" + h.repo + "\nmarker=" + enableMarker + "\n"; out != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	snap := h.read()
	r := snap.Manifest.GetReview()
	if snap.Manifest.GetSchemaVersion() != manifest.ReviewSchemaVersion || r.GetMarker() != enableMarker || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		t.Fatalf("manifest %v, want a complete index with the marker", snap.Manifest)
	}
	key, err := reviewindex.RefKey([]byte("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	if rec, found, err := reviewindex.Lookup(t.Context(), h.live, reviewindex.Tree{RepoID: h.repo, ManifestVersion: manifest.ReviewSchemaVersion, Review: r}, key); err != nil || !found || rec.Seq != snap.Manifest.GetSeq() {
		t.Errorf("record of main: %v, %t, %v, want the seq of the entry", rec, found, err)
	}
	entries := snap.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), h.live, h.b.verifier, h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetEnableReview().GetMarker() != enableMarker || e.GetActor() != operator {
		t.Errorf("entry %v, want EnableReview by the operator", e)
	}
	if n := countKeys(t, h.archive, ""); n != archived {
		t.Errorf("%d archive objects, want %d, because every generation had a record", n, archived)
	}

	// A pod with the same file pushes, and a second run changes nothing.
	h.push("refs/heads/next", map[string]string{h.repo: enableMarker})
	before := h.read()
	if out, err := h.enable(enableMarker); !errors.Is(err, wal.ErrReviewEnabled) || out != "" {
		t.Errorf("second run = %q, %v, want ErrReviewEnabled", out, err)
	}
	if after := h.read(); after.Version != before.Version || after.Manifest.GetReview().GetThroughSeq() != after.Manifest.GetSeq() {
		t.Errorf("manifest %v after the second run, want %v", after.Manifest, before.Manifest)
	}
}

// The refusal of an enabled repository says whether a pod with the same marker file
// accepts review operations there, also if another run enables it during this one.
func TestReviewEnableExisting(t *testing.T) {
	const usable = "which this -review-markers-file has too, and the index is complete"
	for name, tc := range map[string]struct {
		marker  string
		gap     bool
		want    string
		refused bool
	}{
		"usable":           {marker: enableMarker, want: usable},
		"other marker":     {marker: "initial-" + markerRepo2, want: "the pod's marker isn't the manifest's", refused: true},
		"incomplete index": {marker: enableMarker, gap: true, want: "the index is incomplete", refused: true},
	} {
		for when, during := range map[string]bool{"before": false, "during": true} {
			t.Run(name+" "+when, func(t *testing.T) {
				h := newEnableHost(t)
				rival := func() {
					other := *h
					other.b.live = h.live
					if _, err := other.enable(enableMarker); err != nil {
						t.Fatal(err)
					}
					if tc.gap {
						h.push("refs/heads/next", map[string]string{h.repo: "restored-" + markerULID})
					}
				}
				if during {
					h.b.live = &rivalStore{Store: h.live, key: manifest.Key(h.repo), rival: rival}
				} else {
					rival()
				}

				out, err := h.enable(tc.marker)
				if !errors.Is(err, wal.ErrReviewEnabled) || out != "" || !strings.Contains(err.Error(), "with marker "+enableMarker) || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("enable = %q, %v, want ErrReviewEnabled with %q", out, err, tc.want)
				}
				if errors.Is(err, wal.ErrReviewUnavailable) != tc.refused || strings.Contains(err.Error(), usable) == tc.refused {
					t.Errorf("enable = %v, want refused review operations: %t", err, tc.refused)
				}
				if strings.Contains(err.Error(), "generation=1 sha384=") != during {
					t.Errorf("enable = %v, want the directory it confirmed: %t", err, during)
				}
			})
		}
	}
}

// rivalStore runs rival before the second read of the manifest.
type rivalStore struct {
	*fake.Store
	key   string
	reads int
	rival func()
}

func (s *rivalStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == s.key {
		if s.reads++; s.reads == 2 {
			s.rival()
		}
	}
	return s.Store.Get(ctx, key, v)
}

// If stdout fails after the commit, the error has what the command would have printed
// and the directory that it confirmed.
func TestReviewEnableUnprinted(t *testing.T) {
	h := newEnableHost(t)
	live, err := h.live.Get(t.Context(), accounts.Key, "")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := io.ReadAll(live.Body)
	if err := errors.Join(err, live.Body.Close()); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	err = h.enableTo(enableMarker, w)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("enable = %v, want ErrClosedPipe", err)
	}
	for _, want := range []string{
		"review is enabled in acme/app", "repository_id=" + h.repo, "marker=" + enableMarker,
		fmt.Sprintf("epoch=%s generation=1 sha384=%x", h.b.config.Epoch, sha512.Sum384(directory)),
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("enable = %v, want %q", err, want)
		}
	}
	if h.read().Manifest.GetReview().GetMarker() != enableMarker {
		t.Error("review isn't enabled")
	}
}

// A refusal writes nothing to the repository. Only a load of the directory can
// write to the archive, and only a record that is missing there.
func TestReviewEnableRefused(t *testing.T) {
	down := errors.New("store down")
	for name, tc := range map[string]struct {
		marker string
		change func(h *enableHost)
		want   string

		// exported is how many archive records the refused run adds.
		exported int

		// advice is what the error says about another run, if it says anything.
		advice string
	}{
		"no marker":       {want: "needs an initial- marker for acme/app, repository ID"},
		"restored marker": {marker: "restored-" + markerULID, want: "can never enable review"},
		"repository missing": {marker: enableMarker, want: objectstore.ErrNotFound.Error(), change: func(h *enableHost) {
			if err := h.live.Delete(h.t.Context(), names.Key("acme", "app")); err != nil {
				h.t.Fatal(err)
			}
		}},
		"accounts off": {marker: enableMarker, want: accounts.ErrMissing.Error(), advice: investigateDirectory, change: func(h *enableHost) {
			if err := h.live.Delete(h.t.Context(), accounts.Key); err != nil {
				h.t.Fatal(err)
			}
		}},
		"pin of another epoch": {marker: enableMarker, want: accounts.ErrMismatch.Error(), advice: investigateDirectory, change: func(h *enableHost) {
			h.b.config.Epoch = ulid.New(time.Now())
		}},
		"archive without retention": {marker: enableMarker, want: "no default retention", change: func(h *enableHost) {
			h.b.archive = fakeArchive{Store: h.archive, unprotected: errors.New("no default retention")}
		}},
		"archive down": {marker: enableMarker, want: accounts.ErrArchiveUnavailable.Error(), advice: investigateDirectory, change: func(h *enableHost) {
			h.archive.Add(fake.Rule{Op: fake.OpGet, Key: "accounts/*/*/*", Fault: fake.Fail(down)})
		}},
		"manifest unreadable": {marker: enableMarker, want: "can't tell whether review is enabled", change: func(h *enableHost) {
			h.live.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(h.repo), Skip: 1, Times: 1, Fault: fake.Fail(down)})
		}},

		// The archive answers 412, so it had the record, and then can't be read.
		"record found and then unreadable": {marker: enableMarker, want: accounts.ErrArchiveUnavailable.Error(), advice: investigateDirectory, change: func(h *enableHost) {
			h.archive.Add(fake.Rule{Op: fake.OpGet, Key: archiveRecordKey(h.b.config), Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
			h.archive.Add(fake.Rule{Op: fake.OpGet, Key: archiveRecordKey(h.b.config), Fault: fake.Fail(down)})
		}},
		"missing archive record is exported first": {marker: enableMarker, want: down.Error(), exported: 1, advice: "generation=1 sha384=", change: func(h *enableHost) {
			if err := h.archive.Delete(h.t.Context(), archiveRecordKey(h.b.config)); err != nil {
				h.t.Fatal(err)
			}
			h.live.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(h.repo), Skip: 2, Times: 1, Fault: fake.Fail(down)})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newEnableHost(t)
			if tc.change != nil {
				tc.change(h)
			}
			before, objects, archived := h.read(), h.list(""), countKeys(t, h.archive, "")
			out, err := h.enable(tc.marker)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
				t.Fatalf("enable = %q, %v, want %q", out, err, tc.want)
			}
			for _, advice := range []string{investigateDirectory, "generation=1 sha384="} {
				if strings.Contains(err.Error(), advice) != (advice == tc.advice) {
					t.Errorf("enable = %v, want the advice %q and no other", err, tc.advice)
				}
			}
			if after := h.read(); after.Version != before.Version || !slices.Equal(h.list(""), objects) {
				t.Errorf("the repository changed: %q, want %q", h.list(""), objects)
			}
			if n := countKeys(t, h.archive, "") - archived; n != tc.exported {
				t.Errorf("%d new archive records, want %d", n, tc.exported)
			}
		})
	}
}

// A lost CAS reply whose read-backs fail too leaves the outcome open, and the same
// command settles it. If review is enabled, it needs no archive for that.
func TestReviewEnableUnknownOutcome(t *testing.T) {
	for name, landed := range map[string]bool{"landed": true, "not landed": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newEnableHost(t)
				h.b.live = &lostStore{Store: h.live, key: manifest.Key(h.repo), applied: landed}
				out, err := h.enable(enableMarker)
				if !errors.Is(err, wal.ErrUnknownOutcome) || !strings.Contains(err.Error(), "review may be enabled") || !strings.Contains(err.Error(), "generation=1 sha384=") || out != "" {
					t.Fatalf("enable = %q, %v, want an unknown outcome and the directory it confirmed", out, err)
				}

				h.b.live = h.live
				if landed {
					h.archive.Add(fake.Rule{Fault: fake.Fail(errors.New("archive down"))})
				}
				if _, err := h.enable(enableMarker); landed != errors.Is(err, wal.ErrReviewEnabled) || !landed && err != nil {
					t.Errorf("second run = %v, want ErrReviewEnabled: %t", err, landed)
				}
				h.tree()
			})
		})
	}
}

// lostStore loses the reply to the first manifest CAS, which reaches the store only
// if applied is set. No manifest can be read after that.
type lostStore struct {
	*fake.Store
	key           string
	applied, sent bool
}

func (s *lostStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key != s.key {
		return s.Store.Put(ctx, key, body, size, cond)
	}
	s.sent = true
	if s.applied {
		if _, err := s.Store.Put(ctx, key, body, size, cond); err != nil {
			return "", err
		}
	}
	return "", objectstore.ErrUnknownOutcome
}

func (s *lostStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if s.sent && key == s.key {
		return nil, errors.New("store down")
	}
	return s.Store.Get(ctx, key, v)
}

// abandon runs review enable with a CAS that never lands, and returns the nodes that
// it leaves.
func (h *enableHost) abandon() []string {
	h.t.Helper()
	before := h.read()
	h.live.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(h.repo), Times: 1, Fault: fake.Fail(errors.New("connection refused"))})
	if out, err := h.enable(enableMarker); err == nil || out != "" {
		h.t.Fatalf("enable = %q, %v, want an error", out, err)
	}
	nodes := h.list("review/")
	if after := h.read(); after.Version != before.Version || len(nodes) == 0 {
		h.t.Fatalf("manifest %v and nodes %q, want the old manifest and some nodes", after.Manifest, nodes)
	}
	return nodes
}

// The GC of a pod deletes the nodes of an abandoned command after 7 days, and keeps
// them where it can't tell that the command was abandoned. See
// docs/adr/0094-review-node-retention.md.
func TestReviewEnableAbandoned(t *testing.T) {
	for name, tc := range map[string]struct {
		marker string
		change func(h *enableHost)
		fails  bool
		kept   bool
	}{
		"initial marker":  {marker: enableMarker},
		"restored marker": {marker: "restored-" + markerULID, kept: true},
		"no marker":       {kept: true},
		"unnamed repository": {marker: enableMarker, kept: true, change: func(h *enableHost) {
			if err := h.live.Delete(h.t.Context(), names.Key("acme", "app")); err != nil {
				h.t.Fatal(err)
			}
		}},
		"signed review": {marker: enableMarker, kept: true, fails: true, change: func(h *enableHost) {
			// The second run commits. Then the manifest loses its review state, and its
			// head entry still signs it.
			if _, err := h.enable(enableMarker); err != nil {
				h.t.Fatal(err)
			}
			snap := h.read()
			m := proto.CloneOf(snap.Manifest)
			m.Review, m.SchemaVersion = nil, manifest.SchemaVersion
			b, err := manifest.Encode(h.repo, m)
			if err != nil {
				h.t.Fatal(err)
			}
			if _, err := h.live.Put(h.t.Context(), manifest.Key(h.repo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
				h.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newEnableHost(t)
				h.abandon()
				if tc.change != nil {
					tc.change(h)
				}
				nodes := h.list("review/")

				time.Sleep(gc.Retention)
				if err := h.gc(tc.marker, nil); (err != nil) != tc.fails {
					t.Errorf("GC at the age limit = %v, want an error: %t", err, tc.fails)
				}
				if got := h.list("review/"); !slices.Equal(got, nodes) {
					t.Errorf("nodes %q at the age limit, want %q", got, nodes)
				}

				time.Sleep(time.Second)
				if err := h.gc(tc.marker, nil); (err != nil) != tc.fails {
					t.Errorf("GC = %v, want an error: %t", err, tc.fails)
				}
				want := nodes
				if !tc.kept {
					want = nil
				}
				if got := h.list("review/"); !slices.Equal(got, want) {
					t.Errorf("nodes %q past the age limit, want %q", got, want)
				}
				if name != "initial marker" {
					return
				}

				// The next run doesn't need the nodes that are gone.
				if _, err := h.enable(enableMarker); err != nil {
					t.Fatal(err)
				}
				h.tree()
			})
		})
	}
}

// lateCAS holds the first manifest CAS until land is closed, and applies it although
// its sender has given up by then.
type lateCAS struct {
	*fake.Store
	key        string
	sent, land chan struct{}
}

func (s *lateCAS) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == s.key {
		close(s.sent)
		<-s.land
	}
	return s.Store.Put(context.WithoutCancel(ctx), key, body, size, cond)
}

// A GC run reads the manifest without review state, and the command commits right
// after, almost a day after its uploads. The run then takes longer than the window. It
// deletes the nodes of an earlier attempt and none of the live tree.
func TestReviewEnableCommitsDuringGC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newEnableHost(t)
		abandoned := h.abandon()
		time.Sleep(gc.Retention)

		held := &lateCAS{Store: h.live, key: manifest.Key(h.repo), sent: make(chan struct{}), land: make(chan struct{})}
		command := *h
		command.b.live = held
		done := make(chan error, 1)
		go func() {
			_, err := command.enable(enableMarker)
			done <- err
		}()
		<-held.sent
		time.Sleep(wal.MaxCommitDelay - time.Second)
		reads := 0
		err := h.gc(enableMarker, func(n int) {
			// The first read is for the observation.
			if reads = n; n == 2 {
				close(held.land)
				if err := <-done; err != nil {
					t.Errorf("enable = %v", err)
				}
				time.Sleep(3 * gc.Retention)
			}
		})
		if err != nil || reads != 2 {
			t.Fatalf("GC = %v after %d reads, want 2", err, reads)
		}
		live := h.tree()
		if got := h.list("review/"); !slices.Equal(got, live) {
			t.Errorf("nodes %q left, want the live ones %q and not %q", got, live, abandoned)
		}

		// Later runs see the review state.
		for range 21 {
			time.Sleep(24 * time.Hour)
			if err := h.gc(enableMarker, nil); err != nil {
				t.Fatal(err)
			}
		}
		if got := h.tree(); !slices.Equal(got, live) || !slices.Equal(h.list("review/"), live) {
			t.Errorf("nodes %q left for the tree %q, want %q", h.list("review/"), got, live)
		}
	})
}

// Every refusal comes from the operator's files and flags alone, before the archive
// credentials are read.
func TestReviewEnableInputs(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	pin, markers := formatPin(b.config), `{"`+markerRepo+`": "`+enableMarker+`"}`
	missing := filepath.Join(t.TempDir(), "missing")
	for name, tc := range map[string]struct{ extra, want string }{
		"pin missing":       {"-pin-file=" + missing, "-pin-file"},
		"other client":      {"-oidc-cli-client-id=other", "-pin-file"},
		"markers missing":   {"-review-markers-file=" + missing, "-review-markers-file"},
		"markers malformed": {"-review-markers-file=" + writeFile(t, "markers.json", "{}"), "-review-markers-file"},
		"untrusted signing": {"-trusted-key-ids=" + strings.Repeat("a", 96), "isn't in -trusted-key-ids"},
		"valid":             {"-repo=acme/app", "-archive-credentials-file"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout strings.Builder
			err := run(t.Context(), slices.Concat([]string{"review", "enable"}, enableArgs(t, pin, markers, tc.extra)), &stdout, io.Discard)
			if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) || stdout.String() != "" {
				t.Errorf("run = %v, printed %q, want %q", err, stdout.String(), tc.want)
			}
		})
	}
}

func TestReviewEnableUsage(t *testing.T) {
	isolate(t)
	b, _ := newBootstrap(t, fake.New(nil))
	pin, markers := formatPin(b.config), `{"`+markerRepo+`": "`+enableMarker+`"}`
	for name, extra := range map[string]string{
		"argument":           "acme/app",
		"no repository":      "-repo=",
		"no organization":    "-repo=app",
		"path too long":      "-repo=acme/app/x",
		"no key dir":         "-signing-key-dir=",
		"no pin":             "-pin-file=",
		"no markers":         "-review-markers-file=",
		"no archive":         "-archive-bucket=",
		"no issuer":          "-oidc-issuer=",
		"not never restored": "-confirm-never-restored=false",
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(t.Context(), slices.Concat([]string{"review", "enable"}, enableArgs(t, pin, markers, extra)), io.Discard, io.Discard); !errors.Is(err, errUsage) {
				t.Errorf("run = %v, want errUsage", err)
			}
		})
	}
	for _, args := range [][]string{{"review"}, {"review", "disable"}} {
		if err := run(t.Context(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("run %q = %v, want errUsage", args, err)
		}
	}
}
