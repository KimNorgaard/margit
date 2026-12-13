package storageapi

import (
	"bytes"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/manifest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/margit/storageapi/v1"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// listRefs answers a page of the manifest's refs, which are sorted by name.
func (h *handler) listRefs(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q.Get("limit"))
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "limit must be an integer from 1 to 100")
		return
	}
	prefix, cursor := []byte(q.Get("prefix")), []byte(q.Get("cursor"))
	list := &storageapiv1.RefList{Refs: []*storageapiv1.Ref{}}
	for _, ref := range c.snap.Manifest.GetRefs() {
		name := ref.GetName()
		if !bytes.HasPrefix(name, prefix) || bytes.Compare(name, cursor) <= 0 {
			continue
		}
		if len(list.GetRefs()) == limit {
			next := url.Values{"limit": {strconv.Itoa(limit)}, "cursor": {string(list.GetRefs()[limit-1].GetNameRaw())}}
			if len(prefix) > 0 {
				next.Set("prefix", string(prefix))
			}
			setNext(w, r, next)
			break
		}
		list.Refs = append(list.Refs, toRef(ref))
	}
	h.write(w, r, http.StatusOK, list)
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
