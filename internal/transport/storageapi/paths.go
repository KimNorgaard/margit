package storageapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxPaths bounds the paths of one response, and maxPage their bytes.
	maxPaths = 100000

	// pathMeta is what ls-tree prints for a path besides the path: mode, type, object
	// ID, three separators and a NUL.
	pathMeta = 6 + 4 + 40 + 3 + 1
)

// listPaths answers the paths of all files at a revision.
func (h *handler) listPaths(w http.ResponseWriter, r *http.Request, c *call) {
	rev := r.URL.Query().Get("ref")
	if !h.checkBrowse(w, r, rev, "") {
		return
	}
	var list *storageapiv1.PathList
	ok := h.browse(w, r, c, func(ctx context.Context, g *git) error {
		commit, err := g.commit(ctx, rev)
		if err != nil {
			return err
		}
		out, err := g.capture(ctx, maxPage+maxPaths*pathMeta, "ls-tree", "-r", "-z", "--end-of-options", commit)
		if err != nil {
			return err
		}
		list, err = parsePaths(out.buf, out.over)
		return err
	})
	if ok {
		h.write(w, r, http.StatusOK, list)
	}
}

// parsePaths returns the paths of the files in the output of ls-tree -r -z. cut tells
// that the output was cut off, at any byte.
func parsePaths(out []byte, cut bool) (*storageapiv1.PathList, error) {
	list := &storageapiv1.PathList{PathsRaw: [][]byte{}, Truncated: cut}
	size := 0
	for len(out) > 0 {
		rec, rest, ok := bytes.Cut(out, []byte{0})
		if !ok {
			if cut {
				break
			}
			return nil, fmt.Errorf("storageapi: unexpected ls-tree output %q", rec)
		}
		out = rest
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})
		f := bytes.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("storageapi: unexpected ls-tree output %q", rec)
		}

		// A submodule has no content here.
		if storageapiv1.TreeEntryType(f[1]) != storageapiv1.TreeEntryTypeBlob {
			continue
		}
		size += len(path)
		if len(list.PathsRaw) == maxPaths || size > maxPage {
			list.Truncated = true
			break
		}
		list.PathsRaw = append(list.PathsRaw, path)
	}
	return list, nil
}
