package storageapi

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/usecases/decide"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// issueMergeTicket answers a ticket for a merge that the forge has reserved. It writes
// nothing and looks up no registration, so a ticket doesn't show that the merge is
// allowed. No answer or log line may hold the client ID or a value of the request,
// except the repository ID, and only a 200 holds the ticket. See
// docs/adr/0110-merge-ticket-credential.md.
func (h *handler) issueMergeTicket(w http.ResponseWriter, r *http.Request, c *call) {
	if h.SealMergeTicket == nil {
		h.error(w, r, http.StatusNotImplemented, "browser merges are not enabled on this server")
		return
	}
	body, ok := h.readBody(w, r)
	if !ok {
		return
	}

	var req storageapiv1.MergeTicketRequest
	if err := unmarshal(body, &req); err != nil {
		// The decoder's own text repeats unknown member names.
		if unmarshal(body, &storageapiv1.MergeTicketRequest{}, skipValues) == nil {
			h.error(w, r, http.StatusUnprocessableEntity, "a value in the body has the wrong type or form")
		} else {
			h.error(w, r, http.StatusBadRequest, "the body must be a JSON object with a merge binding, a deadline and no other fields")
		}
		return
	}
	b := fromBinding(&req.Binding)
	err := decide.CheckBinding(b, c.forgeClient, c.repoID)
	if err == nil {
		err = h.WAL.CheckReview(c.repoID, c.snap.Manifest, b.GetMarker())
	}
	if err != nil {
		h.settled(w, r, c, wal.ReviewReceipt{}, err)
		return
	}

	ticket, err := h.SealMergeTicket(&margitv1.MergeTicket{
		SchemaVersion: 1, Org: c.org, Repo: c.repo, RepoId: c.repoID,
		PullRequestId: b.GetPullRequestId(), VersionId: b.GetVersionId(), OperationId: b.GetOperationId(),
		ForgeClientId: c.forgeClient, Deadline: timestamppb.New(req.Deadline), RequestDigest: b.GetRequestDigest(),
	})
	switch {
	case errors.Is(err, ErrInvalid):
		h.error(w, r, http.StatusUnprocessableEntity, "the deadline must be in the future and at most 16 minutes ahead")
	case err != nil:
		h.fail(w, r, err)
	default:
		h.write(w, r, http.StatusOK, &storageapiv1.MergeTicket{Ticket: ticket})
	}
}

// skipValues reads the field names of a MergeTicketRequest and skips every value. The
// decoder stops at the first malformed value, so an unknown field can follow it unseen.
var skipValues = json.WithUnmarshalers(json.UnmarshalFromFunc(func(d *jsontext.Decoder, v any) error {
	switch v.(type) {
	case *storageapiv1.MergeTicketRequest, *storageapiv1.MergeBinding:
		if d.PeekKind() == '{' {
			return errors.ErrUnsupported // Falls back to the decoder's own handling.
		}
	}
	return d.SkipValue()
}))
