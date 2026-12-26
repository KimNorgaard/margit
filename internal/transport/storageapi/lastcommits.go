package storageapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/gitexec"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// missingTime bounds the time addMissing starts git commands in. It is under
// the 3 seconds that the web UI waits. A variable, so tests can lower it.
var missingTime = 2 * time.Second

// getLastCommits answers the last commit that changed each entry of the root
// tree, or of the tree at the path.
func (h *handler) getLastCommits(w http.ResponseWriter, r *http.Request, c *call) {
	rev, p := r.URL.Query().Get("ref"), r.PathValue("path")
	if !h.checkBrowse(w, r, rev, p) {
		return
	}
	var last *storageapiv1.LastCommits
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		commit, err := g.commit(ctx, rev)
		if err != nil {
			return err
		}
		oid, err := g.tree(ctx, commit, p)
		if err != nil {
			return err
		}
		last, err = g.lastCommits(ctx, commit, oid, p)
		if err != nil {
			return err
		}
		last.Oid = oid
		return nil
	})
	if ok {
		h.write(w, r, http.StatusOK, last)
	}
}

// lastCommits finds the last commits of the entries of tree, which is at path
// in commit.
func (g *git) lastCommits(ctx context.Context, commit, tree, path string) (*storageapiv1.LastCommits, error) {
	prefix := ""
	var pathspec []string
	if path != "" {
		prefix = path + "/"
		pathspec = []string{"--", prefix}
	}
	out, err := g.capture(ctx, maxPage, slices.Insert(pathspec, 0, "last-modified", "-z", "--show-trees", "--max-depth=0", "--end-of-options", commit)...)
	if err != nil && (ctx.Err() != nil || !errors.As(err, new(*exec.ExitError))) {
		return nil, err
	}
	// The bound can cut the last record short.
	buf := out.buf[:bytes.LastIndexByte(out.buf, 0)+1]

	// git 2.56 and 2.98 abort for some merges, with part of the output or none, when
	// commit dates aren't strictly increasing, and git before 2.54 lacks the options.
	missing := false
	if err != nil {
		if buf, missing, err = g.addMissing(ctx, buf, commit, tree, prefix); err != nil {
			return nil, err
		}
	}
	entries, oids, more, err := parseLastModified(buf, prefix)
	if err != nil {
		return nil, err
	}
	last := &storageapiv1.LastCommits{Entries: entries, Commits: []storageapiv1.Commit{}, Truncated: out.over || more || missing}
	if len(oids) == 0 {
		return last, nil
	}
	list, cut, err := g.log(ctx, slices.Insert(oids, 0, "log", "-z", "--date=raw", logFormat, "--no-walk=unsorted", "--end-of-options")...)
	if err != nil {
		return nil, err
	}
	last.Commits = list.Commits
	if cut {
		last.Truncated = true
		kept := make(map[string]bool, len(list.Commits))
		for _, c := range list.Commits {
			kept[c.Oid] = true
		}
		last.Entries = make([]storageapiv1.LastCommitEntry, 0, len(entries))
		for _, e := range entries {
			if kept[e.CommitOid] {
				last.Entries = append(last.Entries, e)
			}
		}
	}
	return last, nil
}

// addMissing appends a record to buf, output of git last-modified, for each
// entry of tree without one. It runs git log once per entry, so it stops after
// missingTime or past maxPage, and more tells whether entries are left.
func (g *git) addMissing(ctx context.Context, buf []byte, commit, tree, prefix string) (all []byte, more bool, err error) {
	found, _, _, err := parseLastModified(buf, prefix)
	if err != nil {
		return nil, false, err
	}
	have := make(map[string]bool, len(found))
	for _, e := range found {
		have[string(e.NameRaw)] = true
	}
	start := time.Now()
	var es entries
	cmd := g.command(ctx, "ls-tree", "-z", "--name-only", "--end-of-options", tree)
	cmd.Stdout = &es
	if err := gitexec.Run(cmd); err != nil {
		return nil, false, err
	}
	for name := range bytes.SplitSeq(bytes.TrimSuffix(es.buf, []byte{0}), []byte{0}) {
		if len(name) == 0 || have[string(name)] {
			continue
		}
		if len(buf) > maxPage || time.Since(start) > missingTime {
			return buf, true, nil
		}
		path := prefix + string(name)
		oid, err := g.output(ctx, "log", "--max-count=1", "--format=%H", "--end-of-options", commit, "--", path)
		if err != nil {
			return nil, false, err
		}
		buf = fmt.Appendf(buf, "%s\t%s\x00", bytes.TrimSpace(oid), path)
	}
	return buf, es.truncated, nil
}

// parseLastModified parses the output of git last-modified -z: records of a
// commit ID, a tab and a path. It returns at most maxEntries entries directly
// under prefix and each of their commits once, and whether there were more
// entries. git also prints the directories that lead to prefix, which are left
// out.
func parseLastModified(out []byte, prefix string) (entries []storageapiv1.LastCommitEntry, oids []string, more bool, err error) {
	entries = []storageapiv1.LastCommitEntry{}
	seen := map[string]bool{}
	for rec := range bytes.SplitSeq(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		id, path, ok := bytes.Cut(rec, []byte{'\t'})
		oid := string(id)
		if !ok || !isOID(oid) {
			return nil, nil, false, fmt.Errorf("storageapi: unexpected last-modified output %q", rec)
		}
		name, ok := bytes.CutPrefix(path, []byte(prefix))
		if !ok || len(name) == 0 || bytes.IndexByte(name, '/') >= 0 {
			continue
		}
		if len(entries) == maxEntries {
			return entries, oids, true, nil
		}
		entries = append(entries, storageapiv1.LastCommitEntry{Name: strings.ToValidUTF8(string(name), "\uFFFD"), NameRaw: name, CommitOid: oid})
		if !seen[oid] {
			seen[oid] = true
			oids = append(oids, oid)
		}
	}
	return entries, oids, false, nil
}
