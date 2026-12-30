package storageapi

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// receiptNotFound is the error code that tells a missing receipt from an older pod
// without the route.
const receiptNotFound = "receipt_not_found"

// receiptTimeout bounds the read of the manifest, including both automatic version routes,
// and the index reads for receipts, merge tickets and moved versions.
var receiptTimeout = 30 * time.Second

// getMerge answers the receipt that the forge client has under an operation ID. As in
// cancelMerge, no error or log line may hold the client ID or a value of a binding,
// except the repository ID.
func (h *handler) getMerge(w http.ResponseWriter, r *http.Request, c *call) {
	repoID, ok := h.receiptRequest(w, r)
	if !ok {
		return
	}
	id := r.PathValue("operation_id")
	if !ulid.Valid(id) {
		h.error(w, r, http.StatusUnprocessableEntity, "the operation ID must be a ULID")
		return
	}

	var receipt *storageapiv1.MergeReceipt
	if !h.readReceipts(w, r, c, repoID, func(ctx context.Context, m *margitv1.Manifest) error {
		got, found, err := h.WAL.ReviewReads().MergeReceipt(ctx, c.repoID, m, c.forgeClient, id)
		if err != nil || !found {
			return err
		}
		receipt, err = toMergeReceipt(got)
		return err
	}) {
		return
	}
	if receipt == nil {
		h.errorCode(w, r, http.StatusNotFound, receiptNotFound, "no receipt, which doesn't prove that the merge failed")
		return
	}
	h.write(w, r, http.StatusOK, receipt)
}

// listMerges answers a page of the forge client's receipts, under the rule of getMerge
// for errors. The cursor is the operation ID of the last receipt of the page before.
func (h *handler) listMerges(w http.ResponseWriter, r *http.Request, c *call) {
	repoID, ok := h.receiptRequest(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, ok := parseLimit(q)
	if !ok {
		h.error(w, r, http.StatusUnprocessableEntity, "limit must be an integer from 1 to 100")
		return
	}
	after := q.Get("cursor")
	if after != "" && !ulid.Valid(after) {
		h.error(w, r, http.StatusUnprocessableEntity, "invalid cursor")
		return
	}

	list := &storageapiv1.MergeReceiptList{}
	var more bool
	if !h.readReceipts(w, r, c, repoID, func(ctx context.Context, m *margitv1.Manifest) error {
		var page []wal.ReviewReceipt
		var err error
		page, more, err = h.WAL.ReviewReads().MergeReceipts(ctx, c.repoID, m, c.forgeClient, after, limit)
		if err != nil {
			return err
		}
		list.Receipts = make([]storageapiv1.MergeReceipt, len(page))
		for i, got := range page {
			receipt, err := toMergeReceipt(got)
			if err != nil {
				return err
			}
			list.Receipts[i] = *receipt
		}
		return nil
	}) {
		return
	}
	if more {
		last := list.Receipts[len(list.Receipts)-1].Binding.OperationId
		setNext(w, r, limit, last, url.Values{"repository_id": {repoID}})
	}
	h.write(w, r, http.StatusOK, list)
}

// receiptRequest returns the repository ID in the query, and refuses a malformed query
// and a body with any field. It answers the request and returns false when the request may not go on.
func (h *handler) receiptRequest(w http.ResponseWriter, r *http.Request) (repoID string, ok bool) {
	if !h.query(w, r) {
		return "", false
	}
	if r.ContentLength != 0 {
		b, ok := h.readBody(w, r)
		if !ok {
			return "", false
		}
		// The decoder's own text repeats unknown member names.
		if unmarshal(b, &struct{}{}) != nil {
			h.error(w, r, http.StatusBadRequest, "the route takes no body fields")
			return "", false
		}
	}
	ids := r.URL.Query()["repository_id"]
	if len(ids) != 1 || !ulid.Valid(ids[0]) {
		h.error(w, r, http.StatusUnprocessableEntity, "repository_id must be given exactly once and be a ULID")
		return "", false
	}
	return ids[0], true
}

// forgeManifest checks the manifest before the body. Automatic registration reads
// it again for the commit. The other routes use this snapshot for the answer.
// Any failure is a 500, also a timeout. See
// docs/adr/0108-merge-receipt-credentials.md and docs/adr/0110-merge-ticket-credential.md.
func (h *handler) forgeManifest(w http.ResponseWriter, r *http.Request, c *call) bool {
	ctx, cancel := context.WithTimeout(r.Context(), receiptTimeout)
	defer cancel()
	snap, err := h.Guard.Read(ctx, c.repoID)
	if err != nil {
		if c.route.caller == automaticForge {
			// A damaged manifest can name private refs in its error.
			err = automaticFailure("read manifest", c.repoID, err)
		}
		h.fail(w, r, err)
		return false
	}
	c.snap = snap
	return true
}

// readReceipts runs read on the request's manifest if repoID, from the request, is the
// repository's ID. It answers the request and returns false on any error, so an index
// that can't answer never looks like one without receipts.
//
// It compares no marker, so that receipts can be read after a restore. See
// docs/adr/0087-review-storage.md.
func (h *handler) readReceipts(w http.ResponseWriter, r *http.Request, c *call, repoID string, read func(context.Context, *margitv1.Manifest) error) bool {
	if repoID != c.repoID {
		h.error(w, r, http.StatusConflict, otherRepository)
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), receiptTimeout)
	defer cancel()
	if err := read(ctx, c.snap.Manifest); err != nil {
		h.receiptsFailed(w, r, c, err)
		return false
	}
	return true
}

func (h *handler) receiptsFailed(w http.ResponseWriter, r *http.Request, c *call, err error) {
	switch {
	case errors.Is(err, wal.ErrReviewUnavailable):
		h.error(w, r, http.StatusConflict, "review is not enabled in this repository, so it has no receipts to read")
	case errors.Is(err, context.DeadlineExceeded):
		h.Log.WarnContext(r.Context(), "storage api: reading receipts timed out", "route", r.Pattern, "repo", c.repoID, "error", err)
		h.error(w, r, http.StatusServiceUnavailable, "the request took too long, try again")
	default:
		h.fail(w, r, err)
	}
}
