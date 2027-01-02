package storageapi_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// beforeRead runs fn once, right before the first manifest read.
type beforeRead struct {
	objectstore.Getter
	once sync.Once
	fn   func()
}

func (b *beforeRead) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if strings.HasSuffix(key, "/manifest") {
		b.once.Do(b.fn)
	}
	return b.Getter.Get(ctx, key, v)
}

// TestTurnedPrivate checks that a git read authorized while the repository
// was public isn't served what was pushed after it turned private. The cache
// is cold, so it reads the manifest after the lookup, and the repository
// turns private and gets a new commit right before that read.
func TestTurnedPrivate(t *testing.T) {
	// failing allows a public repository and fails for a private one.
	failing := authz.Func(func(_ context.Context, _ authn.Principal, _ string, _ authz.Action, res authz.Resource) (bool, error) {
		if res.Public {
			return true, nil
		}
		return false, errors.New("authorizer down")
	})
	const repo = "/-/api/v1/repos/acme/app/"
	for _, tc := range []struct {
		name  string
		az    authz.Authorizer
		path  string
		token string
		want  int
	}{
		{"paths", builtin.New(), "paths", "", http.StatusUnauthorized},
		{"tree", builtin.New(), "tree", "", http.StatusUnauthorized},
		{"blob", builtin.New(), "blob/README.md", "", http.StatusUnauthorized},
		{"commits", builtin.New(), "commits", "", http.StatusUnauthorized},
		{"commit", builtin.New(), "commits/", "", http.StatusUnauthorized},
		{"compare", builtin.New(), "compare?base=refs/heads/main&head=refs/heads/main", "", http.StatusUnauthorized},
		{"compare file", builtin.New(), "compare/file?path=README.md", "", http.StatusUnauthorized},
		{"branches", builtin.New(), "branches", "", http.StatusUnauthorized},
		{"branches without scope", builtin.New(), "branches", "other", http.StatusForbidden},
		{"no scope", builtin.New(), "tree", "other", http.StatusForbidden},
		{"reader", builtin.New(), "tree", "appreader", http.StatusOK},
		{"authorizer error", failing, "tree", "", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *env
			var src *source
			var secret string
			changed := false
			var log lockedBuffer
			e = newEnvWith(t, tc.az, func(cfg *storageapi.Config) {
				cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
				bound := map[string]string{"appreader": aliceID}
				cfg.Authn = accountTokens{principals, bound}
				cfg.Authz = authz.Func(func(ctx context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
					if accountID != bound[tc.token] || res.RepoID != src.id {
						t.Errorf("checked account %q on repository %q, want %q on %q", accountID, res.RepoID, bound[tc.token], src.id)
					}
					return tc.az.Check(ctx, p, accountID, act, res)
				})
				br := &beforeRead{Getter: cfg.Store, fn: func() {
					snap, err := manifest.Read(t.Context(), e.s, src.id)
					if err != nil {
						t.Error(err)
						return
					}
					if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, src.id, snap, margitv1.Visibility_VISIBILITY_PRIVATE); err != nil {
						t.Error(err)
						return
					}
					src.push("refs/heads/main", secret)
					changed = true
				}}
				cfg.Cache = cache.New(t.TempDir(), br, wal.NewGuard(br, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
			})
			e.org("acme")
			src = e.source(e.repo("acme", "app", true))
			readme := src.tree("100644 blob " + src.blob("# app\n") + "\tREADME.md")
			main := src.commit(readme)
			src.push("refs/heads/main", main)
			secret = src.commit(src.tree("100644 blob "+src.blob("secret\n")+"\tsecret.txt", "100644 blob "+src.blob("# app\n")+"\tREADME.md"), main)

			path := tc.path
			switch tc.name {
			case "commit":
				path += main
			case "compare file":
				path += "&base=" + main + "&head=" + main
			}
			r := e.do("GET", repo+path, tc.token, "")
			if !changed {
				t.Fatal("the repository didn't turn private during the request")
			}
			if r.status != tc.want {
				t.Fatalf("status %d, want %d: %s", r.status, tc.want, r.body)
			}
			if got := strings.Contains(log.String(), "request denied"); got != (tc.want == http.StatusForbidden) {
				t.Errorf("denial logged: %v", got)
			}
			if tc.want == http.StatusForbidden && !strings.Contains(log.String(), " repo="+src.id+" subject=") {
				t.Errorf("the denial doesn't name repository %s:\n%s", src.id, log.String())
			}
			switch tc.want {
			case http.StatusUnauthorized:
				if r.header.Get("WWW-Authenticate") == "" {
					t.Error("no WWW-Authenticate header")
				}
			case http.StatusOK:
				// The reader got the snapshot after the change, so the
				// recheck ran on it.
				if !strings.Contains(string(r.body), "secret.txt") {
					t.Errorf("body %s, want the commit pushed after the change", r.body)
				}
			}
		})
	}
}
