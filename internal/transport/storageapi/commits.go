package storageapi

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// logFormat prints a commit as logFields NUL-terminated fields, with -z
// ending the last one. Messages can't hold NUL, because fsck refuses it on
// push.
const (
	logFormat = "--format=%H%x00%P%x00%an%x00%ae%x00%ad%x00%cn%x00%ce%x00%cd%x00%B"
	logFields = 9

	commitTooLarge = "the commit is larger than 8 MiB"
)

// listCommits answers a page of the history of ref, or of the commits in it
// that touch path. The cursor holds the commit the walk starts at and the
// number of commits already returned, so a ref that moves between pages
// doesn't change the walk.
func (h *handler) listCommits(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	rev, p := q.Get("ref"), q.Get("path")
	limit, ok := parseLimit(q.Get("limit"))
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, badLimit)
		return
	}
	start, skip, ok := parseLogCursor(q.Get("cursor"))
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "invalid cursor")
		return
	}
	if !validLogPath(p) {
		h.error(w, r, http.StatusUnprocessableEntity, "path must be a relative path without empty, . or .. names")
		return
	}
	if !h.checkBrowse(w, r, rev, "") {
		return
	}
	signed, err := optIn(q, "signatures")
	if err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if start != "" {
		rev = start
	}
	var s signers
	if signed {
		s = h.loadSigners(r, c)
	}
	var objects map[string][]byte
	var list *storageapiv1.CommitList
	var commit string
	var cut bool
	ok = h.browse(w, r, c, func(ctx context.Context, g *git) error {
		var err error
		if commit, err = g.commit(ctx, rev); err != nil {
			return err
		}
		args := []string{"log", "-z", "--date=raw", logFormat, "--skip=" + strconv.Itoa(skip), "--max-count=" + strconv.Itoa(limit+1), "--end-of-options", commit}
		if p != "" {
			args = append(args, "--", p)
		}
		if list, cut, err = g.log(ctx, args...); err == nil && signed {
			objects, err = g.commitObjects(ctx, list.Commits[:min(limit, len(list.Commits))])
		}
		return err
	})
	if !ok {
		return
	}
	if cut && len(list.Commits) == 0 {
		h.error(w, r, http.StatusUnprocessableEntity, commitTooLarge)
		return
	}
	if cut || len(list.Commits) > limit {
		list.Commits = list.Commits[:min(limit, len(list.Commits))]
		q := url.Values{}
		if p != "" {
			q.Set("path", p)
		}
		if signed {
			q.Set("signatures", "true")
		}
		setNext(w, r, limit, commit+"."+strconv.Itoa(skip+len(list.Commits)), q)
	}
	if signed {
		s.addSignatures(list.Commits, objects)
	}
	h.write(w, r, http.StatusOK, list)
}

// getCommit answers one commit. An object that isn't a commit, such as a
// tag, is 404 rather than the commit it peels to.
func (h *handler) getCommit(w http.ResponseWriter, r *http.Request, c *call) {
	oid := r.PathValue("oid")
	if !isOID(oid) {
		h.error(w, r, http.StatusUnprocessableEntity, "not a 40-character object ID")
		return
	}
	signed, err := optIn(r.URL.Query(), "signatures")
	if err != nil {
		h.error(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	var s signers
	if signed {
		s = h.loadSigners(r, c)
	}
	var objects map[string][]byte
	var list *storageapiv1.CommitList
	var cut bool
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		commit, err := g.commit(ctx, oid)
		if err != nil {
			return err
		}
		if commit != oid {
			return notFound("commit not found")
		}
		list, cut, err = g.log(ctx, "log", "-z", "--date=raw", logFormat, "--max-count=1", "--end-of-options", commit)
		if err == nil && signed {
			objects, err = g.commitObjects(ctx, list.Commits)
		}
		return err
	})
	if !ok {
		return
	}
	if cut {
		h.error(w, r, http.StatusUnprocessableEntity, commitTooLarge)
		return
	}
	if len(list.Commits) != 1 {
		h.fail(w, r, fmt.Errorf("storageapi: git log of %s printed %d commits", oid, len(list.Commits)))
		return
	}
	if signed {
		s.addSignatures(list.Commits, objects)
	}
	h.write(w, r, http.StatusOK, &list.Commits[0])
}

// parseLogCursor parses a cursor of the form <oid>.<skip>. An empty cursor
// starts at the beginning. git refuses a skip past a 32-bit int.
func parseLogCursor(s string) (start string, skip int, ok bool) {
	if s == "" {
		return "", 0, true
	}
	start, n, found := strings.Cut(s, ".")
	skip, err := strconv.Atoi(n)
	return start, skip, found && isOID(start) && err == nil && skip > 0 && skip <= math.MaxInt32-maxLimit
}

// validLogPath reports whether p, if set, is a clean relative path.
func validLogPath(p string) bool {
	if p == "" {
		return true
	}
	for name := range strings.SplitSeq(p, "/") {
		if name == "" || name == "." || name == ".." || strings.IndexByte(name, 0) >= 0 {
			return false
		}
	}
	return true
}

// log runs git log with args, which must print logFormat with -z and
// --date=raw, and parses its output. cut is true when the output passed
// maxPage, and the list then holds only the commits before that point.
func (g *git) log(ctx context.Context, args ...string) (list *storageapiv1.CommitList, cut bool, err error) {
	out, err := g.capture(ctx, maxPage, args...)
	if err != nil {
		return nil, false, err
	}
	if out.over {
		out.buf = wholeCommits(out.buf)
	}
	list, err = parseLog(out.buf)
	return list, out.over, err
}

// wholeCommits returns the part of b, output of git log with logFormat and
// -z, that ends with its last complete commit.
func wholeCommits(b []byte) []byte {
	end, fields := 0, 0
	for i, c := range b {
		if c != 0 {
			continue
		}
		if fields++; fields%logFields == 0 {
			end = i + 1
		}
	}
	return b[:end]
}

// parseLog parses the output of git log with logFormat, -z and --date=raw.
func parseLog(out []byte) (*storageapiv1.CommitList, error) {
	f := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	list := &storageapiv1.CommitList{Commits: make([]storageapiv1.Commit, 0, len(f)/logFields)}
	if len(out) == 0 {
		return list, nil
	}
	if len(f)%logFields != 0 {
		return nil, fmt.Errorf("storageapi: git log printed %d fields", len(f))
	}
	for ; len(f) > 0; f = f[logFields:] {
		author, err := signature(f[2], f[3], f[4])
		if err != nil {
			return nil, err
		}
		committer, err := signature(f[5], f[6], f[7])
		if err != nil {
			return nil, err
		}
		list.Commits = append(list.Commits, storageapiv1.Commit{
			Oid: string(f[0]), Parents: strings.Fields(string(f[1])), Author: author, Committer: committer, Message: validUTF8(f[8]),
		})
	}
	return list, nil
}

// signature builds a Signature from a name, an email and a raw date, which
// is Unix seconds and an offset.
func signature(name, email, date []byte) (storageapiv1.Signature, error) {
	secs, tz, _ := strings.Cut(string(date), " ")
	t, err := strconv.ParseInt(secs, 10, 64)
	if err != nil {
		return storageapiv1.Signature{}, fmt.Errorf("storageapi: git log printed the date %q", date)
	}
	return storageapiv1.Signature{Name: validUTF8(name), Email: validUTF8(email), Time: t, TzOffset: tz}, nil
}

func validUTF8(b []byte) string { return strings.ToValidUTF8(string(b), "�") }
