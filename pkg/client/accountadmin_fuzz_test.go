package client

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// FuzzAccountError checks that only documented refusals and conflicts escape
// ErrOutcomeUnknown, and that a conflict confirms a possible current state.
func FuzzAccountError(f *testing.F) {
	for _, seed := range []struct {
		status int
		body   string
	}{
		{403, accountErrorBody("")},
		{499, accountErrorBody("")},
		{500, accountErrorBody("")},
		{503, accountErrorBody("")},
		{503, unknownBody},
		{403, unknownBody},
		{429, unknownBody},
		{429, `{"message":"the outcome is unknown","request_id":"` + activeRepo + `"}`},
		{429, busyBody},
		{429, accountErrorBody(activeStatus)},
		{500, unknownBody},
		{501, unknownBody},
		{500, "<html>mgt_x</html>"},
		{401, `{"message":"invalid bearer mgt_x"}`},
		{403, `{"message":"invalid bearer mgt_x","request_id":"` + activeRepo + `"}`},
		{409, strings.Replace(accountErrorBody(activeStatus), accountMessage, "invalid bearer secret", 1)},
		{403, `{"message":"m","request_id":"mgt_x"}`},
		{403, `{"request_id":"` + activeRepo + `"}`},
		{409, accountErrorBody("")},
		{409, accountErrorBody("null")},
		{409, accountErrorBody(suspendedStatus)},
		{409, accountErrorBody(newerSuspension)},
		{409, accountErrorBody(activeStatus)},
		{409, accountErrorBody(neverStatus)},
		{409, accountErrorBody(activeNoCutoff)},
		{409, accountErrorBody(accountState(false, activeB, "1970-01-01T00:00:00Z"))},
		{409, accountErrorBody(accountState(false, activeB, "2026-12-23T12:01:00.5Z"))},
		{409, accountErrorBody(`{"account_id":"` + activeA + `","event_id":null,"not_before":null,"suspended":false}`)},
		{409, accountErrorBody(`{"account_id":"` + activeA + `","event_id":"","not_before":null,"suspended":true}`)},
	} {
		f.Add(seed.status, "", []byte(seed.body), false)
		f.Add(seed.status, activeB, []byte(seed.body), true)
		f.Add(seed.status, "mgt_x", []byte(seed.body), true)
	}
	refusals := []int{400, 401, 403, 404, 408, 413, 415, 422, 429, 501}

	f.Fuzz(func(t *testing.T, status int, header string, body []byte, reactivate bool) {
		lifted := ""
		if reactivate {
			lifted = accountEvent
		}
		err := accountError(status, http.Header{"X-Request-Id": {header}}, body, lifted, "secret")
		e, ok := errors.AsType[*Error](err)
		if !ok || e.StatusCode != status {
			t.Fatalf("err %v, want an *Error with status %d", err, status)
		}
		if e.Message != http.StatusText(status) {
			var sent struct {
				Message   string `json:"message"`
				RequestID string `json:"request_id"`
			}
			if json.Unmarshal(body, &sent) != nil || e.Message != sent.Message || !ulidForm.MatchString(sent.RequestID) ||
				strings.Contains(e.Message, "mgt_") || strings.Contains(e.Message, "secret") {
				t.Fatalf("message %q for the body %q", e.Message, body)
			}
		}
		if e.RequestID != "" && !ulidForm.MatchString(e.RequestID) || e.RequestID == "" && ulidForm.MatchString(header) {
			t.Fatalf("request ID %q with the header %q", e.RequestID, header)
		}

		if status == 429 && string(body) == busyBody && errors.Is(err, ErrOutcomeUnknown) {
			t.Fatal("storage's 429 left the outcome unknown")
		}
		if errors.Is(err, ErrOutcomeUnknown) {
			if e.Account != nil {
				t.Fatalf("unknown outcome with %+v", e)
			}
			return
		}
		if e.RequestID == "" || strings.Contains(e.Message, "could not establish the outcome") || strings.Contains(e.Message, "the outcome is unknown") {
			t.Fatalf("status %d should leave the outcome unknown: %+v", status, e)
		}
		if (e.Account != nil) != (status == 409) {
			t.Fatalf("status %d with account %+v", status, e.Account)
		}
		if e.Account == nil {
			var fields map[string]jsontext.Value
			if !slices.Contains(refusals, status) || json.Unmarshal(body, &fields) != nil || fields["account"] != nil {
				t.Fatalf("status %d with body %q treated as a refusal", status, body)
			}
			return
		}

		s := e.Account
		never := !s.Suspended && s.EventId == "" && s.NotBefore == nil
		changed := ulidForm.MatchString(s.EventId) && (s.Suspended || s.NotBefore != nil)
		if !ulidForm.MatchString(s.AccountId) || !never && !changed {
			t.Fatalf("impossible state %+v", s)
		}
		if nb := s.NotBefore; nb != nil && (nb.Nanosecond() != 0 || nb.Unix() < 1 || nb.Unix() >= 1<<35) {
			t.Fatalf("impossible cutoff %v", nb)
		}
		if reactivate && s.Suspended && s.EventId == accountEvent || !reactivate && (s.Suspended || never) {
			t.Fatalf("reactivate %t can't fail on %+v", reactivate, s)
		}
	})
}
