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
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	regPull  = "01JF000000000000000000000P"
	regFirst = "01JF0000000000000000000011"
	regLater = "01JF0000000000000000000012"
	regMark  = "initial-01JF000000000000000000000M"
	regPath  = "/-/api/v1/repos/acme/app/review/pull-requests"
	regAlice = "oidc-0123456789abcdef0123456789abcdef:alice"
	regBob   = "oidc-0123456789abcdef0123456789abcdef:bob"

	regSession = "01JF000000000000000000000S"
)

var (
	regCredential = "forge-1:" + activeSecret
	regDigest     = strings.Repeat("Q", 42) + "A"
)

// regVersion is a later version, by someone else than the opener. The source
// branch isn't valid UTF-8.
func regVersion() storageapiv1.Registration {
	return storageapiv1.Registration{
		RepositoryId: activeRepo, Marker: regMark, PullRequestId: regPull, VersionId: regLater, FirstVersionId: regFirst,
		OpenerAccountId: activeA, OpenerSubject: regAlice, AuthorAccountId: activeB, AuthorSubject: regBob,
		SourceRef: "refs/heads/caf\uFFFD", SourceRefRaw: []byte("refs/heads/caf\xe9"),
		TargetRef: "refs/heads/main", TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: strings.Repeat("a", 40), TargetOid: strings.Repeat("b", 40), MergeBase: strings.Repeat("c", 40),
	}
}

// regAutomatic is r as an automatic version, which has no author.
func regAutomatic(r storageapiv1.Registration) storageapiv1.Registration {
	r.Automatic, r.AuthorAccountId, r.AuthorSubject = true, "", ""
	return r
}

func regOpened() storageapiv1.Registration {
	r := regVersion()
	r.VersionId, r.AuthorAccountId, r.AuthorSubject = r.FirstVersionId, r.OpenerAccountId, r.OpenerSubject
	return r
}

type regCall struct {
	name  string
	want  storageapiv1.Registration
	send  func(context.Context, *Client, string, storageapiv1.Registration) error
	write bool
}

func regCalls() []regCall {
	return []regCall{
		{"get", regVersion(), func(ctx context.Context, c *Client, cred string, r storageapiv1.Registration) error {
			return c.GetRegistration(ctx, "acme", "app", cred, r)
		}, false},
		{"open", regOpened(), func(ctx context.Context, c *Client, cred string, r storageapiv1.Registration) error {
			return c.RegisterPullRequest(ctx, "acme", "app", cred, r)
		}, true},
		{"version", regVersion(), func(ctx context.Context, c *Client, cred string, r storageapiv1.Registration) error {
			return c.RegisterVersion(ctx, "acme", "app", cred, r)
		}, true},
	}
}

// regSessionCalls are the calls of Sessions, on the server and transport of c. The
// forge's session secret takes the place of its token.
func regSessionCalls() []regCall {
	by := func(cred string) SessionRegistration {
		return SessionRegistration{ID: regSession, Digest: regDigest, Org: "acme", Repo: "app", Credential: cred}
	}
	return []regCall{
		{"session open", regOpened(), func(ctx context.Context, c *Client, cred string, r storageapiv1.Registration) error {
			return NewSessions(c.baseURL, activeSecret, c.hc).RegisterPullRequest(ctx, by(cred), r)
		}, true},
		{"session version", regVersion(), func(ctx context.Context, c *Client, cred string, r storageapiv1.Registration) error {
			return NewSessions(c.baseURL, activeSecret, c.hc).RegisterVersion(ctx, by(cred), r)
		}, true},
	}
}

func regAllCalls() []regCall { return append(regCalls(), regSessionCalls()...) }

func regJSON(t *testing.T, r storageapiv1.Registration) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func regError(code string) string {
	return fmt.Sprintf(`{"code":%q,"message":"mgt_xQ %s","request_id":%q}`, code, activeSecret, activeB)
}

// checkRegFailure checks that err reports an unknown outcome exactly if unknown is
// set, and holds no credential.
func checkRegFailure(t *testing.T, err error, unknown bool) {
	t.Helper()
	if err == nil || errors.Is(err, ErrOutcomeUnknown) != unknown {
		t.Fatalf("err %v, want an unknown outcome: %t", err, unknown)
	}
	if strings.Contains(err.Error(), "mgt_xQ") || strings.Contains(err.Error(), activeSecret) || strings.Contains(err.Error(), regDigest) {
		t.Errorf("err holds a credential: %v", err)
	}
}

func TestRegistrationRequests(t *testing.T) {
	oids := `"source_oid":"` + strings.Repeat("a", 40) + `","target_oid":"` + strings.Repeat("b", 40) + `"`
	base := `"marker":"` + regMark + `","merge_base":"` + strings.Repeat("c", 40) + `",`
	for name, want := range map[string]struct{ method, uri, body string }{
		"get": {"GET", regPath + "/" + regPull + "/versions/" + regLater + "?marker=" + regMark + "&repository_id=" + activeRepo, ""},
		"open": {"POST", regPath, `{` + base + `"pull_request_id":"` + regPull + `","repository_id":"` + activeRepo + `","source_oid":"` + strings.Repeat("a", 40) +
			`","source_ref_raw":"cmVmcy9oZWFkcy9jYWbp","target_oid":"` + strings.Repeat("b", 40) + `","target_ref_raw":"cmVmcy9oZWFkcy9tYWlu","version_id":"` + regFirst + `"}`},
		"version": {"POST", regPath + "/" + regPull + "/versions", `{` + base + `"repository_id":"` + activeRepo + `",` + oids + `,"version_id":"` + regLater + `"}`},
	} {
		calls := regCalls()
		call := calls[slices.IndexFunc(calls, func(c regCall) bool { return c.name == name })]

		// The text of a ref doesn't count, and a later server can add a field.
		answer := call.want
		answer.SourceRef = "other text"
		c, reqs := serveActive(t, http.StatusOK, strings.Replace(regJSON(t, answer), "{", `{"later":1,`, 1))
		if err := call.send(t.Context(), c, regCredential, call.want); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(*reqs) != 1 {
			t.Fatalf("%s: %d requests, want 1", name, len(*reqs))
		}
		r := (*reqs)[0]
		body, _ := io.ReadAll(r.Body)
		if r.Method != want.method || r.URL.RequestURI() != want.uri || string(body) != want.body {
			t.Errorf("%s: %s %s %s, want %+v", name, r.Method, r.URL.RequestURI(), body, want)
		}
		if r.Header.Get("Authorization") != "Bearer mgt_xQ" || !slices.Equal(r.Header.Values("Margit-Forge-Client"), []string{regCredential}) {
			t.Errorf("%s: header %v", name, r.Header)
		}

		// The credential stays out of the client's other requests.
		_, _ = c.Caller(t.Context())
		if got := (*reqs)[1].Header.Values("Margit-Forge-Client"); got != nil {
			t.Errorf("%s: the next request has the forge credential", name)
		}
	}
}

// Nothing is sent without both credentials, to a server that isn't https, or for
// a value that an answer couldn't confirm. The outcome is then known.
func TestRegistrationNotSent(t *testing.T) {
	for name, tt := range map[string]struct {
		base, credential string
		token            func(context.Context) (string, error)
		change           func(*storageapiv1.Registration)
		want             error
	}{
		"plain HTTP":      {base: "http://git.example"},
		"path":            {base: "https://git.example/sub"},
		"empty fragment":  {base: "https://git.example#"},
		"query":           {base: "https://git.example?a"},
		"userinfo":        {base: "https://u:p@git.example"},
		"no credential":   {credential: " "},
		"no client ID":    {credential: ":" + activeSecret},
		"secret alone":    {credential: activeSecret},
		"client ID form":  {credential: "Forge:" + activeSecret},
		"long client ID":  {credential: strings.Repeat("a", 65) + ":" + activeSecret},
		"short secret":    {credential: "forge:" + activeSecret[1:]},
		"line break":      {credential: regCredential + "\n"},
		"no token":        {token: static("")},
		"token error":     {token: func(context.Context) (string, error) { return "", errors.New("boom") }, want: errTokenSource},
		"token newline":   {token: static("mgt_xQ\n")},
		"token control":   {token: static("mgt_xQ\x00")},
		"token space":     {token: static("mgt_xQ y")},
		"token prefix":    {token: static("Bearer mgt_xQ")},
		"other token":     {token: static("eyJh.mgt_xQ")},
		"bare prefix":     {token: static("mgt_")},
		"token length":    {token: static("mgt_x")},
		"token length 5":  {token: static("mgt_xQxQx")},
		"token padding":   {token: static("mgt_xQ==")},
		"token bits":      {token: static("mgt_xR")},
		"token bits of 3": {token: static("mgt_xQB")},
		"token alphabet":  {token: static("mgt_xQ+/")},
		"long token":      {token: static("mgt_" + strings.Repeat("a", 4093))},
		"repository":      {change: func(r *storageapiv1.Registration) { r.RepositoryId = "" }},
		"pull request":    {change: func(r *storageapiv1.Registration) { r.PullRequestId = "../x" }},
		"marker":          {change: func(r *storageapiv1.Registration) { r.Marker = "initial-" }},
		"opener account":  {change: func(r *storageapiv1.Registration) { r.OpenerAccountId = "" }},
		"author account":  {change: func(r *storageapiv1.Registration) { r.AuthorAccountId = "" }},
		"opener subject":  {change: func(r *storageapiv1.Registration) { r.OpenerSubject = "" }},
		"author subject":  {change: func(r *storageapiv1.Registration) { r.AuthorSubject = "" }},
		"source commit":   {change: func(r *storageapiv1.Registration) { r.SourceOid = "abc" }},
		"target commit":   {change: func(r *storageapiv1.Registration) { r.TargetOid = strings.Repeat("A", 40) }},
		"merge base":      {change: func(r *storageapiv1.Registration) { r.MergeBase = "" }},
		"tag":             {change: func(r *storageapiv1.Registration) { r.SourceRefRaw = []byte("refs/tags/v1") }},
		"no branch name":  {change: func(r *storageapiv1.Registration) { r.TargetRefRaw = []byte("refs/heads/") }},
		"long branch":     {change: func(r *storageapiv1.Registration) { r.SourceRefRaw = fmt.Appendf(nil, "refs/heads/%0990d", 1) }},
		"ref form":        {change: func(r *storageapiv1.Registration) { r.SourceRefRaw = []byte("refs/heads/a..b") }},
		"zero source":     {change: func(r *storageapiv1.Registration) { r.SourceOid = strings.Repeat("0", 40) }},
		"zero target":     {change: func(r *storageapiv1.Registration) { r.TargetOid = strings.Repeat("0", 40) }},
		"zero merge base": {change: func(r *storageapiv1.Registration) { r.MergeBase = strings.Repeat("0", 40) }},
		"service opener":  {change: func(r *storageapiv1.Registration) { r.OpenerSubject = "serviceaccount:ci" }},
		"service author":  {change: func(r *storageapiv1.Registration) { r.AuthorSubject = "serviceaccount:ci" }},
		"the same branch": {change: func(r *storageapiv1.Registration) { r.SourceRefRaw = r.TargetRefRaw }},
		"automatic":       {change: func(r *storageapiv1.Registration) { r.Automatic = true }},
	} {
		for _, call := range regCalls() {
			base, credential, token, want := "https://git.example", regCredential, static("mgt_xQ"), ErrRegistrationRequest
			if tt.base != "" {
				base = tt.base
			}
			if tt.credential != "" {
				credential = tt.credential
			}
			if tt.token != nil {
				token = tt.token
			}
			if tt.want != nil {
				want = tt.want
			}
			reg := call.want
			if tt.change != nil {
				tt.change(&reg)
			}
			err := call.send(t.Context(), New(base, token, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				t.Errorf("%s, %s: request sent", call.name, name)
				return nil, errors.New("sent")
			})}), credential, reg)
			checkRegFailure(t, err, false)
			if !errors.Is(err, want) {
				t.Errorf("%s, %s: err %v, want %v", call.name, name, err, want)
			}
		}
	}

	c := New("https://git.example", static("mgt_xQ"), nil)
	for name, err := range map[string]error{
		"open as a later version": c.RegisterPullRequest(t.Context(), "acme", "app", regCredential, regVersion()),
		"first as a later one":    c.RegisterVersion(t.Context(), "acme", "app", regCredential, regOpened()),
		"open as automatic":       c.RegisterPullRequest(t.Context(), "acme", "app", regCredential, regAutomatic(regOpened())),
		"automatic":               c.RegisterVersion(t.Context(), "acme", "app", regCredential, regAutomatic(regVersion())),
		"first as automatic":      c.GetRegistration(t.Context(), "acme", "app", regCredential, regAutomatic(regOpened())),
	} {
		if !errors.Is(err, ErrRegistrationRequest) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("%s: err %v, want ErrRegistrationRequest", name, err)
		}
	}
	for _, call := range regCalls() {
		if err := call.send(t.Context(), New("https://git.example", static("mgt_xQ"), nil), "", call.want); !errors.Is(err, ErrRegistrationRequest) {
			t.Errorf("%s, empty credential: err %v", call.name, err)
		}
	}
	if err := c.GetRegistration(t.Context(), "acme", "..", regCredential, regVersion()); !errors.Is(err, ErrName) {
		t.Errorf("name: err %v, want ErrName", err)
	}
	if err := c.RegisterVersion(t.Context(), "acme", "..", regCredential, regVersion()); !errors.Is(err, ErrName) {
		t.Errorf("name: err %v, want ErrName", err)
	}
}

// The body has the session, the account of the author and the fields of the route
// that takes a token, and the headers have both secrets of the forge.
func TestSessionRegistrationRequests(t *testing.T) {
	commits := `"merge_base":"` + strings.Repeat("c", 40) + `","org":"acme","pull_request_id":"` + regPull + `","repo":"app","repository_id":"` + activeRepo +
		`","source_oid":"` + strings.Repeat("a", 40) + `",`
	want := map[string]struct{ path, body string }{
		"session open": {"/-/sessions/register-pull-request", `{"account_id":"` + activeA + `","digest":"` + regDigest + `","id":"` + regSession + `","marker":"` + regMark + `",` + commits +
			`"source_ref_raw":"cmVmcy9oZWFkcy9jYWbp","target_oid":"` + strings.Repeat("b", 40) + `","target_ref_raw":"cmVmcy9oZWFkcy9tYWlu","version_id":"` + regFirst + `"}`},
		"session version": {"/-/sessions/register-version", `{"account_id":"` + activeB + `","digest":"` + regDigest + `","id":"` + regSession + `","marker":"` + regMark + `",` + commits +
			`"target_oid":"` + strings.Repeat("b", 40) + `","version_id":"` + regLater + `"}`},
	}
	for _, call := range regSessionCalls() {
		c, reqs := serveActive(t, http.StatusOK, regJSON(t, call.want))
		if err := call.send(t.Context(), c, regCredential, call.want); err != nil {
			t.Errorf("%s: %v", call.name, err)
		}
		if len(*reqs) != 1 {
			t.Fatalf("%s: %d requests, want 1", call.name, len(*reqs))
		}
		r := (*reqs)[0]
		var body map[string]string
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(body, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		if w := want[call.name]; r.Method != http.MethodPost || r.URL.RequestURI() != w.path || string(got) != w.body {
			t.Errorf("%s: %s %s %s, want %+v", call.name, r.Method, r.URL.RequestURI(), got, w)
		}
		if !slices.Equal(r.Header.Values("Authorization"), []string{"Bearer " + activeSecret}) || !slices.Equal(r.Header.Values("Margit-Forge-Client"), []string{regCredential}) {
			t.Errorf("%s: header %v", call.name, r.Header)
		}
	}
}

// The forge credential stays out of the other calls of the same Sessions.
func TestSessionRegistrationCredentialStays(t *testing.T) {
	var got [][]string
	s := NewSessions("https://git.example", activeSecret, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		got = append(got, r.Header.Values("Margit-Forge-Client"))
		return nil, errors.New("down")
	})})
	_ = s.RegisterVersion(t.Context(), SessionRegistration{ID: regSession, Digest: regDigest, Org: "acme", Repo: "app", Credential: regCredential}, regVersion())
	_, _ = s.Token(t.Context(), regSession, regDigest)
	if len(got) != 2 || !slices.Equal(got[0], []string{regCredential}) || len(got[1]) != 0 {
		t.Errorf("forge credentials sent: %v, want one on the first request only", got)
	}
}

// Nothing is sent for what storage would refuse for its form, so the outcome is
// known.
func TestSessionRegistrationNotSent(t *testing.T) {
	type input struct {
		base, secret string
		by           SessionRegistration
		reg          storageapiv1.Registration
		later        bool
	}
	for name, tt := range map[string]struct {
		change func(*input)
		want   error
	}{
		"plain HTTP":            {func(in *input) { in.base = "http://git.example" }, ErrRegistrationRequest},
		"path":                  {func(in *input) { in.base = "https://git.example/sub" }, ErrRegistrationRequest},
		"no secret":             {func(in *input) { in.secret = "" }, ErrRegistrationRequest},
		"short secret":          {func(in *input) { in.secret = activeSecret[1:] }, ErrRegistrationRequest},
		"secret newline":        {func(in *input) { in.secret += "\n" }, ErrRegistrationRequest},
		"no session":            {func(in *input) { in.by.ID = "" }, ErrRegistrationRequest},
		"session form":          {func(in *input) { in.by.ID = strings.ToLower(regSession) }, ErrRegistrationRequest},
		"no digest":             {func(in *input) { in.by.Digest = "" }, ErrRegistrationRequest},
		"digest padding":        {func(in *input) { in.by.Digest += "=" }, ErrRegistrationRequest},
		"no credential":         {func(in *input) { in.by.Credential = "" }, ErrRegistrationRequest},
		"secret alone":          {func(in *input) { in.by.Credential = activeSecret }, ErrRegistrationRequest},
		"no organization":       {func(in *input) { in.by.Org = "" }, ErrName},
		"repository":            {func(in *input) { in.by.Repo = "a/b" }, ErrName},
		"no author":             {func(in *input) { in.reg.AuthorAccountId = "" }, ErrRegistrationRequest},
		"zero merge base":       {func(in *input) { in.reg.MergeBase = strings.Repeat("0", 40) }, ErrRegistrationRequest},
		"automatic":             {func(in *input) { in.reg = regAutomatic(in.reg) }, ErrRegistrationRequest},
		"automatic by a person": {func(in *input) { in.reg.Automatic = true }, ErrRegistrationRequest},
		"the other method": {func(in *input) {
			if in.reg = regOpened(); !in.later {
				in.reg = regVersion()
			}
		}, ErrRegistrationRequest},
	} {
		for _, later := range []bool{false, true} {
			in := input{"https://git.example", activeSecret, SessionRegistration{ID: regSession, Digest: regDigest, Org: "acme", Repo: "app", Credential: regCredential}, regOpened(), later}
			if later {
				in.reg = regVersion()
			}
			tt.change(&in)
			s := NewSessions(in.base, in.secret, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				t.Errorf("%s, later %t: request sent", name, later)
				return nil, errors.New("sent")
			})})
			send := s.RegisterPullRequest
			if later {
				send = s.RegisterVersion
			}
			err := send(t.Context(), in.by, in.reg)
			checkRegFailure(t, err, false)
			if !errors.Is(err, tt.want) {
				t.Errorf("%s, later %t: err %v, want %v", name, later, err, tt.want)
			}
		}
	}
}

// A token of exactly the largest size that storage accepts is sent.
func TestRegistrationLongestToken(t *testing.T) {
	tok := "mgt_" + strings.Repeat("a", 4092)
	for _, call := range regCalls() {
		c, reqs := serveActive(t, http.StatusOK, regJSON(t, call.want))
		c.token = static(tok)
		if err := call.send(t.Context(), c, regCredential, call.want); err != nil {
			t.Errorf("%s: %v", call.name, err)
		}
		if len(*reqs) != 1 || (*reqs)[0].Header.Get("Authorization") != "Bearer "+tok {
			t.Errorf("%s: want one request with the whole token", call.name)
		}
	}
}

// The token source runs after the check of the values. If it changes the caller's
// slices, the request and the expected answer keep the original refs.
func TestRegistrationRefsCopied(t *testing.T) {
	for _, call := range regCalls() {
		original := regJSON(t, call.want)
		for _, stale := range []bool{false, true} {
			want := call.want
			want.SourceRefRaw, want.TargetRefRaw = slices.Clone(want.SourceRefRaw), slices.Clone(want.TargetRefRaw)
			token := func(context.Context) (string, error) {
				copy(want.SourceRefRaw, "refs/heads/xxx")
				copy(want.TargetRefRaw, "refs/heads/yyy")
				return "mgt_xQ", nil
			}
			var sent string
			c := New("https://git.example", token, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					b, _ := io.ReadAll(r.Body)
					sent = string(b)
				}
				answer := original
				if stale {
					answer = regJSON(t, want)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
			})})
			err := call.send(t.Context(), c, regCredential, want)
			if !stale && err != nil || stale && !errors.Is(err, ErrRegistrationMismatch) {
				t.Errorf("%s, answer with the changed refs %t: err %v", call.name, stale, err)
			}
			if call.name == "open" && (!strings.Contains(sent, `"source_ref_raw":"cmVmcy9oZWFkcy9jYWbp"`) || !strings.Contains(sent, `"target_ref_raw":"cmVmcy9oZWFkcy9tYWlu"`)) {
				t.Errorf("sent %s, want the original refs", sent)
			}
		}
	}
}

// An oversized value is refused before it is copied, also into the path, and
// before the token source runs.
func TestRegistrationLongValues(t *testing.T) {
	const size = 64 << 20
	long := strings.Repeat("a", size)
	ref := []byte("refs/heads/" + long)
	c := New("https://git.example", func(context.Context) (string, error) {
		t.Error("the token source ran")
		return "mgt_xQ", nil
	}, &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("request sent")
		return nil, errors.New("sent")
	})})
	for name, change := range map[string]func(*storageapiv1.Registration){
		"source ref":   func(r *storageapiv1.Registration) { r.SourceRefRaw = ref },
		"target ref":   func(r *storageapiv1.Registration) { r.TargetRefRaw = ref },
		"pull request": func(r *storageapiv1.Registration) { r.PullRequestId = long },
		"version":      func(r *storageapiv1.Registration) { r.VersionId = long },
	} {
		for _, call := range regAllCalls() {
			want := call.want
			change(&want)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			err := call.send(t.Context(), c, regCredential, want)
			runtime.ReadMemStats(&after)
			if !errors.Is(err, ErrRegistrationRequest) {
				t.Errorf("%s, %s: err %v, want ErrRegistrationRequest", call.name, name, err)
			}
			if n := after.TotalAlloc - before.TotalAlloc; n >= size {
				t.Errorf("%s, %s: allocated %d bytes for a value of %d", call.name, name, n, size)
			}
		}
	}
}

// A custom transport can return a status of 0, which no code belongs to.
func TestRegistrationUnlistedCode(t *testing.T) {
	for _, call := range regAllCalls() {
		c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{Header: http.Header{}, Body: io.NopCloser(strings.NewReader(regError("mgt_xQ")))}, nil
		})})
		err := call.send(t.Context(), c, regCredential, call.want)
		checkRegFailure(t, err, call.write)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != 0 || e.Code != "" {
			t.Errorf("%s: got %+v, want status 0 without a code", call.name, e)
		}
	}
}

// Only the codes of Spec 13 section 4.5.1, each with its own status and in a whole
// error body, prove that a request registered nothing.
func TestRegisterOutcomes(t *testing.T) {
	type answer struct {
		name, body, code string
		status           int
		proof            []string // The calls for which the answer is proof.
	}
	both := []string{"open", "version"}
	refused := regError(CodeRegistrationRefused)
	answers := []answer{
		{"refused", refused, CodeRegistrationRefused, 409, both},
		{"mismatch", regError(CodeRegistrationMismatch), CodeRegistrationMismatch, 409, both},
		{"conflict", regError(CodeRegistrationConflict), CodeRegistrationConflict, 409, both},
		{"too large", regError(CodeManifestTooLarge), CodeManifestTooLarge, 409, both},
		{"not registered", regError(CodeNotRegistered), CodeNotRegistered, 404, []string{"version"}},
		{"unknown", regError(CodeOutcomeUnknown), CodeOutcomeUnknown, 503, nil},
		{"forge refused", regError(CodeInvalidForgeClient), CodeInvalidForgeClient, 403, nil},
		{"write denied", regError(CodeWriteDenied), CodeWriteDenied, 403, nil},

		// A proxy changed the status or the body.
		{"codeless 409", `{"message":"m","request_id":"` + activeB + `"}`, "", 409, nil},
		{"empty 409", "", "", 409, nil},
		{"HTML 409", "<html>mgt_xQ</html>", "", 409, nil},
		{"unlisted code", regError("mgt_xQ"), "", 409, nil},
		{"null code", `{"code":null,"message":"m","request_id":"` + activeB + `"}`, "", 409, nil},
		{"503 as 409", regError(CodeOutcomeUnknown), "", 409, nil},
		{"404 as 409", regError(CodeNotRegistered), "", 409, nil},
		{"409 as 404", refused, "", 404, nil},
		{"409 as 503", refused, "", 503, nil},
		{"cut off", refused[:len(refused)-1], "", 409, nil},
		{"data after", refused + "{}", "", 409, nil},
		{"no request ID", `{"code":"registration_refused","message":"m"}`, "", 409, nil},
		{"no message", `{"code":"registration_refused","request_id":"` + activeB + `"}`, "", 409, nil},
		{"repeated code", strings.Replace(refused, "{", `{"code":"outcome_unknown",`, 1), "", 409, nil},
		{"over the limit", strings.Repeat(" ", errorBodyLimit) + refused, "", 409, nil},
	}
	statuses := []int{201, 202, 204, 302, 307, 400, 401, 403, 404, 408, 413, 415, 422, 429, 500, 502, 503, 504}
	answers = slices.Grow(answers, len(statuses))
	for _, status := range statuses {
		answers = append(answers, answer{fmt.Sprintf("codeless %d", status), `{"message":"m","request_id":"` + activeB + `"}`, "", status, nil})
	}
	for _, call := range regAllCalls() {
		if !call.write {
			continue
		}
		for _, a := range answers {
			code := a.code
			if code == CodeWriteDenied && !strings.HasPrefix(call.name, "session ") {
				code = "" // Only the session routes send it.
			}
			t.Run(call.name+" "+a.name, func(t *testing.T) {
				c, reqs := serveActive(t, a.status, a.body)
				err := call.send(t.Context(), c, regCredential, call.want)
				checkRegFailure(t, err, !slices.Contains(a.proof, strings.TrimPrefix(call.name, "session ")))
				e, ok := errors.AsType[*Error](err)
				if !ok || e.StatusCode != a.status || e.Code != code || e.Message != http.StatusText(a.status) {
					t.Errorf("got %+v, want status %d with code %q", e, a.status, code)
				}
				if a.code != "" && e.RequestID != activeB {
					t.Errorf("request ID %q", e.RequestID)
				}
				if len(*reqs) != 1 {
					t.Errorf("%d requests, want 1", len(*reqs))
				}
			})
		}
	}
}

// A 200 counts only with every value that the caller expects.
func TestRegistrationExactMatch(t *testing.T) {
	const other = "01JF000000000000000000000Z"
	malformed := map[string]func(*storageapiv1.Registration){
		"repository":     func(r *storageapiv1.Registration) { r.RepositoryId = other },
		"marker":         func(r *storageapiv1.Registration) { r.Marker = "restored-" + other },
		"pull request":   func(r *storageapiv1.Registration) { r.PullRequestId = other },
		"version":        func(r *storageapiv1.Registration) { r.VersionId = other },
		"no opener":      func(r *storageapiv1.Registration) { r.OpenerAccountId = "" },
		"no merge base":  func(r *storageapiv1.Registration) { r.MergeBase = "" },
		"no source name": func(r *storageapiv1.Registration) { r.SourceRefRaw = nil },
		"no author":      func(r *storageapiv1.Registration) { r.AuthorAccountId, r.AuthorSubject = "", "" },

		// No server sends this, because an automatic version has no author.
		"automatic, author":  func(r *storageapiv1.Registration) { r.Automatic = true },
		"automatic, account": func(r *storageapiv1.Registration) { r.Automatic, r.AuthorSubject = true, "" },
		"automatic, subject": func(r *storageapiv1.Registration) { r.Automatic, r.AuthorAccountId = true, "" },
		"automatic, first": func(r *storageapiv1.Registration) {
			*r = regAutomatic(*r)
			r.FirstVersionId = r.VersionId
		},
	}
	mismatched := map[string]func(*storageapiv1.Registration){
		"first version":  func(r *storageapiv1.Registration) { r.FirstVersionId = other },
		"opener account": func(r *storageapiv1.Registration) { r.OpenerAccountId = other },
		"opener subject": func(r *storageapiv1.Registration) { r.OpenerSubject = regBob },
		"author account": func(r *storageapiv1.Registration) { r.AuthorAccountId = other },
		"author subject": func(r *storageapiv1.Registration) { r.AuthorSubject = regBob + "2" },
		"automatic": func(r *storageapiv1.Registration) {
			*r = regAutomatic(*r)
			if r.FirstVersionId == r.VersionId {
				r.FirstVersionId = other
			}
		},
		// The same text as the expected branch.
		"source ref":    func(r *storageapiv1.Registration) { r.SourceRefRaw = []byte("refs/heads/caf\xe8") },
		"target ref":    func(r *storageapiv1.Registration) { r.TargetRefRaw = []byte("refs/heads/dev") },
		"source commit": func(r *storageapiv1.Registration) { r.SourceOid = strings.Repeat("d", 40) },
		"target commit": func(r *storageapiv1.Registration) { r.TargetOid = strings.Repeat("d", 40) },
		"merge base":    func(r *storageapiv1.Registration) { r.MergeBase = strings.Repeat("d", 40) },
	}
	for _, call := range regAllCalls() {
		check := func(name, body string, want error) {
			t.Helper()
			c, _ := serveActive(t, http.StatusOK, body)
			err := call.send(t.Context(), c, regCredential, call.want)
			checkRegFailure(t, err, call.write)
			if !errors.Is(err, want) {
				t.Errorf("%s, %s: err %v, want %v", call.name, name, err, want)
			}
		}
		for name, change := range malformed {
			r := call.want
			change(&r)
			check(name, regJSON(t, r), errRegistrationResponse)
		}
		for name, change := range mismatched {
			r := call.want
			change(&r)
			check(name, regJSON(t, r), ErrRegistrationMismatch)
		}
		whole := regJSON(t, call.want)
		if strings.Contains(whole, "automatic") {
			t.Errorf("%s: a person's version has the field automatic: %s", call.name, whole)
		}

		// An explicit false says the same as an answer without the field.
		c, _ := serveActive(t, http.StatusOK, strings.Replace(whole, "{", `{"automatic":false,`, 1))
		if err := call.send(t.Context(), c, regCredential, call.want); err != nil {
			t.Errorf("%s, automatic false: %v", call.name, err)
		}
		check("automatic null", strings.Replace(whole, "{", `{"automatic":null,`, 1), errRegistrationResponse)
		check("null", "null", errRegistrationResponse)
		check("no body", "", errRegistrationResponse)
		check("data after", whole+"{}", errRegistrationResponse)
		check("repeated field", strings.Replace(whole, "{", `{"marker":"`+regMark+`",`, 1), errRegistrationResponse)
		check("over the limit", strings.Repeat(" ", errorBodyLimit)+whole, errRegistrationResponse)
	}
}

// A lookup of an automatic version takes only an automatic one with the same values,
// and never a person's version with the same commits.
func TestGetRegistrationAutomatic(t *testing.T) {
	want := regAutomatic(regVersion())
	moved, authored := want, regVersion()
	moved.SourceOid = strings.Repeat("d", 40)
	authored.Automatic = true
	for name, tt := range map[string]struct {
		answer storageapiv1.Registration
		err    error
	}{
		"same":         {want, nil},
		"person's":     {regVersion(), ErrRegistrationMismatch},
		"other commit": {moved, ErrRegistrationMismatch},
		"with author":  {authored, errRegistrationResponse},
	} {
		c, _ := serveActive(t, http.StatusOK, regJSON(t, tt.answer))
		if err := c.GetRegistration(t.Context(), "acme", "app", regCredential, want); !errors.Is(err, tt.err) {
			t.Errorf("%s: err %v, want %v", name, err, tt.err)
		}
	}
}

// An automatic version has an empty author. An answer that lacks a field, or has null
// for it, is malformed whichever kind of version the caller expects.
func TestGetRegistrationAutomaticFields(t *testing.T) {
	whole := regJSON(t, regAutomatic(regVersion()))
	for _, field := range []string{`"author_account_id":""`, `"author_subject":""`, `"automatic":true`} {
		if strings.Count(whole, field+",") != 1 {
			t.Fatalf("%s isn't once in %s", field, whole)
		}
		name, _, _ := strings.Cut(field, ":")
		for _, value := range []string{"", name + ":null,", name + ":0,"} {
			body := strings.Replace(whole, field+",", value, 1)
			for _, want := range []storageapiv1.Registration{regAutomatic(regVersion()), regVersion()} {
				c, _ := serveActive(t, http.StatusOK, body)
				err := c.GetRegistration(t.Context(), "acme", "app", regCredential, want)
				if !errors.Is(err, errRegistrationResponse) {
					t.Errorf("%s as %q, want automatic %t: err %v, want errRegistrationResponse", name, value, want.Automatic, err)
				}
			}
		}
	}
}

// A lookup has a Code only for an answer that storage sends as such.
func TestGetRegistrationErrors(t *testing.T) {
	for _, tt := range []struct {
		name, body, code string
		status           int
	}{
		{"absent", regError(CodeNotRegistered), CodeNotRegistered, 404},
		{"forge refused", regError(CodeInvalidForgeClient), CodeInvalidForgeClient, 403},
		{"write denied", regError(CodeWriteDenied), "", 403},
		{"missing repository", `{"message":"m","request_id":"` + activeB + `"}`, "", 404},
		{"older pod", "404 page not found", "", 404},
		{"absent with another status", regError(CodeNotRegistered), "", 502},
		{"other marker", `{"message":"m","request_id":"` + activeB + `"}`, "", 409},
		{"redirect", "", "", 307},
		{"other success", regJSON(t, regVersion()), "", 203},
	} {
		c, reqs := serveActive(t, tt.status, tt.body)
		err := c.GetRegistration(t.Context(), "acme", "app", regCredential, regVersion())
		checkRegFailure(t, err, false)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != tt.status || e.Code != tt.code {
			t.Errorf("%s: err %v (%+v), want status %d with code %q", tt.name, err, e, tt.status, tt.code)
		}
		if len(*reqs) != 1 {
			t.Errorf("%s: %d requests, want 1", tt.name, len(*reqs))
		}
	}
}

// A reply that is lost before or inside the body proves nothing, whatever its
// status, and the error keeps only whether the call ended early.
func TestRegistrationLostReply(t *testing.T) {
	echo := errors.New("mgt_xQ " + activeSecret)
	canceled, cancel := context.WithCancelCause(t.Context())
	cancel(echo)
	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
		want error // nil means no cause.
	}{
		{"other", t.Context(), echo, nil},
		{"cut off", t.Context(), io.ErrUnexpectedEOF, nil},
		{"reset", t.Context(), &net.OpError{Op: "read", Net: "tcp", Err: echo}, nil},
		{"certificate", t.Context(), &tls.CertificateVerificationError{Err: echo}, nil},
		{"connection deadline", t.Context(), &net.OpError{Op: "read", Net: "tcp", Err: fmt.Errorf("%w: %w", echo, context.DeadlineExceeded)}, context.DeadlineExceeded},
		{"deadline", t.Context(), fmt.Errorf("%w: %w", echo, context.DeadlineExceeded), context.DeadlineExceeded},
		{"canceled with a cause", canceled, echo, context.Canceled},
	} {
		for _, call := range regAllCalls() {
			for _, status := range []int{0, 200, 404, 409} {
				n := 0
				c := New("https://git.example", static("mgt_xQ"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
					n++
					if status == 0 {
						return nil, tt.err
					}
					return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(iotest.ErrReader(tt.err))}, nil
				})})
				err := call.send(tt.ctx, c, regCredential, call.want)
				checkRegFailure(t, err, call.write)
				if errors.Is(err, tt.err) {
					t.Errorf("%s, %s, %d: err wraps the transport's error", call.name, tt.name, status)
				}
				if tt.want != nil && !errors.Is(err, tt.want) {
					t.Errorf("%s, %s, %d: err %v, want %v", call.name, tt.name, status, err, tt.want)
				}
				if e, ok := errors.AsType[*Error](err); ok != (status != 0) || ok && (e.StatusCode != status || e.Code != "") {
					t.Errorf("%s, %s, %d: got %+v", call.name, tt.name, status, e)
				}
				if n != 1 {
					t.Errorf("%s, %s, %d: %d requests, want 1", call.name, tt.name, status, n)
				}
			}
		}
	}
}

func TestRegistrationTimeout(t *testing.T) {
	for _, call := range regAllCalls() {
		c := New("https://git.example", static("mgt_xQ"), &http.Client{
			Timeout: time.Millisecond,
			Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}),
		})
		err := call.send(t.Context(), c, regCredential, call.want)
		checkRegFailure(t, err, call.write)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: err %v, want a deadline", call.name, err)
		}
	}
}

// http.Client quotes a malformed Location in its error and drops the status.
func TestRegistrationMalformedLocation(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://%zz/"+r.Header.Get("Authorization")+"/"+r.Header.Get("Margit-Forge-Client"))
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	for _, call := range regAllCalls() {
		err := call.send(t.Context(), New(srv.URL, static("mgt_xQ"), srv.Client()), regCredential, call.want)
		checkRegFailure(t, err, call.write)
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusTemporaryRedirect {
			t.Errorf("%s: err %v, want the status", call.name, err)
		}
	}
}

// http.Transport would send a POST again after REFUSED_STREAM, although an
// intermediary can have passed the first request on.
func TestRegisterNoHTTP2Replay(t *testing.T) {
	for _, call := range regAllCalls() {
		if !call.write {
			continue
		}
		c, n := refuseHTTP2(t, []byte{0, 0, 4, 3, 0, 0, 0, 0, 1, 0, 0, 0, 7})
		checkRegFailure(t, call.send(t.Context(), c, regCredential, call.want), true)
		if n.Load() != 1 {
			t.Errorf("%s: %d requests, want 1", call.name, n.Load())
		}
	}
}

// FuzzRegistrationError checks that a code is reported only with its own status,
// in a body that has a message and a request ID.
func FuzzRegistrationError(f *testing.F) {
	for code, status := range registrationStatus {
		f.Add(status, []byte(regError(code)))
		f.Add(http.StatusConflict, []byte(regError(code)))
	}
	f.Add(0, []byte(regError("unlisted")))
	f.Add(http.StatusConflict, []byte(`{"message":"m","request_id":"`+activeB+`"}`))
	f.Add(http.StatusConflict, []byte("<html>"))
	f.Fuzz(func(t *testing.T, status int, b []byte) {
		e := registrationError("/-/sessions/register-version", status, http.Header{}, b)
		if e.StatusCode != status || e.Message != http.StatusText(status) {
			t.Fatalf("got %+v for status %d", e, status)
		}
		var body storageapiv1.Error
		whole := json.Unmarshal(b, &body) == nil && body.Message != "" && ulidForm.MatchString(body.RequestId)
		want, listed := registrationStatus[e.Code]
		if e.Code != "" && (!whole || body.Code == nil || *body.Code != e.Code || !listed || want != status) {
			t.Fatalf("code %q for status %d and body %q", e.Code, status, b)
		}
		if e.RequestID != "" && (!whole || e.RequestID != body.RequestId) {
			t.Fatalf("request ID %q for body %q", e.RequestID, b)
		}
		byToken := registrationError(regPath, status, http.Header{}, b)
		if e.Code == CodeWriteDenied {
			e.Code = ""
		}
		if *byToken != *e {
			t.Fatalf("got %+v from a token route, want %+v", byToken, e)
		}
	})
}

// FuzzMatchRegistration checks that an accepted answer has every expected value.
func FuzzMatchRegistration(f *testing.F) {
	want := regVersion()
	b, err := json.Marshal(want)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add([]byte("null"))
	f.Add([]byte(`{"repository_id":"` + activeRepo + `"}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		if matchRegistration(b, &want) != nil {
			return
		}
		var got storageapiv1.Registration
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		got.SourceRef, got.TargetRef = want.SourceRef, want.TargetRef
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Fatalf("accepted %+v", got)
		}
	})
}
