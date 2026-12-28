package storageapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/gitexec"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxEntries bounds the entries of one tree response.
	maxEntries = 10000
	// maxPage bounds the bytes of git output or WAL entries that one tree,
	// log or WAL response is built from. Names and messages are the pusher's
	// choice, so a count alone doesn't bound memory.
	maxPage = 8 << 20
	// sniffLen is how much of a blob decides its type, as in git's own
	// binary test.
	sniffLen = 8000
)

// getTree answers the entries of the root tree, or of the tree at the path.
func (h *handler) getTree(w http.ResponseWriter, r *http.Request, c *call) {
	rev, p := r.URL.Query().Get("ref"), r.PathValue("path")
	if !h.checkBrowse(w, r, rev, p) {
		return
	}
	var tree *storageapiv1.Tree
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		commit, err := g.commit(ctx, rev)
		if err != nil {
			return err
		}
		oid, err := g.tree(ctx, commit, p)
		if err != nil {
			return err
		}
		var es entries
		cmd := g.command(ctx, "ls-tree", "-z", "-l", "--end-of-options", oid)
		cmd.Stdout = &es
		if err := gitexec.Run(cmd); err != nil {
			return err
		}
		tree = &storageapiv1.Tree{Oid: oid, Truncated: es.truncated, Entries: make([]storageapiv1.TreeEntry, 0, es.n)}
		for rec := range bytes.SplitSeq(es.buf, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			e, err := parseEntry(rec)
			if err != nil {
				return err
			}
			tree.Entries = append(tree.Entries, *e)
		}
		return nil
	})
	// The response goes out after the lock is released, so a slow client
	// doesn't hold it.
	if ok {
		h.write(w, r, http.StatusOK, tree)
	}
}

// commitOIDHeader names the commit that a file was read from, so a client can link to
// the same version after the ref moves.
const commitOIDHeader = "Margit-Commit-Oid"

// getBlob answers the bytes of the file at the path.
func (h *handler) getBlob(w http.ResponseWriter, r *http.Request, c *call) {
	rev, p := r.URL.Query().Get("ref"), r.PathValue("path")
	if !h.checkBrowse(w, r, rev, p) {
		return
	}
	h.browse(w, r, c, func(ctx context.Context, g *git) error {
		commit, err := g.commit(ctx, rev)
		if err != nil {
			return err
		}
		e, err := g.entry(ctx, commit, p)
		if err != nil {
			return err
		}
		if e == nil || e.Type != "blob" {
			return notFound("file not found")
		}
		return streamBlob(ctx, w, g, commit, e)
	})
}

// streamBlob sends blob e, which was found in commit. The headers depend on its first sniffLen bytes,
// and once they are sent, a failure aborts the connection, so the client
// never takes a short body for the whole file. Writes stop at ctx's
// deadline, because the stream runs under the cache lock and a client that
// stops reading would hold it.
func streamBlob(ctx context.Context, w http.ResponseWriter, g *git, commit string, e *storageapiv1.TreeEntry) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := g.command(ctx, "cat-file", "blob", e.Oid)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	head := make([]byte, min(e.Size, sniffLen))
	if _, err := io.ReadFull(out, head); err != nil {
		cancel()
		_ = gitexec.Wait(cmd)
		return err
	}
	if isText(head, e.Size > sniffLen) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("Content-Length", strconv.FormatInt(e.Size, 10))
	if d, ok := ctx.Deadline(); ok {
		if err := http.NewResponseController(w).SetWriteDeadline(d); err != nil {
			cancel()
			_ = gitexec.Wait(cmd)
			return err
		}
	}

	// Every error answer is behind us, and none of them names a commit.
	w.Header().Set(commitOIDHeader, commit)
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(head)
	if err == nil {
		_, err = io.Copy(w, out)
	}
	if err != nil {
		cancel()
	}
	if werr := gitexec.Wait(cmd); err != nil || werr != nil {
		// git has exited, so the cache lock may go. A short body with
		// Content-Length makes net/http close the connection anyway, and
		// this doesn't depend on it.
		panic(http.ErrAbortHandler)
	}
	return nil
}

// isText reports whether a blob that starts with head is UTF-8 text: no NUL,
// git's binary test, and valid UTF-8. When more bytes follow, a sequence cut
// off at the end of head is ignored.
func isText(head []byte, more bool) bool {
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	if more {
		for i := len(head) - 1; i >= 0 && i >= len(head)-utf8.UTFMax+1; i-- {
			if utf8.RuneStart(head[i]) {
				if !utf8.FullRune(head[i:]) {
					head = head[:i]
				}
				break
			}
		}
	}
	return utf8.Valid(head)
}

// checkBrowse checks a browse request's revision and path before any git
// runs. It answers the request and returns false when they are refused.
func (h *handler) checkBrowse(w http.ResponseWriter, r *http.Request, rev, p string) bool {
	switch {
	case strings.IndexByte(p, 0) >= 0:
		h.error(w, r, http.StatusNotFound, "not found")
	case !validRevision(rev):
		h.error(w, r, http.StatusUnprocessableEntity, badRevision)
	default:
		return true
	}
	return false
}

// tree returns the ID of the tree at path in commit, or of its root tree when
// path is empty.
func (g *git) tree(ctx context.Context, commit, path string) (string, error) {
	if path == "" {
		out, err := g.output(ctx, "rev-parse", "--verify", "--end-of-options", commit+"^{tree}")
		return strings.TrimSpace(string(out)), err
	}
	e, err := g.entry(ctx, commit, path)
	if err != nil {
		return "", err
	}
	if e == nil || e.Type != "tree" {
		return "", notFound("tree not found")
	}
	return e.Oid, nil
}

// entry returns the entry at path in commit, or nil if there is none. With
// literal pathspecs and a path without a trailing slash, ls-tree prints at
// most that one entry.
func (g *git) entry(ctx context.Context, commit, path string) (*storageapiv1.TreeEntry, error) {
	out, err := g.output(ctx, "ls-tree", "-z", "-l", "--end-of-options", commit, "--", path)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return parseEntry(bytes.TrimSuffix(out, []byte{0}))
}

// parseEntry parses one record of ls-tree -l: mode, type, OID and size, then
// a tab and the name.
func parseEntry(rec []byte) (*storageapiv1.TreeEntry, error) {
	meta, name, ok := bytes.Cut(rec, []byte{'\t'})
	f := strings.Fields(string(meta))
	if !ok || len(f) != 4 {
		return nil, fmt.Errorf("storageapi: unexpected ls-tree output %q", rec)
	}
	e := &storageapiv1.TreeEntry{
		Name: strings.ToValidUTF8(string(name), "�"), NameRaw: name, Mode: f[0], Type: storageapiv1.TreeEntryType(f[1]), Oid: f[2],
	}
	if f[1] == "blob" {
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("storageapi: unexpected ls-tree output %q", rec)
		}
		e.Size = size
	}
	return e, nil
}

// entries keeps the first maxEntries NUL-terminated records written to it, up
// to maxPage bytes, and discards the rest, so git runs to its end without
// filling memory.
type entries struct {
	buf       []byte
	n         int
	truncated bool
}

func (e *entries) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !e.truncated {
		if e.n == maxEntries {
			e.truncated = true
			break
		}
		i := bytes.IndexByte(p, 0)
		size := i + 1
		if i < 0 {
			size = len(p)
		}
		if len(e.buf)+size > maxPage {
			e.truncated = true
			e.buf = e.buf[:bytes.LastIndexByte(e.buf, 0)+1]
			break
		}
		if i < 0 {
			e.buf = append(e.buf, p...)
			break
		}
		e.buf = append(e.buf, p[:i+1]...)
		e.n++
		p = p[i+1:]
	}
	return n, nil
}
