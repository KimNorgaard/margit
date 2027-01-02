package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSessionCalls(t *testing.T) {
	const id = "01J0123456789ABCDEFGHJKMNP"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer forge" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Error("wrong credentials or method")
		}
		var in map[string]string
		if json.UnmarshalRead(r.Body, &in) != nil || in["digest"] != "digest" {
			t.Error("bad digest")
		}
		if r.URL.Path != "/-/sessions" && in["id"] != id {
			t.Error("wrong session")
		}
		switch r.URL.Path {
		case "/-/sessions":
			if in["id_token"] != "identity" || in["nonce"] != "nonce" {
				t.Error("bad grant")
			}
			_, _ = io.WriteString(w, `{"id":"`+id+`","expires_at":"2030-01-01T00:00:00Z"}`)
		case "/-/sessions/token":
			_, _ = io.WriteString(w, `{"token":"mgt_token"}`)
		case "/-/sessions/end":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("wrong path")
		}
	}))
	defer srv.Close()
	s := NewSessions(srv.URL, "forge", srv.Client())
	ctx := t.Context()
	got, exp, err := s.Create(ctx, "identity", "nonce", "digest")
	if err != nil || got != id || exp.Year() != 2030 {
		t.Fatal(got, exp, err)
	}
	if tok, err := s.Token(ctx, id, "digest"); err != nil || tok != "mgt_token" {
		t.Fatal("exchange failed", err)
	}
	if err := s.End(ctx, id, "digest"); err != nil {
		t.Fatal(err)
	}
}

func TestSessionFailure(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{
		{401, `{"message":"secret"}`}, {302, ""}, {200, `{"token":""}`}, {200, `{"token":"mgt_a","token":"mgt_b"}`}, {200, strings.Repeat(" ", 8192) + `{"token":"mgt_a"}`}, {202, ""},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirect" {
				t.Error("followed redirect")
			}
			w.Header().Set("Location", "/redirect")
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.body)
		}))
		s := NewSessions(srv.URL, "forge", srv.Client())
		ctx := t.Context()
		if _, exp, err := s.Create(ctx, "secret", "nonce", "digest"); err == nil || !exp.Equal(time.Time{}) {
			t.Error("accepted bad session")
		}
		if _, err := s.Token(ctx, "id", "digest"); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("bad token response")
		}
		err := s.End(ctx, "id", "digest")
		var e *Error
		if err == nil || tc.code == 401 && (!errors.As(err, &e) || e.StatusCode != 401) {
			t.Error("unconfirmed logout")
		}
		srv.Close()
	}
	if NewSessions("http://example.org", "forge", nil).End(t.Context(), "id", "digest") == nil {
		t.Fatal("accepted HTTP")
	}
}

// Only a successful exchange changes MembershipsAdvertised.
func TestSessionMembershipsAdvertised(t *testing.T) {
	const (
		id = "01J0123456789ABCDEFGHJKMNP"
		ok = `{"token":"mgt_token"}`
	)
	type answer struct {
		header []string
		code   int // 0 for no answer
		body   string
	}
	var next answer
	s := NewSessions("https://git.example", "forge", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		if next.code == 0 {
			return nil, errors.New("down")
		}
		return &http.Response{StatusCode: next.code, Header: http.Header{"Margit-Memberships": next.header}, Body: io.NopCloser(strings.NewReader(next.body))}, nil
	})})
	if s.MembershipsAdvertised() {
		t.Error("advertised before the first exchange")
	}

	one := []string{"1"}
	for _, before := range []bool{true, false} {
		for name, tc := range map[string]struct {
			answer
			want bool
		}{
			"supported":   {answer{one, 200, ok}, true},
			"missing":     {answer{nil, 200, ok}, false},
			"empty":       {answer{[]string{""}, 200, ok}, false},
			"zero":        {answer{[]string{"0"}, 200, ok}, false},
			"other value": {answer{[]string{"true"}, 200, ok}, false},
			"list":        {answer{[]string{"1, 1"}, 200, ok}, false},
			"repeated":    {answer{[]string{"1", "1"}, 200, ok}, false},

			"refused":              {answer{nil, 401, `{"message":"no"}`}, before},
			"refused, header":      {answer{one, 401, `{"message":"no"}`}, before},
			"unavailable":          {answer{nil, 503, `{"message":"no"}`}, before},
			"no answer":            {answer{}, before},
			"malformed token":      {answer{nil, 200, `{"token":""}`}, before},
			"bad token, header":    {answer{one, 200, `{"token":""}`}, before},
			"unknown field":        {answer{one, 200, `{"token":"mgt_token","memberships":true}`}, before},
			"unexpected 2xx, none": {answer{nil, 202, ok}, before},
		} {
			next = answer{nil, 200, ok}
			if before {
				next.header = one
			}
			if _, err := s.Token(t.Context(), id, "digest"); err != nil || s.MembershipsAdvertised() != before {
				t.Fatalf("%s: first exchange: %v, advertised %v, want %v", name, err, s.MembershipsAdvertised(), before)
			}
			next = tc.answer
			_, _ = s.Token(t.Context(), id, "digest")
			if got := s.MembershipsAdvertised(); got != tc.want {
				t.Errorf("%s after %v: %v, want %v", name, before, got, tc.want)
			}
		}
	}

	next = answer{nil, 200, ok}
	if _, err := s.Token(t.Context(), id, "digest"); err != nil {
		t.Fatal(err)
	}
	next = answer{one, 200, `{"repository_id":"` + id + `"}`}
	if _, err := s.WriteAccess(t.Context(), id, "digest", "acme", "widgets"); err != nil || s.MembershipsAdvertised() {
		t.Errorf("write access: %v, advertised %v, want no change", err, s.MembershipsAdvertised())
	}
}

// Only the exact answer to a refused person is ErrSignInRefused, and no error
// has text from the response.
func TestSessionSignInRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		body string
		want bool
	}{
		"refused person":     {403, `{"message":"sign-in refused","request_id":"leak"}`, true},
		"wrong forge secret": {403, `{"message":"invalid client credentials","request_id":"leak"}`, false},
		"longer message":     {403, `{"message":"sign-in refused: leak"}`, false},
		"no message":         {403, `{"request_id":"leak"}`, false},
		"not JSON":           {403, `sign-in refused leak`, false},
		"over the limit":     {403, atErrorLimit(`{"message":"sign-in refused"}`) + `{}`, false},
		"other status":       {401, `{"message":"sign-in refused","request_id":"leak"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			s := NewSessions(srv.URL, "forge", srv.Client())
			_, _, createErr := s.Create(t.Context(), "identity", "nonce", "digest")
			_, _, writeErr := s.CreateWithWrite(t.Context(), "identity", "nonce", "digest")
			_, accessErr := s.WriteAccess(t.Context(), "id", "digest", "org", "repo")
			_, tokenErr := s.Token(t.Context(), "id", "digest")
			endErr := s.End(t.Context(), "id", "digest")
			for call, err := range map[string]error{"create": createErr, "create with write": writeErr, "write access": accessErr, "token": tokenErr, "end": endErr} {
				var e *Error
				if !errors.As(err, &e) || e.StatusCode != tc.code || strings.Contains(err.Error(), "leak") {
					t.Errorf("%s: %v, want status %d without the response's text", call, err, tc.code)
				}
				if want := tc.want && strings.HasPrefix(call, "create"); errors.Is(err, ErrSignInRefused) != want {
					t.Errorf("%s: %v, want ErrSignInRefused %v", call, err, want)
				}
			}
		})
	}
}

// Create never asks for write, so its body has exactly the fields it had before
// CreateWithWrite existed. An older storage server refuses any other field.
func TestSessionCreateBody(t *testing.T) {
	const id = "01J0123456789ABCDEFGHJKMNP"
	var path, body string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.Method+" "+r.URL.Path, string(b)
		_, _ = io.WriteString(w, `{"id":"`+id+`","expires_at":"2030-01-01T00:00:00Z"}`)
	}))
	defer srv.Close()
	s := NewSessions(srv.URL, "forge", srv.Client())
	for name, tc := range map[string]struct {
		create func(context.Context, string, string, string) (string, time.Time, error)
		want   string
	}{
		"read only":  {s.Create, `{"digest":"digest","id_token":"identity","nonce":"nonce"}`},
		"with write": {s.CreateWithWrite, `{"digest":"digest","id_token":"identity","nonce":"nonce","write":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			got, exp, err := tc.create(t.Context(), "identity", "nonce", "digest")
			if err != nil || got != id || exp.Year() != 2030 {
				t.Fatal(got, exp, err)
			}
			if path != "POST /-/sessions" || body != tc.want {
				t.Errorf("sent %s %s, want body %s", path, body, tc.want)
			}
		})
	}
}

// An older storage server refuses the write field with 400. The caller gets that
// status, and the client doesn't create a read-only session instead.
func TestSessionCreateWithWriteOlderStorage(t *testing.T) {
	var bodies []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"message":"leak","code":"leak","request_id":"leak"}`)
	}))
	defer srv.Close()
	id, exp, err := NewSessions(srv.URL, "forge", srv.Client()).CreateWithWrite(t.Context(), "identity", "nonce", "digest")
	if id != "" || !exp.IsZero() {
		t.Errorf("got session %q, %v", id, exp)
	}
	var e *Error
	if !errors.As(err, &e) || *e != (Error{StatusCode: http.StatusBadRequest, Message: "Bad Request"}) {
		t.Errorf("got %#v, want only status 400 and its text", err)
	}
	if want := `{"digest":"digest","id_token":"identity","nonce":"nonce","write":true}`; len(bodies) != 1 || bodies[0] != want {
		t.Errorf("sent %q, want only %s", bodies, want)
	}
}

// atErrorLimit pads body with spaces to the most bytes an error may have.
func atErrorLimit(body string) string {
	return body + strings.Repeat(" ", errorBodyLimit-len(body))
}

func TestSessionWriteAccess(t *testing.T) {
	const (
		repoID = "01J0123456789ABCDEFGHJKMNP"
		ok     = `{"repository_id":"` + repoID + `"}`
		denied = `{"message":"leak","code":"write_denied"}`
	)
	for name, tc := range map[string]struct {
		code   int
		body   string
		want   string
		is     error
		status int // of the *Error, or 0 for none
	}{
		"allowed":              {code: 200, body: ok, want: repoID},
		"denied":               {code: 403, body: `{"message":"leak","code":"write_denied","request_id":"leak"}`, is: ErrWriteDenied, status: 403},
		"wrong forge secret":   {code: 403, body: `{"message":"invalid client credentials","request_id":"leak"}`, status: 403},
		"code as message":      {code: 403, body: `{"message":"write_denied"}`, status: 403},
		"other code":           {code: 403, body: `{"message":"leak","code":"write_denied_leak"}`, status: 403},
		"repeated code":        {code: 403, body: `{"message":"leak","code":"leak","code":"write_denied"}`, status: 403},
		"403 not JSON":         {code: 403, body: `write_denied leak`, status: 403},
		"403 at the limit":     {code: 403, body: atErrorLimit(denied), is: ErrWriteDenied, status: 403},
		"403 over the limit":   {code: 403, body: atErrorLimit(denied) + denied, status: 403},
		"code on other status": {code: 401, body: `{"message":"leak","code":"write_denied"}`, status: 401},
		"older storage":        {code: 404, body: `{"message":"not found","request_id":"leak"}`, is: ErrWriteAccessUnavailable},
		"no repository":        {code: 404, body: `{"message":"repository not found","request_id":"leak"}`, status: 404},
		"404 not JSON":         {code: 404, body: `repository not found`, is: ErrWriteAccessUnavailable},
		"404 empty":            {code: 404, is: ErrWriteAccessUnavailable},
		"404 longer message":   {code: 404, body: `{"message":"repository not found: leak"}`, is: ErrWriteAccessUnavailable},
		"404 other case":       {code: 404, body: `{"message":"Repository not found"}`, is: ErrWriteAccessUnavailable},
		"404 as code":          {code: 404, body: `{"message":"leak","code":"repository not found"}`, is: ErrWriteAccessUnavailable},
		"storage unavailable":  {code: 503, body: `{"message":"leak"}`, status: 503},
		"redirect":             {code: 307, body: ok, status: 307},
		"other success":        {code: 202, body: ok},
		"no content":           {code: 204},
		"empty body":           {code: 200},
		"no ID":                {code: 200, body: `{}`},
		"null ID":              {code: 200, body: `{"repository_id":null}`},
		"malformed ID":         {code: 200, body: `{"repository_id":"leak"}`},
		"lowercase ID":         {code: 200, body: strings.ToLower(ok)},
		"unknown field":        {code: 200, body: `{"repository_id":"` + repoID + `","token":"leak"}`},
		"repeated ID":          {code: 200, body: `{"repository_id":"leak","repository_id":"` + repoID + `"}`},
		"trailing data":        {code: 200, body: ok + ok},
		"over the limit":       {code: 200, body: strings.Repeat(" ", 8192) + ok},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.URL.String() != "/-/sessions/write-access" ||
					r.Header.Get("Authorization") != "Bearer forge" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("wrong request %s %s", r.Method, r.URL)
				}
				if want := `{"digest":"digest","id":"session","org":"acme","repo":"widgets"}`; string(b) != want {
					t.Errorf("sent %s, want %s", b, want)
				}
				w.Header().Set("Location", "/leak")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := NewSessions(srv.URL, "forge", srv.Client()).WriteAccess(t.Context(), "session", "digest", "acme", "widgets")
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v, want %q", got, err, tc.want)
			}
			for _, sentinel := range []error{ErrWriteDenied, ErrWriteAccessUnavailable, ErrSignInRefused} {
				if errors.Is(err, sentinel) != errors.Is(tc.is, sentinel) {
					t.Errorf("%v, want %v", err, tc.is)
				}
			}
			var e *Error
			if errors.As(err, &e) != (tc.status != 0) || e != nil && e.StatusCode != tc.status {
				t.Errorf("%v, want an *Error with status %d", err, tc.status)
			}
			if err != nil && strings.Contains(err.Error(), "leak") {
				t.Errorf("%v has text from the response", err)
			}
		})
	}

	if _, err := NewSessions("http://example.org", "forge", nil).WriteAccess(t.Context(), "session", "digest", "acme", "widgets"); err == nil {
		t.Error("accepted HTTP")
	}
}

func TestSessionActiveAccounts(t *testing.T) {
	const (
		repo   = `{"repository_id":"` + activeRepo + `",`
		ok     = repo + `"account_ids":["` + activeB + `"]}`
		denied = `{"message":"leak","code":"write_denied"}`
		wrong  = `{"message":"leak","code":"invalid_reviewer_client","request_id":"leak"}`
	)
	both := []string{activeA, activeB}
	for name, tc := range map[string]struct {
		code    int
		body    string
		ids     []string
		want    []string // nil means an error
		is      error
		status  int    // of the *Error, or 0 for none
		errCode string // the Code of the *Error
	}{
		"subset":                {code: 200, body: ok, ids: both, want: []string{activeB}},
		"none active":           {code: 200, body: repo + `"account_ids":[]}`, ids: both, want: []string{}},
		"empty":                 {code: 200, body: repo + `"account_ids":[]}`, ids: []string{}, want: []string{}},
		"nil":                   {code: 200, body: repo + `"account_ids":[]}`, want: []string{}},
		"denied":                {code: 403, body: denied, ids: both, is: ErrWriteDenied, status: 403},
		"wrong session secret":  {code: 403, body: `{"message":"invalid client credentials","request_id":"leak"}`, ids: both, status: 403},
		"wrong reviewer secret": {code: 403, body: wrong, ids: both, status: 403, errCode: CodeInvalidReviewerClient},
		"other code":            {code: 403, body: `{"message":"leak","code":"leak"}`, ids: both, status: 403},
		"403 not JSON":          {code: 403, body: `write_denied leak`, ids: both, status: 403},
		"denied, other status":  {code: 401, body: denied, ids: both, status: 401},
		"secret, other status":  {code: 401, body: wrong, ids: both, status: 401},
		"older storage":         {code: 404, body: `{"message":"not found","request_id":"leak"}`, ids: both, is: ErrActiveAccountsUnavailable},
		"404 empty":             {code: 404, ids: both, is: ErrActiveAccountsUnavailable},
		"no repository":         {code: 404, body: `{"message":"repository not found","request_id":"leak"}`, ids: both, status: 404},
		"malformed request":     {code: 400, body: `{"message":"leak"}`, ids: both, status: 400},
		"undecided":             {code: 503, body: `{"message":"leak"}`, ids: both, status: 503},
		"redirect":              {code: 307, body: ok, ids: both, status: 307},
		"other success":         {code: 202, body: ok, ids: both},
		"no content":            {code: 204, ids: both},
		"empty body":            {code: 200, ids: both},
		"null":                  {code: 200, body: `null`, ids: both},
		"no repository ID":      {code: 200, body: `{"account_ids":[]}`, ids: both},
		"malformed ID":          {code: 200, body: `{"repository_id":"leak","account_ids":[]}`, ids: both},
		"no list":               {code: 200, body: `{"repository_id":"` + activeRepo + `"}`, ids: both},
		"null list":             {code: 200, body: repo + `"account_ids":null}`, ids: both},
		"ID nobody asked for":   {code: 200, body: ok, ids: []string{activeA}},
		"all active":            {code: 200, body: repo + `"account_ids":["` + activeA + `","` + activeB + `"]}`, ids: both, want: both},
		"other order":           {code: 200, body: repo + `"account_ids":["` + activeB + `","` + activeA + `"]}`, ids: both},
		"repeated account ID":   {code: 200, body: repo + `"account_ids":["` + activeA + `","` + activeA + `"]}`, ids: both},
		"repeated in both":      {code: 200, body: repo + `"account_ids":["` + activeA + `","` + activeA + `"]}`, ids: []string{activeA, activeA}},
		"repeated field":        {code: 200, body: repo + `"account_ids":[],"account_ids":[]}`, ids: both},
		"unknown field":         {code: 200, body: repo + `"account_ids":[],"token":"leak"}`, ids: both},
		"trailing data":         {code: 200, body: ok + ok, ids: both},
		"over the limit":        {code: 200, body: strings.Repeat(" ", 8192) + ok, ids: both},
	} {
		t.Run(name, func(t *testing.T) {
			var n int
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n++
				b, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || r.URL.String() != "/-/sessions/active-accounts" ||
					r.Header.Get("Authorization") != "Bearer forge" || r.Header.Get("Content-Type") != "application/json" ||
					!slices.Equal(r.Header.Values("Margit-Reviewer-Client"), []string{activeSecret}) {
					t.Errorf("wrong request %s %s", r.Method, r.URL)
				}
				list := ""
				if len(tc.ids) > 0 {
					list = `"` + strings.Join(tc.ids, `","`) + `"`
				}
				if want := `{"account_ids":[` + list + `],"digest":"digest","id":"session","org":"acme","repo":"widgets"}`; string(b) != want {
					t.Errorf("sent %s, want %s", b, want)
				}
				w.Header().Set("Location", "/leak")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := NewSessions(srv.URL, "forge", srv.Client()).ActiveAccounts(t.Context(), SessionActiveQuery{ID: "session", Digest: "digest", Org: "acme", Repo: "widgets", Credential: activeSecret, AccountIDs: tc.ids})
			if n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
			if tc.want != nil {
				if err != nil || got.RepositoryId != activeRepo || !slices.Equal(got.AccountIds, tc.want) {
					t.Fatalf("got %+v, %v, want %v", got, err, tc.want)
				}
				return
			}
			if got != nil || err == nil {
				t.Fatalf("got %+v, %v, want an error", got, err)
			}
			for _, sentinel := range []error{ErrWriteDenied, ErrActiveAccountsUnavailable, ErrWriteAccessUnavailable, ErrSignInRefused} {
				if errors.Is(err, sentinel) != errors.Is(tc.is, sentinel) {
					t.Errorf("%v, want %v", err, tc.is)
				}
			}
			e, ok := errors.AsType[*Error](err)
			if ok != (tc.status != 0) || ok && *e != (Error{StatusCode: tc.status, Message: http.StatusText(tc.status), Code: tc.errCode}) {
				t.Errorf("%#v, want an *Error with only status %d and code %q", err, tc.status, tc.errCode)
			}
			if strings.Contains(err.Error(), "leak") {
				t.Errorf("%v has text from the response", err)
			}
		})
	}
}

// Nothing is sent without an HTTPS origin or a well-formed reviewer secret, and
// a transport error keeps no text.
func TestSessionActiveAccountsNotSent(t *testing.T) {
	for name, tc := range map[string]struct {
		base, credential string
		sent             bool
	}{
		"plain HTTP":    {"http://git.example", activeSecret, false},
		"no host":       {"https:git.example", activeSecret, false},
		"userinfo":      {"https://user:pw@git.example", activeSecret, false},
		"path":          {"https://git.example/sub", activeSecret, false},
		"query":         {"https://git.example?a=b", activeSecret, false},
		"empty query":   {"https://git.example?", activeSecret, false},
		"fragment":      {"https://git.example#a", activeSecret, false},
		"bare #":        {"https://git.example#", activeSecret, false},
		"slash, bare #": {"https://git.example/#", activeSecret, false},
		"no secret":     {"https://git.example", "", false},
		"padded secret": {"https://git.example", activeSecret + "=", false},
		"newline":       {"https://git.example", activeSecret + "\n", false},
		"line break":    {"https://git.example", activeSecret[:42] + "\n", false},
		"trailing bits": {"https://git.example", activeSecret[:42] + "B", false},
		"transport":     {"https://git.example", activeSecret, true},
	} {
		sent := false
		s := NewSessions(tc.base, "forge", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			sent = true
			return nil, errors.New("leak " + activeSecret)
		})})
		got, err := s.ActiveAccounts(t.Context(), SessionActiveQuery{ID: "session", Digest: "digest", Org: "acme", Repo: "widgets", Credential: tc.credential})
		if got != nil || err != errSession || sent != tc.sent { //nolint:errorlint // A wrapped error could hold a secret.
			t.Errorf("%s: %+v, %v, sent %v, want %v and sent %v", name, got, err, sent, errSession, tc.sent)
		}
	}
}

// The reviewer secret goes with the active accounts call only.
func TestSessionActiveAccountsSecretStays(t *testing.T) {
	var headers [][]string
	s := NewSessions("https://git.example", "forge", &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		headers = append(headers, r.Header.Values("Margit-Reviewer-Client"))
		return nil, errors.New("down")
	})})
	_, _ = s.ActiveAccounts(t.Context(), SessionActiveQuery{ID: "session", Digest: "digest", Org: "acme", Repo: "widgets", Credential: activeSecret})
	_, _ = s.WriteAccess(t.Context(), "session", "digest", "acme", "widgets")
	if len(headers) != 2 || !slices.Equal(headers[0], []string{activeSecret}) || len(headers[1]) != 0 {
		t.Errorf("reviewer secrets sent: %v, want one on the first request only", headers)
	}
}

func TestWithToken(t *testing.T) {
	c := New("https://example.org", nil, nil)
	for _, tok := range []string{"a", "b", ""} {
		v, err := c.WithToken(tok).token(t.Context())
		if v != tok || (err != nil) != (tok == "") {
			t.Fatal("wrong token")
		}
		if v, _ := c.token(t.Context()); v != "" {
			t.Fatal("shared client changed")
		}
	}
}
