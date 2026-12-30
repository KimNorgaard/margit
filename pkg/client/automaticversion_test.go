package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// automaticRequest has a sequence that a float64 can't hold.
func automaticRequest() storageapiv1.RegisterAutomaticVersionRequest {
	return storageapiv1.RegisterAutomaticVersionRequest{
		RepositoryId: activeRepo, Marker: regMark, VersionId: regLater, PreviousVersionId: regFirst, SourceSeq: math.MaxUint64,
	}
}

func automaticAnswer() storageapiv1.AutomaticVersion {
	r := automaticRequest()
	return storageapiv1.AutomaticVersion{
		RepositoryId: r.RepositoryId, Marker: r.Marker, PullRequestId: regPull,
		VersionId: r.VersionId, PreviousVersionId: r.PreviousVersionId, SourceSeq: r.SourceSeq,
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
}

func registerAutomatic(ctx context.Context, c *Client, cred string) (*storageapiv1.AutomaticVersion, error) {
	return c.RegisterAutomaticVersion(ctx, "acme", "app", cred, regPull, automaticRequest())
}

// checkAutomaticError is checkSubmitError, and also checks that err holds no value of the
// request or the answer.
func checkAutomaticError(t *testing.T, name string, err error, unknown bool) {
	t.Helper()
	checkSubmitError(t, name, err, unknown)
	for _, value := range []string{activeRepo, regMark, regPull, regLater, regFirst, activeB, strings.Repeat("a", 40)} {
		if err != nil && strings.Contains(err.Error(), value) {
			t.Errorf("%s: err %v holds %s", name, err, value)
		}
	}
}

func TestRegisterAutomaticVersion(t *testing.T) {
	want := automaticAnswer()
	c, reqs := serveActive(t, http.StatusOK, strings.Replace(receiptJSON(t, want), "{", `{"later":1,`, 1))
	got, err := registerAutomatic(t.Context(), c, regCredential)
	if err != nil || *got != want {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	if len(*reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(*reqs))
	}
	r := (*reqs)[0]
	if r.Method != http.MethodPost || r.URL.RequestURI() != regPath+"/"+regPull+"/automatic-versions" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("%s %s with %v", r.Method, r.URL.RequestURI(), r.Header)
	}
	var sent storageapiv1.RegisterAutomaticVersionRequest
	if err := json.UnmarshalRead(r.Body, &sent, json.RejectUnknownMembers(true)); err != nil || sent != automaticRequest() {
		t.Errorf("sent %+v, %v, want %+v", sent, err, automaticRequest())
	}
}

func TestRegisterAutomaticVersionNotSent(t *testing.T) {
	c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("request sent")
		return nil, errors.New("sent")
	})})
	refused := func(name, org, repo, pull string, req storageapiv1.RegisterAutomaticVersionRequest, want error) {
		t.Helper()
		got, err := c.RegisterAutomaticVersion(t.Context(), org, repo, regCredential, pull, req)
		checkAutomaticError(t, name, err, false)
		if got != nil || !errors.Is(err, want) {
			t.Errorf("%s: got %+v, %v, want %v", name, got, err, want)
		}
	}
	for name, change := range map[string]func(*storageapiv1.RegisterAutomaticVersionRequest){
		"repository":       func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.RepositoryId = "../x" },
		"no marker":        func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.Marker = "" },
		"restored marker":  func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.Marker = "restored-" + activeA },
		"version":          func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.VersionId = strings.ToLower(regLater) },
		"previous version": func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.PreviousVersionId = "" },
		"same version":     func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.PreviousVersionId = r.VersionId },
		"sequence":         func(r *storageapiv1.RegisterAutomaticVersionRequest) { r.SourceSeq = 1 },
	} {
		req := automaticRequest()
		change(&req)
		refused(name, "acme", "app", regPull, req, ErrReceiptRequest)
	}
	for _, pull := range []string{"", "../x", regPull + "\n"} {
		refused("pull request", "acme", "app", pull, automaticRequest(), ErrReceiptRequest)
	}
	for _, name := range [][2]string{{"acme", ".."}, {"Acme", "app"}, {"api", "app"}, {"acme", "app.git"}} {
		refused("name", name[0], name[1], regPull, automaticRequest(), ErrName)
	}
}

// Only a 409 with a code of the route, in a whole error body, proves that the request
// registered nothing. No answer leads to a second request.
func TestRegisterAutomaticVersionOutcomes(t *testing.T) {
	type answer struct {
		name, body, code string
		status           int
		refused          bool
	}
	superseded := regError(CodeSuperseded)
	answers := []answer{
		{"unknown", regError(CodeOutcomeUnknown), CodeOutcomeUnknown, 503, false},

		// A proxy changed the status or the body.
		{"empty 409", "", "", 409, false},
		{"unlisted code", regError("mgt_xQ"), "", 409, false},
		{"code of another route", regError(CodeMergeRefused), "", 409, false},
		{"503 as 409", regError(CodeOutcomeUnknown), "", 409, false},
		{"cut off", superseded[:len(superseded)-1], "", 409, false},
		{"no request ID", `{"code":"superseded","message":"m"}`, "", 409, false},
		{"over the limit", strings.Repeat(" ", errorBodyLimit) + superseded, "", 409, false},
		{"answer with another status", receiptJSON(t, automaticAnswer()), "", 201, false},
	}
	codes := []string{"registration_mismatch", "registration_refused", "source_seq_ahead", "superseded", "registration_conflict", "manifest_too_large"}
	statuses := []int{307, 400, 401, 403, 404, 409, 422, 429, 500, 503}
	answers = slices.Grow(answers, 2*len(codes)+len(statuses))
	for _, code := range codes {
		answers = append(answers, answer{code, regError(code), code, 409, true}, answer{code + " as 502", regError(code), "", 502, false})
	}
	for _, status := range statuses {
		answers = append(answers, answer{fmt.Sprintf("codeless %d", status), `{"message":"` + regPull + `","request_id":"` + regLater + `"}`, "", status, false})
	}
	for _, a := range answers {
		c, reqs := serveActive(t, a.status, a.body)
		got, err := registerAutomatic(t.Context(), c, regCredential)
		checkAutomaticError(t, a.name, err, !a.refused)
		if e, ok := errors.AsType[*Error](err); !ok || got != nil || e.StatusCode != a.status || e.Code != a.code || e.RequestID != "" {
			t.Errorf("%s: got %+v, %v, want status %d with code %q and no request ID", a.name, got, err, a.status, a.code)
		}
		if len(*reqs) != 1 {
			t.Errorf("%s: %d requests, want 1", a.name, len(*reqs))
		}
	}
}

// Storage may have registered the version before a proxy damaged its answer.
func TestRegisterAutomaticVersionMalformed(t *testing.T) {
	whole := receiptJSON(t, automaticAnswer())
	bodies := map[string]string{
		"none": "", "null": "null", "array": "[]", "cut off": whole[:len(whole)-1], "data after": whole + "{}",
		"repeated field": strings.Replace(whole, "{", `{"marker":"`+regMark+`",`, 1),
		"over the limit": whole + strings.Repeat(" ", receiptsLimit),
		"sequence text":  strings.Replace(whole, "18446744073709551615", `"18446744073709551615"`, 1),
		"other sequence": strings.Replace(whole, "18446744073709551615", "18446744073709551614", 1),
	}
	fields := map[string]string{
		"repository_id": activeA, "marker": "initial-" + activeA, "pull_request_id": activeB, "version_id": regFirst, "previous_version_id": regLater,
		"source_seq": "", "source_oid": strings.Repeat("0", 40), "target_oid": strings.Repeat("B", 40), "merge_base": strings.Repeat("c", 39),
	}
	for field, other := range fields {
		for _, value := range []any{nil, map[string]any{}, "", other} {
			// The raw values keep the sequence, which a float64 would change.
			var answer map[string]any
			if err := json.Unmarshal([]byte(strings.Replace(whole, "18446744073709551615", "0", 1)), &answer); err != nil || len(answer) != len(fields) {
				t.Fatalf("%d fields, %v, want %d", len(answer), err, len(fields))
			}
			answer["source_seq"] = uint64(math.MaxUint64)
			answer[field] = value
			bodies[fmt.Sprintf("%s %v", field, value)] = receiptJSON(t, answer)
			delete(answer, field)
			bodies["no "+field] = receiptJSON(t, answer)
		}
	}
	for name, body := range bodies {
		c, _ := serveActive(t, http.StatusOK, body)
		got, err := registerAutomatic(t.Context(), c, regCredential)
		checkAutomaticError(t, name, err, true)
		if got != nil || !errors.Is(err, errReceiptResponse) {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
}

// A reply that is lost before or inside the body proves nothing, whatever its status.
// Nothing sends the request again, not even http.Transport after REFUSED_STREAM.
func TestRegisterAutomaticVersionLostReply(t *testing.T) {
	echo := fmt.Errorf("%s %s: %w", regPull, regCredential, context.DeadlineExceeded)
	for _, status := range []int{0, 200, 409} {
		n := 0
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			n++
			if status == 0 {
				return nil, echo
			}
			return &http.Response{StatusCode: status, Header: http.Header{"X-Request-Id": {regLater}}, Body: io.NopCloser(iotest.ErrReader(echo))}, nil
		})})
		_, err := registerAutomatic(t.Context(), c, regCredential)
		checkAutomaticError(t, fmt.Sprint(status), err, true)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, echo) || n != 1 {
			t.Errorf("%d: err %v after %d requests, want a deadline after 1", status, err, n)
		}
	}

	c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
	_, err := registerAutomatic(t.Context(), c, regCredential)
	checkAutomaticError(t, "refused stream", err, true)
	if n.Load() != 1 {
		t.Errorf("refused stream: %d requests, want 1", n.Load())
	}
}

// FuzzRegisterAutomaticVersion checks that every accepted answer has the values of the
// request and three commit IDs, as in the JSON.
func FuzzRegisterAutomaticVersion(f *testing.F) {
	whole := receiptJSON(f, automaticAnswer())
	for _, body := range []string{
		whole, "", "null", "{}", whole + "{}", strings.Replace(whole, regPull, activeB, 1), strings.Replace(whole, "source_oid", "Source_oid", 1),
		strings.Replace(whole, "18446744073709551615", "18446744073709551616", 1), strings.Replace(whole, "18446744073709551615", "1.8446744073709551615e19", 1),
		strings.Replace(whole, strings.Repeat("a", 40), strings.Repeat("0", 40), 1), strings.Replace(whole, `"`+strings.Repeat("c", 40)+`"`, "null", 1),
	} {
		f.Add([]byte(body))
	}
	req := automaticRequest()
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := parseAutomaticVersion(b, regPull, &req)
		if err != nil {
			if got != nil || !errors.Is(err, errReceiptResponse) {
				t.Fatalf("got %+v, %v", got, err)
			}
			return
		}
		var in storageapiv1.AutomaticVersion
		if err := json.Unmarshal(b, &in); err != nil || *got != in {
			t.Fatalf("got %+v, want %+v, %v", got, in, err)
		}
		want := automaticAnswer()
		want.SourceOid, want.TargetOid, want.MergeBase = got.SourceOid, got.TargetOid, got.MergeBase
		if *got != want {
			t.Fatalf("accepted %+v", got)
		}
		for _, oid := range []string{got.SourceOid, got.TargetOid, got.MergeBase} {
			if !commitID.MatchString(oid) || oid == strings.Repeat("0", 40) {
				t.Fatalf("accepted the commit %q", oid)
			}
		}
	})
}
