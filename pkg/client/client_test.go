package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

func static(tok string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return tok, nil }
}

// recorder is one request as the server saw it.
type recorder struct {
	method, path, auth, agent, ctype, body string
}

func serve(t *testing.T, status int, resp string, hdr http.Header) (*Client, *recorder, *atomic.Int32) {
	t.Helper()
	rec := &recorder{}
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		b, _ := io.ReadAll(r.Body)
		*rec = recorder{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("User-Agent"), r.Header.Get("Content-Type"), string(b)}
		for k, vs := range hdr {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", static("mgt_x"), srv.Client()), rec, &n
}

func ptr[T any](v T) *T { return &v }

func TestMethods(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name, method, path, body, resp string
		call                           func(*Client) (any, error)
		want                           any
	}{
		{
			name: "Caller", method: "GET", path: "/-/api/v1/caller",
			resp: `{"kind":"human","subject":"oidc-0123456789abcdef0123456789abcdef:alice","account_id":"01J"}`,
			call: func(c *Client) (any, error) { return c.Caller(ctx) },
			want: &storageapiv1.Caller{Kind: "human", Subject: "oidc-0123456789abcdef0123456789abcdef:alice", AccountId: ptr("01J")},
		},
		{
			name: "Caller without an account", method: "GET", path: "/-/api/v1/caller",
			resp: `{"kind":"service","subject":"serviceaccount:ci","account_id":null}`,
			call: func(c *Client) (any, error) { return c.Caller(ctx) },
			want: &storageapiv1.Caller{Kind: "service", Subject: "serviceaccount:ci"},
		},
		{
			name: "VerifiedCaller", method: "GET", path: "/-/api/v1/caller",
			resp: `{"kind":"human","subject":"oidc-0123456789abcdef0123456789abcdef:alice","account_id":"01JF0000000000000000000000"}`,
			call: func(c *Client) (any, error) { return c.VerifiedCaller(ctx) },
			want: &storageapiv1.Caller{Kind: "human", Subject: "oidc-0123456789abcdef0123456789abcdef:alice", AccountId: ptr("01JF0000000000000000000000")},
		},
		{
			name: "VerifiedCaller without an account", method: "GET", path: "/-/api/v1/caller",
			resp: `{"kind":"service","subject":"serviceaccount:ci","account_id":null}`,
			call: func(c *Client) (any, error) { return c.VerifiedCaller(ctx) },
			want: &storageapiv1.Caller{Kind: "service", Subject: "serviceaccount:ci"},
		},
		{
			name: "CreateOrg", method: "POST", path: "/-/api/v1/orgs", body: `{"name":"acme"}`,
			resp: `{"id":"01J","name":"acme"}`,
			call: func(c *Client) (any, error) { return c.CreateOrg(ctx, "acme") },
			want: &storageapiv1.Organization{Id: "01J", Name: "acme"},
		},
		{
			name: "GetOrg", method: "GET", path: "/-/api/v1/orgs/acme",
			resp: `{"id":"01J","name":"acme"}`,
			call: func(c *Client) (any, error) { return c.GetOrg(ctx, "acme") },
			want: &storageapiv1.Organization{Id: "01J", Name: "acme"},
		},
		{
			name: "CreateRepo", method: "POST", path: "/-/api/v1/orgs/acme/repos", body: `{"default_branch":"refs/heads/dev","name":"app"}`,
			resp: `{"id":"01K","org":"acme","name":"app","visibility":"private","default_branch":"refs/heads/dev"}`,
			call: func(c *Client) (any, error) {
				return c.CreateRepo(ctx, "acme", storageapiv1.CreateRepositoryRequest{Name: "app", DefaultBranch: ptr("refs/heads/dev")})
			},
			want: &storageapiv1.Repository{Id: "01K", Org: "acme", Name: "app", Visibility: "private", DefaultBranch: "refs/heads/dev"},
		},
		{
			name: "GetRepo", method: "GET", path: "/-/api/v1/repos/acme/app",
			resp: `{"id":"01K","org":"acme","name":"app","visibility":"public","default_branch":"refs/heads/main"}`,
			call: func(c *Client) (any, error) { return c.GetRepo(ctx, "acme", "app") },
			want: &storageapiv1.Repository{Id: "01K", Org: "acme", Name: "app", Visibility: "public", DefaultBranch: "refs/heads/main"},
		},
		{
			name: "GetTree root", method: "GET", path: "/-/api/v1/repos/acme/app/tree",
			resp: `{"oid":"a1","entries":[],"truncated":false}`,
			call: func(c *Client) (any, error) { return c.GetTree(ctx, "acme", "app", "", "") },
			want: &storageapiv1.Tree{Oid: "a1", Entries: []storageapiv1.TreeEntry{}},
		},
		{
			name: "GetTree path", method: "GET",
			path: "/-/api/v1/repos/acme/app/tree/a%20b/%3Fc%23%2B%25%3A/%FF?ref=refs%2Fheads%2Fx%26y",
			resp: `{"oid":"a1","entries":[{"name":"f","name_raw":"Zg==","type":"blob","mode":"100644","oid":"b2","size":3}],"truncated":true}`,
			call: func(c *Client) (any, error) {
				return c.GetTree(ctx, "acme", "app", "refs/heads/x&y", "a b/?c#+%:/\xff")
			},
			want: &storageapiv1.Tree{Oid: "a1", Truncated: true, Entries: []storageapiv1.TreeEntry{
				{Name: "f", NameRaw: []byte("f"), Type: "blob", Mode: "100644", Oid: "b2", Size: 3},
			}},
		},
		{
			name: "ListAllRepos", method: "GET", path: "/-/api/v1/repos",
			resp: `{"repositories":[{"id":"01K","org":"acme","name":"app","visibility":"public","default_branch":"refs/heads/main"}],"incomplete":true}`,
			call: func(c *Client) (any, error) { return c.ListAllRepos(ctx) },
			want: &storageapiv1.HostRepositoryList{Incomplete: true, Repositories: []storageapiv1.Repository{
				{Id: "01K", Org: "acme", Name: "app", Visibility: "public", DefaultBranch: "refs/heads/main"},
			}},
		},
		{
			name: "ListPaths", method: "GET", path: "/-/api/v1/repos/acme/app/paths?ref=refs%2Fheads%2Fx%26y",
			resp: `{"paths_raw":["YS//"],"truncated":true}`,
			call: func(c *Client) (any, error) { return c.ListPaths(ctx, "acme", "app", "refs/heads/x&y") },
			want: &storageapiv1.PathList{PathsRaw: [][]byte{[]byte("a/\xff")}, Truncated: true},
		},
		{
			name: "GetLastCommits", method: "GET",
			path: "/-/api/v1/repos/acme/app/last-commits/a%20b/%FF?ref=refs%2Fheads%2Fx%26y",
			resp: `{"oid":"a1","entries":[{"name":"f","name_raw":"Zg==","commit_oid":"c3"}],"commits":[],"truncated":true}`,
			call: func(c *Client) (any, error) {
				return c.GetLastCommits(ctx, "acme", "app", "refs/heads/x&y", "a b/\xff")
			},
			want: &storageapiv1.LastCommits{Oid: "a1", Truncated: true, Commits: []storageapiv1.Commit{}, Entries: []storageapiv1.LastCommitEntry{
				{Name: "f", NameRaw: []byte("f"), CommitOid: "c3"},
			}},
		},
		{
			name: "GetBlobPreview", method: "GET",
			path: "/-/api/v1/repos/acme/app/blob/a%20b/%3Fc%23%2B%25%3A/%FF?ref=refs%2Fheads%2Fx%26y",
			resp: "hi\n",
			call: func(c *Client) (any, error) {
				return c.GetBlobPreview(ctx, "acme", "app", "refs/heads/x&y", "a b/?c#+%:/\xff")
			},
			want: &BlobPreview{Data: []byte("hi\n"), Size: 3},
		},
		{
			name: "ListCommits", method: "GET", path: "/-/api/v1/repos/acme/app/commits?limit=30",
			resp: `{"commits":[]}`,
			call: func(c *Client) (any, error) { return c.ListCommits(ctx, "acme", "app", CommitQuery{}) },
			want: &CommitPage{Commits: []storageapiv1.Commit{}},
		},
		{
			name: "ListCommits path", method: "GET",
			path: "/-/api/v1/repos/acme/app/commits?limit=30&path=a+b%2F%2A%26%FF&ref=refs%2Fheads%2Fx%26y",
			resp: `{"commits":[{"oid":"a1","parents":["b2"],"author":{"name":"A","email":"a@x","time":-1,"tz_offset":"+0200"},"committer":{"name":"C","email":"c@x","time":2,"tz_offset":"-0100"},"message":"m\n"}]}`,
			call: func(c *Client) (any, error) {
				return c.ListCommits(ctx, "acme", "app", CommitQuery{Ref: "refs/heads/x&y", Path: "a b/*&\xff"})
			},
			want: &CommitPage{Commits: []storageapiv1.Commit{{
				Oid:       "a1",
				Parents:   []string{"b2"},
				Message:   "m\n",
				Author:    storageapiv1.Signature{Name: "A", Email: "a@x", Time: -1, TzOffset: "+0200"},
				Committer: storageapiv1.Signature{Name: "C", Email: "c@x", Time: 2, TzOffset: "-0100"},
			}}},
		},
		{
			name: "ListCommits cursor", method: "GET", path: "/-/api/v1/repos/acme/app/commits?cursor=a%26b.30&limit=30&path=f",
			resp: `{"commits":[]}`,
			call: func(c *Client) (any, error) {
				return c.ListCommits(ctx, "acme", "app", CommitQuery{Ref: "refs/heads/main", Path: "f", Cursor: "a&b.30"})
			},
			want: &CommitPage{Commits: []storageapiv1.Commit{}},
		},
		{
			name: "GetCommit", method: "GET", path: "/-/api/v1/repos/acme/app/commits/a1?signatures=true",
			resp: `{"oid":"a1","parents":[],"author":{},"committer":{},"message":"m"}`,
			call: func(c *Client) (any, error) { return c.GetCommit(ctx, "acme", "app", "a1") },
			want: &storageapiv1.Commit{Oid: "a1", Parents: []string{}, Message: "m"},
		},
		{
			name: "GetCommit signed", method: "GET", path: "/-/api/v1/repos/acme/app/commits/a1?signatures=true",
			resp: `{"oid":"a1","parents":[],"author":{},"committer":{},"message":"m","signature":{"state":"unknown_key","fingerprint":"SHA256:x"}}`,
			call: func(c *Client) (any, error) { return c.GetCommit(ctx, "acme", "app", "a1") },
			want: &storageapiv1.Commit{Oid: "a1", Parents: []string{}, Message: "m", Signature: &storageapiv1.SignatureResult{State: "unknown_key", Fingerprint: ptr("SHA256:x")}},
		},
		{
			name: "ListBranches page", method: "GET",
			path: "/-/api/v1/repos/acme/app/branches?cursor=refs%2Fheads%2Fa%26%FF&limit=100&prefix=refs%2Fheads%2F",
			resp: `{"branches":[{"name":"refs/heads/b","name_raw":"cmVmcy9oZWFkcy9i","oid":"a1"}],"commits":[{"oid":"a1","parents":[],"author":{},"committer":{},"message":"m"}]}`,
			call: func(c *Client) (any, error) {
				return c.ListBranches(ctx, "acme", "app", RefQuery{Prefix: "refs/heads/", Cursor: "refs/heads/a&\xff"})
			},
			want: &BranchPage{
				Branches: []storageapiv1.Ref{{Name: "refs/heads/b", NameRaw: []byte("refs/heads/b"), Oid: "a1"}},
				Commits:  map[string]storageapiv1.Commit{"a1": {Oid: "a1", Parents: []string{}, Message: "m"}},
			},
		},
		{
			name: "ListTags page", method: "GET",
			path: "/-/api/v1/repos/acme/app/tags?cursor=refs%2Ftags%2Fa%26%FF&limit=100&prefix=refs%2Ftags%2F",
			resp: `{"tags":[{"name":"refs/tags/b","name_raw":"cmVmcy90YWdzL2I=","oid":"a1","target_oid":"c3","signature":{"state":"none"}}]}`,
			call: func(c *Client) (any, error) {
				return c.ListTags(ctx, "acme", "app", RefQuery{Prefix: "refs/tags/", Cursor: "refs/tags/a&\xff"})
			},
			want: &TagPage{Tags: []storageapiv1.Tag{{
				Name: "refs/tags/b", NameRaw: []byte("refs/tags/b"), Oid: "a1", TargetOid: ptr("c3"), Signature: storageapiv1.SignatureResult{State: "none"},
			}}},
		},
		{
			name: "ListRefs", method: "GET", path: "/-/api/v1/repos/acme/app/refs?limit=100",
			resp: `{"refs":[]}`,
			call: func(c *Client) (any, error) { return c.ListRefs(ctx, "acme", "app", RefQuery{}) },
			want: &RefPage{Refs: []storageapiv1.Ref{}},
		},
		{
			name: "ListRefs page", method: "GET",
			path: "/-/api/v1/repos/acme/app/refs?cursor=refs%2Ftags%2Fa%26%FF&limit=100&prefix=refs%2Ftags%2F",
			resp: `{"refs":[{"name":"refs/tags/b","name_raw":"cmVmcy90YWdzL2I=","oid":"a1"}]}`,
			call: func(c *Client) (any, error) {
				return c.ListRefs(ctx, "acme", "app", RefQuery{Prefix: "refs/tags/", Cursor: "refs/tags/a&\xff"})
			},
			want: &RefPage{Refs: []storageapiv1.Ref{{Name: "refs/tags/b", NameRaw: []byte("refs/tags/b"), Oid: "a1"}}},
		},
		{
			name: "UpdateRepo", method: "PATCH", path: "/-/api/v1/repos/acme/app", body: `{"visibility":"public"}`,
			resp: `{"id":"01K","org":"acme","name":"app","visibility":"public","default_branch":"refs/heads/main"}`,
			call: func(c *Client) (any, error) {
				return c.UpdateRepo(ctx, "acme", "app", storageapiv1.UpdateRepositoryRequest{Visibility: ptr("public")})
			},
			want: &storageapiv1.Repository{Id: "01K", Org: "acme", Name: "app", Visibility: "public", DefaultBranch: "refs/heads/main"},
		},
		{
			name: "IssueToken", method: "POST", path: "/-/api/v1/tokens", body: `{"name":"ci","scopes":["acme/*:read"],"ttl_seconds":3600}`,
			resp: `{"token":"mgt_y","id":"01L","expires":null}`,
			call: func(c *Client) (any, error) {
				return c.IssueToken(ctx, storageapiv1.IssueTokenRequest{Name: "ci", Scopes: []string{"acme/*:read"}, TtlSeconds: 3600})
			},
			want: &storageapiv1.IssuedToken{Token: "mgt_y", Id: "01L"},
		},
		{
			name: "Revoke", method: "POST", path: "/-/api/v1/revocations", body: `{"token_id":"01L"}`,
			resp: `{"token_id":"01L","subject":"","before":null}`,
			call: func(c *Client) (any, error) { return c.Revoke(ctx, storageapiv1.RevokeRequest{TokenId: ptr("01L")}) },
			want: &storageapiv1.Revocation{TokenId: "01L"},
		},
		{
			name: "Verify", method: "POST", path: "/-/api/v1/repos/acme/app/verify",
			resp: `{"seq":3,"entries":3,"checkpoints":0,"packs":1,"bytes":10,"problems":[{"key":"k","message":"m"}]}`,
			call: func(c *Client) (any, error) { return c.Verify(ctx, "acme", "app") },
			want: &storageapiv1.VerifyReport{Seq: 3, Entries: 3, Packs: 1, Bytes: 10, Problems: []storageapiv1.Problem{{Key: "k", Message: "m"}}},
		},
		{
			name: "VerifyGit", method: "POST", path: "/-/api/v1/repos/acme/app/verify?git=true",
			resp: `{"seq":3,"entries":3,"checkpoints":0,"packs":1,"bytes":10,"problems":[],"git_checked":true}`,
			call: func(c *Client) (any, error) { return c.VerifyGit(ctx, "acme", "app") },
			want: &storageapiv1.VerifyReport{Seq: 3, Entries: 3, Packs: 1, Bytes: 10, Problems: []storageapiv1.Problem{}, GitChecked: ptr(true)},
		},
		{
			name: "Usage", method: "GET", path: "/-/api/v1/repos/acme/app/usage",
			resp: `{"seq":3,"refs":1,"packs":1,"pack_bytes":7,"index_bytes":2,"pending_entries":3,"checkpointed":false,"unknown":1}`,
			call: func(c *Client) (any, error) { return c.Usage(ctx, "acme", "app") },
			want: &storageapiv1.Usage{Seq: 3, Refs: 1, Packs: 1, PackBytes: 7, IndexBytes: 2, PendingEntries: 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec, _ := serve(t, http.StatusOK, tt.resp, nil)
			got, err := tt.call(c)
			if err != nil {
				t.Fatal(err)
			}
			if rec.method != tt.method || rec.path != tt.path || rec.body != tt.body {
				t.Errorf("request %s %s %q, want %s %s %q", rec.method, rec.path, rec.body, tt.method, tt.path, tt.body)
			}
			if rec.auth != "Bearer mgt_x" || !strings.HasPrefix(rec.agent, "margit/") {
				t.Errorf("Authorization %q, User-Agent %q", rec.auth, rec.agent)
			}
			if (tt.body != "") != (rec.ctype == "application/json") {
				t.Errorf("Content-Type %q with body %q", rec.ctype, tt.body)
			}
			gb, _ := json.Marshal(got)
			wb, _ := json.Marshal(tt.want)
			if string(gb) != string(wb) {
				t.Errorf("got %s, want %s", gb, wb)
			}
		})
	}
}

func TestVerifiedCallerStatus(t *testing.T) {
	const valid = `{"kind":"human","subject":"oidc-0123456789abcdef0123456789abcdef:alice","account_id":"01JF0000000000000000000000"}`
	for _, status := range []int{201, 202, 203, 206, 302, 401, 404, 500} {
		c, _, _ := serve(t, status, valid, nil)
		got, err := c.VerifiedCaller(t.Context())
		var e *Error
		if got != nil || !errors.As(err, &e) || e.StatusCode != status {
			t.Errorf("status %d: %+v, err %v, want an *Error with that status", status, got, err)
		}
	}
}

func TestVerifiedCallerMalformed(t *testing.T) {
	for name, resp := range map[string]string{
		"empty object":            `{}`,
		"null":                    `null`,
		"no body":                 ``,
		"no kind":                 `{"subject":"private-sub","account_id":null}`,
		"empty kind":              `{"kind":"","subject":"private-sub","account_id":null}`,
		"kind form":               `{"kind":"Human ","subject":"private-sub","account_id":null}`,
		"kind type":               `{"kind":1,"subject":"private-sub","account_id":null}`,
		"no subject":              `{"kind":"human","account_id":"01JF0000000000000000000000"}`,
		"empty subject":           `{"kind":"human","subject":"","account_id":"01JF0000000000000000000000"}`,
		"null subject":            `{"kind":"human","subject":null,"account_id":"01JF0000000000000000000000"}`,
		"no account ID":           `{"kind":"human","subject":"private-sub"}`,
		"empty account ID":        `{"kind":"human","subject":"private-sub","account_id":""}`,
		"account ID form":         `{"kind":"human","subject":"private-sub","account_id":"private-id"}`,
		"account ID newline":      `{"kind":"human","subject":"private-sub","account_id":"01JF0000000000000000000000\n"}`,
		"account ID type":         `{"kind":"human","subject":"private-sub","account_id":7}`,
		"truncated trailing data": `{"kind":"human","subject":"private-sub","account_id":null}` + strings.Repeat(" ", callerLimit) + "{}",
		"over the limit":          strings.Repeat(" ", callerLimit) + `{"kind":"human","subject":"private-sub","account_id":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := serve(t, http.StatusOK, resp, nil)
			got, err := c.VerifiedCaller(t.Context())
			if err == nil || got != nil {
				t.Fatalf("got %+v, err %v, want an error", got, err)
			}
			if strings.Contains(err.Error(), "private-") {
				t.Errorf("the error identifies the caller: %v", err)
			}
		})
	}
}

func TestAnonymous(t *testing.T) {
	c, rec, _ := serve(t, http.StatusOK, `{"id":"01J","name":"acme"}`, nil)
	c.token = static("")
	if _, err := c.GetOrg(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
	if rec.auth != "" {
		t.Errorf("Authorization %q, want none", rec.auth)
	}
}

func TestTokenError(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, `{}`, nil)
	boom := errors.New("boom")
	c.token = func(context.Context) (string, error) { return "", boom }
	if _, err := c.GetOrg(context.Background(), "acme"); !errors.Is(err, boom) {
		t.Fatalf("err %v, want %v", err, boom)
	}
	if n.Load() != 0 {
		t.Error("request sent without a token")
	}
}

func TestErrorBody(t *testing.T) {
	tests := []struct {
		name, resp, msg, id, text string
		status                    int
	}{
		{"spec body", `{"message":"name taken","request_id":"01R"}`, "name taken", "01R", "name taken (request 01R)", 409},
		{"no request id", `{"message":"forbidden"}`, "forbidden", "", "forbidden", 403},
		{"not json", `<html>bad gateway</html>`, "502 Bad Gateway", "", "502 Bad Gateway", 502},
		{"empty message", `{"message":""}`, "500 Internal Server Error", "", "500 Internal Server Error", 500},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _, _ := serve(t, tt.status, tt.resp, nil)
			_, err := c.GetOrg(context.Background(), "acme")
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("err %v, want *Error", err)
			}
			if e.StatusCode != tt.status || e.Message != tt.msg || e.RequestID != tt.id || e.Error() != tt.text {
				t.Errorf("got %+v %q", e, e.Error())
			}
		})
	}
}

func TestDecodeError(t *testing.T) {
	c, _, _ := serve(t, http.StatusOK, `{"id":`, nil)
	_, err := c.GetOrg(context.Background(), "acme")
	var e *Error
	if err == nil || errors.As(err, &e) {
		t.Fatalf("err %v, want a decode error", err)
	}
}

func TestNames(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"", ".", "..", "acme/repos"} {
		c, _, n := serve(t, http.StatusOK, `{}`, nil)
		calls := map[string]func() error{
			"GetOrg":      func() error { _, err := c.GetOrg(ctx, name); return err },
			"CreateRepo":  func() error { _, err := c.CreateRepo(ctx, name, storageapiv1.CreateRepositoryRequest{}); return err },
			"ListRepos":   func() error { _, err := c.ListRepos(ctx, name); return err },
			"GetRepo org": func() error { _, err := c.GetRepo(ctx, name, "app"); return err },
			"GetRepo":     func() error { _, err := c.GetRepo(ctx, "acme", name); return err },
			"UpdateRepo": func() error {
				_, err := c.UpdateRepo(ctx, "acme", name, storageapiv1.UpdateRepositoryRequest{})
				return err
			},
			"Verify": func() error { _, err := c.Verify(ctx, "acme", name); return err },
			"Usage":  func() error { _, err := c.Usage(ctx, name, "app"); return err },
		}
		for call, f := range calls {
			if err := f(); !errors.Is(err, ErrName) {
				t.Errorf("%s(%q): err %v, want ErrName", call, name, err)
			}
		}
		if n.Load() != 0 {
			t.Errorf("name %q: %d requests sent", name, n.Load())
		}
	}
}

func TestTreePath(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, `{}`, nil)
	for _, path := range []string{"/", "/a", "a/", "a//b", ".", "a/../b", ".."} {
		if _, err := c.GetTree(context.Background(), "acme", "app", "", path); !errors.Is(err, ErrName) {
			t.Errorf("path %q: err %v, want ErrName", path, err)
		}
	}
	if _, err := c.GetTree(context.Background(), "..", "app", "", ""); !errors.Is(err, ErrName) {
		t.Errorf("org ..: err %v, want ErrName", err)
	}
	for _, path := range []string{"", "/a", "a/", "a//b", "a/../b"} {
		if _, err := c.GetBlobPreview(context.Background(), "acme", "app", "", path); !errors.Is(err, ErrName) {
			t.Errorf("blob path %q: err %v, want ErrName", path, err)
		}
	}
	for _, path := range []string{"/a", "a/", "a//b", "a/../b"} {
		if _, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{Path: path}); !errors.Is(err, ErrName) {
			t.Errorf("history path %q: err %v, want ErrName", path, err)
		}
	}
	if _, err := c.ListCommits(t.Context(), "acme", "..", CommitQuery{}); !errors.Is(err, ErrName) {
		t.Errorf("history of repository ..: err %v, want ErrName", err)
	}
	for _, name := range []string{"", "..", "a/b"} {
		if _, err := c.GetCommit(t.Context(), "acme", "app", name); !errors.Is(err, ErrName) {
			t.Errorf("commit %q: err %v, want ErrName", name, err)
		}
	}
	if _, err := c.GetCommit(t.Context(), "acme", "..", "a1"); !errors.Is(err, ErrName) {
		t.Errorf("commit in repository ..: err %v, want ErrName", err)
	}
	if n.Load() != 0 {
		t.Errorf("%d requests sent", n.Load())
	}
}

// countingBody yields size bytes, and counts what is read.
type countingBody struct {
	size, read int64
	closed     bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	n := min(int64(len(p)), b.size-b.read)
	if n == 0 {
		return 0, io.EOF
	}
	b.read += n
	return int(n), nil
}

func (b *countingBody) Close() error {
	b.closed = true
	return nil
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBlobPreviewLimit(t *testing.T) {
	const huge = 1 << 40
	tests := []struct {
		name                       string
		declared, size, read, want int64
		tooLarge                   bool
	}{
		{"declared at limit", PreviewLimit, PreviewLimit, PreviewLimit, PreviewLimit, false},
		{"declared over limit", PreviewLimit + 1, PreviewLimit + 1, 0, PreviewLimit + 1, true},
		{"undeclared at limit", -1, PreviewLimit, PreviewLimit, PreviewLimit, false},
		{"undeclared over limit", -1, PreviewLimit + 1, PreviewLimit + 1, -1, true},
		{"undeclared huge", -1, huge, PreviewLimit + 1, -1, true},
		{"declared too short", 3, huge, PreviewLimit + 1, -1, true},
		{"empty", 0, 0, 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &countingBody{size: tt.size}
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, ContentLength: tt.declared, Request: r}, nil
			})})
			got, err := c.GetBlobPreview(t.Context(), "acme", "app", "", "f")
			if err != nil {
				t.Fatal(err)
			}
			if got.Size != tt.want || got.TooLarge != tt.tooLarge {
				t.Errorf("size %d, too large %v, want %d, %v", got.Size, got.TooLarge, tt.want, tt.tooLarge)
			}
			if tt.tooLarge != (got.Data == nil) || (!tt.tooLarge && int64(len(got.Data)) != tt.size) {
				t.Errorf("%d bytes of data", len(got.Data))
			}
			if body.read != tt.read || !body.closed {
				t.Errorf("read %d bytes, closed %v, want %d bytes and closed", body.read, body.closed, tt.read)
			}
		})
	}
}

func TestBlobCommit(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for header, want := range map[string]string{oid: oid, "": "", "main": "", oid + "a": ""} {
		c, _, _ := serve(t, http.StatusOK, "abc", http.Header{"Margit-Commit-Oid": {header}})
		// A file that is too large to read has a commit as well.
		for _, limit := range []int64{2, 3} {
			got, err := c.GetBlobLimited(t.Context(), "acme", "app", "", "f", limit)
			if err != nil || got.Commit != want {
				t.Errorf("header %q, limit %d: %+v, err %v", header, limit, got, err)
			}
		}
	}
}

func TestGetBlobLimited(t *testing.T) {
	for limit, tooLarge := range map[int64]bool{2: true, 3: false, PreviewLimit + 1: false} {
		c, _, _ := serve(t, http.StatusOK, "abc", nil)
		got, err := c.GetBlobLimited(t.Context(), "acme", "app", "", "f", limit)
		if err != nil || got.TooLarge != tooLarge || got.Size != 3 {
			t.Errorf("limit %d: %+v, err %v", limit, got, err)
		}
	}
}

func TestBlobPreviewErrors(t *testing.T) {
	c, _, _ := serve(t, http.StatusNotFound, `{"message":"file not found"}`, nil)
	_, err := c.GetBlobPreview(t.Context(), "acme", "app", "", "f")
	var e *Error
	if !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		t.Errorf("err %v, want a 404 *Error", err)
	}

	c, _, _ = serve(t, http.StatusOK, "abc", http.Header{"Content-Length": {"10"}})
	if got, err := c.GetBlobPreview(t.Context(), "acme", "app", "", "f"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut off response: %+v, err %v, want ErrUnexpectedEOF", got, err)
	}
}

func TestCompare(t *testing.T) {
	base, head, other := strings.Repeat("a", 40), strings.Repeat("b1", 20), strings.Repeat("c", 40)
	tips := func(b, h string) string {
		return `{"base_oid":"` + b + `","head_oid":"` + h + `","merge_base":"` + base + `","ahead_by":1,"behind_by":0,"commits":[],"files":[],"truncated":true}`
	}
	for name, tt := range map[string]struct {
		base, head, query, resp string
		fails                   bool
	}{
		"full refs":      {base: "refs/heads/main", head: "refs/heads/x&y", query: "base=refs%2Fheads%2Fmain&head=refs%2Fheads%2Fx%26y", resp: tips(base, head)},
		"commit IDs":     {base: base, head: head, query: "base=" + base + "&head=" + head, resp: tips(base, head)},
		"default branch": {head: head, query: "base=&head=" + head, resp: tips(base, head)},

		"other base":      {base: base, head: head, resp: tips(other, head), fails: true},
		"other head":      {base: base, head: head, resp: tips(base, other), fails: true},
		"swapped":         {base: base, head: head, resp: tips(head, base), fails: true},
		"older server":    {base: base, head: head, resp: `{"merge_base":"` + base + `","ahead_by":0,"behind_by":0,"commits":[],"files":[],"truncated":false}`, fails: true},
		"no base":         {base: "refs/heads/main", head: "refs/heads/x", resp: `{"head_oid":"` + head + `"}`, fails: true},
		"no head":         {base: "refs/heads/main", head: "refs/heads/x", resp: `{"base_oid":"` + base + `"}`, fails: true},
		"null head":       {base: "refs/heads/main", head: "refs/heads/x", resp: `{"base_oid":"` + base + `","head_oid":null}`, fails: true},
		"short base":      {base: "refs/heads/main", head: "refs/heads/x", resp: tips(base[1:], head), fails: true},
		"upper case head": {base: "refs/heads/main", head: "refs/heads/x", resp: tips(base, strings.ToUpper(head)), fails: true},
		"newline in head": {base: "refs/heads/main", head: "refs/heads/x", resp: tips(base, head+`\n`), fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, _ := serve(t, http.StatusOK, tt.resp, nil)
			got, err := c.Compare(t.Context(), "acme", "app", tt.base, tt.head)
			if tt.fails {
				if err == nil || got != nil {
					t.Fatalf("got %+v, err %v, want an error", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := "/-/api/v1/repos/acme/app/compare?" + tt.query; rec.method != http.MethodGet || rec.path != want {
				t.Errorf("request %s %s, want GET %s", rec.method, rec.path, want)
			}
			if got.BaseOid != base || got.HeadOid != head || got.MergeBase != base || got.AheadBy != 1 || !got.Truncated {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// reviewBody is a comparison of oid with itself, with member as its last member.
func reviewBody(oid, member string) string {
	return `{"base_oid":"` + oid + `","head_oid":"` + oid + `","merge_base":"` + oid + `","ahead_by":0,"behind_by":0,"commits":[],"files":[],"truncated":false` + member + `}`
}

func TestCompareForRegistration(t *testing.T) {
	oid := strings.Repeat("a", 40)
	marker := "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	source, target, largest := uint64(7), uint64(3), uint64(math.MaxUint64)
	withSeqs := func(members string) string { return `{"marker":"` + marker + `"` + members + `}` }
	for review, want := range map[string]storageapiv1.ComparisonReview{
		`{"marker":null}`:                                     {},
		`{"marker":null,"other":"later"}`:                     {},
		`{"marker":null,"source_seq":null,"target_seq":null}`: {},

		withSeqs(``): {Marker: &marker}, // An older server.
		withSeqs(`,"source_seq":null,"target_seq":null`):              {Marker: &marker},
		withSeqs(`,"source_seq":7,"target_seq":3`):                    {Marker: &marker, SourceSeq: &source, TargetSeq: &target},
		withSeqs(`,"source_seq":7,"target_seq":null`):                 {Marker: &marker, SourceSeq: &source},
		withSeqs(`,"source_seq":null,"target_seq":3`):                 {Marker: &marker, TargetSeq: &target},
		withSeqs(`,"source_seq":7`):                                   {Marker: &marker, SourceSeq: &source},
		withSeqs(`,"target_seq":3`):                                   {Marker: &marker, TargetSeq: &target},
		withSeqs(`,"source_seq":18446744073709551615,"target_seq":3`): {Marker: &marker, SourceSeq: &largest, TargetSeq: &target},
	} {
		c, rec, _ := serve(t, http.StatusOK, reviewBody(oid, `,"review":`+review), nil)
		got, err := c.CompareForRegistration(t.Context(), "acme", "app", oid, oid)
		if err != nil {
			t.Fatalf("review %s: %v", review, err)
		}
		if got.Review == nil || !reflect.DeepEqual(*got.Review, want) || got.HeadOid != oid {
			t.Errorf("review %s: got %+v, want %+v", review, got.Review, want)
		}
		if want := "/-/api/v1/repos/acme/app/compare?base=" + oid + "&head=" + oid + "&review=true"; rec.path != want {
			t.Errorf("request %s, want %s", rec.path, want)
		}
	}
}

// None of these may look like a null marker, which means that review is off, or like an
// unknown seq. Compare doesn't ask for review, so it ignores one of any form.
func TestCompareForRegistrationRefusesReview(t *testing.T) {
	oid := strings.Repeat("a", 40)
	const id = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	reviews := []string{
		`{}`, `null`, `[]`, `"initial-` + id + `"`, `{"Marker":null}`, `{"other":1}`,
		`{"marker":1}`, `{"marker":{}}`, `{"marker":""}`, `{"marker":"initial-"}`, `{"marker":"` + id + `"}`, `{"marker":"restored-` + id + `"}`,
		`{"marker":"initial-8` + id[1:] + `"}`, `{"marker":"initial-` + strings.ToLower(id) + `"}`,
		`{"marker":"initial-` + id + `0"}`, `{"marker":"initial-` + id + `\n"}`,
	}
	members := make([]string, 1, len(reviews)+1) // The first has no review.
	for _, review := range reviews {
		members = append(members, `,"review":`+review)
	}
	for _, field := range []string{"source_seq", "target_seq"} {
		for _, seq := range []string{`0`, `-1`, `1.5`, `"7"`, `true`, `{}`, `[7]`, `18446744073709551616`} {
			members = append(members, `,"review":{"marker":"initial-`+id+`","`+field+`":`+seq+`}`)
		}
		members = append(members, `,"review":{"marker":null,"`+field+`":0}`)
	}
	for _, member := range members {
		c, _, _ := serve(t, http.StatusOK, reviewBody(oid, member), nil)
		if got, err := c.CompareForRegistration(t.Context(), "acme", "app", oid, oid); got != nil || !errors.Is(err, errReview) {
			t.Errorf("member %q: got %+v, err %v, want errReview", member, got, err)
		}
		if got, err := c.Compare(t.Context(), "acme", "app", oid, oid); err != nil || got.Review != nil {
			t.Errorf("member %q: Compare gave %+v, err %v, want no review", member, got, err)
		}
	}
}

// The review counts toward the limit, and Compare has the same limit without it.
func TestCompareForRegistrationLimit(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for _, over := range []int{0, 1} {
		member := func(end string) string {
			pad := commitsLimit + over - len(reviewBody(oid, `,"x":""`+end))
			return `,"x":"` + strings.Repeat("x", pad) + `"` + end
		}
		for _, marker := range []string{"null", `"initial-01ARYZ6S41TSV4RRFFQ69G5FAV"`} {
			c, _, _ := serve(t, http.StatusOK, reviewBody(oid, member(`,"review":{"marker":`+marker+`}`)), nil)
			if _, err := c.CompareForRegistration(t.Context(), "acme", "app", oid, oid); (err == nil) != (over == 0) || over == 1 && !errors.Is(err, ErrTooLarge) {
				t.Errorf("%d bytes over with the marker %s: CompareForRegistration gave %v", over, marker, err)
			}
		}
		c, _, _ := serve(t, http.StatusOK, reviewBody(oid, member("")), nil)
		if _, err := c.Compare(t.Context(), "acme", "app", oid, oid); (err == nil) != (over == 0) || over == 1 && !errors.Is(err, ErrTooLarge) {
			t.Errorf("%d bytes over: Compare gave %v", over, err)
		}
	}
}

func TestCompareIncomplete(t *testing.T) {
	oid := strings.Repeat("a", 40)
	members := []string{`"merge_base":"` + oid + `"`, `"ahead_by":0`, `"behind_by":0`, `"commits":[]`, `"files":[]`, `"truncated":false`}
	full := `{"base_oid":"` + oid + `","head_oid":"` + oid + `",` + strings.Join(members, ",") + `}`
	c, _, _ := serve(t, http.StatusOK, full, nil)
	if _, err := c.Compare(t.Context(), "acme", "app", oid, oid); err != nil {
		t.Fatalf("complete comparison: %v", err)
	}
	for _, member := range members {
		field, _, _ := strings.Cut(member, ":")
		bads := []string{`"other":0`, field + ":null"}
		switch field {
		case `"ahead_by"`:
			bads = append(bads, `"ahead_by":1`)
		case `"commits"`:
			bads = append(bads, `"commits":[{}]`)
		}
		for _, bad := range bads {
			c, _, _ := serve(t, http.StatusOK, strings.Replace(full, member, bad, 1), nil)
			if got, err := c.Compare(t.Context(), "acme", "app", oid, oid); err == nil || got != nil {
				t.Errorf("%s in place of %s: got %+v, err %v, want an error", bad, member, got, err)
			}
		}
	}
}

func TestCompareCommitIDs(t *testing.T) {
	oid := strings.Repeat("a", 40)
	first, valid := `{"oid":"`+oid+`"}`, `{"oid":"`+strings.Repeat("b", 40)+`"}`
	for _, commit := range []string{
		valid, first, `{}`, `null`, `{"oid":null}`, `{"oid":""}`, `{"oid":"` + oid[1:] + `"}`, `{"oid":"` + oid + `a"}`,
		`{"oid":"` + strings.ToUpper(oid) + `"}`, `{"oid":"` + oid + `\n"}`,
	} {
		ok := commit == valid
		for _, truncated := range []string{"false", "true"} {
			resp := `{"base_oid":"` + oid + `","head_oid":"` + oid + `","merge_base":"` + oid + `","ahead_by":2,"behind_by":0,"commits":[` +
				first + `,` + commit + `],"files":[],"truncated":` + truncated + `}`
			c, _, _ := serve(t, http.StatusOK, resp, nil)
			if got, err := c.Compare(t.Context(), "acme", "app", oid, oid); (err == nil) != ok || (got != nil) != ok {
				t.Errorf("commit %s, truncated %s: got %+v, err %v, want success %v", commit, truncated, got, err, ok)
			}
		}
	}
}

func TestCompareLimits(t *testing.T) {
	oid := strings.Repeat("a", 40)
	commits := make([]string, maxCommits+1)
	for i := range commits {
		commits[i] = fmt.Sprintf(`{"oid":"%040x"}`, i)
	}
	atLimit, overLimit := strings.Join(commits[:maxCommits], ","), strings.Join(commits, ",")
	empty := func(n int) string { return strings.TrimSuffix(strings.Repeat("{},", n), ",") }
	const many = 1 << 20

	for name, tt := range map[string]struct {
		commits, files string
		want           string // in the error, and "" for success
	}{
		"at the limits":    {atLimit, empty(maxFiles), ""},
		"one commit over":  {overLimit, "", "more than 250 commits"},
		"one file over":    {"", empty(maxFiles + 1), "more than 300 files"},
		"many commits":     {empty(many), "", "more than 250 commits"},
		"many files":       {"", empty(many), "more than 300 files"},
		"many null files":  {"", strings.Repeat("null,", many) + "null", "more than 300 files"},
		"many after limit": {atLimit, empty(many), "more than 300 files"},
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.NewReader(`{"base_oid":"` + oid + `","head_oid":"` + oid + `","merge_base":"` + oid +
				`","ahead_by":1000,"behind_by":0,"truncated":true,"commits":[` + tt.commits + `],"files":[` + tt.files + `]}`)
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body), ContentLength: -1, Request: r}, nil
			})})
			got, err := c.Compare(t.Context(), "acme", "app", oid, oid)
			if tt.want == "" {
				if err != nil || len(got.Commits) != maxCommits || len(got.Files) != maxFiles {
					t.Fatalf("got %+v, err %v, want both lists whole", got, err)
				}
				return
			}

			// ErrTooLarge would tell the forge that the branches moved.
			if got != nil || err == nil || !strings.Contains(err.Error(), tt.want) || errors.Is(err, ErrTooLarge) {
				t.Fatalf("got %+v, err %v, want %q", got, err, tt.want)
			}
			if body.Size() > many && int64(body.Len()) < body.Size()/2 {
				t.Errorf("read %d of %d bytes, want the read to stop at the limit", body.Size()-int64(body.Len()), body.Size())
			}
		})
	}
}

func TestCompareErrors(t *testing.T) {
	c, _, n := serve(t, http.StatusNotFound, `{"message":"ref not found"}`, nil)
	if _, err := c.Compare(t.Context(), "acme", "..", "refs/heads/a", "refs/heads/b"); !errors.Is(err, ErrName) || n.Load() != 0 {
		t.Errorf("repository ..: err %v after %d requests, want ErrName after none", err, n.Load())
	}
	var e *Error
	if _, err := c.Compare(t.Context(), "acme", "app", "refs/heads/a", "refs/heads/b"); !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		t.Errorf("err %v, want a 404 *Error", err)
	}

	c, _, _ = serve(t, http.StatusOK, strings.Repeat(" ", commitsLimit+1), nil)
	if _, err := c.Compare(t.Context(), "acme", "app", "refs/heads/a", "refs/heads/b"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err %v, want ErrTooLarge", err)
	}
}

func TestComparePatch(t *testing.T) {
	for name, tt := range map[string]struct {
		declared, size, read int64
		ctype                string
		tooLarge, fails      bool
	}{
		"declared at limit":     {declared: PreviewLimit, size: PreviewLimit, read: PreviewLimit, ctype: "text/plain; charset=utf-8"},
		"declared over limit":   {declared: PreviewLimit + 1, size: PreviewLimit + 1, ctype: "text/plain", tooLarge: true},
		"undeclared at limit":   {declared: -1, size: PreviewLimit, read: PreviewLimit, ctype: "text/plain"},
		"undeclared over limit": {declared: -1, size: 1 << 40, read: PreviewLimit + 1, ctype: "text/plain", tooLarge: true},
		"empty":                 {ctype: "text/plain"},
		"JSON":                  {declared: 2, size: 2, ctype: "application/json", fails: true},
		"no content type":       {declared: 2, size: 2, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			body := &countingBody{size: tt.size}
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				if got := r.URL.RequestURI(); got != "/-/api/v1/repos/acme/app/compare?base=a1&head=refs%2Fheads%2Fx%26y" || r.Header.Get("Accept") != "text/plain" {
					t.Errorf("request %s, Accept %q", got, r.Header.Get("Accept"))
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tt.ctype}}, Body: body, ContentLength: tt.declared, Request: r}, nil
			})})
			got, err := c.ComparePatch(t.Context(), "acme", "app", "a1", "refs/heads/x&y")
			if (err != nil) != (tt.tooLarge || tt.fails) || errors.Is(err, ErrTooLarge) != tt.tooLarge {
				t.Errorf("err %v, want too large %v, failure %v", err, tt.tooLarge, tt.fails)
			}
			if err != nil && got != nil || err == nil && int64(len(got)) != tt.size {
				t.Errorf("%d bytes of patch with err %v", len(got), err)
			}
			if body.read != tt.read || !body.closed {
				t.Errorf("read %d bytes, closed %v, want %d bytes and closed", body.read, body.closed, tt.read)
			}
		})
	}
}

func TestComparePatchErrors(t *testing.T) {
	c, _, n := serve(t, http.StatusUnprocessableEntity, `{"message":"the patch is larger than 10 MiB"}`, nil)
	if _, err := c.ComparePatch(t.Context(), "acme", "..", "a1", "b2"); !errors.Is(err, ErrName) || n.Load() != 0 {
		t.Errorf("repository ..: err %v after %d requests, want ErrName after none", err, n.Load())
	}
	var e *Error
	if _, err := c.ComparePatch(t.Context(), "acme", "app", "a1", "b2"); !errors.As(err, &e) || e.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("err %v, want a 422 *Error", err)
	}

	c, _, _ = serve(t, http.StatusPartialContent, "abc", http.Header{"Content-Type": {"text/plain"}})
	if got, err := c.ComparePatch(t.Context(), "acme", "app", "a1", "b2"); got != nil || !errors.As(err, &e) || e.StatusCode != http.StatusPartialContent {
		t.Errorf("part of a patch: %q, err %v, want a 206 *Error", got, err)
	}

	c, _, _ = serve(t, http.StatusOK, "abc", http.Header{"Content-Length": {"10"}, "Content-Type": {"text/plain"}})
	if got, err := c.ComparePatch(t.Context(), "acme", "app", "a1", "b2"); got != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("cut off response: %q, err %v, want ErrUnexpectedEOF", got, err)
	}
}

// TestComparePatchBetween also reads each answer with the methods that check no
// commits, which must keep working with a server that names none.
func TestComparePatchBetween(t *testing.T) {
	a, b, other := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	for name, tt := range map[string]struct {
		mergeBase, head []string
		ok              bool
	}{
		"confirmed":        {[]string{a}, []string{b}, true},
		"older server":     {nil, nil, false},
		"other merge base": {[]string{other}, []string{b}, false},
		"no merge base":    {nil, []string{b}, false},
		"two merge bases":  {[]string{a, a}, []string{b}, false},
		"other head":       {[]string{a}, []string{other}, false},
		"no head":          {[]string{a}, nil, false},
		"two heads":        {[]string{a}, []string{b, b}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := serve(t, http.StatusOK, "abc", http.Header{"Content-Type": {"text/plain"}, "Margit-Merge-Base": tt.mergeBase, "Margit-Head-Oid": tt.head})
			q := FilePatchQuery{Base: a, Head: b, Path: "f"}
			whole, wholeErr := c.ComparePatchBetween(t.Context(), "acme", "app", a, b)
			file, fileErr := c.CompareFilePatchBetween(t.Context(), "acme", "app", q)
			for method, got := range map[string]struct {
				patch []byte
				err   error
			}{"ComparePatchBetween": {whole, wholeErr}, "CompareFilePatchBetween": {file, fileErr}} {
				if (got.err == nil) != tt.ok || (string(got.patch) == "abc") != tt.ok || !tt.ok && got.patch != nil {
					t.Errorf("%s: patch %q, err %v, want success %v", method, got.patch, got.err, tt.ok)
				}
			}
			if patch, err := c.ComparePatch(t.Context(), "acme", "app", a, b); err != nil || string(patch) != "abc" {
				t.Errorf("ComparePatch: patch %q, err %v", patch, err)
			}
			if patch, err := c.CompareFilePatch(t.Context(), "acme", "app", q); err != nil || string(patch) != "abc" {
				t.Errorf("CompareFilePatch: patch %q, err %v", patch, err)
			}
		})
	}
}

func TestComparePatchBetweenErrors(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	c, _, n := serve(t, http.StatusNotFound, `{"message":"no"}`, nil)
	if _, err := c.ComparePatchBetween(t.Context(), "acme", "..", a, b); !errors.Is(err, ErrName) {
		t.Errorf("ComparePatchBetween: repository ..: err %v, want ErrName", err)
	}
	if _, err := c.CompareFilePatchBetween(t.Context(), "acme", "app", FilePatchQuery{Base: a, Head: b, Path: "../a"}); !errors.Is(err, ErrName) {
		t.Errorf("CompareFilePatchBetween: path ../a: err %v, want ErrName", err)
	}
	if n.Load() != 0 {
		t.Errorf("%d requests with bad names, want none", n.Load())
	}

	_, whole := c.ComparePatchBetween(t.Context(), "acme", "app", a, b)
	_, file := c.CompareFilePatchBetween(t.Context(), "acme", "app", FilePatchQuery{Base: a, Head: b, Path: "f"})
	for _, err := range []error{whole, file} {
		var e *Error
		if !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
			t.Errorf("err %v, want a 404 *Error", err)
		}
	}
}

func TestCompareFilePatch(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	const patch = "diff --git a/x b/x\n+\xff\n"
	for name, tt := range map[string]struct {
		path, oldPath, query string
	}{
		"changed": {path: "src/a.go", query: "&path=src%2Fa.go"},
		"renamed": {path: "new", oldPath: "dir/old", query: "&old_path=dir%2Fold&path=new"},
		"raw bytes": {
			path: "a b/\xff&path=%2e\n", oldPath: "*+?#",
			query: "&old_path=%2A%2B%3F%23&path=a+b%2F%FF%26path%3D%252e%0A",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				want := "/-/api/v1/repos/acme/app/compare/file?base=" + base + "&head=" + head + tt.query
				if got := r.URL.RequestURI(); r.Method != http.MethodGet || got != want || r.Header.Get("Accept") != "text/plain" {
					t.Errorf("request %s %s, Accept %q, want GET %s", r.Method, got, r.Header.Get("Accept"), want)
				}
				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
					Body: io.NopCloser(strings.NewReader(patch)), ContentLength: int64(len(patch)), Request: r,
				}, nil
			})})
			got, err := c.CompareFilePatch(t.Context(), "acme", "app", FilePatchQuery{Base: base, Head: head, Path: tt.path, OldPath: tt.oldPath})
			if err != nil || string(got) != patch {
				t.Errorf("patch %q, err %v, want %q", got, err, patch)
			}
		})
	}
}

func TestCompareFilePatchErrors(t *testing.T) {
	q := FilePatchQuery{Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40), Path: "f"}

	c, _, n := serve(t, http.StatusOK, "", http.Header{"Content-Type": {"text/plain"}})
	if _, err := c.CompareFilePatch(t.Context(), "acme", "..", q); !errors.Is(err, ErrName) {
		t.Errorf("repository ..: err %v, want ErrName", err)
	}
	for _, path := range []string{"", "/", "/a", "a/", "a//b", ".", "a/./b", "../a"} {
		bad := q
		bad.Path = path
		if _, err := c.CompareFilePatch(t.Context(), "acme", "app", bad); !errors.Is(err, ErrName) {
			t.Errorf("path %q: err %v, want ErrName", path, err)
		}
		if path == "" {
			continue // An empty OldPath means no rename.
		}
		bad = q
		bad.OldPath = path
		if _, err := c.CompareFilePatch(t.Context(), "acme", "app", bad); !errors.Is(err, ErrName) {
			t.Errorf("old path %q: err %v, want ErrName", path, err)
		}
	}
	if n.Load() != 0 {
		t.Errorf("%d requests sent", n.Load())
	}

	for _, status := range []int{http.StatusPartialContent, http.StatusNotFound, http.StatusUnprocessableEntity} {
		c, _, _ := serve(t, status, `{"message":"no"}`, http.Header{"Content-Type": {"text/plain"}})
		var e *Error
		if got, err := c.CompareFilePatch(t.Context(), "acme", "app", q); got != nil || !errors.As(err, &e) || e.StatusCode != status {
			t.Errorf("status %d: patch %q, err %v, want an *Error", status, got, err)
		}
	}

	c, _, _ = serve(t, http.StatusOK, strings.Repeat("x", PreviewLimit+1), http.Header{"Content-Type": {"text/plain"}})
	if got, err := c.CompareFilePatch(t.Context(), "acme", "app", q); got != nil || !errors.Is(err, ErrTooLarge) {
		t.Errorf("%d bytes of patch, err %v, want ErrTooLarge", len(got), err)
	}

	c, _, _ = serve(t, http.StatusOK, "{}", http.Header{"Content-Type": {"application/json"}})
	if got, err := c.CompareFilePatch(t.Context(), "acme", "app", q); got != nil || err == nil {
		t.Errorf("JSON response: patch %q, err %v, want an error", got, err)
	}
}

func TestCommitsNext(t *testing.T) {
	const endpoint = "/-/api/v1/repos/acme/app/commits"
	for link, want := range map[string]string{
		"": "",
		"<" + endpoint + `?cursor=c1.30&limit=30&path=a+b>; rel="next"`:   "c1.30",
		"<" + endpoint + `?path=a%20b&limit=30&cursor=x%26y>; rel="next"`: "x&y",
	} {
		c, _, _ := serve(t, http.StatusOK, `{"commits":[]}`, http.Header{"Link": {link}})
		page, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{Path: "a b"})
		if err != nil || page.Next != want {
			t.Errorf("%s: page %+v, err %v, want cursor %q", link, page, err, want)
		}
	}
	for _, target := range []string{
		"https://other.example" + endpoint + "?cursor=c&limit=30&path=a+b",
		"//other.example" + endpoint + "?cursor=c&limit=30&path=a+b",
		"/-/api/v1/repos/acme/other/commits?cursor=c&limit=30&path=a+b",
		"/-/api/v1/repos/acme/app/commits/../refs?cursor=c&limit=30&path=a+b",
		"/-/api/v1/repos/acme/app/refs?cursor=c&limit=30&path=a+b",
		endpoint + "/?cursor=c&limit=30&path=a+b",
		endpoint,
		endpoint + "?limit=30&path=a+b",
		endpoint + "?cursor=&limit=30&path=a+b",
		endpoint + "?cursor=c&limit=30",
		endpoint + "?cursor=c&limit=30&path=other",
		endpoint + "?cursor=c&limit=100&path=a+b",
		endpoint + "?cursor=c&cursor=d&limit=30&path=a+b",
		endpoint + "?cursor=c&limit=30&path=a+b&extra=1",
		endpoint + "?cursor=c&limit=30&path=a+b&x=%zz",
	} {
		c, _, n := serve(t, http.StatusOK, `{"commits":[]}`, http.Header{"Link": {"<" + target + `>; rel="next"`}})
		if page, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{Path: "a b"}); !errors.Is(err, ErrLink) {
			t.Errorf("%s: page %+v, err %v, want ErrLink", target, page, err)
		}
		if n.Load() != 1 {
			t.Errorf("%s: %d requests", target, n.Load())
		}
	}
}

func TestRefsNext(t *testing.T) {
	const endpoint = "/-/api/v1/repos/acme/app/refs"
	q := RefQuery{Prefix: "refs/heads/", Cursor: "refs/heads/a"}
	for link, want := range map[string]string{
		"": "",
		"<" + endpoint + `?cursor=refs%2Fheads%2Fb%FF&limit=100&prefix=refs%2Fheads%2F>; rel="next"`: "refs/heads/b\xff",
	} {
		c, _, _ := serve(t, http.StatusOK, `{"refs":[]}`, http.Header{"Link": {link}})
		page, err := c.ListRefs(t.Context(), "acme", "app", q)
		if err != nil || page.Next != want {
			t.Errorf("%s: page %+v, err %v, want cursor %q", link, page, err, want)
		}
	}
	for _, target := range []string{
		"https://other.example" + endpoint + "?cursor=c&limit=100&prefix=refs%2Fheads%2F",
		"/-/api/v1/repos/acme/other/refs?cursor=c&limit=100&prefix=refs%2Fheads%2F",
		endpoint + "?limit=100&prefix=refs%2Fheads%2F",
		endpoint + "?cursor=c&limit=100",
		endpoint + "?cursor=c&limit=100&prefix=refs%2Ftags%2F",
		endpoint + "?cursor=c&limit=30&prefix=refs%2Fheads%2F",
		endpoint + "?cursor=c&limit=100&prefix=refs%2Fheads%2F&x=1",
	} {
		c, _, n := serve(t, http.StatusOK, `{"refs":[]}`, http.Header{"Link": {"<" + target + `>; rel="next"`}})
		if page, err := c.ListRefs(t.Context(), "acme", "app", q); !errors.Is(err, ErrLink) {
			t.Errorf("%s: page %+v, err %v, want ErrLink", target, page, err)
		}
		if n.Load() != 1 {
			t.Errorf("%s: %d requests", target, n.Load())
		}
	}
}

func TestRefsErrors(t *testing.T) {
	c, _, n := serve(t, http.StatusNotFound, `{"message":"no"}`, nil)
	if _, err := c.ListRefs(t.Context(), "acme", "..", RefQuery{}); !errors.Is(err, ErrName) || n.Load() != 0 {
		t.Errorf("repository ..: err %v after %d requests, want ErrName after none", err, n.Load())
	}
	var e *Error
	if _, err := c.ListRefs(t.Context(), "acme", "app", RefQuery{}); !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		t.Errorf("err %v, want a 404 *Error", err)
	}

	const list = `{"refs":[]}`
	for size, want := range map[int]error{refsLimit: nil, refsLimit + 1: ErrTooLarge} {
		c, _, _ := serve(t, http.StatusOK, list+strings.Repeat(" ", size-len(list)), nil)
		if _, err := c.ListRefs(t.Context(), "acme", "app", RefQuery{}); !errors.Is(err, want) {
			t.Errorf("%d bytes: err %v, want %v", size, err, want)
		}
	}
}

func TestCommitsLimit(t *testing.T) {
	const start, end = `{"commits":[],"message":"`, `"}`
	fit := start + strings.Repeat("a", commitsLimit-len(start)-len(end)) + end
	for name, tt := range map[string]struct {
		body     string
		declared bool
		want     error
	}{
		"declared at limit":     {fit, true, nil},
		"undeclared at limit":   {fit, false, nil},
		"declared over limit":   {fit + " ", true, ErrTooLarge},
		"undeclared over limit": {fit + " ", false, ErrTooLarge},
		"cut off":               {start, false, io.ErrUnexpectedEOF},
	} {
		t.Run(name, func(t *testing.T) {
			c := New("https://git.example", nil, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				n := int64(-1)
				if tt.declared {
					n = int64(len(tt.body))
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.body)), ContentLength: n, Request: r}, nil
			})})
			if _, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{}); !errors.Is(err, tt.want) {
				t.Errorf("ListCommits: err %v, want %v", err, tt.want)
			}
			if _, err := c.GetCommit(t.Context(), "acme", "app", "a1"); !errors.Is(err, tt.want) {
				t.Errorf("GetCommit: err %v, want %v", err, tt.want)
			}
		})
	}
}

func TestCommitErrors(t *testing.T) {
	c, _, _ := serve(t, http.StatusNotFound, `{"message":"commit not found"}`, nil)
	var e *Error
	if _, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{}); !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		t.Errorf("ListCommits: err %v, want a 404 *Error", err)
	}
	e = nil
	if _, err := c.GetCommit(t.Context(), "acme", "app", "a1"); !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		t.Errorf("GetCommit: err %v, want a 404 *Error", err)
	}
}

func TestEscape(t *testing.T) {
	c, rec, _ := serve(t, http.StatusOK, `{}`, nil)
	if _, err := c.GetRepo(context.Background(), "a?b", "c#d"); err != nil {
		t.Fatal(err)
	}
	if rec.path != "/-/api/v1/repos/a%3Fb/c%23d" {
		t.Errorf("path %q", rec.path)
	}
}

func TestListRepos(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Query().Get("cursor") {
		case "":
			w.Header().Set("Link", `</-/api/v1/orgs/acme/repos?cursor=b>; rel="next"`)
			_, _ = io.WriteString(w, `{"repositories":[{"name":"a"}]}`)
		case "b":
			w.Header().Add("Link", `<https://docs.example/>; rel="help", </-/api/v1/orgs/acme/repos?cursor=c>; REL=next`)
			_, _ = io.WriteString(w, `{"repositories":[{"name":"b"}]}`)
		default:
			_, _ = io.WriteString(w, `{"repositories":[{"name":"c"}]}`)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, static("mgt_x"), srv.Client())
	repos, err := c.ListRepos(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(repos))
	for _, r := range repos {
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "a,b,c" || len(paths) != 3 {
		t.Errorf("names %v, paths %v", names, paths)
	}
	first, more, err := c.ListReposLimited(t.Context(), "acme", 2)
	if err != nil || len(first) != 2 || !more || len(paths) != 5 {
		t.Fatalf("limited list: %v, more %v, paths %v, err %v", first, more, paths, err)
	}
}

func TestListReposEmpty(t *testing.T) {
	c, _, _ := serve(t, http.StatusOK, `{"repositories":[]}`, nil)
	repos, err := c.ListRepos(context.Background(), "acme")
	if err != nil || repos == nil || len(repos) != 0 {
		t.Fatalf("repos %v, err %v, want an empty non-nil list", repos, err)
	}
}

func TestListReposPageError(t *testing.T) {
	c, _, _ := serve(t, http.StatusForbidden, `{"message":"no"}`, nil)
	if _, err := c.ListRepos(context.Background(), "acme"); err == nil {
		t.Fatal("no error")
	}
}

func TestNextLink(t *testing.T) {
	tests := []struct{ header, want string }{
		{`</a?cursor=x%2Cy>; rel="next"`, "/a?cursor=x%2Cy"},
		{`</a?cursor=x,y>; rel="next"`, "/a?cursor=x,y"},
		{`<https://docs.example/>; title="x, y; rel=next"; rel="help", </b>; rel="next"`, "/b"},
		{`</c>; rel="prefetch next"`, "/c"},
		{`</d>; rel=NEXT`, "/d"},
		{`</q>; title="a\"b"; rel="next"`, "/q"},
		{`</e>; rel="help"; rel="next"`, ""},
		{`</f>; rel="nextpage"`, ""},
		{`</g>`, ""},
		{`</h; rel="next"`, ""},
		{``, ""},
	}
	for _, tt := range tests {
		got, err := nextLink(http.Header{"Link": {tt.header}})
		if err != nil || got != tt.want {
			t.Errorf("nextLink(%q) = %q, %v, want %q", tt.header, got, err, tt.want)
		}
	}
}

func TestNilArguments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = io.WriteString(w, `{"id":"01J","name":"acme"}`)
	}))
	defer srv.Close()
	if _, err := New(srv.URL, nil, nil).GetOrg(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyOptionalField(t *testing.T) {
	c, rec, _ := serve(t, http.StatusOK, `{}`, nil)
	if _, err := c.UpdateRepo(context.Background(), "acme", "app", storageapiv1.UpdateRepositoryRequest{DefaultBranch: ptr("")}); err != nil {
		t.Fatal(err)
	}
	if rec.body != `{"default_branch":""}` {
		t.Errorf("body %s, want the empty default_branch sent", rec.body)
	}
}

func TestBadLinks(t *testing.T) {
	for _, link := range []string{
		`<https://other/x>; rel="next"`,
		`<//other/x>; rel="next"`,
		`<next>; rel="next"`,
		`/-/api/v1/orgs/acme/repos; rel="next"`,
		`</\\host.example/x>; rel="next"`,
	} {
		c, _, n := serve(t, http.StatusOK, `{"repositories":[]}`, http.Header{"Link": {link}})
		// A client that follows the link would wait on an unreachable host.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := c.ListRepos(ctx, "acme")
		cancel()
		if !errors.Is(err, ErrLink) {
			t.Errorf("%s: err %v, want ErrLink", link, err)
		}
		if n.Load() != 1 {
			t.Errorf("%s: %d requests", link, n.Load())
		}
	}
}

func TestNoRedirect(t *testing.T) {
	var hit atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Add(1) }))
	defer target.Close()
	c, _, _ := serve(t, http.StatusFound, ``, http.Header{"Location": {target.URL + "/-/api/v1/orgs/acme"}})
	_, err := c.GetOrg(context.Background(), "acme")
	var e *Error
	if !errors.As(err, &e) || e.StatusCode != http.StatusFound {
		t.Fatalf("err %v, want a 302 *Error", err)
	}
	if hit.Load() != 0 {
		t.Error("the redirect target got a request")
	}
}

func TestBadBaseURL(t *testing.T) {
	c := New("http://[::1", static(""), http.DefaultClient)
	if _, err := c.GetOrg(context.Background(), "acme"); err == nil {
		t.Fatal("no error")
	}
}

func TestTransportError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	c := New(srv.URL, static(""), srv.Client())
	srv.Close()
	if _, err := c.GetOrg(context.Background(), "acme"); err == nil {
		t.Fatal("no error")
	}
}

// A link must keep the parameter, except the one of a server that is too old for
// it.
func TestListCommitsSignatures(t *testing.T) {
	const signed, plain = `{"commits":[{"oid":"a1","signature":{"state":"none"}}]}`, `{"commits":[{"oid":"a1"}]}`
	const kept, dropped = "?cursor=c&limit=30&signatures=true", "?cursor=c&limit=30"
	for _, tt := range []struct {
		body, link string
		ok         bool
	}{{signed, kept, true}, {signed, dropped, false}, {plain, dropped, true}, {plain, kept, false}} {
		c, rec, _ := serve(t, http.StatusOK, tt.body, http.Header{"Link": {"</-/api/v1/repos/acme/app/commits" + tt.link + `>; rel="next"`}})
		page, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{Signatures: true})
		if rec.path != "/-/api/v1/repos/acme/app/commits?limit=30&signatures=true" {
			t.Errorf("request %s", rec.path)
		}
		if tt.ok && (err != nil || page.Next != "c") || !tt.ok && !errors.Is(err, ErrLink) {
			t.Errorf("%s with the link %s: %+v, %v", tt.body, tt.link, page, err)
		}
	}
}

func TestListCommitsLimit(t *testing.T) {
	c, rec, _ := serve(t, http.StatusOK, `{"commits":[{"oid":"a1"}]}`, http.Header{"Link": {`</-/api/v1/repos/acme/app/commits?cursor=c&limit=1>; rel="next"`}})
	page, err := c.ListCommits(t.Context(), "acme", "app", CommitQuery{Limit: 1})
	if err != nil || len(page.Commits) != 1 || page.Next != "c" || rec.path != "/-/api/v1/repos/acme/app/commits?limit=1" {
		t.Errorf("%+v, %v, request %s", page, err, rec.path)
	}
}

func TestCompareSigned(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	c, rec, _ := serve(t, http.StatusOK, `{"base_oid":"`+a+`","head_oid":"`+b+`","merge_base":"`+a+`","ahead_by":1,"behind_by":0,"files":[],"truncated":false,
		"commits":[{"oid":"`+b+`","parents":[],"signature":{"state":"invalid"}}]}`, nil)
	got, err := c.CompareSigned(t.Context(), "acme", "app", a, b)
	if err != nil || len(got.Commits) != 1 || got.Commits[0].Signature == nil || got.Commits[0].Signature.State != "invalid" {
		t.Errorf("got %+v, %v", got, err)
	}
	if want := "/-/api/v1/repos/acme/app/compare?base=" + a + "&head=" + b + "&signatures=true"; rec.path != want {
		t.Errorf("request %s, want %s", rec.path, want)
	}
}
