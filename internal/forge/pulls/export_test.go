package pulls

import (
	"net/http"
	"time"
)

var (
	CommitNotSent = commitNotSent
	StoredReceipt = MergeOperation.receipt
)

const SelectPending = selectPending

// SetEvery shortens the wait between rounds and the first backoff.
func (r *MergeRecovery) SetEvery(d time.Duration) { r.every = d }

// ServeMerge adds a merge route to a handler from NewHandler, which has none yet. It
// answers with the reservation and sends no merge.
func ServeMerge(served http.Handler) {
	h, ok := served.(*handler)
	if !ok {
		panic("not a handler from NewHandler")
	}
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/merge", h.route(func(r *http.Request, c call) (int, any, error) {
		op, err := h.reserveMerge(r, c)
		return http.StatusOK, map[string]string{"operation": op.Binding.OperationId, "state": op.State}, err
	}))
}
