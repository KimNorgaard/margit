package client

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	receiptOp    = "01JF0000000000000000000021"
	receiptLater = "01JF0000000000000000000022"
	receiptsPath = "/-/api/v1/repos/acme/app/review/merges"

	receiptCanceled storageapiv1.MergeReceiptOutcome = "cancelled" //nolint:misspell // The API's spelling.
)

// receiptDigest has the form of a request digest. The client doesn't compute one.
var receiptDigest = strings.Repeat("0123456789abcdef", 6)

// receipt is of a merge whose source branch isn't valid UTF-8.
func receipt(op string) storageapiv1.MergeReceipt {
	v := regVersion()
	return storageapiv1.MergeReceipt{
		Outcome: storageapiv1.Committed, Seq: 7, EntryKey: "repos/" + activeRepo + "/wal/00000000000000000007-" + activeA,
		Binding: storageapiv1.MergeBinding{
			OperationId: op, Marker: regMark, ForgeClientId: "forge-1", RepositoryId: activeRepo, PullRequestId: regPull, VersionId: regLater,
			SourceRefRaw: v.SourceRefRaw, TargetRefRaw: v.TargetRefRaw, SourceOid: v.SourceOid, TargetOid: v.TargetOid, MergeBase: v.TargetOid,
			ActorAccountId: activeA, ActorSubject: regAlice, RequestDigest: receiptDigest,
		},
	}
}

func receiptJSON(tb testing.TB, v any) string {
	tb.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

type receiptCall struct {
	name string
	send func(context.Context, *Client, string) error
	wrap func(string) string // The answer that holds one receipt.
}

func receiptCalls() []receiptCall {
	return []receiptCall{
		{"get", func(ctx context.Context, c *Client, cred string) error {
			_, err := c.GetMergeReceipt(ctx, "acme", "app", cred, receipt(receiptOp).Binding)
			return err
		}, func(r string) string { return r }},
		{"cancel", func(ctx context.Context, c *Client, cred string) error {
			_, err := c.CancelMerge(ctx, "acme", "app", cred, receipt(receiptOp).Binding)
			return err
		}, func(r string) string { return r }},
		{"list", func(ctx context.Context, c *Client, cred string) error {
			_, err := c.ListMergeReceipts(ctx, "acme", "app", cred, ReceiptQuery{RepositoryID: activeRepo})
			return err
		}, func(r string) string { return `{"receipts":[` + r + `]}` }},
	}
}

// boundCalls are the methods that take the whole binding and return its receipt.
var boundCalls = map[string]func(*Client, context.Context, string, string, string, storageapiv1.MergeBinding) (*storageapiv1.MergeReceipt, error){
	"get": (*Client).GetMergeReceipt, "cancel": (*Client).CancelMerge, "submit": (*Client).SubmitMerge,
}

func checkReceiptError(t *testing.T, name string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s: err %v, want %v", name, err, want)
	}
	for _, secret := range []string{"mgt_xQ", activeSecret, "forge-1", receiptOp, "alice"} {
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("%s: err %v holds %s", name, err, secret)
		}
	}
}

func TestMergeReceiptRequests(t *testing.T) {
	want := receipt(receiptOp)
	c, reqs := serveActive(t, http.StatusOK, strings.Replace(receiptJSON(t, want), "{", `{"later":1,`, 1))
	got, err := c.GetMergeReceipt(t.Context(), "acme", "app", regCredential, want.Binding)
	if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
		t.Errorf("got %+v, %v, want %+v", got, err, want)
	}
	if r := (*reqs)[0]; r.Method != http.MethodGet || r.URL.RequestURI() != receiptsPath+"/"+receiptOp+"?repository_id="+activeRepo {
		t.Errorf("get: %s %s", r.Method, r.URL.RequestURI())
	}

	c, reqs = serveActive(t, http.StatusOK, `{"receipts":[]}`)
	page, err := c.ListMergeReceipts(t.Context(), "acme", "app", regCredential, ReceiptQuery{RepositoryID: activeRepo, Cursor: "a&b"})
	if err != nil || len(page.Receipts) != 0 || page.Next != "" {
		t.Errorf("list: %+v, %v, want an empty last page", page, err)
	}
	if r := (*reqs)[0]; r.Method != http.MethodGet || r.URL.RequestURI() != receiptsPath+"?cursor=a%26b&limit=100&repository_id="+activeRepo {
		t.Errorf("list: %s %s", r.Method, r.URL.RequestURI())
	}

	// The credential stays out of the client's other requests, which keep the token.
	_, _ = c.Caller(t.Context())
	if h := (*reqs)[1].Header; h.Values("Margit-Forge-Client") != nil || h.Get("Authorization") != "Bearer mgt_xQ" {
		t.Errorf("the next request has the header %v", h)
	}
}

// The forge's client answers a 401 with no request that has a caller's credentials,
// whatever the challenge asks for (docs/adr/0108-merge-receipt-credentials.md).
func TestMergeReceiptsNoCallerCredentials(t *testing.T) {
	for _, challenge := range []string{`Margit-Forge-Client realm="margit"`, `Bearer realm="margit"`, `Basic realm="margit"`} {
		for _, call := range forgeCalls() {
			var got []http.Header
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.Header)
				w.Header().Set("WWW-Authenticate", challenge)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			hc := srv.Client()
			if hc.Jar, err = cookiejar.New(nil); err != nil {
				t.Fatal(err)
			}
			hc.Jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "alice"}})
			c := New(srv.URL, func(context.Context) (string, error) {
				t.Errorf("%s: the token source ran", call.name)
				return "mgt_xQ", nil
			}, hc)
			err = call.send(t.Context(), c, regCredential)
			if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s, %s: err %v, want a 401", call.name, challenge, err)
			}
			if len(got) != 1 {
				t.Fatalf("%s, %s: %d requests, want 1", call.name, challenge, len(got))
			}
			h := got[0]
			if h.Values("Authorization") != nil || h.Values("Cookie") != nil || len(h.Values("Margit-Forge-Client")) != 1 || h.Get("Margit-Forge-Client") != regCredential {
				t.Errorf("%s, %s: header %v, want only the forge credential", call.name, challenge, h)
			}
		}
	}
}

// A transport with its own root CA and a wrapper for tracing stays in use, and neither
// the wrapper nor the server sees a caller's credentials.
func TestMergeReceiptsCustomTransport(t *testing.T) {
	for _, call := range forgeCalls() {
		var got []http.Header
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = append(got, r.Header)
			_, _ = io.WriteString(w, call.wrap(receiptJSON(t, receipt(receiptOp))))
		}))
		t.Cleanup(srv.Close)

		// The transport of srv.Client trusts only the server's own certificate.
		hc := srv.Client()
		next := hc.Transport
		hc.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
			got = append(got, r.Header)
			r = r.Clone(r.Context())
			r.Header.Set("Traceparent", "trace")
			return next.RoundTrip(r)
		})
		if err := call.send(t.Context(), New(srv.URL, static("mgt_xQ"), hc), regCredential); err != nil {
			t.Errorf("%s: %v", call.name, err)
		}
		if len(got) != 2 || got[1].Get("Traceparent") != "trace" {
			t.Fatalf("%s: headers %v, want those of the wrapper and the server", call.name, got)
		}
		for _, h := range got {
			if h.Values("Authorization") != nil || h.Values("Cookie") != nil || h.Get("Margit-Forge-Client") != regCredential {
				t.Errorf("%s: header %v, want only the forge credential", call.name, h)
			}
		}
	}
}

func TestMergeReceiptsNotSent(t *testing.T) {
	unsent := func(base string) *Client {
		return New(base, nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			t.Error("request sent")
			return nil, errors.New("sent")
		})})
	}
	for _, call := range forgeCalls() {
		for _, base := range []string{"http://git.example", "https://git.example/sub", "https://u:p@git.example", "https://git.example?a"} {
			checkReceiptError(t, call.name+" "+base, call.send(t.Context(), unsent(base), regCredential), ErrReceiptRequest)
		}
		for _, cred := range []string{"", activeSecret, "Forge:" + activeSecret, "forge-1:" + activeSecret[1:], regCredential + "\n"} {
			checkReceiptError(t, call.name+" credential", call.send(t.Context(), unsent("https://git.example"), cred), ErrReceiptRequest)
		}
	}
	c := unsent("https://git.example")
	for name, change := range badBindings() {
		b := receipt(receiptOp).Binding
		change(&b)
		for call, send := range boundCalls {
			_, err := send(c, t.Context(), "acme", "app", regCredential, b)
			checkReceiptError(t, call+" "+name, err, ErrReceiptRequest)
		}
	}
	_, err := c.ListMergeReceipts(t.Context(), "acme", "app", regCredential, ReceiptQuery{RepositoryID: "../x"})
	checkReceiptError(t, "repository", err, ErrReceiptRequest)
	_, err = c.ListMergeReceipts(t.Context(), "acme", "..", regCredential, ReceiptQuery{RepositoryID: activeRepo})
	checkReceiptError(t, "name", err, ErrName)
	for call, send := range boundCalls {
		_, err = send(c, t.Context(), "acme", "..", regCredential, receipt(receiptOp).Binding)
		checkReceiptError(t, call+" name", err, ErrName)
	}
}

// badBindings are changes that leave no binding of forge-1.
func badBindings() map[string]func(*storageapiv1.MergeBinding) {
	return map[string]func(*storageapiv1.MergeBinding){
		"no digest":        func(b *storageapiv1.MergeBinding) { b.RequestDigest = "" },
		"short digest":     func(b *storageapiv1.MergeBinding) { b.RequestDigest = receiptDigest[2:] },
		"long digest":      func(b *storageapiv1.MergeBinding) { b.RequestDigest += "00" },
		"uppercase digest": func(b *storageapiv1.MergeBinding) { b.RequestDigest = strings.ToUpper(receiptDigest) },
		"digest not hex":   func(b *storageapiv1.MergeBinding) { b.RequestDigest = "g" + receiptDigest[1:] },
		"digest and line":  func(b *storageapiv1.MergeBinding) { b.RequestDigest += "\n" },
		"operation":        func(b *storageapiv1.MergeBinding) { b.OperationId = "../x" },
		"restored marker":  func(b *storageapiv1.MergeBinding) { b.Marker = "restored-" + activeA },
		"client":           func(b *storageapiv1.MergeBinding) { b.ForgeClientId = "forge-2" },
		"client form":      func(b *storageapiv1.MergeBinding) { b.ForgeClientId = "" },
		"repository":       func(b *storageapiv1.MergeBinding) { b.RepositoryId = "" },
		"pull request":     func(b *storageapiv1.MergeBinding) { b.PullRequestId = "" },
		"version":          func(b *storageapiv1.MergeBinding) { b.VersionId = "" },
		"source ref":       func(b *storageapiv1.MergeBinding) { b.SourceRefRaw = nil },
		"same ref":         func(b *storageapiv1.MergeBinding) { b.SourceRefRaw = b.TargetRefRaw },
		"source commit":    func(b *storageapiv1.MergeBinding) { b.SourceOid = "" },
		"target commit":    func(b *storageapiv1.MergeBinding) { b.TargetOid = strings.Repeat("0", 40) },
		"merge base":       func(b *storageapiv1.MergeBinding) { b.MergeBase = "" },
		"account":          func(b *storageapiv1.MergeBinding) { b.ActorAccountId = "" },
		"subject":          func(b *storageapiv1.MergeBinding) { b.ActorSubject = "serviceaccount:ci" },
	}
}

func TestMergeReceiptsMalformed(t *testing.T) {
	bodies := map[string]string{}
	for name, change := range badBindings() {
		r := receipt(receiptOp)
		change(&r.Binding)
		bodies[name] = receiptJSON(t, r)
	}
	for _, outcome := range []storageapiv1.MergeReceiptOutcome{storageapiv1.Committed, receiptCanceled} {
		r := receipt(receiptOp)
		r.Outcome = outcome
		r.Seq, r.EntryKey = 1, strings.Replace(r.EntryKey, "07-", "01-", 1)
		bodies[string(outcome)+" at repository creation"] = receiptJSON(t, r)
	}
	for name, change := range map[string]func(*storageapiv1.MergeReceipt){
		"other repository":           func(r *storageapiv1.MergeReceipt) { r.Binding.RepositoryId = activeB },
		"committed off the target":   func(r *storageapiv1.MergeReceipt) { r.Binding.MergeBase = strings.Repeat("d", 40) },
		"committed without a change": func(r *storageapiv1.MergeReceipt) { r.Binding.SourceOid = r.Binding.TargetOid },
		"outcome":                    func(r *storageapiv1.MergeReceipt) { r.Outcome = "canceled" },
		"no outcome":                 func(r *storageapiv1.MergeReceipt) { r.Outcome = "" },
		"no sequence": func(r *storageapiv1.MergeReceipt) {
			r.Seq, r.EntryKey = 0, strings.Replace(r.EntryKey, "07-", "00-", 1)
		},
		"entry of a sequence": func(r *storageapiv1.MergeReceipt) { r.Seq = 8 },
		"entry elsewhere":     func(r *storageapiv1.MergeReceipt) { r.EntryKey = strings.Replace(r.EntryKey, activeRepo, activeB, 1) },
		"entry without ID":    func(r *storageapiv1.MergeReceipt) { r.EntryKey = strings.TrimSuffix(r.EntryKey, activeA) },
	} {
		r := receipt(receiptOp)
		change(&r)
		bodies[name] = receiptJSON(t, r)
	}
	whole := receiptJSON(t, receipt(receiptOp))
	bodies["null"] = "null"
	bodies["empty"] = "{}"
	bodies["cut off"] = whole[:len(whole)-1]
	bodies["data after"] = whole + "{}"
	bodies["repeated field"] = strings.Replace(whole, "{", `{"seq":7,`, 1)
	bodies["over the limit"] = whole + strings.Repeat(" ", receiptsLimit)
	for name, body := range bodies {
		for _, call := range receiptCalls() {
			c, _ := serveActive(t, http.StatusOK, call.wrap(body))
			checkReceiptError(t, call.name+" "+name, call.send(t.Context(), c, regCredential), errReceiptResponse)
		}
	}

	later := receiptJSON(t, receipt(receiptLater))
	many := make([]storageapiv1.MergeReceipt, 0, receiptsPerPage+1)
	for i := range cap(many) {
		many = append(many, receipt(fmt.Sprintf("01JF0000000000000000000%03d", i)))
	}
	if got, err := parseReceipts([]byte(receiptJSON(t, storageapiv1.MergeReceiptList{Receipts: many[1:]})), activeRepo, "forge-1"); err != nil || len(got) != receiptsPerPage {
		t.Errorf("full page: %d receipts, %v", len(got), err)
	}
	for name, body := range map[string]string{
		"no list": `{}`, "null list": `{"receipts":null}`, "null": `null`, "none": ``, "repeated": `{"receipts":[` + whole + `,` + whole + `]}`,
		"order": `{"receipts":[` + later + `,` + whole + `]}`, "too many": receiptJSON(t, storageapiv1.MergeReceiptList{Receipts: many}),
	} {
		c, _ := serveActive(t, http.StatusOK, body)
		_, err := c.ListMergeReceipts(t.Context(), "acme", "app", regCredential, ReceiptQuery{RepositoryID: activeRepo})
		checkReceiptError(t, "list "+name, err, errReceiptResponse)
	}

	for call, send := range boundCalls {
		c, _ := serveActive(t, http.StatusOK, later)
		_, err := send(c, t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
		checkReceiptError(t, call+" other operation", err, errReceiptResponse)
	}
}

// The list stops at the first receipt over the limit, before it decodes the rest.
func TestMergeReceiptsDecodeLimit(t *testing.T) {
	dec := jsontext.NewDecoder(strings.NewReader("[" + strings.Repeat("{},", receiptsLimit/3-1) + "{}]"))
	var list receiptList
	if err := list.UnmarshalJSONFrom(dec); !errors.Is(err, errReceiptResponse) {
		t.Errorf("err %v, want %v", err, errReceiptResponse)
	}
	if len(list) != receiptsPerPage || dec.InputOffset() > 3*receiptsPerPage+1 {
		t.Errorf("decoded %d receipts in %d bytes, want %d receipts", len(list), dec.InputOffset(), receiptsPerPage)
	}
}

// Storage can cancel a merge that it would never commit.
func TestMergeReceiptsCancelled(t *testing.T) {
	for name, change := range map[string]func(*storageapiv1.MergeBinding){
		"fast-forward":     func(*storageapiv1.MergeBinding) {},
		"off the target":   func(b *storageapiv1.MergeBinding) { b.MergeBase = strings.Repeat("d", 40) },
		"without a change": func(b *storageapiv1.MergeBinding) { b.SourceOid = b.TargetOid },
	} {
		want := receipt(receiptOp)
		want.Outcome = receiptCanceled
		change(&want.Binding)
		for call, send := range boundCalls {
			c, _ := serveActive(t, http.StatusOK, receiptJSON(t, want))
			got, err := send(c, t.Context(), "acme", "app", regCredential, want.Binding)
			if err != nil || got.Outcome != receiptCanceled {
				t.Errorf("%s %s: %+v, %v", call, name, got, err)
			}
		}
		c, _ := serveActive(t, http.StatusOK, `{"receipts":[`+receiptJSON(t, want)+`]}`)
		page, err := c.ListMergeReceipts(t.Context(), "acme", "app", regCredential, ReceiptQuery{RepositoryID: activeRepo})
		if err != nil || len(page.Receipts) != 1 || page.Receipts[0].Outcome != receiptCanceled {
			t.Errorf("list %s: %+v, %v", name, page, err)
		}
	}
}

// The methods compare every value, because an operation ID alone doesn't identify a merge.
// All but the first case keep the digest, which the client can't check against the
// other values. The receipts are canceled, because a committed one with some of these
// values is malformed.
func TestMergeReceiptMismatch(t *testing.T) {
	for name, change := range map[string]func(*storageapiv1.MergeBinding){
		"digest":        func(b *storageapiv1.MergeBinding) { b.RequestDigest = strings.Repeat("0", 96) },
		"marker":        func(b *storageapiv1.MergeBinding) { b.Marker = "initial-" + activeB },
		"pull request":  func(b *storageapiv1.MergeBinding) { b.PullRequestId = activeB },
		"version":       func(b *storageapiv1.MergeBinding) { b.VersionId = regFirst },
		"source ref":    func(b *storageapiv1.MergeBinding) { b.SourceRefRaw = []byte("refs/heads/caf\xe8") },
		"target ref":    func(b *storageapiv1.MergeBinding) { b.TargetRefRaw = []byte("refs/heads/dev") },
		"source commit": func(b *storageapiv1.MergeBinding) { b.SourceOid = strings.Repeat("d", 40) },
		"target commit": func(b *storageapiv1.MergeBinding) { b.TargetOid = strings.Repeat("d", 40) },
		"merge base":    func(b *storageapiv1.MergeBinding) { b.MergeBase = strings.Repeat("d", 40) },
		"account":       func(b *storageapiv1.MergeBinding) { b.ActorAccountId = activeB },
		"subject":       func(b *storageapiv1.MergeBinding) { b.ActorSubject = regBob },
	} {
		r := receipt(receiptOp)
		r.Outcome = receiptCanceled
		change(&r.Binding)
		for call, send := range boundCalls {
			c, _ := serveActive(t, http.StatusOK, receiptJSON(t, r))
			_, err := send(c, t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
			checkReceiptError(t, call+" "+name, err, ErrReceiptMismatch)
		}
	}
}

// The client takes only the cursor from a link that is the next page of the same
// list, and never requests a URL that the server names.
func TestListMergeReceiptsLink(t *testing.T) {
	const query = "&limit=100&repository_id=" + activeRepo
	for name, tt := range map[string]struct {
		link, next string
		err        error
	}{
		"none":             {"", "", nil},
		"next":             {receiptsPath + "?cursor=b" + query, "b", nil},
		"the same page":    {receiptsPath + "?cursor=a" + query, "", ErrLink},
		"no cursor":        {receiptsPath + "?cursor=" + query, "", ErrLink},
		"two cursors":      {receiptsPath + "?cursor=b&cursor=c" + query, "", ErrLink},
		"other limit":      {receiptsPath + "?cursor=b&limit=1&repository_id=" + activeRepo, "", ErrLink},
		"other repository": {receiptsPath + "?cursor=b&limit=100&repository_id=" + activeB, "", ErrLink},
		"more":             {receiptsPath + "?cursor=b&x=" + activeSecret + query, "", ErrLink},
		"other path":       {"/-/api/v1/repos/acme/other/review/merges?cursor=b" + query, "", ErrLink},
		"other host":       {"https://evil.example" + receiptsPath + "?cursor=b" + query, "", ErrLink},
		"no scheme":        {"//evil.example" + receiptsPath + "?cursor=b" + query, "", ErrLink},
	} {
		n := 0
		c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			n++
			h := http.Header{}
			if tt.link != "" {
				h.Set("Link", "<"+tt.link+`>; rel="next"`)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(`{"receipts":[` + receiptJSON(t, receipt(receiptOp)) + `]}`))}, nil
		})})
		page, err := c.ListMergeReceipts(t.Context(), "acme", "app", regCredential, ReceiptQuery{RepositoryID: activeRepo, Cursor: "a"})
		if tt.err != nil {
			checkReceiptError(t, name, err, tt.err)
		} else if err != nil || page.Next != tt.next || len(page.Receipts) != 1 {
			t.Errorf("%s: page %+v, %v, want the cursor %q", name, page, err, tt.next)
		}
		if n != 1 {
			t.Errorf("%s: %d requests, want 1", name, n)
		}
	}
}

// A cancellation sends the whole binding once, and the result is the outcome in the
// receipt, which can be that of the merge.
func TestCancelMerge(t *testing.T) {
	for _, outcome := range []storageapiv1.MergeReceiptOutcome{receiptCanceled, storageapiv1.Committed} {
		want := receipt(receiptOp)
		want.Outcome = outcome
		c, reqs := serveActive(t, http.StatusOK, receiptJSON(t, want))
		got, err := c.CancelMerge(t.Context(), "acme", "app", regCredential, want.Binding)
		if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s: got %+v, %v, want %+v", outcome, got, err, want)
		}
		if len(*reqs) != 1 {
			t.Fatalf("%s: %d requests, want 1", outcome, len(*reqs))
		}
		r := (*reqs)[0]
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/-/api/v1/repos/acme/app/review/merge-cancellations" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: %s %s with %v", outcome, r.Method, r.URL.RequestURI(), r.Header)
		}
		var sent storageapiv1.MergeBinding
		if err := json.UnmarshalRead(r.Body, &sent, json.RejectUnknownMembers(true)); err != nil || fmt.Sprintf("%+v", sent) != fmt.Sprintf("%+v", want.Binding) {
			t.Errorf("%s: sent %+v, %v, want %+v", outcome, sent, err, want.Binding)
		}
	}
}

// A refusal gives no receipt, and its code counts only with storage's own status.
func TestCancelMergeRefused(t *testing.T) {
	for code, status := range map[string]int{
		CodeMergeRefused: 409, CodeOperationReused: 409, CodeMergeConflict: 409, CodeManifestTooLarge: 409, CodeOutcomeUnknown: 503,
	} {
		for _, sent := range []int{status, http.StatusBadGateway} {
			want := code
			if sent != status {
				want = ""
			}
			c, reqs := serveActive(t, sent, regError(code))
			got, err := c.CancelMerge(t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
			checkReceiptError(t, code, err, err)
			if e, ok := errors.AsType[*Error](err); !ok || got != nil || e.StatusCode != sent || e.Code != want {
				t.Errorf("%s with %d: got %+v, %v, want the code %q", code, sent, got, err, want)
			}
			if len(*reqs) != 1 {
				t.Errorf("%s with %d: %d requests, want 1", code, sent, len(*reqs))
			}
		}
	}
}

// A merge sends the whole binding once, with the person's token and the forge
// credential and no cookie. The result is the outcome in the receipt, which can be that
// of a cancellation.
func TestSubmitMerge(t *testing.T) {
	for _, outcome := range []storageapiv1.MergeReceiptOutcome{storageapiv1.Committed, receiptCanceled} {
		want := receipt(receiptOp)
		want.Outcome = outcome
		c, reqs := serveActive(t, http.StatusOK, receiptJSON(t, want))
		u, err := url.Parse(c.baseURL)
		if err != nil {
			t.Fatal(err)
		}
		if c.hc.Jar, err = cookiejar.New(nil); err != nil {
			t.Fatal(err)
		}
		c.hc.Jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "alice"}})
		got, err := c.SubmitMerge(t.Context(), "acme", "app", regCredential, want.Binding)
		if err != nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", want) {
			t.Errorf("%s: got %+v, %v, want %+v", outcome, got, err, want)
		}
		if len(*reqs) != 1 {
			t.Fatalf("%s: %d requests, want 1", outcome, len(*reqs))
		}
		r := (*reqs)[0]
		if r.Method != http.MethodPost || r.URL.RequestURI() != receiptsPath || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s: %s %s with %v", outcome, r.Method, r.URL.RequestURI(), r.Header)
		}
		if r.Header.Get("Authorization") != "Bearer mgt_xQ" || r.Header.Get("Margit-Forge-Client") != regCredential || r.Header.Values("Cookie") != nil {
			t.Errorf("%s: header %v, want the token, the forge credential and no cookie", outcome, r.Header)
		}
		var sent storageapiv1.MergeBinding
		if err := json.UnmarshalRead(r.Body, &sent, json.RejectUnknownMembers(true)); err != nil || fmt.Sprintf("%+v", sent) != fmt.Sprintf("%+v", want.Binding) {
			t.Errorf("%s: sent %+v, %v, want %+v", outcome, sent, err, want.Binding)
		}
	}
}

// checkSubmitError checks that err reports an unknown outcome exactly if unknown is set.
func checkSubmitError(t *testing.T, name string, err error, unknown bool) {
	t.Helper()
	checkReceiptError(t, name, err, err)
	if err == nil || errors.Is(err, ErrOutcomeUnknown) != unknown {
		t.Errorf("%s: err %v, want an unknown outcome: %t", name, err, unknown)
	}
}

// Without both credentials, an https server and names that storage accepts, nothing is
// sent and the outcome is known.
func TestSubmitMergeNotSent(t *testing.T) {
	const base = "https://git.example"
	submit := func(name, base, org, repo, credential string, token func(context.Context) (string, error), want error) {
		t.Helper()
		c := New(base, token, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			t.Errorf("%s: request sent", name)
			return nil, errors.New("sent")
		})})
		got, err := c.SubmitMerge(t.Context(), org, repo, credential, receipt(receiptOp).Binding)
		checkSubmitError(t, name, err, false)
		if got != nil || !errors.Is(err, want) {
			t.Errorf("%s: got %+v, %v, want %v", name, got, err, want)
		}
	}
	for _, server := range []string{"http://git.example", base + "/sub", "https://u:p@git.example", base + "?a"} {
		submit(server, server, "acme", "app", regCredential, static("mgt_xQ"), ErrReceiptRequest)
	}
	for _, credential := range []string{"", activeSecret, "forge-2:" + activeSecret, regCredential + "\n"} {
		submit("credential", base, "acme", "app", credential, static("mgt_xQ"), ErrReceiptRequest)
	}
	for _, tok := range []string{"", "mgt_", "mgt_xQ\n", "mgt_xR", "Bearer mgt_xQ", "mgt_" + strings.Repeat("a", 4093)} {
		submit("token", base, "acme", "app", regCredential, static(tok), ErrReceiptRequest)
	}
	submit("token source", base, "acme", "app", regCredential, func(context.Context) (string, error) { return "", errors.New("mgt_xQ") }, errTokenSource)
	for _, name := range [][2]string{{"acme", ".."}, {"Acme", "app"}, {"api", "app"}, {"acme", "app.git"}} {
		submit("name", base, name[0], name[1], regCredential, static("mgt_xQ"), ErrName)
	}
}

// Only a 409 with a code of the route, in a whole error body, proves that the request
// recorded nothing. No answer leads to a second request.
func TestSubmitMergeOutcomes(t *testing.T) {
	type answer struct {
		name, body, code string
		status           int
		refused          bool
	}
	refused := regError(CodeMergeRefused)
	answers := []answer{
		{"refused", refused, CodeMergeRefused, 409, true},
		{"reused", regError(CodeOperationReused), CodeOperationReused, 409, true},
		{"conflict", regError(CodeMergeConflict), CodeMergeConflict, 409, true},
		{"too large", regError(CodeManifestTooLarge), CodeManifestTooLarge, 409, true},
		{"unknown", regError(CodeOutcomeUnknown), CodeOutcomeUnknown, 503, false},
		{"forge refused", regError(CodeInvalidForgeClient), CodeInvalidForgeClient, 403, false},

		// A proxy changed the status or the body.
		{"empty 409", "", "", 409, false},
		{"unlisted code", regError("mgt_xQ"), "", 409, false},
		{"code of another route", regError(CodeRegistrationRefused), "", 409, false},
		{"503 as 409", regError(CodeOutcomeUnknown), "", 409, false},
		{"409 as 502", refused, "", 502, false},
		{"cut off", refused[:len(refused)-1], "", 409, false},
		{"no request ID", `{"code":"merge_refused","message":"m"}`, "", 409, false},
		{"over the limit", strings.Repeat(" ", errorBodyLimit) + refused, "", 409, false},
		{"receipt with another status", receiptJSON(t, receipt(receiptOp)), "", 201, false},
	}
	statuses := []int{204, 307, 400, 401, 403, 404, 409, 422, 429, 500, 503, 504}
	answers = slices.Grow(answers, len(statuses))
	for _, status := range statuses {
		answers = append(answers, answer{fmt.Sprintf("codeless %d", status), `{"message":"m","request_id":"` + receiptOp + `"}`, "", status, false})
	}
	for _, a := range answers {
		c, reqs := serveActive(t, a.status, a.body)
		got, err := c.SubmitMerge(t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
		checkSubmitError(t, a.name, err, !a.refused)
		if e, ok := errors.AsType[*Error](err); !ok || got != nil || e.StatusCode != a.status || e.Code != a.code || e.RequestID != "" {
			t.Errorf("%s: got %+v, %v, want status %d with code %q and no request ID", a.name, got, err, a.status, a.code)
		}
		if len(*reqs) != 1 {
			t.Errorf("%s: %d requests, want 1", a.name, len(*reqs))
		}
	}

	// A receipt that doesn't confirm the merge leaves it open too.
	other := receipt(receiptOp)
	other.Binding.VersionId = regFirst
	for body, want := range map[string]error{receiptJSON(t, other): ErrReceiptMismatch, "{}": errReceiptResponse} {
		c, _ := serveActive(t, http.StatusOK, body)
		got, err := c.SubmitMerge(t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
		checkSubmitError(t, want.Error(), err, true)
		if got != nil || !errors.Is(err, want) {
			t.Errorf("got %+v, %v, want %v", got, err, want)
		}
	}
}

// A reply that is lost before or inside the body proves nothing, whatever its status.
// Nothing sends the merge again, not even http.Transport after REFUSED_STREAM.
func TestSubmitMergeLostReply(t *testing.T) {
	echo := fmt.Errorf("mgt_xQ %s: %w", regCredential, context.DeadlineExceeded)
	for _, status := range []int{0, 200, 409} {
		n := 0
		c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			n++
			if status == 0 {
				return nil, echo
			}
			return &http.Response{StatusCode: status, Header: http.Header{"X-Request-Id": {receiptOp}}, Body: io.NopCloser(iotest.ErrReader(echo))}, nil
		})})
		_, err := c.SubmitMerge(t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
		checkSubmitError(t, fmt.Sprint(status), err, true)
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, echo) || n != 1 {
			t.Errorf("%d: err %v after %d requests, want a deadline after 1", status, err, n)
		}
	}

	c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
	_, err := c.SubmitMerge(t.Context(), "acme", "app", regCredential, receipt(receiptOp).Binding)
	checkSubmitError(t, "refused stream", err, true)
	if n.Load() != 1 {
		t.Errorf("refused stream: %d requests, want 1", n.Load())
	}
}

// The token source runs after the check of the binding. If it changes the caller's
// slices, the request and the expected receipt keep the original refs.
func TestSubmitMergeRefsCopied(t *testing.T) {
	want := receipt(receiptOp)
	original := receiptJSON(t, want)
	var sent storageapiv1.MergeBinding
	c := New("https://git.example", func(context.Context) (string, error) {
		copy(want.Binding.SourceRefRaw, "refs/heads/xxx")
		copy(want.Binding.TargetRefRaw, "refs/heads/yyy")
		return "mgt_xQ", nil
	}, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if err := json.UnmarshalRead(r.Body, &sent); err != nil {
			t.Error(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(original))}, nil
	})})
	got, err := c.SubmitMerge(t.Context(), "acme", "app", regCredential, want.Binding)
	if err != nil || receiptJSON(t, got) != original || receiptJSON(t, sent) != receiptJSON(t, got.Binding) {
		t.Errorf("got %+v, %v after sending %+v, want the original refs", got, err, sent)
	}
}

// The client doesn't retry a failure, and a code counts only as storage sends it.
func TestMergeReceiptsErrors(t *testing.T) {
	for _, tt := range []struct {
		name, body, code string
		status           int
	}{
		{"absent", regError(CodeReceiptNotFound), CodeReceiptNotFound, 404},
		{"older pod", "404 page not found", "", 404},
		{"absent with another status", regError(CodeReceiptNotFound), "", 502},
		{"code of another route", regError(CodeNotRegistered), "", 404},
		{"forbidden", `{"message":"forbidden","request_id":"` + activeB + `"}`, "", 403},
		{"redirect", "", "", 307},
		{"other success", receiptJSON(t, receipt(receiptOp)), "", 203},
		{"timeout", `{"message":"m","request_id":"` + activeB + `"}`, "", 503},
	} {
		for _, call := range forgeCalls() {
			c, reqs := serveActive(t, tt.status, tt.body)
			err := call.send(t.Context(), c, regCredential)
			checkReceiptError(t, call.name+" "+tt.name, err, err)
			code := tt.code
			if call.name != "get" {
				code = "" // The list has no codes, and the others have their own.
			}
			if call.name == "moved" && tt.name == "code of another route" {
				code = CodeNotRegistered
			}
			if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != tt.status || e.Code != code {
				t.Errorf("%s, %s: err %v (%+v), want status %d with code %q", call.name, tt.name, err, e, tt.status, code)
			}
			if len(*reqs) != 1 {
				t.Errorf("%s, %s: %d requests, want 1", call.name, tt.name, len(*reqs))
			}
		}
	}

	echo := fmt.Errorf("%s: %w", regCredential, context.DeadlineExceeded)
	for _, call := range forgeCalls() {
		for _, answered := range []bool{false, true} {
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				if !answered {
					return nil, echo
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(echo))}, nil
			})})
			err := call.send(t.Context(), c, regCredential)
			checkReceiptError(t, call.name+" lost reply", err, errReceiptFailed)
			checkReceiptError(t, call.name+" lost reply", err, context.DeadlineExceeded)
		}
	}
}

// A proxy can send a value of the binding as the request ID, in the header, the body or
// both, and also with a body that breaks off.
func TestMergeReceiptsRequestID(t *testing.T) {
	coded := strings.Replace(regError(CodeReceiptNotFound), activeB, receiptOp, 1)
	for name, body := range map[string]func() io.Reader{
		"header":  func() io.Reader { return strings.NewReader("not found") },
		"both":    func() io.Reader { return strings.NewReader(coded) },
		"cut off": func() io.Reader { return iotest.ErrReader(io.ErrUnexpectedEOF) },
	} {
		for _, call := range forgeCalls() {
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"X-Request-Id": {receiptOp}}, Body: io.NopCloser(body())}, nil
			})})
			err := call.send(t.Context(), c, regCredential)
			checkReceiptError(t, call.name+" "+name, err, err)
			if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusNotFound || e.RequestID != "" {
				t.Errorf("%s %s: err %+v, want a 404 without a request ID", call.name, name, e)
			}
		}
	}
}

// http.Client quotes a malformed Location in its error and drops the status.
func TestMergeReceiptsMalformedLocation(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://%zz/"+r.Header.Get("Margit-Forge-Client"))
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	for _, call := range forgeCalls() {
		err := call.send(t.Context(), New(srv.URL, nil, srv.Client()), regCredential)
		checkReceiptError(t, call.name, err, err)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusTemporaryRedirect {
			t.Errorf("%s: err %v, want the status", call.name, err)
		}
	}
}

// FuzzMergeReceipts checks that every accepted receipt is one of the repository and
// the client, in strict order, with a digest of the right form, and that a committed
// one is a fast-forward.
func FuzzMergeReceipts(f *testing.F) {
	first, second := receiptJSON(f, receipt(receiptOp)), receiptJSON(f, receipt(receiptLater))
	f.Add([]byte(`{"receipts":[` + first + `,` + second + `]}`))
	f.Add([]byte(`{"receipts":[` + second + `,` + first + `]}`))
	f.Add([]byte(`{"receipts":[]}`))
	f.Add([]byte(`{"receipts":null}`))
	f.Add([]byte(`{"receipts":[{}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		receipts, err := parseReceipts(b, activeRepo, "forge-1")
		if err != nil {
			return
		}
		last := ""
		for _, r := range receipts {
			b := r.Binding
			committed := r.Outcome == storageapiv1.Committed
			if r.Binding.RepositoryId != activeRepo || r.Binding.ForgeClientId != "forge-1" || !requestDigest.MatchString(b.RequestDigest) ||
				committed && (b.MergeBase != b.TargetOid || b.SourceOid == b.TargetOid) ||
				r.Seq < 2 || !r.Outcome.Valid() || r.Binding.OperationId <= last {
				t.Fatalf("accepted %+v after %q", r, last)
			}
			last = r.Binding.OperationId
		}
	})
}

// FuzzMergeReceipt checks that a get and a cancellation accept only a well-formed
// receipt with the whole expected binding, and that a mismatch is a receipt of the
// same operation with another binding.
func FuzzMergeReceipt(f *testing.F) {
	want := receipt(receiptOp).Binding
	for _, change := range []func(*storageapiv1.MergeReceipt){
		func(*storageapiv1.MergeReceipt) {},
		func(r *storageapiv1.MergeReceipt) { r.Outcome = receiptCanceled },
		func(r *storageapiv1.MergeReceipt) { r.Binding.RequestDigest = strings.Repeat("0", 96) },
		func(r *storageapiv1.MergeReceipt) { r.Binding.ActorSubject = regBob },
		func(r *storageapiv1.MergeReceipt) { r.Binding.OperationId = receiptLater },
		func(r *storageapiv1.MergeReceipt) { r.Binding.ForgeClientId = "forge-2" },
		func(r *storageapiv1.MergeReceipt) { r.Binding.MergeBase = strings.Repeat("d", 40) },
		func(r *storageapiv1.MergeReceipt) { r.Seq = 8 },
	} {
		r := receipt(receiptOp)
		change(&r)
		f.Add([]byte(receiptJSON(f, r)))
	}
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"binding":`))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := matchReceipt(b, &want)
		if err != nil && got != nil {
			t.Fatalf("got %+v with %v", got, err)
		}
		switch {
		case err == nil:
			if fmt.Sprintf("%+v", got.Binding) != fmt.Sprintf("%+v", want) || got.Outcome != storageapiv1.Committed && got.Outcome != receiptCanceled ||
				got.Seq < 2 || !strings.HasPrefix(got.EntryKey, fmt.Sprintf("repos/%s/wal/%020d-", activeRepo, got.Seq)) {
				t.Fatalf("accepted %+v", got)
			}
		case errors.Is(err, ErrReceiptMismatch):
			var other storageapiv1.MergeReceipt
			if err := json.Unmarshal(b, &other); err != nil {
				t.Fatalf("mismatch for a malformed answer: %v", err)
			}
			o := other.Binding
			if o.OperationId != want.OperationId || o.RepositoryId != want.RepositoryId || o.ForgeClientId != want.ForgeClientId ||
				!requestDigest.MatchString(o.RequestDigest) || fmt.Sprintf("%+v", o) == fmt.Sprintf("%+v", want) {
				t.Fatalf("mismatch for %+v", other)
			}
		case !errors.Is(err, errReceiptResponse):
			t.Fatalf("err %v", err)
		}
	})
}
