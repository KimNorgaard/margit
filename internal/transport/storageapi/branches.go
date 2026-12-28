package storageapi

import (
	"context"
	"net/http"
	"slices"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const branchRefs = "refs/heads/"

// listBranches answers a page of the branches, with the commits at their tips. It
// reads the refs from the snapshot that the commits are read at.
func (h *handler) listBranches(w http.ResponseWriter, r *http.Request, c *call) {
	q := r.URL.Query()
	limit, ok := parseLimit(q)
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, badLimit)
		return
	}
	prefix, cursor := []byte(q.Get("prefix")), []byte(q.Get("cursor"))
	var (
		refs []*margitv1.Ref
		more bool
	)
	list := &storageapiv1.BranchList{Commits: []storageapiv1.Commit{}}
	ok = h.browse(w, r, c, func(ctx context.Context, g *git) error {
		refs, more = pageRefs(g.snap, limit, cursor, []byte(branchRefs), prefix)
		if len(refs) == 0 {
			return nil
		}
		oids := make([]string, len(refs))
		for i, ref := range refs {
			oids[i] = ref.GetOid()
		}

		// Git prints a commit once however many branches name it. The commits past
		// the bound are missing, and their branches are listed without one.
		log, _, err := g.log(ctx, slices.Insert(oids, 0, "log", "-z", "--date=raw", logFormat, "--no-walk=unsorted", "--end-of-options")...)
		if err != nil {
			return err
		}
		list.Commits = log.Commits
		return nil
	})
	if !ok {
		return
	}
	list.Branches = make([]storageapiv1.Ref, len(refs))
	for i, ref := range refs {
		list.Branches[i] = *toRef(ref)
	}
	if more {
		setRefsNext(w, r, limit, refs, prefix)
	}
	h.write(w, r, http.StatusOK, list)
}
