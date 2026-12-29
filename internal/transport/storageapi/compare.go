package storageapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxCompareCommits and maxCompareFiles bound a comparison, as GitHub's
	// do.
	maxCompareCommits = 250
	maxCompareFiles   = 300
	// maxPatch bounds a patch, which is read whole before the response.
	maxPatch = 10 << 20
	// maxFilePatch bounds the patch of one file.
	maxFilePatch = 1 << 20
	// maxFilePath bounds each path of a file patch in bytes. Linux refuses to
	// start git with an argument of 128 KiB.
	maxFilePath = 4096
	// maxFileList bounds what git's file lists keep. maxCompareFiles
	// entries of two long paths fit in it.
	maxFileList = 8 << 20
	// refSeqTimeout bounds the reads of the review index for a comparison.
	refSeqTimeout = 5 * time.Second
)

// The headers of a patch name the commits it starts and ends at.
const (
	mergeBaseHeader = "Margit-Merge-Base"
	headOIDHeader   = "Margit-Head-Oid"
)

// compare answers what head adds to base since their merge base, as JSON or,
// for Accept: text/plain, as a patch. With review=true, the JSON for a signed-in
// caller has the review marker and the last moves of both branches too.
func (h *handler) compare(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	base, head := q.Get("base"), q.Get("head")
	if !h.checkBrowse(w, r, base, "") || !h.checkBrowse(w, r, head, "") {
		return
	}
	review, err := optIn(q, "review")
	if err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	signed, err := optIn(q, "signatures")
	if err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	patch := acceptsText(r)
	signed = signed && !patch
	var s signers
	if signed {
		s = h.loadSigners(r, c)
	}
	var cmp *storageapiv1.Comparison
	var objects map[string][]byte
	var diff *capped
	var mb, hd string
	var snap manifest.Snapshot
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		snap = g.snap
		b, err := g.commit(ctx, base)
		if err != nil {
			return err
		}
		if hd, err = g.commit(ctx, head); err != nil {
			return err
		}
		if mb, err = g.mergeBase(ctx, b, hd); err != nil {
			return err
		}
		if patch {
			if diff, err = g.capture(ctx, maxPatch, "diff", "--find-renames", "--end-of-options", mb, hd); err != nil {
				return err
			}
			if diff.over {
				return &statusError{http.StatusUnprocessableEntity, "the patch is larger than 10 MiB"}
			}
			return nil
		}
		if cmp, err = g.comparison(ctx, b, hd, mb); err != nil {
			return err
		}
		if signed {
			if objects, err = g.commitObjects(ctx, cmp.Commits); err != nil {
				return err
			}
		}
		return nil
	})
	if !ok {
		return
	}
	if patch {
		h.sendPatch(w, r, mb, hd, diff)
		return
	}
	if signed {
		s.addSignatures(cmp.Commits, objects)
	}

	// The index is read from the store, so this waits until browse has given back the
	// cache lock and the read slot.
	if review && !c.principal.Anonymous() {
		if cmp.Review, err = h.comparisonReview(r, c.repoID, snap, base, head); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	h.write(w, r, http.StatusOK, cmp)
}

// sendPatch answers with the patch from the merge base mb to the commit head, and
// names both, which the patch itself doesn't.
func (h *handler) sendPatch(w http.ResponseWriter, r *http.Request, mb, head string, diff *capped) {
	w.Header().Set(mergeBaseHeader, mb)
	w.Header().Set(headOIDHeader, head)
	h.send(w, r, http.StatusOK, "text/plain; charset=utf-8", diff.buf)
}

// optIn reports whether q asks for an optional part of the answer with name=true. Its
// error is for the client.
func optIn(q url.Values, name string) (bool, error) {
	switch v := q[name]; {
	case len(v) == 0:
		return false, nil
	case len(v) == 1 && v[0] == "true":
		return true, nil
	}
	return false, fmt.Errorf("%s must be true, and given at most once", name)
}

// comparisonReview returns the review marker in snap, the snapshot that the tips of
// the comparison come from, and the last moves of the refs base and head in its index.
// All are null where review is off or has ended.
func (h *handler) comparisonReview(r *http.Request, repoID string, snap manifest.Snapshot, base, head string) (*storageapiv1.ComparisonReview, error) {
	marker, err := h.WAL.ReviewMarker(repoID, snap.Manifest)
	if err != nil {
		return nil, err
	}
	if marker == "" {
		return &storageapiv1.ComparisonReview{}, nil
	}

	ctx, cancel := context.WithTimeout(r.Context(), refSeqTimeout)
	defer cancel()
	reads := h.WAL.ReviewReads()
	review := &storageapiv1.ComparisonReview{Marker: &marker}
	for _, side := range []struct {
		rev string
		seq **uint64
	}{{head, &review.SourceSeq}, {base, &review.TargetSeq}} {
		// Null means unknown, so a damaged index doesn't refuse a comparison that
		// needs only the marker.
		if *side.seq, err = refSeq(ctx, reads, repoID, snap.Manifest, side.rev); err != nil {
			h.Log.WarnContext(r.Context(), "storage api: last move of a compared ref unknown", "route", r.Pattern, "repo", repoID, "error", err)
		}
	}
	return review, nil
}

// refSeq returns the seq of the last move of the ref that rev names, from the complete
// review index of m, or nil if rev is an object ID.
func refSeq(ctx context.Context, reads *wal.ReviewReads, repoID string, m *margitv1.Manifest, rev string) (*uint64, error) {
	if isOID(rev) {
		return nil, nil //nolint:nilnil // An object ID never moves, which is no error.
	}
	name := []byte(rev)
	if rev == "" {
		name = m.GetDefaultBranch()
	}
	key, err := reviewindex.RefKey(name)
	if err != nil {
		return nil, err
	}
	rec, found, err := reads.Lookup(ctx, repoID, m, key)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("storageapi: the review index has no record of the ref")
	}
	return &rec.Seq, nil
}

// compareFile answers the patch of one file from the merge base of two commits
// to head.
func (h *handler) compareFile(w http.ResponseWriter, r *http.Request, c *call) {
	q, err := parseFileQuery(r.URL.Query())
	if err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	var diff *capped
	var mb string
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		for _, oid := range []string{q.base, q.head} {
			commit, err := g.commit(ctx, oid)
			if err != nil {
				return err
			}
			if commit != oid {
				return notFound("commit not found")
			}
		}
		var err error
		if mb, err = g.mergeBase(ctx, q.base, q.head); err != nil {
			return err
		}
		diff, err = g.filePatch(ctx, mb, q)
		return err
	})
	if ok {
		h.sendPatch(w, r, mb, q.head, diff)
	}
}

// fileQuery is the checked query of compareFile. oldPath is empty unless the
// file was renamed.
type fileQuery struct {
	base, head, path, oldPath string
}

// parseFileQuery checks the query before any git runs. Its errors are for the
// client.
func parseFileQuery(v url.Values) (fileQuery, error) {
	for _, name := range []string{"base", "head", "path", "old_path"} {
		if n := len(v[name]); n > 1 || (n == 0 && name != "old_path") {
			return fileQuery{}, fmt.Errorf("%s must be given exactly once", name)
		}
	}
	q := fileQuery{base: v.Get("base"), head: v.Get("head"), path: v.Get("path"), oldPath: v.Get("old_path")}
	switch {
	case !isOID(q.base) || !isOID(q.head):
		return fileQuery{}, errors.New("base and head must be 40-character object IDs")
	case !validFilePath(q.path):
		return fileQuery{}, fmt.Errorf("path must be a relative path of at most %d bytes without empty, . or .. names", maxFilePath)
	case v.Has("old_path") && (!validFilePath(q.oldPath) || q.oldPath == q.path):
		return fileQuery{}, fmt.Errorf("old_path must be a relative path of at most %d bytes without empty, . or .. names, and differ from path", maxFilePath)
	}
	return q, nil
}

func validFilePath(p string) bool {
	return p != "" && len(p) <= maxFilePath && validLogPath(p)
}

// filePatch returns the patch of the one file q names between mb and q.head. A
// pathspec also matches everything under a directory of that name, so the
// patch is made only when the pathspecs match that single change.
func (g *git) filePatch(ctx context.Context, mb string, q fileQuery) (*capped, error) {
	// One path is then a directory on one side, and its pathspec matches the
	// other path too.
	if strings.HasPrefix(q.path, q.oldPath+"/") || strings.HasPrefix(q.oldPath, q.path+"/") {
		return nil, notFound("changed file not found")
	}

	args := []string{"--find-renames", "--end-of-options", mb, q.head, "--", q.path}
	if q.oldPath != "" {
		args = append(args, q.oldPath)
	}

	// The longest record that can match is a rename, such as R100, and its two
	// paths, each ending in NUL.
	limit := len("R100") + len(q.oldPath) + len(q.path) + 3
	status, err := g.capture(ctx, limit, append([]string{"diff", "--name-status", "-z"}, args...)...)
	if err != nil {
		return nil, err
	}
	if status.over {
		return nil, notFound("changed file not found")
	}
	files, err := parseNameStatus(status.tokens())
	if err != nil {
		return nil, err
	}
	if len(files) != 1 || string(files[0].PathRaw) != q.path || string(files[0].OldPathRaw) != q.oldPath {
		return nil, notFound("changed file not found")
	}
	if q.oldPath != "" {
		if err := g.checkRename(ctx, mb, q); err != nil {
			return nil, err
		}
	}

	diff, err := g.capture(ctx, maxFilePatch, append([]string{"diff"}, args...)...)
	if err != nil {
		return nil, err
	}
	if diff.over {
		return nil, &statusError{http.StatusUnprocessableEntity, "the patch is larger than 1 MiB"}
	}
	return diff, nil
}

// checkRename checks that the whole change from mb to q.head has the rename q
// names. git applies pathspecs before it looks for renames, so with them it can
// pair two files that the whole change pairs with others or not at all.
func (g *git) checkRename(ctx context.Context, mb string, q fileQuery) error {
	out, err := g.capture(ctx, maxFileList, "diff", "--name-status", "-z", "--find-renames", "--end-of-options", mb, q.head)
	if err != nil {
		return err
	}
	if out.over {
		return &statusError{http.StatusUnprocessableEntity, "the comparison has too many changed files to check the rename"}
	}
	found, err := listsRename(out.buf, q.oldPath, q.path)
	if err != nil {
		return err
	}
	if !found {
		return notFound("changed file not found")
	}
	return nil
}

// listsRename reports whether b, the output of git diff --name-status -z, has
// the rename of oldPath to path. It reads the records in place, because
// maxFileList has room for millions of them.
func listsRename(b []byte, oldPath, path string) (bool, error) {
	for len(b) > 0 {
		if _, ok := statuses[b[0]]; !ok {
			return false, fmt.Errorf("storageapi: git diff printed the status %q", b[0])
		}
		n := 2
		if b[0] == 'R' {
			n = 3
		}
		var rec [3][]byte
		for i := range n {
			var ok bool
			if rec[i], b, ok = bytes.Cut(b, []byte{0}); !ok {
				return false, errors.New("storageapi: git diff printed an incomplete record")
			}
		}
		if n == 3 && string(rec[1]) == oldPath && string(rec[2]) == path {
			return true, nil
		}
	}
	return false, nil
}

// acceptsText reports whether the request asks for text/plain, in any of
// its Accept headers and with a weight above 0.
func acceptsText(r *http.Request) bool {
	for _, h := range r.Header.Values("Accept") {
		for v := range strings.SplitSeq(h, ",") {
			mt, params, err := mime.ParseMediaType(strings.TrimSpace(v))
			if q, qerr := strconv.ParseFloat(params["q"], 64); err == nil && mt == "text/plain" && (qerr != nil || q > 0) {
				return true
			}
		}
	}
	return false
}

// capture runs git with args and keeps at most limit bytes of its output. git
// is stopped once the output passes limit, so it holds the cache lock no
// longer than it must, and the output is then marked over without an error.
// With an error it returns the output before it.
func (g *git) capture(ctx context.Context, limit int, args ...string) (*capped, error) {
	return g.captureInput(ctx, limit, nil, args...)
}

// captureInput is capture for a git that reads stdin.
func (g *git) captureInput(ctx context.Context, limit int, stdin []byte, args ...string) (*capped, error) {
	out, over, err := gitexec.Capture(ctx, limit, func(ctx context.Context) *gitexec.Cmd {
		cmd := g.command(ctx, args...)
		cmd.Stdin = bytes.NewReader(stdin)
		return cmd
	})
	return &capped{buf: out, over: over}, err
}

// mergeBase returns the best common ancestor of two commits. Histories with
// none are 404, as on GitHub.
func (g *git) mergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := g.output(ctx, "merge-base", "--end-of-options", a, b)
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) && ee.ExitCode() == 1 {
		return "", notFound("the commits have no common ancestor")
	} else if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// comparison builds the JSON comparison of base and head, whose merge base
// is mb.
func (g *git) comparison(ctx context.Context, base, head, mb string) (*storageapiv1.Comparison, error) {
	cmp := &storageapiv1.Comparison{BaseOid: base, HeadOid: head, MergeBase: mb}
	out, err := g.output(ctx, "rev-list", "--left-right", "--count", "--end-of-options", base+"..."+head)
	if err != nil {
		return nil, err
	}
	behind, ahead, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	b, errB := strconv.ParseInt(behind, 10, 64)
	a, errA := strconv.ParseInt(ahead, 10, 64)
	if errB != nil || errA != nil {
		return nil, fmt.Errorf("storageapi: rev-list printed %q", out)
	}
	cmp.BehindBy, cmp.AheadBy = b, a
	list, cut, err := g.log(ctx, "log", "-z", "--date=raw", logFormat, "--max-count="+strconv.Itoa(maxCompareCommits+1), "--end-of-options", base+".."+head)
	if err != nil {
		return nil, err
	}
	commits := list.Commits
	cmp.Truncated = cut
	if len(commits) > maxCompareCommits {
		commits, cmp.Truncated = commits[:maxCompareCommits], true
	}
	cmp.Commits = commits
	files, truncated, err := g.files(ctx, mb, head)
	if err != nil {
		return nil, err
	}
	cmp.Files, cmp.Truncated = files, cmp.Truncated || truncated
	return cmp, nil
}

// files lists the files that differ between a and b, with renames found.
// git prints the statuses and the line counts in two runs, in the same order.
func (g *git) files(ctx context.Context, a, b string) ([]storageapiv1.FileChange, bool, error) {
	status, err := g.capture(ctx, maxFileList, "diff", "--name-status", "-z", "--find-renames", "--end-of-options", a, b)
	if err != nil {
		return nil, false, err
	}
	stat, err := g.capture(ctx, maxFileList, "diff", "--numstat", "-z", "--find-renames", "--end-of-options", a, b)
	if err != nil {
		return nil, false, err
	}
	files, err := parseNameStatus(status.tokens())
	if err != nil {
		return nil, false, err
	}
	counts, err := parseNumstat(stat.tokens())
	if err != nil {
		return nil, false, err
	}
	return join(files, counts, status.over || stat.over)
}

// join adds the line counts to the files, which must list the same paths
// unless a cap cut either list, and keeps maxCompareFiles of them.
func join(files []storageapiv1.FileChange, counts []lineCount, cut bool) ([]storageapiv1.FileChange, bool, error) {
	n := min(len(files), len(counts), maxCompareFiles)
	truncated := cut || len(files) > n || len(counts) > n
	if !cut && len(files) != len(counts) {
		return nil, false, fmt.Errorf("storageapi: git diff listed %d statuses and %d counts", len(files), len(counts))
	}
	files = files[:n]
	for i := range files {
		f, c := &files[i], counts[i]
		if !bytes.Equal(c.path, f.PathRaw) {
			return nil, false, fmt.Errorf("storageapi: git diff listed %q and %q at %d", f.PathRaw, c.path, i)
		}
		f.Additions, f.Deletions = c.additions, c.deletions
	}
	return files, truncated, nil
}

var statuses = map[byte]storageapiv1.FileChangeStatus{'A': "added", 'M': "modified", 'D': "deleted", 'R': "renamed", 'T': "type_changed"}

// parseNameStatus parses git diff --name-status -z, where a rename has a
// score and two paths, old first.
func parseNameStatus(t [][]byte) ([]storageapiv1.FileChange, error) {
	var files []storageapiv1.FileChange
	for len(t) >= 2 {
		if len(t[0]) == 0 {
			return nil, errors.New("storageapi: git diff printed an empty status")
		}
		s, ok := statuses[t[0][0]]
		if !ok {
			return nil, fmt.Errorf("storageapi: git diff printed the status %q", t[0])
		}
		f := storageapiv1.FileChange{Status: s}
		if s == "renamed" {
			if len(t) < 3 {
				break
			}
			f.OldPath, f.OldPathRaw = validUTF8(t[1]), t[1]
			t = t[1:]
		}
		f.Path, f.PathRaw = validUTF8(t[1]), t[1]
		files = append(files, f)
		t = t[2:]
	}
	return files, nil
}

type lineCount struct {
	path                 []byte
	additions, deletions int64
}

// parseNumstat parses git diff --numstat -z, where a rename has an empty path
// followed by the old and the new path, and a binary file counts "-".
func parseNumstat(t [][]byte) ([]lineCount, error) {
	var counts []lineCount
	for len(t) > 0 {
		rec := t[0]
		f := bytes.SplitN(rec, []byte{'\t'}, 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("storageapi: git diff printed the count %q", rec)
		}
		c := lineCount{path: f[2], additions: -1, deletions: -1}
		t = t[1:]
		if len(c.path) == 0 {
			if len(t) < 2 {
				break
			}
			c.path, t = t[1], t[2:]
		}
		if string(f[0]) != "-" {
			var err1, err2 error
			c.additions, err1 = strconv.ParseInt(string(f[0]), 10, 64)
			c.deletions, err2 = strconv.ParseInt(string(f[1]), 10, 64)
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("storageapi: git diff printed the count %q", rec)
			}
		}
		counts = append(counts, c)
	}
	return counts, nil
}

// capped is git output that capture kept. over says that git printed more.
type capped struct {
	buf  []byte
	over bool
}

// tokens returns the NUL-terminated tokens kept, without one cut off by the
// cap.
func (c *capped) tokens() [][]byte {
	i := bytes.LastIndexByte(c.buf, 0)
	if i < 0 {
		return nil
	}
	return bytes.Split(c.buf[:i], []byte{0})
}
