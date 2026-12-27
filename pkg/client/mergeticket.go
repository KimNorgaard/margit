package client

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// maxMergeTicket is the most characters that a ticket has (Spec 9 appendix B.2).
const maxMergeTicket = 1024

// ticketStatus is registrationStatus for IssueMergeTicket.
var ticketStatus = map[string]int{CodeMergeRefused: http.StatusConflict}

// IssueMergeTicket asks storage for the ticket of a merge in the browser, which a person
// then confirms on storage's own page. The ticket is opaque, and the client checks only
// that it is at most 1024 characters of canonical unpadded base64url.
//
// req has the binding and the deadline of the reservation, which the caller stores before
// it calls this. credential is as for GetMergeReceipt, with the same limits on the server
// and the transport. The transport must not log or export the body of the request or the
// answer, which hold the binding and the ticket (see New). The client's token is neither
// read nor sent, because storage refuses this request with one
// (docs/adr/0110-merge-ticket-credential.md). Storage checks the deadline and the client
// doesn't, because their clocks can differ.
//
// No answer changes the reservation, so the merge stays pending after every error, also
// after CodeMergeRefused, the only Code. An *Error with status 501 means that storage has
// browser merges off, and one with 404 that the pod doesn't know the route. The client
// sends the request once. It writes nothing in storage, so sending the same one again is
// safe. The errors hold no text from the response or the transport and no value of the
// request, and an *Error has no RequestID.
func (c *Client) IssueMergeTicket(ctx context.Context, org, repo, credential string, req storageapiv1.MergeTicketRequest) (string, error) {
	one, err := c.forBinding(credential, &req.Binding)
	if err != nil {
		return "", err
	}
	path, err := registrationPath(org, repo, "/review/merge-tickets")
	if err != nil {
		return "", err
	}
	_, b, err := one.readReceipts(ctx, http.MethodPost, path, req, ticketStatus)
	if err != nil {
		return "", err
	}
	var got storageapiv1.MergeTicket
	if json.Unmarshal(b, &got) != nil || !validMergeTicket(got.Ticket) {
		return "", fmt.Errorf("%w: no well-formed ticket", errReceiptResponse)
	}
	return got.Ticket, nil
}

// validMergeTicket reports whether s has the encoding of a ticket. Only storage can
// verify what it holds.
func validMergeTicket(s string) bool {
	// The decoder skips line breaks.
	if s == "" || len(s) > maxMergeTicket || strings.ContainsAny(s, "\r\n") {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil
}
