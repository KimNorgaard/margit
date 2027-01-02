package storageapi_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/status"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	giteaProbe = "/api/v1/version"
	giteaSHA   = "0123456789abcdef0123456789abcdef01234567"
	giteaList  = "/api/v1/repos/acme/app/commits/" + giteaSHA + "/statuses"
	giteaPost  = "/api/v1/repos/acme/app/statuses/" + giteaSHA
)

// Use the same verifier as serve, including its revocation checks.
func giteaEnv(t *testing.T, scopes ...string) (*env, string) {
	t.Helper()
	k, err := token.NewKey(bytes.Repeat([]byte{1}, 48))
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := token.Issue(k, token.Claims{Subject: "serviceaccount:reader", Scopes: scopes}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.GiteaStatus = true
		if err := token.EnsureRevocations(t.Context(), c.Store, time.Now()); err != nil {
			t.Fatal(err)
		}
		c.Authn = &token.Authenticator{Keys: token.Keys{k.ID: k}, Revocations: token.NewRevocationCache(c.Store, time.Now), Now: time.Now}
	})
	e.org("acme")
	return e, tok
}

func giteaRows(t *testing.T, e *env, id string) {
	t.Helper()
	row := &margitv1.CommitStatus{
		RequestId: "01JF0000000000000000000001", TokenId: "01JF0000000000000000000002", ReporterSubject: "serviceaccount:ci",
		Context: "ci/check", State: "failure",
	}
	for i := range 2 {
		if i == 1 {
			row.RequestId = "01JF0000000000000000000003"
			row.State = "warning"
			row.Description = "Canceled"
			row.TargetUrl = "https://ci.invalid/runs/42"
		}
		if err := status.Publish(t.Context(), e.s, status.Report{
			RepoID: id, Commit: giteaSHA, Row: row, Recheck: func(context.Context) bool { return true },
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func giteaGet(t *testing.T, e *env, path, authorization string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", authorization)
	return req
}

func TestGiteaRoutes(t *testing.T) {
	off := newEnv(t, builtin.New())
	for _, path := range []string{giteaProbe, giteaList} {
		if got := off.do("GET", path, "reader", ""); got.status != 404 {
			t.Errorf("disabled %s: %d", path, got.status)
		}
	}
	e, tok := giteaEnv(t, "acme/app:read")
	id := e.repo("acme", "app", false)
	if res := off.do("POST", giteaPost, tok, "{}"); res.status != 404 {
		t.Errorf("status POST: %d", res.status)
	}
	if res := e.do("GET", giteaList, tok, ""); res.status != 200 || string(res.body) != "[]" {
		t.Fatalf("absent list: %d %s", res.status, res.body)
	}
	// The repository is empty. The commit need not exist to read its list.
	giteaRows(t, e, id)
	for name, path := range map[string]string{"gitea_version": giteaProbe, "gitea_statuses": giteaList + "?limit=0&page=1"} {
		req := giteaGet(t, e, path, "token "+tok)
		req.Header.Set("Origin", "https://untrusted.invalid")
		res := e.send(req)
		if res.status != 200 || res.header.Get("Link") != "" || res.header.Get("Access-Control-Allow-Origin") != "" ||
			res.header.Get("X-Request-Id") == "" || res.header.Get("Content-Type") != "application/json" ||
			res.header.Get("Cache-Control") != "no-store" || res.header.Get("Content-Security-Policy") != "sandbox" ||
			res.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: %d %v", path, res.status, res.header)
		}
		golden(t, name, res.body)
		if res := e.do("HEAD", path, tok, ""); res.status != 200 || len(res.body) != 0 {
			t.Errorf("HEAD %s: %d %s", path, res.status, res.body)
		}
	}
}

func TestGiteaQuery(t *testing.T) {
	e, tok := giteaEnv(t, "acme/app:read")
	e.repo("acme", "app", false)
	for _, path := range []string{giteaProbe, giteaList} {
		if res := e.do("GET", path+"?page=1;token=hidden", "", ""); res.status != 400 {
			t.Errorf("malformed query before auth: %d", res.status)
		}
		for _, q := range []string{"?token=hidden", "?access_token=hidden", "?sudo=user", "?cursor=abc", "?page=2", "?limit=30", "?page=1&page=1", "?limit=0&limit=0", "?limit=", "?page=01"} {
			if res := e.do("GET", path+q, tok, ""); res.status != 422 || bytes.Contains(res.body, []byte("hidden")) {
				t.Errorf("%s%s: %d %s", path, q, res.status, res.body)
			}
		}
		for _, q := range []string{"?limit=0", "?page=1", "?page=1&limit=0"} {
			want := 200
			if path == giteaProbe {
				want = 422
			}
			if res := e.do("GET", path+q, tok, "{}"); res.status != want {
				t.Errorf("%s%s: %d, want %d", path, q, res.status, want)
			}
		}
		for body, want := range map[string]int{`{"field":1}`: 400, "null": 400, strings.Repeat("x", 65537): 413} {
			if res := e.do("GET", path, tok, body); res.status != want {
				t.Errorf("body: %d, want %d", res.status, want)
			}
		}
	}
	for _, sha := range []string{strings.ToUpper(giteaSHA), giteaSHA[:8], strings.Repeat("0", 40)} {
		if res := e.do("GET", strings.Replace(giteaList, giteaSHA, sha, 1), tok, ""); res.status != 422 {
			t.Errorf("%s: %d", sha, res.status)
		}
	}
	for _, path := range []string{giteaProbe + "/", "/api/v1/%76ersion", "/api//v1/version", strings.Replace(giteaList, "app", "a%70p", 1), strings.Replace(giteaList, "acme", "acme%2Fapp", 1)} {
		if res := e.do("GET", path, tok, ""); res.status != 404 || res.header.Get("Location") != "" {
			t.Errorf("%s: %d", path, res.status)
		}
	}
}

func TestGiteaAccess(t *testing.T) {
	e, tok := giteaEnv(t, "acme/app:status")
	e.repo("acme", "app", false)
	e.repo("acme", "pub", true)
	pub := strings.Replace(giteaList, "app", "pub", 1)
	for _, path := range []string{giteaProbe, pub, giteaList, strings.Replace(giteaList, "app", "missing", 1)} {
		if res := e.do("GET", path, "", ""); res.status != 401 {
			t.Errorf("anonymous GET %s: %d", path, res.status)
		}
		for _, header := range []string{"", "token invalid", "token  " + tok, "token " + tok + ", Bearer " + tok} {
			res := e.send(giteaGet(t, e, path, header))
			if res.status != 401 || res.header.Get("WWW-Authenticate") != `Bearer realm="margit"` {
				t.Errorf("%s: %d %v", path, res.status, res.header)
			}
		}
		for _, h := range []string{"Authorization", "Sudo", "Margit-Reviewer-Client", "Margit-Forge-Client"} {
			req := giteaGet(t, e, path, "token "+tok)
			req.Header.Add(h, "Bearer "+tok)
			if res := e.send(req); res.status != 401 {
				t.Errorf("%s with %s: %d", path, h, res.status)
			}
		}
	}
	for _, path := range []string{giteaProbe, pub} {
		req := giteaGet(t, e, path, "ToKeN "+tok)
		if res := e.send(req); res.status != 200 {
			t.Errorf("%s with token: %d", path, res.status)
		}
		req.SetBasicAuth("unused", tok)
		if res := e.send(req); res.status != 200 {
			t.Errorf("%s with Basic: %d", path, res.status)
		}
	}
	for _, path := range []string{giteaList, strings.Replace(giteaList, "app", "missing", 1)} {
		if res := e.do("GET", path+"?page=2", tok, ""); res.status != 403 {
			t.Errorf("status scope on %s: %d", path, res.status)
		}
	}
	if res := e.send(giteaGet(t, e, "/-/api/v1/caller", "token "+tok)); res.status != 401 {
		t.Errorf("token alias on caller: %d", res.status)
	}
}

// A change while reading the object must take effect before the reply.
type statusStore struct {
	objectstore.Getter
	objectstore.Putter
	objectstore.Lister
	reads int
}

func (s *statusStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Getter.Get(ctx, key, v)
	if strings.HasPrefix(key, "compat/statuses/") {
		s.reads++
	}
	return o, err
}

func TestGiteaRecheck(t *testing.T) {
	for _, change := range []string{"token", "subject", "account", "scope", "groups", "denied", "revoked", "empty"} {
		t.Run(change, func(t *testing.T) {
			e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
				s := &statusStore{c.Store, c.Store, c.Store, 0}
				c.Store = s
				c.GiteaStatus = true
				c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
					p := principals["reader"]
					if s.reads > 0 {
						switch change {
						case "token":
							p.TokenID = "different"
						case "subject":
							p.Subject = "serviceaccount:other"
						case "account":
							return p, aliceID, nil
						case "scope":
							p.Scopes = []string{"acme/app:read"}
						case "groups":
							p.Groups = []string{"other"}
						case "denied":
							p.Scopes = nil
						case "revoked", "empty":
							return authn.Principal{}, "", authn.ErrUnauthenticated
						}
					}
					return p, "", nil
				})
			})
			e.org("acme")
			id := e.repo("acme", "app", false)
			if change != "empty" {
				giteaRows(t, e, id)
			}
			want := 403
			if change == "empty" || change == "revoked" {
				want = 401
			}
			if res := e.do("GET", giteaList, "reader", ""); res.status != want || bytes.Contains(res.body, []byte("ci/check")) {
				t.Errorf("status %d, want %d: %s", res.status, want, res.body)
			}
		})
	}
}

func TestGiteaPrivacy(t *testing.T) {
	const secret = "private-details"
	for _, failure := range []string{"authn", "credential", "authz", "repository", "read", "corrupt"} {
		t.Run(failure, func(t *testing.T) {
			var log lockedBuffer
			e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
				c.GiteaStatus = true
				c.Log = slog.New(slog.NewTextHandler(&log, nil))
				switch failure {
				case "authn", "credential":
					c.Authn = authnFunc(func(*http.Request) (authn.Principal, error) {
						if failure == "credential" {
							return authn.Principal{}, fmt.Errorf("%w: %s", authn.ErrUnauthenticated, secret)
						}
						return authn.Principal{}, errors.New(secret)
					})
				case "authz":
					c.Authz = authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
						return false, errors.New(secret)
					})
				}
			})
			e.org("acme")
			id := e.repo("acme", "app", false)
			giteaRows(t, e, id)
			key := "compat/statuses/" + id + "/" + giteaSHA
			switch failure {
			case "repository":
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Fault: fake.Fail(errors.New(secret))})
			case "read":
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Fail(errors.New(secret))})
			case "corrupt":
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Fault: fake.Truncate(0)})
			}
			res := e.do("GET", giteaList, "reader", "")
			want := 500
			if failure == "credential" {
				want = 401
			}
			if res.status != want || log.String() == "" {
				t.Fatalf("status %d, logs %q", res.status, log.String())
			}
			for _, private := range []string{secret, giteaSHA, "ci/check", "Canceled", "ci.invalid"} {
				if strings.Contains(log.String()+string(res.body), private) {
					t.Errorf("leaked %q", private)
				}
			}
		})
	}
}
