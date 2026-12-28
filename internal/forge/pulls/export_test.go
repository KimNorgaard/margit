package pulls

import (
	"net/http"
	"time"
)

var (
	CommitNotSent   = commitNotSent
	StoredReceipt   = MergeOperation.receipt
	ErrInconsistent = errInconsistent
)

const (
	SelectPending           = selectPending
	SelectPendingAutomatic  = selectPendingAutomatic
	SelectCoveringAutomatic = selectCoveringAutomatic
	SelectOpenVersions      = selectOpenVersions
	AccessReserve           = accessReserve
	PageReserve             = pageReserve
	ReviewReserve           = reviewReserve
)

// SetEvery shortens the wait between rounds and the first backoff.
func (r *MergeRecovery) SetEvery(d time.Duration) { r.every = d }

// ServeReserveMerge adds the steps of the merge route before the send to a handler
// from NewHandler. It answers with the reservation.
func ServeReserveMerge(served http.Handler) {
	addMergeRoute(served, func(h *handler, r *http.Request, c call) (int, any, error) {
		op, _, err := h.reserveMerge(r, c)
		return http.StatusOK, map[string]string{"operation": op.Binding.OperationId, "state": op.State}, err
	})
}

// ServeMerge adds the merge route to a handler from NewHandler, which doesn't serve it
// yet.
func ServeMerge(served http.Handler) { addMergeRoute(served, (*handler).mergePull) }

func addMergeRoute(served http.Handler, fn func(*handler, *http.Request, call) (int, any, error)) {
	h, ok := served.(*handler)
	if !ok {
		panic("not a handler from NewHandler")
	}
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/merge", h.route(func(r *http.Request, c call) (int, any, error) {
		return fn(h, r, c)
	}))
}
