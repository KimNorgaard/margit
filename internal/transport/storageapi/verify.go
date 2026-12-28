package storageapi

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// verify reads every object the repository's manifest names and reports the
// ones that fail a check. It has no time bound, because a check of a large
// repository reads all of its packs. A store error fails the request, so an
// outage is never reported as damage.
func (h *handler) verify(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	withGit := false
	if q := r.URL.Query(); q.Has("git") {
		withGit = q.Get("git") == "true"
		if !withGit && q.Get("git") != "false" {
			h.error(w, r, http.StatusUnprocessableEntity, "git must be true or false")
			return
		}
	}
	if withGit {
		if !h.checking.CompareAndSwap(false, true) {
			h.busy(w, r, "a git check already runs on this server, try again later")
			return
		}
		defer h.checking.Store(false)
	}
	repoID, ok := h.claimed(w, r, c)
	if !ok {
		return
	}
	v := &check{h: h, repoID: repoID}
	if withGit {
		git, err := newGitCheck(h.Git, h.RunDir)
		defer os.RemoveAll(git.dir) //nolint:errcheck // serve clears RunDir when it starts.
		if err != nil {
			git.fail(err)
		}
		v.git = git
	}
	if err := v.run(ctx); err != nil {
		h.fail(w, r, err)
		return
	}
	report := &storageapiv1.VerifyReport{
		Seq: v.seq, Entries: v.entries, Checkpoints: v.checkpoints,
		Packs: v.packsRead, Bytes: v.bytes, Problems: v.problems,
	}
	if v.replay.stoppedAt != 0 {
		report.ReplayStoppedAt = &v.replay.stoppedAt
	}
	if withGit {
		if checked := v.gitErr == nil; checked {
			report.GitChecked = &checked
		} else {
			h.Log.WarnContext(ctx, "storage api: git check failed", "repo", repoID, "error", v.gitErr)
			msg := printable(v.gitErr.Error())
			report.GitError = &msg
		}
	}
	h.write(w, r, http.StatusOK, report)
}

// claimed returns the ID of the repository in the path. It answers the
// request and returns false when there is none or the claim can't be read.
// Host routes check before this lookup, so only a host admin learns which
// repositories exist.
func (h *handler) claimed(w http.ResponseWriter, r *http.Request, c *call) (string, bool) {
	claim, err := names.Read(r.Context(), h.Store, c.org, r.PathValue("repo"))
	if errors.Is(err, objectstore.ErrNotFound) {
		h.error(w, r, http.StatusNotFound, "repository not found")
		return "", false
	} else if err != nil {
		h.fail(w, r, err)
		return "", false
	}
	return claim.GetRepoId(), true
}

// errNoPacks is the git check's result when it had no intact packs to check.
var errNoPacks = errors.New("the manifest or a pack is missing or damaged, so git checked nothing")

type check struct {
	h      *handler
	repoID string
	replay replay

	// git is nil without the git check, and gitErr says why it failed.
	git    *gitCheck
	gitErr error

	seq, entries, checkpoints, packsRead, bytes uint64
	problems                                    []storageapiv1.Problem
}

// damage reports whether err means the object is damaged, as opposed to a
// failure to read it.
func damage(err error) bool {
	for _, target := range []error{
		objectstore.ErrNotFound, wal.ErrCorrupt, checkpoint.ErrCorrupt, checkpoint.ErrRepoID,
		manifest.ErrCorrupt, manifest.ErrRefs, manifest.ErrDefaultBranch, signing.ErrSignature,
		reviewindex.ErrNode,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (v *check) problem(key, format string, a ...any) {
	v.problems = append(v.problems, storageapiv1.Problem{Key: key, Message: fmt.Sprintf(format, a...)})
}

func (v *check) run(ctx context.Context) error {
	v.gitErr = errNoPacks
	snap, err := manifest.Read(ctx, v.h.Store, v.repoID)
	if damage(err) {
		v.problem(manifest.Key(v.repoID), "%v", err)
		return nil
	} else if err != nil {
		return err
	}
	v.seq = snap.Manifest.GetSeq()
	v.replay = newReplay(snap.Manifest)

	// Creation commits entry 1, so no repository has a manifest at 0. The walk
	// finds no gap there and would pass it.
	if v.seq == 0 {
		v.problem(manifest.Key(v.repoID), "seq is 0, and a repository starts at entry 1")
	}
	if err := v.chain(ctx, snap.Manifest); err != nil {
		return err
	}
	intact, err := v.packs(ctx, snap.Manifest)
	if err != nil || v.git == nil || !intact {
		return err
	}
	v.gitErr = v.git.check(ctx, v.repoID, snap.Manifest, v.problem)
	return ctx.Err()
}

// chain reads every WAL entry from the manifest's seq down to 1, through the
// checkpoint chain, as WAL read does, and replays each one backward. After a
// sequence break it goes on from the entry it found, so one break doesn't
// hide the entries below it, and the replay stops.
func (v *check) chain(ctx context.Context, m *margitv1.Manifest) error {
	want := m.GetSeq()
	holder := manifest.Key(v.repoID)
	descs, older := m.GetEntries(), m.GetCheckpoint()
	headPrefix := fmt.Sprintf("repos/%s/wal/%020d-", v.repoID, m.GetSeq())
	headFound := false
	for {
		for i := len(descs) - 1; i >= 0; i-- {
			seq, err := entrySeq(v.repoID, descs[i])
			if err != nil {
				v.problem(holder, "%v", err)
				v.replay.end()
				continue
			}
			if seq != want {
				v.problem(holder, "entry %d where %d belongs", seq, want)
				v.replay.end()
			}
			want = seq - 1

			// Only the entry that wal.Guard takes as the head vouches for the
			// review index. Guard matches the padded key, and entrySeq also
			// accepts other paddings.
			head := !headFound && strings.HasPrefix(descs[i].GetKey(), headPrefix)
			headFound = headFound || head
			_, e, err := wal.Read(ctx, v.h.Store, v.h.Verifier, v.repoID, descs[i])
			switch {
			case damage(err):
				v.problem(descs[i].GetKey(), "%v", err)
				v.replay.end()
			case err != nil:
				return err
			default:
				if err := wal.CheckAutomaticVersion(m, e); err != nil {
					// The guard refuses a manifest with such a head entry, so it
					// doesn't vouch for the review index either.
					v.problem(descs[i].GetKey(), "the entry %v", err)
					head = false
				}
				if e.GetSeq() == m.GetSeq() {
					if err := v.signed(ctx, m, e, descs[i].GetKey(), head); err != nil {
						return err
					}
				}
				if msg := v.replay.undo(e); msg != "" {
					v.problem(descs[i].GetKey(), "replay: %s", msg)
				}
			}
			v.entries++
		}
		if older == nil {
			break
		}
		cp, err := checkpoint.Read(ctx, v.h.Store, v.repoID, older)
		if damage(err) {
			// The entries below a damaged checkpoint can't be found.
			v.problem(older.GetKey(), "%v", err)
			v.replay.end()
			return nil
		} else if err != nil {
			return err
		}
		v.checkpoints++
		holder = older.GetKey()
		descs, older = cp.GetEntries(), cp.GetPrevious()
	}
	if want != 0 {
		v.problem(holder, "the chain ends above entry %d", want)
	}
	v.replay.end()
	return nil
}

// signed compares m's review state and ref policy with e, the entry at key and at
// m's seq. If head is set and e signs the review state, it also reads the review
// index, whether or not the policy matches.
func (v *check) signed(ctx context.Context, m *margitv1.Manifest, e *margitv1.Entry, key string, head bool) error {
	if err := wal.CheckRefPolicyHash(m, e); err != nil {
		v.problem(key, "the entry %v", err)
	}
	if err := wal.CheckReviewHash(v.repoID, m, e); err != nil {
		v.problem(key, "the entry %v", err)
		return nil
	}
	if !head {
		return nil
	}
	return v.review(ctx, m)
}

// review reads every node of the index that m names, or nothing without review
// state. The caller has checked that state against the signed head entry. An index that
// ends below the manifest's seq is valid, and its nodes are checked too.
//
// A missing node is always a problem, even if a commit replaced it and GC deleted
// it during a very long walk. The nodes below it go unchecked, so skipping it
// would pass an index that nobody read. A new run checks the current index.
func (v *check) review(ctx context.Context, m *margitv1.Manifest) error {
	if m.GetReview() == nil {
		return nil
	}
	g := &lastGet{Getter: v.h.Store}
	err := reviewindex.Walk(ctx, g, reviewindex.Tree{RepoID: v.repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, func(string) error { return nil })
	if damage(err) {
		// The nodes below a damaged one can't be found, and Walk stops there.
		v.problem(g.key, "review index: %v", err)
		return nil
	}
	return err
}

// lastGet remembers the key of the last request. Walk reads one node at a time
// and stops at the first bad one, so that is the key of the bad node.
type lastGet struct {
	objectstore.Getter
	key string
}

func (g *lastGet) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	g.key = key
	return g.Getter.Get(ctx, key, ifNoneMatch)
}

// packs reads each pack's data and index and compares them with the
// manifest, and reports whether all are intact. GC deletes packs the manifest
// no longer names, so a missing object the current manifest no longer names is
// skipped.
func (v *check) packs(ctx context.Context, m *margitv1.Manifest) (intact bool, err error) {
	intact = true
	var missing []*margitv1.ObjectRef
	for _, p := range m.GetPacks() {
		for _, ref := range []*margitv1.ObjectRef{p.GetData(), p.GetIndex()} {
			msg, err := v.object(ctx, ref, v.git != nil && ref == p.GetData())
			switch {
			case errors.Is(err, objectstore.ErrNotFound):
				missing = append(missing, ref)
			case err != nil:
				return false, err
			case msg != "":
				v.problem(ref.GetKey(), "%s", msg)
				intact = false
			}
		}
		v.packsRead++
	}
	if len(missing) == 0 {
		return intact, nil
	}
	snap, err := manifest.Read(ctx, v.h.Store, v.repoID)
	if damage(err) {
		// Without a current manifest, every missing object counts.
		v.problem(manifest.Key(v.repoID), "%v", err)
	} else if err != nil {
		return false, err
	}
	current := map[string]bool{}
	for _, p := range snap.Manifest.GetPacks() {
		current[p.GetData().GetKey()], current[p.GetIndex().GetKey()] = true, true
	}
	for _, ref := range missing {
		if current[ref.GetKey()] || snap.Manifest == nil {
			v.problem(ref.GetKey(), "missing")
		}
	}
	return false, nil
}

// object reads ref's object and returns what is wrong with it, or "". With
// spill set, it also writes the object for the git check.
func (v *check) object(ctx context.Context, ref *margitv1.ObjectRef, spill bool) (string, error) {
	o, err := v.h.Store.Get(ctx, ref.GetKey(), "")
	if err != nil {
		return "", err
	}
	defer func() { _ = o.Body.Close() }()
	sum := sha512.New384()
	// One byte past the size is enough to tell that the object is too long.
	dst := io.Writer(sum)
	if spill {
		f := v.git.spill()
		defer f.Close() //nolint:errcheck // Its Close reports to the git check.
		dst = io.MultiWriter(sum, f)
	}
	n, err := io.Copy(dst, io.LimitReader(o.Body, int64(ref.GetSize())+1)) // #nosec G115 -- From MaxInt64 up, the limit is zero or negative, so nothing is read and the size check fails.
	v.bytes += uint64(n)                                                   // #nosec G115 -- n is a byte count from io.Copy and never negative.
	if err != nil {
		return "", err
	}
	switch {
	case uint64(n) != ref.GetSize(): // #nosec G115 -- n is a byte count from io.Copy and never negative.
		return fmt.Sprintf("has %d bytes, want %d", n, ref.GetSize()), nil
	case !bytes.Equal(sum.Sum(nil), ref.GetSha384()):
		return "has the wrong SHA-384", nil
	}
	return "", nil
}
