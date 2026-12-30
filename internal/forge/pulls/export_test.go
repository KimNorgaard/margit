package pulls

import (
	"net/http"
	"time"
)

var (
	ReserveApproval       = reserveApproval
	ErrApprovalComparison = errApprovalComparison
	CommitNotSent         = commitNotSent
	StoredReceipt         = MergeOperation.receipt
	ErrInconsistent       = errInconsistent
)

const (
	SelectPending           = selectPending
	SelectPendingAutomatic  = selectPendingAutomatic
	SelectCoveringAutomatic = selectCoveringAutomatic
	SelectOpenVersions      = selectOpenVersions
	AccessReserve           = accessReserve
	PageReserve             = pageReserve
	ReviewReserve           = reviewReserve
	RegisterReserve         = registerReserve
)

// SetEvery shortens the wait between rounds and the first backoff.
func (r *MergeRecovery) SetEvery(d time.Duration) { r.every = d }

// ServeReserveMerge adds the steps of the merge route before the send to a handler
// from NewHandler without merges. It answers with the reservation.
func ServeReserveMerge(served http.Handler) {
	h, ok := served.(*handler)
	if !ok {
		panic("not a handler from NewHandler")
	}
	h.mux.HandleFunc("POST "+PathPrefix+"repos/{org}/{repo}/pulls/{id}/merge", h.route(func(r *http.Request, c call) (int, any, error) {
		op, _, err := h.reserveMerge(r, c)
		return http.StatusOK, map[string]string{"operation": op.Binding.OperationId, "state": op.State}, err
	}))
}
