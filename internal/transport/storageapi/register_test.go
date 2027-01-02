package storageapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/clocktest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	thirdVersionID = "01ARYZ6S41TSV4RRFFQ69G5FV3"
	carolID        = "01JF000000000000000000000C"
	registerPath   = "/-/api/v1/repos/acme/app/review/pull-requests"
	versionsPath   = registerPath + "/" + pullRequestID + "/versions"
	fillerPrefix   = "refs/heads/fill-"
)

var carol = authn.HumanSubject("https://idp.example.com", "carol")

// carolToken is a fake token for carol in the form that pkg/client sends.
var carolToken = "mgt_" + base64.RawURLEncoding.EncodeToString([]byte("carol"))

// registrants authenticate with an account, except those that have none.
var registrants = accountTokens{
	tokens{
		"carol":    {Subject: carol, TokenID: "01JF0000000000000000000007", Scopes: []string{"acme/*:write"}},
		carolToken: {Subject: carol, TokenID: "01JF0000000000000000000007", Scopes: []string{"acme/*:write"}},
		"alice":    {Subject: alice, TokenID: "01JF0000000000000000000006", Scopes: []string{"acme/*:admin"}},
		"unbound":  {Subject: bob, Scopes: []string{"acme/*:admin"}},
		"robot":    {Subject: "serviceaccount:ci", Scopes: []string{"acme/*:admin"}},
		"reads":    {Subject: carol, Scopes: []string{"acme/*:read"}},
		"unscoped": {Subject: carol},
		"hostonly": {Subject: carol, Scopes: []string{"host:admin"}},
	},
	map[string]string{"carol": carolID, carolToken: carolID, "alice": aliceID, "reads": carolID, "unscoped": carolID, "hostonly": carolID},
}

type fields map[string]any

// with returns a copy of f with one more or another field.
func (f fields) with(name string, v any) fields {
	out := maps.Clone(f)
	out[name] = v
	return out
}

// write is a request to one of the routes that register.
type write struct {
	name, path string
	body       fields
	want       storageapiv1.Registration
}

// writes returns a new pull request and a later version of pullRequestID, both by
// carol at the branches' commits.
func (r *registrationEnv) writes() []write {
	version := fields{
		"repository_id": r.repoID, "marker": reviewMarker, "version_id": thirdVersionID,
		"source_oid": r.second.SourceOid, "target_oid": r.second.TargetOid, "merge_base": r.second.MergeBase,
	}
	first := version.with("pull_request_id", latePull).with("source_ref_raw", []byte(featureRef)).with("target_ref_raw", []byte("refs/heads/main"))
	later := r.second
	later.VersionId, later.AuthorAccountId, later.AuthorSubject = thirdVersionID, carolID, carol
	opened := later
	opened.PullRequestId, opened.FirstVersionId, opened.OpenerAccountId, opened.OpenerSubject = latePull, thirdVersionID, carolID, carol
	return []write{{"first", registerPath, first, opened}, {"later", versionsPath, version, later}}
}

// registering is a pod where registrants can register.
func (r *registrationEnv) registering(change func(*storageapi.Config)) *env {
	r.t.Helper()
	return r.pod(reviewMarker, func(c *storageapi.Config) {
		c.Authn = registrants
		c.Cache = cache.New(r.t.TempDir(), r.s, c.Guard, cache.Options{})
		if change != nil {
			change(c)
		}
	})
}

func sendJSON(e *env, path, token string, body fields, credentials ...string) response {
	e.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	return sendRaw(e, path, token, content{"application/json", string(b)}, credentials...)
}

type content struct{ mediaType, body string }

func sendRaw(e *env, path, token string, c content, credentials ...string) response {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), "POST", e.srv.URL+path, strings.NewReader(c.body))
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if c.mediaType != "" {
		req.Header.Set("Content-Type", c.mediaType)
	}
	for _, credential := range credentials {
		req.Header.Add(forgeclient.Header, credential)
	}
	return e.send(req)
}

func checkRegistration(t *testing.T, name string, r response, want storageapiv1.Registration) {
	t.Helper()
	if r.status != http.StatusOK {
		t.Errorf("%s: status %d, want 200: %s", name, r.status, r.body)
		return
	}
	var got storageapiv1.Registration
	r.decode(t, http.StatusOK, &got)
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("%s: got %+v, want %+v", name, got, want)
	}
}

// unchanged fails the test if fn commits to acme/app.
func (r *registrationEnv) unchanged(name string, fn func()) {
	r.t.Helper()
	before := read(r.t, r.env, r.repoID).Version
	fn()
	if read(r.t, r.env, r.repoID).Version != before {
		r.t.Errorf("%s: the manifest changed", name)
	}
}

// push moves a ref to a commit that the repository has, as another pod does.
func (r *registrationEnv) push(u *margitv1.RefUpdate) error {
	r.t.Helper()
	none := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	_, err := r.registrar().WAL.PushReview(r.t.Context(), wal.Actor{}, r.repoID, read(r.t, r.env, r.repoID), []*margitv1.RefUpdate{u}, nil, nil, none)
	return err
}

// The person comes from the credential and is signed into the entry. The same
// request again returns the same registration without a commit, also after a branch
// has moved.
func TestRegisterRoutes(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.registering(nil)
	for _, w := range r.writes() {
		res := sendJSON(e, w.path, "carol", w.body, forgeCredential)
		checkRegistration(t, w.name, res, w.want)
		entry := lastEntry(t, r.s, r.repoID)
		if entry.GetActor() != carol || entry.GetActorAccountId() != carolID || entry.GetActorTokenId() != registrants.tokens["carol"].TokenID ||
			entry.GetRequestId() == "" || entry.GetRequestId() != res.header.Get("X-Request-Id") ||
			(entry.GetRegisterPullRequest() != nil) != (w.name == "first") || (entry.GetRegisterVersion() != nil) != (w.name == "later") {
			t.Errorf("%s: entry %v, want a registration by carol", w.name, entry)
		}
		got := getWithForge(r.env, registrationPath("app", w.want.PullRequestId, thirdVersionID, r.query()), "reader", forgeCredential)
		checkRegistration(t, w.name+", read back", got, w.want)
	}

	if err := r.push(&margitv1.RefUpdate{Ref: []byte("refs/heads/main"), OldOid: r.second.TargetOid, NewOid: r.second.MergeBase}); err != nil {
		t.Fatal(err)
	}
	r.unchanged("again", func() {
		for _, w := range r.writes() {
			checkRegistration(t, w.name+", again", sendJSON(r.registering(nil), w.path, "carol", w.body, forgeCredential), w.want)
		}
	})
}

// The person needs Write and an account, and the forge its own credential. All of it
// is decided before the body is read, and neither credential stands in for the other.
func TestRegisterPermissions(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.registering(nil)
	r.unchanged("refused callers", func() {
		for _, w := range r.writes() {
			for token, want := range map[string]int{
				"": http.StatusUnauthorized, "nope": http.StatusUnauthorized, forgeCredential: http.StatusUnauthorized,
				"reads": http.StatusForbidden, "unscoped": http.StatusForbidden, "hostonly": http.StatusForbidden,
				"robot": http.StatusForbidden, "unbound": http.StatusForbidden,
			} {
				checkCode(t, w.name+", "+token, sendJSON(e, w.path, token, w.body, forgeCredential), want, "")
				checkCode(t, w.name+", malformed, "+token, sendRaw(e, w.path, token, content{"text/plain", "{"}, forgeCredential), want, "")
			}
			for name, credentials := range map[string][]string{
				"none":                         nil,
				"another secret":               {"forge:" + secret(3)},
				"client of another repository": {"narrow:" + secret(2)},
				"repeated":                     {forgeCredential, forgeCredential},
				"access token":                 {"carol"},
			} {
				checkCode(t, w.name+", "+name, sendJSON(e, w.path, "carol", w.body, credentials...), http.StatusForbidden, "invalid_forge_client")
				checkCode(t, w.name+", malformed, "+name, sendRaw(e, w.path, "carol", content{"text/plain", "{"}, credentials...), http.StatusForbidden, "invalid_forge_client")
			}
			closed := r.registering(func(c *storageapi.Config) { c.ForgeClients = nil })
			checkCode(t, w.name+", no client file", sendJSON(closed, w.path, "carol", w.body, forgeCredential), http.StatusForbidden, "invalid_forge_client")
		}
	})
}

func TestRegisterNeedsBearer(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.registering(func(c *storageapi.Config) {
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) { return registrants.tokens["carol"], carolID, nil })
	})
	for _, w := range r.writes() {
		b, err := json.Marshal(w.body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", e.srv.URL+w.path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(forgeclient.Header, forgeCredential)
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth("carol", "carol")
		r.unchanged("Basic", func() { checkCode(t, w.name, e.send(req), http.StatusUnauthorized, "") })
	}
}

// authnAccount authenticates with a function that also returns an account.
type authnAccount func(*http.Request) (authn.Principal, string, error)

func (f authnAccount) Authenticate(r *http.Request) (authn.Principal, string, error) { return f(r) }

func TestRegisterBody(t *testing.T) {
	const jsonType = "application/json"
	r := newRegistrationEnv(t)
	e := r.registering(nil)
	r.unchanged("refused bodies", func() {
		for _, w := range r.writes() {
			for name, tc := range map[string]struct {
				contentType, body string
				want              int
			}{
				"text":      {"text/plain", `{}`, http.StatusUnsupportedMediaType},
				"too large": {jsonType, `{` + strings.Repeat(" ", 64<<10) + `}`, http.StatusRequestEntityTooLarge},
				"malformed": {jsonType, `{`, http.StatusBadRequest},
				"null":      {jsonType, `null`, http.StatusBadRequest},
				"repeated":  {jsonType, `{"marker":"a","marker":"a"}`, http.StatusBadRequest},
				"empty":     {jsonType, `{}`, http.StatusUnprocessableEntity},
			} {
				checkCode(t, w.name+", "+name, sendRaw(e, w.path, "carol", content{tc.contentType, tc.body}, forgeCredential), tc.want, "")
			}

			// Nobody can name who registers.
			for _, field := range []string{"opener_account_id", "opener_subject", "author_account_id", "author_subject", "account_id"} {
				checkCode(t, w.name+", "+field, sendJSON(e, w.path, "carol", w.body.with(field, aliceID), forgeCredential), http.StatusBadRequest, "")
			}

			// Nor can a person register an automatic version.
			checkCode(t, w.name+", automatic", sendJSON(e, w.path, "carol", w.body.with("automatic", true), forgeCredential), http.StatusBadRequest, "")
			for field := range w.body {
				missing := maps.Clone(w.body)
				delete(missing, field)
				checkCode(t, w.name+", no "+field, sendJSON(e, w.path, "carol", missing, forgeCredential), http.StatusUnprocessableEntity, "")
				checkCode(t, w.name+", null "+field, sendJSON(e, w.path, "carol", w.body.with(field, nil), forgeCredential), http.StatusUnprocessableEntity, "")
			}
			for field, v := range map[string]string{
				"repository_id": strings.ToLower(r.repoID), "version_id": "1", "source_oid": "refs/heads/main",
				"target_oid": strings.ToUpper(r.second.TargetOid), "merge_base": r.second.MergeBase[1:],
			} {
				checkCode(t, w.name+", invalid "+field, sendJSON(e, w.path, "carol", w.body.with(field, v), forgeCredential), http.StatusUnprocessableEntity, "")

				// The form of every value comes before the repository's ID.
				if field != "repository_id" {
					body := w.body.with(field, v).with("repository_id", r.other)
					checkCode(t, w.name+", another repository's ID and invalid "+field, sendJSON(e, w.path, "carol", body, forgeCredential), http.StatusUnprocessableEntity, "")
				}
			}
		}
		first := r.writes()[0]
		for name, ref := range map[string]string{"tag": "refs/tags/v1", "short": "main", "same": "refs/heads/main", "long": "refs/heads/" + strings.Repeat("a", 990)} {
			checkCode(t, name, sendJSON(e, first.path, "carol", first.body.with("source_ref_raw", []byte(ref)), forgeCredential), http.StatusUnprocessableEntity, "")
		}
		checkCode(t, "not base64", sendJSON(e, first.path, "carol", first.body.with("source_ref_raw", "refs/heads/main!"), forgeCredential), http.StatusBadRequest, "")
		checkCode(t, "pull request ID in the path", sendJSON(e, registerPath+"/1/versions", "carol", r.writes()[1].body, forgeCredential), http.StatusUnprocessableEntity, "")
	})
}

// Each reason that a registration can't be made has its own code, so the forge knows
// which ones end a pending registration.
func TestRegisterRefused(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.registering(nil)
	noMarker := r.pod("", func(c *storageapi.Config) { c.Authn = registrants })
	restored := r.pod(restoredMarker, func(c *storageapi.Config) { c.Authn = registrants })
	r.unchanged("refusals", func() {
		for _, w := range r.writes() {
			conflict := func(name string, e *env, body fields) {
				t.Helper()
				checkCode(t, w.name+", "+name, sendJSON(e, w.path, "carol", body, forgeCredential), http.StatusConflict, "registration_refused")
			}
			conflict("another repository's ID", e, w.body.with("repository_id", r.other))
			conflict("another marker", e, w.body.with("marker", restoredMarker))
			conflict("pod without a marker", noMarker, w.body)
			conflict("restored pod", restored, w.body)
			conflict("old source", e, w.body.with("source_oid", r.first.SourceOid))
			conflict("old target", e, w.body.with("target_oid", r.first.MergeBase))
			conflict("another merge base", e, w.body.with("merge_base", r.first.TargetOid))
		}
		first, later := r.writes()[0], r.writes()[1]
		for name, res := range map[string]response{
			"pull request of someone else": sendJSON(e, first.path, "carol", first.body.with("pull_request_id", pullRequestID).with("version_id", firstVersionID), forgeCredential),
			"version of someone else":      sendJSON(e, later.path, "carol", later.body.with("version_id", secondVersionID), forgeCredential),
		} {
			checkCode(t, name, res, http.StatusConflict, "registration_mismatch")
		}
		checkCode(t, "unregistered pull request", sendJSON(e, registerPath+"/"+unknownID+"/versions", "carol", later.body, forgeCredential), http.StatusNotFound, "not_registered")
		checkCode(t, "missing repository", sendJSON(e, "/-/api/v1/repos/acme/ghost/review/pull-requests", "carol", first.body, forgeCredential), http.StatusNotFound, "")
	})
}

// podStore calls before ahead of each manifest CAS of a pod.
type podStore struct {
	*fake.Store
	key    string
	before func()
}

func (s *podStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == s.key {
		s.before()
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

// racing makes the pod's writer call before ahead of each CAS.
func (r *registrationEnv) racing(c *storageapi.Config, before func()) {
	c.WAL = wal.NewWriter(&podStore{r.s, manifest.Key(r.repoID), before}, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{r.repoID: reviewMarker})
}

// commit flips the visibility, which no registrant's access depends on, and so takes
// the next seq.
func (r *registrationEnv) commit() {
	v := margitv1.Visibility_VISIBILITY_PUBLIC
	if manifest.Public(read(r.t, r.env, r.repoID).Manifest.GetVisibility()) {
		v = margitv1.Visibility_VISIBILITY_PRIVATE
	}
	r.setVisibility(v)
}

// Every attempt checks the whole access again, before it reads the manifest and
// before it commits or answers with an existing registration. A failed check is
// answered as one, even if its error looks like an outcome of the commit.
func TestRegisterReauthorized(t *testing.T) {
	carolNow := registrants.tokens["carol"]
	renewed := carolNow
	renewed.TokenID = "01JF0000000000000000000005"
	for name, tc := range map[string]struct {
		p       authn.Principal
		account string
		err     error
		want    int
	}{
		"revoked or suspended":     {authn.Principal{}, "", authn.ErrUnauthenticated, http.StatusUnauthorized},
		"anonymous":                {authn.Principal{}, "", nil, http.StatusUnauthorized},
		"no scope":                 {registrants.tokens["unscoped"], carolID, nil, http.StatusForbidden},
		"account gone":             {carolNow, "", nil, http.StatusForbidden},
		"another account":          {carolNow, bobID, nil, http.StatusForbidden},
		"another login":            {registrants.tokens["alice"], carolID, nil, http.StatusForbidden},
		"another token":            {renewed, carolID, nil, http.StatusForbidden},
		"no decision":              {authn.Principal{}, "", errors.New("directory down"), http.StatusInternalServerError},
		"error like a conflict":    {authn.Principal{}, "", fmt.Errorf("directory: %w", wal.ErrConflict), http.StatusInternalServerError},
		"error like unknown":       {authn.Principal{}, "", fmt.Errorf("directory: %w", wal.ErrUnknownOutcome), http.StatusInternalServerError},
		"error like not available": {authn.Principal{}, "", fmt.Errorf("directory: %w", wal.ErrReviewUnavailable), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRegistrationEnv(t)
			calls, changed, cas := 0, 0, 0
			e := r.registering(func(c *storageapi.Config) {
				c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
					if calls++; calls == changed {
						return tc.p, tc.account, tc.err
					}
					return carolNow, carolID, nil
				})
				r.racing(c, func() {
					if cas++; cas == 1 {
						r.commit()
					}
				})
			})

			// The route checks once, and each attempt twice.
			for _, w := range r.writes() {
				for changed = 2; changed <= 5; changed++ {
					calls, cas = 0, 0
					res := sendJSON(e, w.path, "carol", w.body, forgeCredential)
					checkCode(t, fmt.Sprintf("%s, check %d", w.name, changed), res, tc.want, "")
					if wantCAS := (changed - 2) / 2; calls != changed || cas != wantCAS {
						t.Errorf("%s, check %d: %d checks and %d CASes, want %d", w.name, changed, calls, cas, wantCAS)
					}
				}
				changed = 0
				checkRegistration(t, w.name, sendJSON(e, w.path, "carol", w.body, forgeCredential), w.want)
				r.unchanged("again", func() {
					for changed = 2; changed <= 3; changed++ {
						calls = 0
						checkCode(t, fmt.Sprintf("%s again, check %d", w.name, changed), sendJSON(e, w.path, "carol", w.body, forgeCredential), tc.want, "")
					}
				})
			}
		})
	}
}

// Access is decided on the repository as it is during the attempt, and not as the
// request found it, also when the registration exists.
func TestRegisterTurnedPrivate(t *testing.T) {
	publicOnly := authz.Func(func(_ context.Context, p authn.Principal, _ string, _ authz.Action, res authz.Resource) (bool, error) {
		return res.Public && !p.Anonymous(), nil
	})
	for _, again := range []bool{false, true} {
		for i, during := range []string{"before the first attempt", "during the first CAS"} {
			if again && i == 1 {
				continue // It sends no CAS.
			}
			r := newRegistrationEnv(t)
			for _, w := range r.writes() {
				r.setVisibility(margitv1.Visibility_VISIBILITY_PUBLIC)
				if again {
					checkRegistration(t, w.name, sendJSON(r.registering(nil), w.path, "carol", w.body, forgeCredential), w.want)
				}
				var once sync.Once
				turn := func() { once.Do(func() { r.setVisibility(margitv1.Visibility_VISIBILITY_PRIVATE) }) }
				clients := r.publicPod(publicOnly, func(c *storageapi.Config) {
					if i == 1 {
						r.racing(c, turn)
						return
					}
					loaded, ok := c.ForgeClients.(*forgeclient.Clients)
					if !ok {
						t.Fatalf("ForgeClients is a %T", c.ForgeClients)
					}
					c.ForgeClients = &afterAuthorization{Clients: loaded, fn: turn}
				})
				checkCode(t, fmt.Sprintf("%s, again %v, private %s", w.name, again, during), sendJSON(clients, w.path, "carol", w.body, forgeCredential), http.StatusForbidden, "")
			}
		}
	}
}

// publicPod is registering with another authorizer.
func (r *registrationEnv) publicPod(az authz.Authorizer, change func(*storageapi.Config)) *env {
	r.t.Helper()
	return r.registering(func(c *storageapi.Config) {
		c.Authz = az
		change(c)
	})
}

// A lost race is tried again, and one that is lost every time is a conflict and not
// a failed access check.
func TestRegisterConflict(t *testing.T) {
	r := newRegistrationEnv(t)
	losses, cas := 0, 0
	e := r.registering(func(c *storageapi.Config) {
		r.racing(c, func() {
			if cas++; cas <= losses {
				r.commit()
			}
		})
	})
	for _, w := range r.writes() {
		losses, cas = 100, 0
		checkCode(t, w.name, sendJSON(e, w.path, "carol", w.body, forgeCredential), http.StatusConflict, "registration_conflict")
		if cas != 6 {
			t.Errorf("%s: %d CASes, want 6", w.name, cas)
		}
		losses, cas = 1, 0
		checkRegistration(t, w.name+", one lost race", sendJSON(e, w.path, "carol", w.body, forgeCredential), w.want)
	}
}

// After a reply that says the outcome is unknown, the registration can be read by its
// IDs, and the same request finds it.
func TestRegisterUnknownOutcome(t *testing.T) {
	r := newRegistrationEnv(t)
	key := manifest.Key(r.repoID)
	armed := false
	e := r.registering(func(c *storageapi.Config) {
		r.racing(c, func() {
			if armed {
				armed = false
				r.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
				r.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
			}
		})
	})
	for _, w := range r.writes() {
		armed = true
		checkCode(t, w.name, sendJSON(e, w.path, "carol", w.body, forgeCredential), http.StatusServiceUnavailable, "outcome_unknown")
		r.unchanged("recovery", func() {
			got := getWithForge(r.env, registrationPath("app", w.want.PullRequestId, thirdVersionID, r.query()), "reader", forgeCredential)
			checkRegistration(t, w.name+", read", got, w.want)
			checkRegistration(t, w.name+", sent again", sendJSON(e, w.path, "carol", w.body, forgeCredential), w.want)
			checkCode(t, w.name+", sent by someone else", sendJSON(e, w.path, "alice", w.body, forgeCredential), http.StatusConflict, "registration_mismatch")
		})
	}
}

// A pod that was suspended for a day before its first CAS sends none, which is a time
// limit. If it was suspended before a resend, the first CAS can still land.
func TestRegisterCommitDelay(t *testing.T) {
	r := newRegistrationEnv(t)
	start := time.Now()
	readings, suspended := 0, 0
	e := r.registering(func(c *storageapi.Config) {
		// The writer reads the clock before its first upload and before each CAS.
		c.WAL = wal.NewWriter(r.s, c.Guard, signingtest.Signer(), func() time.Time {
			if readings++; readings >= suspended {
				return clocktest.Suspend(start, wal.MaxCommitDelay)
			}
			return start
		}).WithReviewMarkers(map[string]string{r.repoID: reviewMarker})
	})
	for _, w := range r.writes() {
		r.unchanged(w.name, func() {
			readings, suspended = 0, 2
			checkCode(t, w.name+", first CAS", sendJSON(e, w.path, "carol", w.body, forgeCredential), http.StatusServiceUnavailable, "")

			readings, suspended = 0, 3
			r.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(r.repoID), Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
			checkCode(t, w.name+", resend", sendJSON(e, w.path, "carol", w.body, forgeCredential), http.StatusServiceUnavailable, "outcome_unknown")
			if readings != 3 {
				t.Errorf("%s, resend: %d clock readings, want 3", w.name, readings)
			}
		})
	}
}

// fill adds long branches until the manifest has no room for a registration. room
// deletes the first of them, which makes room for many.
func (r *registrationEnv) fill() {
	r.t.Helper()
	for i := 0; ; i++ {
		free := wal.MaxManifestSize - manifest.Size(read(r.t, r.env, r.repoID).Manifest)
		if free < 100 {
			return
		}
		name := fmt.Sprintf("%s%03d", fillerPrefix, i)
		if pad := min(free-300, 500_000); pad > 0 {
			name += strings.Repeat("f", pad)
		}
		if err := r.push(&margitv1.RefUpdate{Ref: []byte(name), NewOid: r.second.MergeBase}); errors.Is(err, wal.ErrManifestTooLarge) {
			return
		} else if err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *registrationEnv) room() {
	r.t.Helper()
	for _, ref := range read(r.t, r.env, r.repoID).Manifest.GetRefs() {
		if bytes.HasPrefix(ref.GetName(), []byte(fillerPrefix)) {
			if err := r.push(&margitv1.RefUpdate{Ref: ref.GetName(), OldOid: ref.GetOid()}); err != nil {
				r.t.Fatal(err)
			}
			return
		}
	}
	r.t.Fatal("the manifest isn't filled")
}

// A manifest without room refuses a new registration with its own code and still
// answers for one that exists.
func TestRegisterManifestTooLarge(t *testing.T) {
	r := newRegistrationEnv(t)
	first, later := r.writes()[0], r.writes()[1]
	e := r.registering(nil)
	checkRegistration(t, "with room", sendJSON(e, first.path, "carol", first.body, forgeCredential), first.want)

	r.fill()
	r.unchanged("at the cap", func() {
		checkCode(t, "later", sendJSON(e, later.path, "carol", later.body, forgeCredential), http.StatusConflict, "manifest_too_large")
		checkRegistration(t, "again", sendJSON(e, first.path, "carol", first.body, forgeCredential), first.want)
	})
}

// Git needs a read slot, and a registration that exists needs none.
func TestRegisterTakesReadSlot(t *testing.T) {
	r := newRegistrationEnv(t)
	slots := make(chan struct{}, 1)
	e := r.registering(func(c *storageapi.Config) { c.ReadSlots = slots })
	first, later := r.writes()[0], r.writes()[1]
	checkRegistration(t, "free slot", sendJSON(e, first.path, "carol", first.body, forgeCredential), first.want)
	if len(slots) != 0 {
		t.Fatal("the slot is still held")
	}

	defer storageapi.SetReadWait(100 * time.Millisecond)()
	slots <- struct{}{}
	r.unchanged("no slot", func() {
		res := sendJSON(e, later.path, "carol", later.body, forgeCredential)
		checkCode(t, "no slot", res, http.StatusTooManyRequests, "")
		if res.header.Get("Retry-After") != "10" || !res.close {
			t.Errorf("Retry-After %q, close %v, want 10 and a closed connection", res.header.Get("Retry-After"), res.close)
		}
		checkRegistration(t, "again", sendJSON(e, first.path, "carol", first.body, forgeCredential), first.want)
	})
	<-slots
	checkRegistration(t, "slot freed", sendJSON(e, later.path, "carol", later.body, forgeCredential), later.want)
}

// Neither credential reaches the log or a response, and a denial is logged.
func TestRegisterNoLeaks(t *testing.T) {
	const bearer = "bearer-secret-7f3a"
	r := newRegistrationEnv(t)
	var log lockedBuffer
	var out strings.Builder
	change := func(p, account string) *env {
		return r.registering(func(c *storageapi.Config) {
			c.Authn = accountTokens{tokens{bearer: registrants.tokens[p]}, map[string]string{bearer: account}}
			c.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		})
	}
	for _, w := range r.writes() {
		for _, res := range []response{
			sendJSON(change("carol", carolID), w.path, bearer, w.body, "forge:"+secret(3)),
			sendJSON(change("robot", ""), w.path, bearer, w.body, forgeCredential),
			sendJSON(change("carol", carolID), w.path, bearer, w.body.with("marker", "initial"), forgeCredential),
			sendJSON(change("carol", carolID), w.path, bearer, w.body, forgeCredential),
		} {
			out.Write(res.body)
		}
	}
	if !strings.Contains(log.String(), "request denied") || !strings.Contains(log.String(), "review unavailable") {
		t.Errorf("the log lacks a refusal:\n%s", log.String())
	}
	out.WriteString(log.String())
	for _, s := range []string{bearer, secret(1), secret(3)} {
		if strings.Contains(out.String(), s) {
			t.Errorf("log or response holds %q:\n%s", s, out.String())
		}
	}
}
