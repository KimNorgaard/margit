package storageapi

import (
	"bytes"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// listRefs answers a page of the manifest's refs, which are sorted by name.
func (h *handler) listRefs(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q.Get("limit"))
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, badLimit)
		return
	}
	prefix, cursor := []byte(q.Get("prefix")), []byte(q.Get("cursor"))
	refs, more := pageRefs(c.snap, limit, cursor, prefix)
	list := &storageapiv1.RefList{}
	for _, ref := range refs {
		list.Refs = append(list.Refs, *toRef(ref))
	}
	if more {
		setRefsNext(w, r, limit, refs, prefix)
	}
	h.write(w, r, http.StatusOK, list)
}

// pageRefs returns the first limit refs after cursor whose names start with every
// one of prefixes, and whether there are more.
func pageRefs(snap manifest.Snapshot, limit int, cursor []byte, prefixes ...[]byte) (refs []*margitv1.Ref, more bool) {
	for _, ref := range snap.Manifest.GetRefs() {
		name := ref.GetName()
		if bytes.Compare(name, cursor) <= 0 || slices.ContainsFunc(prefixes, func(p []byte) bool { return !bytes.HasPrefix(name, p) }) {
			continue
		}
		if len(refs) == limit {
			return refs, true
		}
		refs = append(refs, ref)
	}
	return refs, false
}

// setRefsNext links to the page after refs.
func setRefsNext(w http.ResponseWriter, r *http.Request, limit int, refs []*margitv1.Ref, prefix []byte) {
	q := url.Values{}
	if len(prefix) > 0 {
		q.Set("prefix", string(prefix))
	}
	setNext(w, r, limit, string(refs[len(refs)-1].GetName()), q)
}

// getRef answers one ref. The path holds its name without refs/.
func (h *handler) getRef(w http.ResponseWriter, r *http.Request, c *call) {
	ref := findRef(c.snap, []byte("refs/"+r.PathValue("ref")))
	if ref == nil {
		h.error(w, r, http.StatusNotFound, "ref not found")
		return
	}
	h.write(w, r, http.StatusOK, toRef(ref))
}

// findRef returns the ref named name in snap, or nil.
func findRef(snap manifest.Snapshot, name []byte) *margitv1.Ref {
	refs := snap.Manifest.GetRefs()
	i, ok := slices.BinarySearchFunc(refs, name, func(ref *margitv1.Ref, n []byte) int { return bytes.Compare(ref.GetName(), n) })
	if !ok {
		return nil
	}
	return refs[i]
}

func toRef(ref *margitv1.Ref) *storageapiv1.Ref {
	return &storageapiv1.Ref{Name: strings.ToValidUTF8(string(ref.GetName()), "�"), NameRaw: ref.GetName(), Oid: ref.GetOid()}
}
