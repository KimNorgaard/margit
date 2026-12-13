package storageapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os/exec"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/gitexec"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
)

const (
	// maxCompareCommits and maxCompareFiles bound a comparison, as GitHub's
	// do.
	maxCompareCommits = 250
	maxCompareFiles   = 300
	// maxPatch bounds a patch, which is read whole before the response.
	maxPatch = 10 << 20
	// maxFileList bounds what git's file lists keep. maxCompareFiles
	// entries of two long paths fit in it.
	maxFileList = 8 << 20
)

// compare answers what head adds to base since their merge base, as JSON or,
// for Accept: text/plain, as a patch.
func (h *handler) compare(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	base, head := q.Get("base"), q.Get("head")
	if !h.checkBrowse(w, r, base, "") || !h.checkBrowse(w, r, head, "") {
		return
	}
	patch := acceptsText(r)
	var cmp *storageapiv1.Comparison
	var diff *capped
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		b, err := g.commit(ctx, base)
		if err != nil {
			return err
		}
		hd, err := g.commit(ctx, head)
		if err != nil {
			return err
		}
		mb, err := g.mergeBase(ctx, b, hd)
		if err != nil {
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
		cmp, err = g.comparison(ctx, b, hd, mb)
		return err
	})
	if !ok {
		return
	}
	if patch {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(diff.buf); err != nil { //nolint:gosec,nolintlint // G705: sent as text/plain with nosniff and CSP sandbox. gosec reports it on some runs only.
			h.Log.DebugContext(r.Context(), "write response", "error", err)
		}
		return
	}
	h.write(w, r, http.StatusOK, cmp)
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
func (g *git) capture(ctx context.Context, limit int, args ...string) (*capped, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := &capped{max: limit, stop: cancel}
	cmd := g.command(ctx, args...)
	cmd.Stdout = out
	if err := gitexec.Run(cmd); err != nil && !out.over {
		return nil, err
	}
	return out, nil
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
	cmp := &storageapiv1.Comparison{MergeBase: mb}
	out, err := g.output(ctx, "rev-list", "--left-right", "--count", "--end-of-options", base+"..."+head)
	if err != nil {
		return nil, err
	}
	behind, ahead, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	if cmp.BehindBy, err = strconv.ParseInt(behind, 10, 64); err != nil {
		return nil, fmt.Errorf("storageapi: rev-list printed %q", out)
	}
	if cmp.AheadBy, err = strconv.ParseInt(ahead, 10, 64); err != nil {
		return nil, fmt.Errorf("storageapi: rev-list printed %q", out)
	}
	list, err := g.log(ctx, "log", "-z", "--date=raw", logFormat, "--max-count="+strconv.Itoa(maxCompareCommits+1), "--end-of-options", base+".."+head)
	if err != nil {
		return nil, err
	}
	commits := list.GetCommits()
	if len(commits) > maxCompareCommits {
		commits, cmp.Truncated = commits[:maxCompareCommits], true
	}
	cmp.Commits = commits
	files, truncated, err := g.files(ctx, mb, head)
	if err != nil {
		return nil, err
	}
	cmp.Files, cmp.Truncated = files, cmp.GetTruncated() || truncated
	return cmp, nil
}

// files lists the files that differ between a and b, with renames found.
// git prints the statuses and the line counts in two runs, in the same order.
func (g *git) files(ctx context.Context, a, b string) ([]*storageapiv1.FileChange, bool, error) {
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
func join(files []*storageapiv1.FileChange, counts []lineCount, cut bool) ([]*storageapiv1.FileChange, bool, error) {
	n := min(len(files), len(counts), maxCompareFiles)
	truncated := cut || len(files) > n || len(counts) > n
	if !cut && len(files) != len(counts) {
		return nil, false, fmt.Errorf("storageapi: git diff listed %d statuses and %d counts", len(files), len(counts))
	}
	files = files[:n]
	for i, f := range files {
		c := counts[i]
		if !bytes.Equal(c.path, f.GetPathRaw()) {
			return nil, false, fmt.Errorf("storageapi: git diff listed %q and %q at %d", f.GetPathRaw(), c.path, i)
		}
		f.Additions, f.Deletions = c.additions, c.deletions
	}
	return files, truncated, nil
}

var statuses = map[byte]string{'A': "added", 'M': "modified", 'D': "deleted", 'R': "renamed", 'T': "type_changed"}

// parseNameStatus parses git diff --name-status -z, where a rename has a
// score and two paths, old first.
func parseNameStatus(t [][]byte) ([]*storageapiv1.FileChange, error) {
	var files []*storageapiv1.FileChange
	for len(t) >= 2 {
		if len(t[0]) == 0 {
			return nil, errors.New("storageapi: git diff printed an empty status")
		}
		s, ok := statuses[t[0][0]]
		if !ok {
			return nil, fmt.Errorf("storageapi: git diff printed the status %q", t[0])
		}
		f := &storageapiv1.FileChange{Status: s}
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

// capped keeps the first max bytes written to it and discards the rest. stop,
// if set, is called once the rest begins.
type capped struct {
	buf  []byte
	max  int
	over bool
	stop func()
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), c.max-len(c.buf))
	c.buf = append(c.buf, p[:n]...)
	if n < len(p) && !c.over {
		c.over = true
		if c.stop != nil {
			c.stop()
		}
	}
	return len(p), nil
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
