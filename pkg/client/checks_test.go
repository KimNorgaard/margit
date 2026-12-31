package client

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	checksPath = "/-/api/v1/repos/acme/app/review/checks"
	checkID    = "01JF0000000000000000000031"
	checkLink  = "https://ci.example/run/7f3a?id=1#log"
)

var checkOID = strings.Repeat("a", 40)

func checkReport() storageapiv1.CheckReport {
	return storageapiv1.CheckReport{
		RepositoryId: activeRepo, Marker: regMark, Commit: checkOID, Context: "ci/build", State: storageapiv1.CheckStateSuccess,
		Id: checkID, After: ptr(uint64(7)), Description: ptr("42 <tests> & more"), TargetUrl: ptr(checkLink),
	}
}

// checkResult is the result of checkReport.
func checkResult() storageapiv1.CheckResult {
	return storageapiv1.CheckResult{
		Context: "ci/build", Reporter: "serviceaccount:ci", State: storageapiv1.CheckStateSuccess, Id: checkID, After: 7, Seq: 9,
		Description: "42 <tests> & more", TargetUrl: checkLink,
	}
}

func checkJSON(tb testing.TB, v any) string {
	tb.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

func report(ctx context.Context, c *Client, r storageapiv1.CheckReport) (*storageapiv1.CheckResult, error) {
	return c.ReportCheck(ctx, "acme", "app", r)
}

// checkReportError checks that err is an unknown outcome exactly if unknown is set, and
// holds neither the token nor a value of the report.
func checkReportError(t *testing.T, name string, got *storageapiv1.CheckResult, err error, unknown bool) {
	t.Helper()
	if got != nil || err == nil || errors.Is(err, ErrOutcomeUnknown) != unknown {
		t.Fatalf("%s: got %+v, err %v, want an unknown outcome: %t", name, got, err, unknown)
	}
	for _, s := range []string{"mgt_", "7f3a", "tests", checkID} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("%s: err holds %q: %v", name, s, err)
		}
	}
}

func TestReportCheck(t *testing.T) {
	c, rec, n := serve(t, http.StatusOK, checkJSON(t, checkResult()), nil)
	c.token = static("mgt_xQ")
	got, err := report(t.Context(), c, checkReport())
	if err != nil || *got != checkResult() {
		t.Fatalf("got %+v, %v", got, err)
	}
	var sent storageapiv1.CheckReport
	if err := json.Unmarshal([]byte(rec.body), &sent, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if checkJSON(t, sent) != checkJSON(t, checkReport()) || rec.method != "POST" || rec.path != checksPath || rec.auth != "Bearer mgt_xQ" || n.Load() != 1 {
		t.Errorf("%d requests, last %+v", n.Load(), rec)
	}

	// The first report of a check replaces nothing, and says so.
	first, result := checkReport(), checkResult()
	first.After, first.Description, first.TargetUrl = ptr(uint64(0)), nil, nil
	result.After, result.Description, result.TargetUrl = 0, "", ""
	c, rec, _ = serve(t, http.StatusOK, checkJSON(t, result), nil)
	c.token = static("mgt_xQ")
	if got, err := report(t.Context(), c, first); err != nil || *got != result {
		t.Errorf("first: got %+v, %v", got, err)
	}
	if !strings.Contains(rec.body, `"after":0`) || strings.Contains(rec.body, "description") || strings.Contains(rec.body, "target_url") {
		t.Errorf("first: body %s", rec.body)
	}
}

func TestReportCheckNotSent(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, checkJSON(t, checkResult()), nil)
	c.token = static("mgt_xQ")
	for name, change := range map[string]func(*storageapiv1.CheckReport){
		"no after":            func(r *storageapiv1.CheckReport) { r.After = nil },
		"after the creation":  func(r *storageapiv1.CheckReport) { r.After = ptr(uint64(1)) },
		"repository":          func(r *storageapiv1.CheckReport) { r.RepositoryId = "app" },
		"marker":              func(r *storageapiv1.CheckReport) { r.Marker = "" },
		"commit":              func(r *storageapiv1.CheckReport) { r.Commit = "main" },
		"no context":          func(r *storageapiv1.CheckReport) { r.Context = "" },
		"no state":            func(r *storageapiv1.CheckReport) { r.State = "" },
		"no ID":               func(r *storageapiv1.CheckReport) { r.Id = "" },
		"broken description":  func(r *storageapiv1.CheckReport) { r.Description = ptr("\xe9") },
		"password in link":    func(r *storageapiv1.CheckReport) { r.TargetUrl = ptr("https://ci:7f3a@ci.example/") },
		"credential in query": func(r *storageapiv1.CheckReport) { r.TargetUrl = ptr("https://ci.example/?token=7f3a") },
	} {
		r := checkReport()
		change(&r)
		got, err := report(t.Context(), c, r)
		checkReportError(t, name, got, err, false)
		if !errors.Is(err, ErrCheckRequest) {
			t.Errorf("%s: err %v, want ErrCheckRequest", name, err)
		}
	}

	for _, repo := range []string{"", "..", "a/b", "App", "app.git"} {
		if _, err := c.ReportCheck(t.Context(), "acme", repo, checkReport()); !errors.Is(err, ErrName) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("repository %q: err %v, want ErrName", repo, err)
		}
	}
	for _, tok := range []string{"", "opaque", "mgt_x", "mgt_xQ\n"} {
		c.token = static(tok)
		got, err := report(t.Context(), c, checkReport())
		checkReportError(t, "token", got, err, false)
		if !errors.Is(err, ErrCheckRequest) {
			t.Errorf("token %q: err %v, want ErrCheckRequest", tok, err)
		}
	}

	// The source can fail with an error of this package.
	c.token = func(context.Context) (string, error) { return "", fmt.Errorf("mgt_xQ: %w", ErrOutcomeUnknown) }
	got, err := report(t.Context(), c, checkReport())
	checkReportError(t, "token source", got, err, false)
	if n.Load() != 0 {
		t.Errorf("%d requests, want none", n.Load())
	}
}

// Only a 409 with a code of the route proves that the request recorded nothing.
func TestReportCheckOutcomes(t *testing.T) {
	body := func(code string) string {
		return fmt.Sprintf(`{"code":%q,"message":"mgt_xQ %s","request_id":%q}`, code, checkLink, activeB)
	}
	codeless := `{"message":"conflict","request_id":"` + activeB + `"}`
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		code    string
		unknown bool
	}{
		{"refused", 409, body(CodeCheckRefused), CodeCheckRefused, false},
		{"conflict", 409, body(CodeCheckConflict), CodeCheckConflict, false},
		{"busy", 409, body(CodeCheckBusy), CodeCheckBusy, false},
		{"busy with wrong status", 503, body(CodeCheckBusy), "", true},
		{"busy without request ID", 409, `{"code":"check_busy","message":"m"}`, "", true},
		{"no room", 409, body(CodeManifestTooLarge), CodeManifestTooLarge, false},
		{"unknown", 503, body(CodeOutcomeUnknown), CodeOutcomeUnknown, true},
		{"409 without a code", 409, codeless, "", true},
		{"409 with another route's code", 409, body(CodeListChanged), "", true},
		{"409 with the code of a 503", 409, body(CodeOutcomeUnknown), "", true},
		{"409 without a request ID", 409, `{"code":"check_conflict","message":"m"}`, "", true},
		{"409 cut off", 409, body(CodeCheckConflict)[:40], "", true},
		{"code with another status", 503, body(CodeCheckConflict), "", true},
		{"503", 503, codeless, "", true},
		{"429", 429, codeless, "", true},
		{"401", 401, codeless, "", true},
		{"403", 403, codeless, "", true},
		{"404", 404, codeless, "", true},
		{"422", 422, codeless, "", true},
		{"500", 500, codeless, "", true},
		{"redirect", 307, "", "", true},
		{"201", 201, checkJSON(t, checkResult()), "", true},
	} {
		c, _, n := serve(t, tc.status, tc.body, http.Header{"Location": {"/elsewhere"}})
		c.token = static("mgt_xQ")
		got, err := report(t.Context(), c, checkReport())
		checkReportError(t, tc.name, got, err, tc.unknown)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != tc.status || e.Code != tc.code {
			t.Errorf("%s: err %+v, want status %d and code %q", tc.name, e, tc.status, tc.code)
		}
		if n.Load() != 1 {
			t.Errorf("%s: %d requests, want 1", tc.name, n.Load())
		}
	}
}

// A 200 with anything but the reported values doesn't settle the outcome.
func TestReportCheckMalformed(t *testing.T) {
	valid := checkJSON(t, checkResult())
	bodies := map[string]string{
		"empty": "", "null": "null", "object": "{}", "cut off": valid[:len(valid)-1], "two": valid + valid,
		"too large":      strings.TrimSuffix(valid, "}") + `,"x":"` + strings.Repeat("x", errorBodyLimit) + `"}`,
		"repeated field": strings.TrimSuffix(valid, "}") + `,"seq":10}`,
	}
	for name, change := range map[string]func(*storageapiv1.CheckResult){
		"context":     func(r *storageapiv1.CheckResult) { r.Context = "ci/lint" },
		"state":       func(r *storageapiv1.CheckResult) { r.State = storageapiv1.CheckStateFailure },
		"ID":          func(r *storageapiv1.CheckResult) { r.Id = activeA },
		"after":       func(r *storageapiv1.CheckResult) { r.After = 6 },
		"description": func(r *storageapiv1.CheckResult) { r.Description = "" },
		"link":        func(r *storageapiv1.CheckResult) { r.TargetUrl = "" },
		"reporter":    func(r *storageapiv1.CheckResult) { r.Reporter = regAlice },
		"reserved":    func(r *storageapiv1.CheckResult) { r.Reporter = "serviceaccount:api" },
		"seq":         func(r *storageapiv1.CheckResult) { r.Seq = 7 },
	} {
		r := checkResult()
		change(&r)
		bodies[name] = checkJSON(t, r)
	}
	for name, body := range bodies {
		c, _, _ := serve(t, http.StatusOK, body, nil)
		c.token = static("mgt_xQ")
		got, err := report(t.Context(), c, checkReport())
		checkReportError(t, name, got, err, true)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusOK {
			t.Errorf("%s: err %v, want the status", name, err)
		}
	}

	// A lost value must not match one that the report leaves out.
	first, result := checkReport(), checkResult()
	first.After, first.Description, first.TargetUrl = ptr(uint64(0)), nil, nil
	result.After, result.Description, result.TargetUrl = 0, "", ""
	for _, field := range []string{`"after":0`, `"description":""`, `"target_url":""`} {
		name, _, _ := strings.Cut(field, ":")
		body := checkJSON(t, result)
		if !strings.Contains(body, field) {
			t.Fatalf("%s isn't in %s", field, body)
		}
		for _, other := range []string{name + ":null", `"x":0`} {
			c, _, _ := serve(t, http.StatusOK, strings.Replace(body, field, other, 1), nil)
			c.token = static("mgt_xQ")
			got, err := report(t.Context(), c, first)
			checkReportError(t, field+" as "+other, got, err, true)
		}
	}
}

// After a lost reply, the caller sends the same report again, and the second request is
// byte for byte the first. The client doesn't do it on its own.
func TestReportCheckLostReply(t *testing.T) {
	var bodies []string
	hc := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if bodies = append(bodies, string(b)); len(bodies) == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(checkJSON(t, checkResult())))}, nil
	})}
	want := checkReport()
	c := New("https://git.example", static("mgt_xQ"), hc)
	got, err := report(t.Context(), c, want)
	checkReportError(t, "lost reply", got, err, true)
	if _, ok := errors.AsType[*Error](err); ok || len(bodies) != 1 {
		t.Errorf("err %v after %d requests, want no *Error after 1", err, len(bodies))
	}
	if got, err := report(t.Context(), c, want); err != nil || *got != checkResult() {
		t.Errorf("again: got %+v, %v", got, err)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Errorf("bodies %q, want the same one twice", bodies)
	}

	// HTTP/2 lets a server refuse a stream, and http.Transport would then send it again.
	c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
	c.token = static("mgt_xQ")
	got, err = report(t.Context(), c, want)
	checkReportError(t, "HTTP/2", got, err, true)
	if n.Load() != 1 {
		t.Errorf("HTTP/2: %d requests, want 1", n.Load())
	}
}

func TestReportCheckBrokenAnswer(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			body := io.MultiReader(strings.NewReader("{"), iotest.ErrReader(errors.New("mgt_xQ")))
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}, nil
		})})
		got, err := report(t.Context(), c, checkReport())
		checkReportError(t, "broken answer", got, err, true)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status {
			t.Errorf("err %v, want status %d", err, status)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		cancel()
		return nil, errors.New("mgt_xQ")
	})})
	got, err := report(ctx, c, checkReport())
	checkReportError(t, "context ended", got, err, true)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want context.Canceled", err)
	}
}

// A transport can put the token in any error, also in one of a type that net/http returns.
func TestReportCheckTransportError(t *testing.T) {
	echo := errors.New("mgt_xQ " + checkLink)
	for name, cause := range map[string]error{
		"reset":       &net.OpError{Op: "read", Net: "tcp", Err: echo},
		"certificate": &tls.CertificateVerificationError{Err: echo},
		"deadline":    &net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("%w: %w", echo, context.DeadlineExceeded)},
	} {
		for _, status := range []int{0, http.StatusOK, http.StatusConflict} {
			c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				if status == 0 {
					return nil, cause
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(cause))}, nil
			})})
			got, err := report(t.Context(), c, checkReport())
			checkReportError(t, name, got, err, true)
			if errors.Is(err, cause) || errors.Is(err, context.DeadlineExceeded) != (name == "deadline") {
				t.Errorf("%s, %d: err %v, want no error of the transport except a deadline", name, status, err)
			}
			if e, ok := errors.AsType[*Error](err); ok != (status != 0) || ok && e.StatusCode != status {
				t.Errorf("%s, %d: got %+v, want the status", name, status, e)
			}
		}
	}
}

// A proxy can send the ID of the report as the request ID, in the header, the body or both.
func TestReportCheckRequestID(t *testing.T) {
	coded := `{"code":"check_conflict","message":"m","request_id":"` + checkID + `"}`
	for _, tc := range []struct {
		name    string
		status  int
		body    io.Reader
		code    string
		unknown bool
	}{
		{"refusal", http.StatusConflict, strings.NewReader(coded), CodeCheckConflict, false},
		{"unknown outcome", http.StatusBadGateway, strings.NewReader(coded), "", true},
		{"header", http.StatusBadGateway, strings.NewReader("bad gateway"), "", true},
		{"malformed result", http.StatusOK, strings.NewReader("{}"), "", true},
		{"cut off", http.StatusOK, iotest.ErrReader(io.ErrUnexpectedEOF), "", true},
	} {
		c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: tc.status, Header: http.Header{"X-Request-Id": {checkID}}, Body: io.NopCloser(tc.body)}, nil
		})})
		got, err := report(t.Context(), c, checkReport())
		checkReportError(t, tc.name, got, err, tc.unknown)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != tc.status || e.Code != tc.code || e.RequestID != "" {
			t.Errorf("%s: got %+v, want status %d, code %q and no request ID", tc.name, e, tc.status, tc.code)
		}
	}
}

// The token source runs after the values were checked, and can't change them.
func TestReportCheckValuesCopied(t *testing.T) {
	c, rec, _ := serve(t, http.StatusOK, checkJSON(t, checkResult()), nil)
	r := checkReport()
	c.token = func(context.Context) (string, error) {
		*r.After, *r.Description, *r.TargetUrl = 8, "other", "https://other.example/"
		return "mgt_xQ", nil
	}
	if got, err := report(t.Context(), c, r); err != nil || *got != checkResult() {
		t.Errorf("got %+v, %v", got, err)
	}
	if !strings.Contains(rec.body, `"after":7`) || strings.Contains(rec.body, "other") {
		t.Errorf("body %s, want the values from the call", rec.body)
	}
}

func checkList(tb testing.TB, results ...storageapiv1.CheckResult) string {
	tb.Helper()
	return checkJSON(tb, storageapiv1.CheckResultList{Marker: regMark, Results: append([]storageapiv1.CheckResult{}, results...)})
}

func checksLink(target string) http.Header {
	return http.Header{"Link": {"<" + target + `>; rel="next"`}}
}

func TestListChecks(t *testing.T) {
	endpoint := checksPath + "/" + checkOID
	first := endpoint + "?limit=100&repository_id=" + activeRepo
	second := endpoint + "?cursor=9.abc&limit=100&repository_id=" + activeRepo
	q := CheckQuery{RepositoryID: activeRepo, Commit: checkOID}

	c, rec, _ := serve(t, http.StatusOK, checkList(t, checkResult()), checksLink(second))
	c.token = static("mgt_xQ")
	page, err := c.ListChecks(t.Context(), "acme", "app", q)
	if err != nil || page.Marker != regMark || len(page.Results) != 1 || page.Results[0] != checkResult() || page.Next != "9.abc" {
		t.Fatalf("got %+v, %v", page, err)
	}
	if rec.method != "GET" || rec.path != first || rec.auth != "Bearer mgt_xQ" || rec.body != "" {
		t.Errorf("request %+v, want %s", rec, first)
	}

	q.Cursor = page.Next
	c, rec, _ = serve(t, http.StatusOK, checkList(t), nil)
	c.token = static("mgt_xQ")
	page, err = c.ListChecks(t.Context(), "acme", "app", q)
	if err != nil || page.Marker != regMark || page.Results == nil || len(page.Results) != 0 || page.Next != "" {
		t.Errorf("last page: got %+v, %v, want the marker and no results", page, err)
	}
	if rec.path != second {
		t.Errorf("request %s, want %s", rec.path, second)
	}
}

func TestListChecksLink(t *testing.T) {
	endpoint := checksPath + "/" + checkOID
	query := "&limit=100&repository_id=" + activeRepo
	for name, target := range map[string]string{
		"host":             "https://other" + endpoint + "?cursor=9.b" + query,
		"other commit":     checksPath + "/" + strings.Repeat("b", 40) + "?cursor=9.b" + query,
		"other repository": endpoint + "?cursor=9.b&limit=100&repository_id=" + activeA,
		"other limit":      endpoint + "?cursor=9.b&limit=1&repository_id=" + activeRepo,
		"extra parameter":  endpoint + "?cursor=9.b&x=1" + query,
		"two cursors":      endpoint + "?cursor=9.b&cursor=9.c" + query,
		"no cursor":        endpoint + "?" + strings.TrimPrefix(query, "&"),
		"same cursor":      endpoint + "?cursor=9.a" + query,
	} {
		c, _, _ := serve(t, http.StatusOK, checkList(t, checkResult()), checksLink(target))
		c.token = static("mgt_xQ")
		page, err := c.ListChecks(t.Context(), "acme", "app", CheckQuery{RepositoryID: activeRepo, Commit: checkOID, Cursor: "9.a"})
		if page != nil || !errors.Is(err, ErrLink) || strings.Contains(err.Error(), "9.") {
			t.Errorf("%s: got %+v, %v, want ErrLink without the link", name, page, err)
		}
	}

	// Only a page without the header is the last one.
	next := endpoint + "?cursor=9.b" + query
	for _, link := range []string{"", "<" + next + ">", "<" + next + `>; rel="nex"`, "<" + next + `>; rel="prev"`} {
		c, _, _ := serve(t, http.StatusOK, checkList(t, checkResult()), http.Header{"Link": {link}})
		c.token = static("mgt_xQ")
		page, err := c.ListChecks(t.Context(), "acme", "app", CheckQuery{RepositoryID: activeRepo, Commit: checkOID})
		if page != nil || !errors.Is(err, ErrLink) {
			t.Errorf("Link %q: got %+v, %v, want ErrLink", link, page, err)
		}
	}
}

// No text from the response, the transport or the token source gets into an error.
func TestListChecksErrors(t *testing.T) {
	q := CheckQuery{RepositoryID: activeRepo, Commit: checkOID}
	list := func(c *Client) error {
		t.Helper()
		page, err := c.ListChecks(t.Context(), "acme", "app", q)
		if page != nil || err == nil || strings.Contains(err.Error(), "mgt_") || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("got %+v, %v, want an error without the token", page, err)
		}
		return err
	}
	coded := `{"code":"list_changed","message":"invalid bearer mgt_xQ","request_id":"` + activeB + `"}`
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{409, coded, CodeListChanged},
		{401, coded, ""},
		{409, `{"code":"mgt_xQ","message":"mgt_xQ","request_id":"mgt_xQ"}`, ""},
		{500, "mgt_xQ", ""},
		{307, "", ""},
		{206, checkList(t, checkResult()), ""},
		{201, checkList(t), ""},
	} {
		c, _, n := serve(t, tc.status, tc.body, http.Header{"Location": {"/%zz?mgt_xQ"}})
		c.token = static("mgt_xQ")
		if e, ok := errors.AsType[*Error](list(c)); !ok || e.StatusCode != tc.status || e.Code != tc.code || n.Load() != 1 {
			t.Errorf("%d: got %+v after %d requests, want the status and code %q", tc.status, e, n.Load(), tc.code)
		}
	}

	c, _, n := serve(t, http.StatusOK, checkList(t), nil)
	for _, tok := range []string{"", "opaque", "mgt_xQ\n"} {
		c.token = static(tok)
		if err := list(c); !errors.Is(err, ErrCheckRequest) {
			t.Errorf("token %q: err %v, want ErrCheckRequest", tok, err)
		}
	}
	c.token = func(context.Context) (string, error) { return "", fmt.Errorf("mgt_xQ: %w", ErrOutcomeUnknown) }
	_ = list(c)
	if n.Load() != 0 {
		t.Errorf("%d requests, want none", n.Load())
	}

	_ = list(New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("mgt_xQ")
	})}))
	err := list(New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader("{"), iotest.ErrReader(errors.New("mgt_xQ")))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}, nil
	})}))
	if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusOK {
		t.Errorf("broken answer: err %v, want the status", err)
	}
}

// The decoder stops at the first result over the limit. Each result it decodes takes at
// least one allocation.
func TestCheckListDecodeLimit(t *testing.T) {
	body := []byte(`{"marker":"` + regMark + `","results":[` + strings.Repeat("0,", checksLimit/2-100) + `0]}`)
	allocs := testing.AllocsPerRun(1, func() {
		if _, err := parseCheckList(body); !errors.Is(err, errCheckResponse) {
			t.Errorf("err %v, want %v", err, errCheckResponse)
		}
	})
	if allocs > 10*checksPerPage {
		t.Errorf("%.0f allocations, want few for %d results", allocs, checksPerPage)
	}
}

func TestListChecksRefused(t *testing.T) {
	q := CheckQuery{RepositoryID: activeRepo, Commit: checkOID}
	full := make([]storageapiv1.CheckResult, checksPerPage+1)
	for i := range full {
		full[i] = checkResult()
		full[i].Context = fmt.Sprint("ci/", i)
	}
	c, _, _ := serve(t, http.StatusOK, checkList(t, full[1:]...), nil)
	c.token = static("mgt_xQ")
	if page, err := c.ListChecks(t.Context(), "acme", "app", q); err != nil || len(page.Results) != checksPerPage {
		t.Errorf("full page: %v", err)
	}

	result := checkJSON(t, checkResult())
	list := func(results string) string { return `{"marker":"` + regMark + `","results":` + results + `}` }
	for name, body := range map[string]string{
		"empty": "", "null": "null", "no marker": `{"results":[]}`, "bad marker": `{"marker":"x","results":[]}`,
		"no results": `{"marker":"` + regMark + `"}`, "null results": list("null"), "null result": list("[null]"), "empty result": list("[{}]"),
		"over the limit": checkList(t, full...), "many empty": list("[" + strings.Repeat("{},", 50000) + "{}]"),
		"same check twice": list("[" + result + "," + result + "]"),
		"unknown state":    list("[" + strings.Replace(result, `"success"`, `"passed"`, 1) + "]"),
		"script link":      list("[" + strings.Replace(result, checkLink, "javascript:alert(1)", 1) + "]"),
		"long description": list("[" + strings.Replace(result, "42 ", strings.Repeat("a", 256), 1) + "]"),
		"credential link":  list("[" + strings.Replace(result, "?id=1", "?access_token=7f3a", 1) + "]"),
		"userinfo link":    list("[" + strings.Replace(result, "ci.example", "ci@ci.example", 1) + "]"),
		"reserved account": list("[" + strings.Replace(result, "serviceaccount:ci", "serviceaccount:api", 1) + "]"),
		"null after":       list("[" + strings.Replace(result, `"after":7`, `"after":null`, 1) + "]"),
		"creation":         list("[" + strings.Replace(result, `"after":7`, `"after":1`, 1) + "]"),
	} {
		c, _, _ := serve(t, http.StatusOK, body, nil)
		c.token = static("mgt_xQ")
		if page, err := c.ListChecks(t.Context(), "acme", "app", q); page != nil || err == nil {
			t.Errorf("%s: got %+v, want an error", name, page)
		}
	}

	c, _, _ = serve(t, http.StatusOK, checkList(t)+strings.Repeat(" ", checksLimit), nil)
	c.token = static("mgt_xQ")
	if _, err := c.ListChecks(t.Context(), "acme", "app", q); !errors.Is(err, ErrTooLarge) {
		t.Errorf("large page: err %v, want ErrTooLarge", err)
	}

	c, _, _ = serve(t, http.StatusConflict, `{"code":"list_changed","message":"m","request_id":"`+activeB+`"}`, nil)
	c.token = static("mgt_xQ")
	_, err := c.ListChecks(t.Context(), "acme", "app", q)
	if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusConflict || e.Code != CodeListChanged {
		t.Errorf("changed list: err %v", err)
	}

	c, _, n := serve(t, http.StatusOK, checkList(t), nil)
	c.token = static("mgt_xQ")
	for _, bad := range []CheckQuery{{Commit: checkOID}, {RepositoryID: activeRepo}, {RepositoryID: activeRepo, Commit: "main"}, {RepositoryID: activeRepo, Commit: strings.Repeat("0", 40)}} {
		if _, err := c.ListChecks(t.Context(), "acme", "app", bad); !errors.Is(err, ErrCheckRequest) {
			t.Errorf("%+v: err %v, want ErrCheckRequest", bad, err)
		}
	}
	if _, err := c.ListChecks(t.Context(), "..", "app", q); !errors.Is(err, ErrName) {
		t.Errorf("err %v, want ErrName", err)
	}
	if n.Load() != 0 {
		t.Errorf("%d requests, want none", n.Load())
	}
}

// FuzzCheckList checks that a page is accepted only with a marker, at most checksPerPage
// results, one for each check and reporter, and values that a caller can use.
func FuzzCheckList(f *testing.F) {
	other := checkResult()
	other.Reporter = "serviceaccount:lint"
	f.Add([]byte(checkList(f, checkResult(), other)))
	f.Add([]byte(checkList(f, checkResult(), checkResult())))
	f.Add([]byte(checkList(f)))
	f.Add([]byte(`{"marker":"` + regMark + `","results":[{}]}`))
	other.TargetUrl = "https://ci.example/?token=7f3a"
	f.Add([]byte(checkList(f, other)))
	f.Fuzz(func(t *testing.T, b []byte) {
		page, err := parseCheckList(b)
		if err != nil {
			return
		}
		if !reviewMarker.MatchString(page.Marker) || page.Results == nil || len(page.Results) > checksPerPage {
			t.Fatalf("accepted %+v", page)
		}
		seen := map[[2]string]bool{}
		for _, r := range page.Results {
			key := [2]string{r.Context, r.Reporter}
			u, err := url.Parse(r.TargetUrl)
			if seen[key] || r.Context == "" || !r.State.Valid() || r.Seq < 2 || r.After >= r.Seq || err != nil ||
				len(r.Description) > maxCheckDescription || r.Reporter == "serviceaccount:api" || u.Query().Get("token") != "" ||
				r.TargetUrl != "" && u.Scheme != "http" && u.Scheme != "https" {
				t.Fatalf("accepted %+v", r)
			}
			seen[key] = true
		}
	})
}
