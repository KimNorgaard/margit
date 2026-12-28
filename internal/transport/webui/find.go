package webui

import (
	"context"
	"net/http"
	"slices"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxFound and foundBytes bound the files on a results page, because each path can
	// be as long as its author likes.
	maxFound   = 100
	foundBytes = 256 << 10
)

// finder is the search for files. Ref is the ref parameter of its form, and Files and
// Count are the results, of which there are Total. Partial is set when storage left out paths.
type finder struct {
	URL, Ref string
	Files    []foundFile
	Count    string
	Total    int
	Partial  bool
}

// foundFile is a file whose path matches. Quoted is as in refRow.
type foundFile struct{ Path, Quoted, URL string }

// newFinder returns the search for files at ref, or nil if a form can't send ref, as in
// menu.
func (v *view) newFinder(repo *storageapiv1.Repository, ref string) *finder {
	if v.plain(display(ref)) != ref {
		return nil
	}
	return &finder{URL: "/" + repo.Org + "/" + repo.Name + "/find", Ref: ref}
}

// find shows the files at a ref whose paths contain the text q. The script puts the
// same results into the search field of other pages.
func (h *handler) find(ctx context.Context, r *http.Request) (*view, error) {
	repo, ref, v, err := h.open(ctx, r)
	if err != nil {
		return nil, err
	}
	v.Template, v.Title = "find", "Go to file · "+v.Title
	v.Find = v.newFinder(repo, ref)
	if v.Find == nil {
		return nil, errNotFound
	}
	text := r.URL.Query().Get("q")
	v.Search = v.plain(display(text))
	if text == "" {
		return v, nil
	}
	list, err := h.client.ListPaths(ctx, repo.Org, repo.Name, ref)
	if err != nil {
		return nil, err
	}
	paths := matchPaths(list.PathsRaw, text)
	remaining := foundBytes
	for _, p := range paths[:min(len(paths), maxFound)] {
		file := foundFile{Path: v.plain(display(p)), Quoted: quotedRef(p), URL: pageURL(repo, "blob", ref, p)}
		size := len(file.Path) + len(file.Quoted) + len(file.URL)
		if size > remaining {
			continue // A shorter path after it may still fit.
		}
		remaining -= size
		v.Find.Files = append(v.Find.Files, file)
	}
	v.Find.Count, v.Find.Total, v.Find.Partial = count(len(paths), false, "file", "files"), len(paths), list.Truncated
	return v, nil
}

// matchPaths returns the paths that contain text in any case. Those with it in the name
// of the file come first, the closest names before the others.
func matchPaths(paths [][]byte, text string) []string {
	text = strings.ToLower(display(text))
	var ranks [4][]string
	for _, raw := range paths {
		p := string(raw)
		lower := strings.ToLower(display(p))
		if !strings.Contains(lower, text) {
			continue
		}
		name, rank := lower[strings.LastIndexByte(lower, '/')+1:], 3
		switch {
		case name == text:
			rank = 0
		case strings.HasPrefix(name, text):
			rank = 1
		case strings.Contains(name, text):
			rank = 2
		}
		ranks[rank] = append(ranks[rank], p)
	}
	return slices.Concat(ranks[:]...)
}
