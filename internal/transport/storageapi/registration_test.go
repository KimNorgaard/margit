package storageapi_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	reviewMarker   = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	restoredMarker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	otherPull      = "01ARYZ6S41TSV4RRFFQ69G5FP2"
	latePull       = "01ARYZ6S41TSV4RRFFQ69G5FP3"
	bobID          = "01JF000000000000000000000B"

	// featureRef isn't valid UTF-8.
	featureRef = "refs/heads/caf\xe9"
)

// registrationReaders authenticate without an account ID, because reading a
// registration needs none.
var registrationReaders = tokens{
	"reader":     {Subject: alice, TokenID: "01JF0000000000000000000009", Scopes: []string{"acme/app:read"}},
	"orgreader":  {Subject: bob, Scopes: []string{"acme/*:read"}},
	"ci":         {Subject: "serviceaccount:ci", Scopes: []string{"acme/app:read"}},
	"unscoped":   {Subject: alice, TokenID: "01JF0000000000000000000008"},
	"elsewhere":  {Subject: alice, Scopes: []string{"other/*:admin"}},
	"hostadmin":  {Subject: "serviceaccount:admin", Scopes: []string{"host:admin"}},
	"otheradmin": {Subject: "serviceaccount:other", Scopes: []string{"acme/other:admin"}},
}

// registrationEnv is the private acme/app, which has pull request pullRequestID
// with two versions and otherPull with one, and acme/other without review.
type registrationEnv struct {
	*env
	t             *testing.T
	repoID, other string
	first, second storageapiv1.Registration

	// enabledSeq is the seq at which review was enabled, and the last move of main.
	enabledSeq uint64
}

func newRegistrationEnv(t *testing.T) *registrationEnv {
	t.Helper()
	e := newEnv(t, builtin.New())
	e.org("acme")
	r := &registrationEnv{env: e, t: t, repoID: e.repo("acme", "app", false), other: e.repo("acme", "other", true)}

	src := e.source(r.repoID)
	base := src.commit(src.tree("100644 blob " + src.blob("base") + "\tf"))
	target := src.commit(src.tree("100644 blob "+src.blob("target")+"\tf"), base)
	source := src.commit(src.tree("100644 blob "+src.blob("source")+"\tf"), base)
	next := src.commit(src.tree("100644 blob "+src.blob("next")+"\tf"), source)
	src.push("refs/heads/main", target)
	src.push(featureRef, source)
	r.enabledSeq = waltest.EnableReview(t, e.s, signingtest.Signer(), r.repoID, reviewMarker).Manifest.GetSeq()

	reg := r.registrar()
	open := func(id, version string) {
		t.Helper()
		if _, err := reg.PullRequest(t.Context(), registrant(alice, aliceID), r.repoID, r.id(id, version), []byte(featureRef), []byte("refs/heads/main"),
			register.Comparison{SourceOID: source, TargetOID: target, MergeBase: base}); err != nil {
			t.Fatal(err)
		}
	}
	open(pullRequestID, firstVersionID)
	open(otherPull, secondVersionID)

	// Push through a writer with the marker, which has to advance the index.
	e.w = reg.WAL
	pushReviewed(t, r, source, next, src)
	if _, err := reg.Version(t.Context(), registrant(bob, bobID), r.repoID, r.id(pullRequestID, secondVersionID),
		register.Comparison{SourceOID: next, TargetOID: target, MergeBase: base}); err != nil {
		t.Fatal(err)
	}

	r.first = storageapiv1.Registration{
		RepositoryId: r.repoID, Marker: reviewMarker, PullRequestId: pullRequestID, VersionId: firstVersionID,
		OpenerAccountId: aliceID, OpenerSubject: alice,
		SourceRef: "refs/heads/caf\uFFFD", SourceRefRaw: []byte(featureRef), TargetRef: "refs/heads/main", TargetRefRaw: []byte("refs/heads/main"),
		FirstVersionId: firstVersionID, AuthorAccountId: aliceID, AuthorSubject: alice,
		SourceOid: source, TargetOid: target, MergeBase: base,
	}
	r.second = r.first
	r.second.VersionId, r.second.AuthorAccountId, r.second.AuthorSubject, r.second.SourceOid = secondVersionID, bobID, bob, next
	r.srv = r.pod(reviewMarker, nil).srv
	return r
}

// pushReviewed moves featureRef from old to next as another push does, with the
// commit it introduces.
func pushReviewed(t *testing.T, r *registrationEnv, old, next string, src *source) {
	t.Helper()
	data, index := src.packOf(src.objects(next, src.objects(old)...)...)
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return []wal.IntroducedCommit{{OID: next}}, nil
	}}
	update := &margitv1.RefUpdate{Ref: []byte(featureRef), OldOid: old, NewOid: next}
	if _, err := r.w.PushReview(t.Context(), wal.Actor{Subject: bob, AccountID: bobID}, r.repoID, read(t, r.env, r.repoID),
		[]*margitv1.RefUpdate{update}, &wal.Pack{Data: strings.NewReader(string(data)), Index: strings.NewReader(string(index))}, nil, review); err != nil {
		t.Fatal(err)
	}
}

func registrant(subject, account string) register.Caller {
	a := wal.Actor{Subject: subject, AccountID: account}
	return register.Caller{Actor: a, Authorize: func(context.Context) (wal.Actor, error) { return a, nil }}
}

func (r *registrationEnv) id(pullRequest, version string) register.ID {
	return register.ID{RepositoryID: r.repoID, Marker: reviewMarker, PullRequestID: pullRequest, VersionID: version}
}

// registrar writes as another pod does.
func (r *registrationEnv) registrar() register.Registrar {
	g := wal.NewGuard(r.s, signingtest.Verifier(r.t, fake.New(time.Now)))
	w := wal.NewWriter(r.s, g, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{r.repoID: reviewMarker})
	return register.Registrar{Guard: g, WAL: w, Cache: cache.New(r.t.TempDir(), r.s, g, cache.Options{}), Git: gitexectest.Runner()}
}

// pod starts a pod on the same bucket with marker for both repositories. The
// client forge may act on acme/app and acme/other, and narrow only on acme/other.
func (r *registrationEnv) pod(marker string, change func(*storageapi.Config)) *env {
	r.t.Helper()
	digest := func(c byte) string {
		return fmt.Sprintf("%x", sha512.Sum384([]byte(strings.Repeat(string(rune(c)), 32))))
	}
	clients, err := forgeclient.Parse(fmt.Appendf(nil,
		`{"clients": [{"id": "forge", "secret_sha384": [%q], "repositories": [%q, %q]}, {"id": "narrow", "secret_sha384": [%q], "repositories": [%q]}]}`,
		digest(1), r.repoID, r.other, digest(2), r.other))
	if err != nil {
		r.t.Fatal(err)
	}
	return newEnvWith(r.t, builtin.New(), func(c *storageapi.Config) {
		c.Store, c.Guard = r.s, wal.NewGuard(r.s, signingtest.Verifier(r.t, fake.New(time.Now)))
		c.Cache = cache.New(r.t.TempDir(), r.s, c.Guard, cache.Options{})
		c.WAL = wal.NewWriter(r.s, c.Guard, signingtest.Signer(), time.Now)
		if marker != "" {
			c.WAL = c.WAL.WithReviewMarkers(map[string]string{r.repoID: marker, r.other: marker})
		}
		c.Authn, c.ForgeClients = registrationReaders, clients
		if change != nil {
			change(c)
		}
	})
}

// openLate registers latePull, as another pod does, with the commits of r.second.
func (r *registrationEnv) openLate() {
	r.t.Helper()
	if _, err := r.registrar().PullRequest(r.t.Context(), registrant(bob, bobID), r.repoID, r.id(latePull, firstVersionID), []byte(featureRef), []byte("refs/heads/main"),
		register.Comparison{SourceOID: r.second.SourceOid, TargetOID: r.second.TargetOid, MergeBase: r.second.MergeBase}); err != nil {
		r.t.Error(err)
	}
}

func (r *registrationEnv) setVisibility(v margitv1.Visibility) {
	r.t.Helper()
	if _, err := r.registrar().WAL.SetVisibility(r.t.Context(), wal.Actor{}, r.repoID, read(r.t, r.env, r.repoID), v); err != nil {
		r.t.Error(err)
	}
}

func registrationPath(repo, pullRequest, version string, query neturl.Values) string {
	return "/-/api/v1/repos/acme/" + repo + "/review/pull-requests/" + pullRequest + "/versions/" + version + "?" + query.Encode()
}

func (r *registrationEnv) query() neturl.Values {
	return neturl.Values{"repository_id": {r.repoID}, "marker": {reviewMarker}}
}

// path names the first version of pullRequestID.
func (r *registrationEnv) path() string {
	return registrationPath("app", pullRequestID, firstVersionID, r.query())
}

func getWithForge(e *env, path, token string, credentials ...string) response {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), "GET", e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, c := range credentials {
		req.Header.Add(forgeclient.Header, c)
	}
	return e.send(req)
}

var forgeCredential = "forge:" + secret(1)

// checkCode fails t unless r is an error with exactly this status and code. An
// empty code means none.
func checkCode(t *testing.T, name string, r response, status int, code string) {
	t.Helper()
	var got storageapiv1.Error
	r.decode(t, status, &got)
	if (got.Code == nil) != (code == "") || got.Code != nil && *got.Code != code || got.Message == "" || got.RequestId == "" {
		t.Errorf("%s: body %s, want the code %q", name, r.body, code)
	}
	for _, s := range []string{aliceID, bobID, alice, bob, "refs/heads/"} {
		if strings.Contains(string(r.body), s) {
			t.Errorf("%s: body %s holds %q", name, r.body, s)
		}
	}
}

// Every registered value comes back, also after the branch has moved, and for a
// caller without a human account.
func TestGetRegistration(t *testing.T) {
	r := newRegistrationEnv(t)
	for _, token := range []string{"reader", "orgreader", "ci"} {
		for _, want := range []storageapiv1.Registration{r.first, r.second} {
			var got storageapiv1.Registration
			res := getWithForge(r.env, registrationPath("app", pullRequestID, want.VersionId, r.query()), token, forgeCredential)
			res.decode(t, http.StatusOK, &got)
			if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
				t.Errorf("%s: got %+v, want %+v", token, got, want)
			}
		}
	}
}

// IDs that aren't registered together are absent, with a code that a missing
// repository doesn't have.
func TestGetRegistrationAbsent(t *testing.T) {
	r := newRegistrationEnv(t)
	for name, ids := range map[string][2]string{
		"unknown pull request":            {unknownID, firstVersionID},
		"unknown version":                 {pullRequestID, unknownID},
		"version of another pull request": {otherPull, firstVersionID},
		"swapped IDs":                     {firstVersionID, pullRequestID},
	} {
		checkCode(t, name, getWithForge(r.env, registrationPath("app", ids[0], ids[1], r.query()), "reader", forgeCredential), http.StatusNotFound, "not_registered")
	}
	checkCode(t, "missing repository", getWithForge(r.env, registrationPath("ghost", pullRequestID, firstVersionID, r.query()), "orgreader", forgeCredential), http.StatusNotFound, "")
}

// The caller's own access is decided first, then the forge credential, and the
// IDs last. Neither credential stands in for the other.
func TestGetRegistrationPermissions(t *testing.T) {
	r := newRegistrationEnv(t)
	public := registrationPath("other", pullRequestID, firstVersionID, neturl.Values{"repository_id": {r.other}, "marker": {reviewMarker}})
	missing := registrationPath("ghost", pullRequestID, firstVersionID, r.query())
	for _, tc := range []struct {
		name, path, token string
		want              int
	}{
		{"anonymous", r.path(), "", http.StatusUnauthorized},
		{"anonymous on a public repository", public, "", http.StatusUnauthorized},
		{"unknown token", r.path(), "nope", http.StatusUnauthorized},
		{"forge credential as token", r.path(), forgeCredential, http.StatusUnauthorized},
		{"no scope", r.path(), "unscoped", http.StatusForbidden},
		{"scope for another organization", r.path(), "elsewhere", http.StatusForbidden},
		{"admin of another repository", r.path(), "otheradmin", http.StatusForbidden},
		{"host admin", r.path(), "hostadmin", http.StatusForbidden},
		{"missing repository, no access", missing, "reader", http.StatusForbidden},
	} {
		checkCode(t, tc.name, getWithForge(r.env, tc.path, tc.token, forgeCredential), tc.want, "")
		checkCode(t, tc.name+", no credential", getWithForge(r.env, tc.path, tc.token), tc.want, "")
	}

	malformed := registrationPath("app", "x", "y", nil)
	for name, credentials := range map[string][]string{
		"none":                         nil,
		"empty":                        {""},
		"another secret":               {"forge:" + secret(3)},
		"secret of another client":     {"forge:" + secret(2)},
		"client of another repository": {"narrow:" + secret(2)},
		"unknown client":               {"nobody:" + secret(1)},
		"secret only":                  {secret(1)},
		"repeated":                     {forgeCredential, forgeCredential},
		"access token":                 {"reader"},
	} {
		for _, path := range []string{r.path(), malformed} {
			checkCode(t, name, getWithForge(r.env, path, "reader", credentials...), http.StatusForbidden, "invalid_forge_client")
		}
	}

	// serve passes a nil *Clients without a client file.
	for _, change := range []func(*storageapi.Config){
		func(c *storageapi.Config) { c.ForgeClients = nil },
		func(c *storageapi.Config) { c.ForgeClients = (*forgeclient.Clients)(nil) },
	} {
		checkCode(t, "no client file", getWithForge(r.pod(reviewMarker, change), r.path(), "reader", forgeCredential), http.StatusForbidden, "invalid_forge_client")
	}
}

func TestGetRegistrationNeedsBearer(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.pod(reviewMarker, func(c *storageapi.Config) {
		c.Authn = authnFunc(func(*http.Request) (authn.Principal, error) { return registrationReaders["reader"], nil })
	})
	req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+r.path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(forgeclient.Header, forgeCredential)
	req.SetBasicAuth("alice", "reader")
	checkCode(t, "Basic", e.send(req), http.StatusUnauthorized, "")
}

func TestGetRegistrationQuery(t *testing.T) {
	r := newRegistrationEnv(t)
	for name, change := range map[string]func(q neturl.Values){
		"no repository ID":        func(q neturl.Values) { q.Del("repository_id") },
		"empty repository ID":     func(q neturl.Values) { q.Set("repository_id", "") },
		"repeated repository ID":  func(q neturl.Values) { q.Add("repository_id", r.repoID) },
		"lowercase repository ID": func(q neturl.Values) { q.Set("repository_id", strings.ToLower(r.repoID)) },
		"no marker":               func(q neturl.Values) { q.Del("marker") },
		"empty marker":            func(q neturl.Values) { q.Set("marker", "") },
		"repeated marker":         func(q neturl.Values) { q.Add("marker", restoredMarker) },
	} {
		q := r.query()
		change(q)
		checkCode(t, name, getWithForge(r.env, registrationPath("app", pullRequestID, firstVersionID, q), "reader", forgeCredential), http.StatusUnprocessableEntity, "")
	}
	for name, ids := range map[string][2]string{
		"pull request ID":   {"1", firstVersionID},
		"version ID":        {pullRequestID, "1"},
		"lowercase version": {pullRequestID, strings.ToLower(firstVersionID)},
	} {
		checkCode(t, name, getWithForge(r.env, registrationPath("app", ids[0], ids[1], r.query()), "reader", forgeCredential), http.StatusUnprocessableEntity, "")
	}
	checkCode(t, "malformed query", getWithForge(r.env, r.path()+"&a;b", "reader", forgeCredential), http.StatusBadRequest, "")
}

// An index that may not answer is never reported as an absent registration.
func TestGetRegistrationUnavailable(t *testing.T) {
	r := newRegistrationEnv(t)
	with := func(name, value string) string {
		q := r.query()
		q.Set(name, value)
		return registrationPath("app", pullRequestID, firstVersionID, q)
	}
	conflict := func(name string, e *env, path string) {
		t.Helper()
		checkCode(t, name, getWithForge(e, path, "orgreader", forgeCredential), http.StatusConflict, "")
	}
	conflict("another repository's ID", r.env, with("repository_id", r.other))
	conflict("another marker", r.env, with("marker", "initial-01ARYZ6S41TSV4RRFFQ69G5FAW"))
	conflict("restored marker", r.env, with("marker", restoredMarker))
	conflict("malformed marker", r.env, with("marker", "initial"))
	conflict("review never enabled", r.env, registrationPath("other", pullRequestID, firstVersionID, neturl.Values{"repository_id": {r.other}, "marker": {reviewMarker}}))
	conflict("pod without a marker", r.pod("", nil), r.path())
	restored := r.pod(restoredMarker, nil)
	conflict("restored pod, old marker", restored, r.path())
	conflict("restored pod, its marker", restored, with("marker", restoredMarker))

	r.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	conflict("gap", r.env, r.path())
}

func (r *registrationEnv) comparePath() string {
	return "/-/api/v1/repos/acme/app/compare?base=refs/heads/main&head=" + r.second.SourceOid
}

// comparisonReview returns the JSON of review in a comparison in acme/app that asks
// for it, or "absent".
func (r *registrationEnv) comparisonReview(e *env, token string) string {
	r.t.Helper()
	var got map[string]jsontext.Value
	e.do("GET", r.comparePath()+"&review=true", token, "").decode(r.t, http.StatusOK, &got)
	review, ok := got["review"]
	if !ok {
		return "absent"
	}
	return string(review)
}

// leaveGap changes the visibility to v under the restored marker, which leaves a gap
// in the index.
func (r *registrationEnv) leaveGap(v margitv1.Visibility) {
	r.t.Helper()
	w := r.registrar().WAL.WithReviewMarkers(map[string]string{r.repoID: restoredMarker})
	if _, err := w.SetVisibility(r.t.Context(), wal.Actor{}, r.repoID, read(r.t, r.env, r.repoID), v); err != nil {
		r.t.Error(err)
	}
}

func TestCompareReview(t *testing.T) {
	const ended, absent = `{"marker":null,"source_seq":null,"target_seq":null}`, "absent"
	r := newRegistrationEnv(t)

	// The path compares main with an object ID, which has no last move.
	enabled := fmt.Sprintf(`{"marker":%q,"source_seq":null,"target_seq":%d}`, reviewMarker, r.enabledSeq)
	check := func(name string, e *env, token, want string) {
		t.Helper()
		if got := r.comparisonReview(e, token); got != want {
			t.Errorf("%s: review of %q is %s, want %s", name, token, got, want)
		}
	}
	for _, token := range []string{"reader", "orgreader", "ci"} {
		check("same marker", r.env, token, enabled)
	}

	// A mistake in the marker file must not look like the end of review.
	check("pod without a marker", r.pod("", nil), "reader", enabled)
	check("pod with another marker", r.pod("initial-01ARYZ6S41TSV4RRFFQ69G5FAW", nil), "reader", enabled)
	restored := r.pod(restoredMarker, nil)
	check("restored pod", restored, "reader", ended)

	// unscoped reads only because the repository is public.
	r.setVisibility(margitv1.Visibility_VISIBILITY_PUBLIC)
	check("public", r.env, "unscoped", enabled)
	check("public", r.env, "", absent)
	check("public, restored pod", restored, "", absent)

	r.leaveGap(margitv1.Visibility_VISIBILITY_PRIVATE)
	check("gap", r.env, "reader", ended)
	check("gap, pod without a marker", r.pod("", nil), "reader", ended)
}

// Only review=true adds the marker, and only to the JSON. Any other value is refused,
// so that a client's mistake doesn't look like an older server.
func TestCompareReviewOptIn(t *testing.T) {
	r := newRegistrationEnv(t)
	plain := r.do("GET", r.comparePath(), "reader", "")
	var got map[string]jsontext.Value
	plain.decode(t, http.StatusOK, &got)
	if _, ok := got["review"]; ok {
		t.Errorf("a comparison without review=true has review: %s", plain.body)
	}
	for _, query := range []string{"review=", "review", "review=false", "review=TRUE", "review=1", "review=true&review=true", "review=false&review=true"} {
		if got := r.do("GET", r.comparePath()+"&"+query, "reader", ""); got.status != http.StatusUnprocessableEntity {
			t.Errorf("%s: status %d, want 422: %s", query, got.status, got.body)
		}
	}

	patch := func(path string) string {
		req, err := http.NewRequestWithContext(t.Context(), "GET", r.srv.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/plain")
		req.Header.Set("Authorization", "Bearer reader")
		got := r.send(req)
		if got.status != http.StatusOK {
			t.Fatalf("patch at %s: status %d: %s", path, got.status, got.body)
		}
		return string(got.body)
	}
	var both storageapiv1.Comparison
	r.do("GET", r.comparePath()+"&review=true&signatures=true", "reader", "").decode(t, http.StatusOK, &both)
	if both.Review == nil || len(both.Commits) == 0 || both.Commits[0].Signature == nil {
		t.Errorf("with both options: review %v, commits %+v", both.Review, both.Commits)
	}
	if patch(r.comparePath()) != patch(r.comparePath()+"&review=true") {
		t.Error("review=true changed the patch")
	}
}

// The marker comes from the manifest of the tips, also if that is newer than the one
// that authorized the caller.
func TestCompareReviewSnapshot(t *testing.T) {
	r := newRegistrationEnv(t)
	changed := false
	e := r.pod(reviewMarker, func(c *storageapi.Config) {
		br := &beforeRead{Getter: r.s, fn: func() {
			r.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
			changed = true
		}}
		c.Cache = cache.New(t.TempDir(), br, wal.NewGuard(br, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
	})
	got := r.comparisonReview(e, "reader")
	if !changed {
		t.Fatal("the index got no gap during the request")
	}
	if got != `{"marker":null,"source_seq":null,"target_seq":null}` {
		t.Errorf("review is %s, want only nulls", got)
	}
}

// refsPath compares the two registered branches by name.
func (r *registrationEnv) refsPath() string {
	return "/-/api/v1/repos/acme/app/compare?" + neturl.Values{"base": {"refs/heads/main"}, "head": {featureRef}, "review": {"true"}}.Encode()
}

// checkSeqs compares path and fails t unless it is 200 with the marker and these two
// values, of which 0 stands for null.
func (r *registrationEnv) checkSeqs(name string, e *env, path string, source, target uint64) storageapiv1.Comparison {
	r.t.Helper()
	var got storageapiv1.Comparison
	e.do("GET", path, "reader", "").decode(r.t, http.StatusOK, &got)
	want := func(seq uint64) string {
		if seq == 0 {
			return "null"
		}
		return strconv.FormatUint(seq, 10)
	}
	// A seq of 0 in the answer stays "0" and matches nothing, because clients refuse it.
	value := func(p *uint64) string {
		if p == nil {
			return "null"
		}
		return strconv.FormatUint(*p, 10)
	}
	switch {
	case got.Review == nil || got.Review.Marker == nil || *got.Review.Marker != reviewMarker:
		r.t.Errorf("%s: review %+v, want the marker", name, got.Review)
	case value(got.Review.SourceSeq) != want(source) || value(got.Review.TargetSeq) != want(target):
		r.t.Errorf("%s: source_seq %s and target_seq %s, want %s and %s", name, value(got.Review.SourceSeq), value(got.Review.TargetSeq), want(source), want(target))
	}
	return got
}

// moveFeature moves featureRef between two commits that the repository has, and returns
// the seq of the push.
func (r *registrationEnv) moveFeature(old, next string) uint64 {
	r.t.Helper()
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	snap, err := r.registrar().WAL.PushReview(r.t.Context(), wal.Actor{Subject: bob, AccountID: bobID}, r.repoID, read(r.t, r.env, r.repoID),
		[]*margitv1.RefUpdate{{Ref: []byte(featureRef), OldOid: old, NewOid: next}}, nil, nil, review)
	if err != nil {
		r.t.Fatal(err)
	}
	return snap.Manifest.GetSeq()
}

func TestCompareReviewSeqs(t *testing.T) {
	r := newRegistrationEnv(t)
	refs := r.refsPath()
	pushed := read(t, r.env, r.repoID).Manifest.GetSeq() - 1 // The last entry registered the second version.
	r.checkSeqs("branches", r.env, refs, pushed, r.enabledSeq)
	r.checkSeqs("swapped", r.env, "/-/api/v1/repos/acme/app/compare?review=true&base="+neturl.QueryEscape(featureRef)+"&head=refs/heads/main", r.enabledSeq, pushed)
	r.checkSeqs("default branch", r.env, "/-/api/v1/repos/acme/app/compare?review=true&base=&head="+neturl.QueryEscape(featureRef), pushed, r.enabledSeq)
	r.checkSeqs("object IDs", r.env, "/-/api/v1/repos/acme/app/compare?review=true&base="+r.second.TargetOid+"&head="+r.second.SourceOid, 0, 0)

	// The index is complete, so a pod that refuses registrations knows the moves too.
	r.checkSeqs("pod without a marker", r.pod("", nil), refs, pushed, r.enabledSeq)

	// Only a move changes the values, not another commit to the repository.
	r.openLate()
	r.checkSeqs("after a registration", r.env, refs, pushed, r.enabledSeq)

	r.moveFeature(r.second.SourceOid, r.first.SourceOid)
	back := r.moveFeature(r.first.SourceOid, r.second.SourceOid)
	if got := r.checkSeqs("away and back", r.env, refs, back, r.enabledSeq); got.HeadOid != r.second.SourceOid {
		t.Errorf("head_oid is %s, want the commit from before the moves, %s", got.HeadOid, r.second.SourceOid)
	}
}

// afterManifest runs fn once, right after the first manifest read.
type afterManifest struct {
	objectstore.Getter
	once sync.Once
	fn   func()
}

func (a *afterManifest) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := a.Getter.Get(ctx, key, v)
	if strings.HasSuffix(key, "/manifest") {
		a.once.Do(a.fn)
	}
	return o, err
}

// The seq belongs to the tip in the answer, also if the branch moves during the request.
func TestCompareReviewSeqsSnapshot(t *testing.T) {
	r := newRegistrationEnv(t)
	pushed := read(t, r.env, r.repoID).Manifest.GetSeq() - 1
	var moved uint64
	move := func() { moved = r.moveFeature(r.second.SourceOid, r.first.SourceOid) }
	pod := func(g objectstore.Getter) *env {
		return r.pod(reviewMarker, func(c *storageapi.Config) {
			c.Cache = cache.New(t.TempDir(), g, wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
		})
	}
	got := r.checkSeqs("moved after the read", pod(&afterManifest{Getter: r.s, fn: move}), r.refsPath(), pushed, r.enabledSeq)
	if moved == 0 || got.HeadOid != r.second.SourceOid {
		t.Errorf("after the read: moved at %d, head_oid %s, want %s", moved, got.HeadOid, r.second.SourceOid)
	}

	back := func() { moved = r.moveFeature(r.first.SourceOid, r.second.SourceOid) }
	e := pod(&beforeRead{Getter: r.s, fn: back})
	var cmp storageapiv1.Comparison
	e.do("GET", r.refsPath(), "reader", "").decode(t, http.StatusOK, &cmp)
	if cmp.HeadOid != r.second.SourceOid || cmp.Review == nil || cmp.Review.SourceSeq == nil || *cmp.Review.SourceSeq != moved {
		t.Errorf("before the read: head_oid %s, review %+v, want %s at %d", cmp.HeadOid, cmp.Review, r.second.SourceOid, moved)
	}
}

// An index that can't be read makes the moves unknown, and leaves the marker and the
// comparison as they were. The log names the cause.
func TestCompareReviewSeqsDamagedIndex(t *testing.T) {
	r := newRegistrationEnv(t)
	var log lockedBuffer
	e := r.pod(reviewMarker, func(c *storageapi.Config) { c.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	root := read(t, r.env, r.repoID).Manifest.GetReview().GetRoot().GetKey()
	for name, fault := range map[string]fake.Fault{"damaged": fake.Corrupt(), "down": fake.Fail(errors.New("store down"))} {
		r.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 2, Fault: fault})
		r.checkSeqs(name, e, r.refsPath(), 0, 0)
	}
	if err := r.s.Delete(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	r.checkSeqs("missing", e, r.refsPath(), 0, 0)
	if !strings.Contains(log.String(), "last move of a compared ref unknown") || !strings.Contains(log.String(), "store down") {
		t.Errorf("the log doesn't name the cause: %s", log.String())
	}
}

// indexReads counts the reads of review index nodes, also those that fail.
type indexReads struct {
	*fake.Store
	n atomic.Int64
}

func (i *indexReads) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if strings.Contains(key, "/review/") {
		i.n.Add(1)
	}
	return i.Store.Get(ctx, key, v)
}

// Only a JSON comparison that returns review pays for reads of the index.
func TestCompareReadsIndexOnlyForReview(t *testing.T) {
	r := newRegistrationEnv(t)
	r.setVisibility(margitv1.Visibility_VISIBILITY_PUBLIC)
	reads := &indexReads{Store: r.s}
	e := r.pod(reviewMarker, func(c *storageapi.Config) {
		c.Store, c.Guard = reads, wal.NewGuard(reads, signingtest.Verifier(t, fake.New(time.Now)))
		c.Cache = cache.New(t.TempDir(), reads, c.Guard, cache.Options{})
		c.WAL = wal.NewWriter(reads, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{r.repoID: reviewMarker})
	})
	plain := strings.TrimSuffix(r.refsPath(), "&review=true")
	for _, tt := range []struct {
		name, path, token, accept string
		reads                     bool
	}{
		{name: "plain", path: plain, token: "reader"},
		{name: "signatures", path: plain + "&signatures=true", token: "reader"},
		{name: "object ID", path: r.comparePath(), token: "reader"},
		{name: "patch", path: plain, token: "reader", accept: "text/plain"},
		{name: "patch with review", path: r.refsPath(), token: "reader", accept: "text/plain"},
		{name: "anonymous with review", path: r.refsPath()},

		// Without this, a counter that sees no read would pass.
		{name: "review", path: r.refsPath(), token: "reader", reads: true},
	} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+tt.path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if tt.token != "" {
			req.Header.Set("Authorization", "Bearer "+tt.token)
		}
		if tt.accept != "" {
			req.Header.Set("Accept", tt.accept)
		}
		before := reads.n.Load()
		if got := e.send(req); got.status != http.StatusOK {
			t.Errorf("%s: status %d, want 200: %s", tt.name, got.status, got.body)
		}
		if n := reads.n.Load() - before; (n > 0) != tt.reads {
			t.Errorf("%s: %d reads of the index, want any: %v", tt.name, n, tt.reads)
		}
	}
}

// afterAuthorization runs fn once, when the route checks the forge credential,
// which is after it has authorized the caller.
type afterAuthorization struct {
	*forgeclient.Clients
	once sync.Once
	fn   func()
}

func (a *afterAuthorization) Authenticate(h http.Header, repoID string) (string, error) {
	a.once.Do(a.fn)
	return a.Clients.Authenticate(h, repoID)
}

// A caller who may read only because the repository is public gets nothing that was
// registered after it turned private, even if that happens during the request.
func TestGetRegistrationTurnedPrivate(t *testing.T) {
	r := newRegistrationEnv(t)
	r.setVisibility(margitv1.Visibility_VISIBILITY_PUBLIC)
	changed := false
	e := r.pod(reviewMarker, func(c *storageapi.Config) {
		clients, ok := c.ForgeClients.(*forgeclient.Clients)
		if !ok {
			t.Fatalf("ForgeClients is a %T", c.ForgeClients)
		}
		c.ForgeClients = &afterAuthorization{Clients: clients, fn: func() {
			r.setVisibility(margitv1.Visibility_VISIBILITY_PRIVATE)
			r.openLate()
			changed = true
		}}
	})
	late := registrationPath("app", latePull, firstVersionID, r.query())
	during := getWithForge(e, late, "unscoped", forgeCredential)
	if !changed {
		t.Fatal("the repository didn't turn private during the request")
	}
	checkCode(t, "during", during, http.StatusNotFound, "not_registered")
	checkCode(t, "after", getWithForge(e, late, "unscoped", forgeCredential), http.StatusForbidden, "")
	if res := getWithForge(e, late, "reader", forgeCredential); res.status != http.StatusOK {
		t.Errorf("reader: status %d, want 200: %s", res.status, res.body)
	}
}

// The route needs no body, and one it gets is checked after both credentials and
// before the IDs.
func TestGetRegistrationBody(t *testing.T) {
	const jsonType = "application/json"
	r := newRegistrationEnv(t)
	send := func(path, token, credential, contentType, body string) response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", r.srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set(forgeclient.Header, credential)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		return r.send(req)
	}
	malformed := registrationPath("app", "x", "y", nil)
	for name, tc := range map[string]struct {
		contentType, body string
		want              int
	}{
		"no content type": {"", `{}`, http.StatusUnsupportedMediaType},
		"text":            {"text/plain", `{}`, http.StatusUnsupportedMediaType},
		"too large":       {jsonType, `{` + strings.Repeat(" ", 64<<10) + `}`, http.StatusRequestEntityTooLarge},
		"malformed":       {jsonType, `{`, http.StatusBadRequest},
		"not an object":   {jsonType, `null`, http.StatusBadRequest},
		"data after":      {jsonType, `{} {}`, http.StatusBadRequest},
		"unknown field":   {jsonType, `{"nope":1}`, http.StatusBadRequest},
		"marker":          {jsonType, `{"marker":"` + reviewMarker + `"}`, http.StatusBadRequest},
	} {
		checkCode(t, name, send(r.path(), "reader", forgeCredential, tc.contentType, tc.body), tc.want, "")
		checkCode(t, name+", malformed IDs", send(malformed, "reader", forgeCredential, tc.contentType, tc.body), tc.want, "")
		checkCode(t, name+", no token", send(r.path(), "", forgeCredential, tc.contentType, tc.body), http.StatusUnauthorized, "")
		checkCode(t, name+", no access", send(r.path(), "unscoped", forgeCredential, tc.contentType, tc.body), http.StatusForbidden, "")
		checkCode(t, name+", wrong credential", send(r.path(), "reader", "forge:"+secret(3), tc.contentType, tc.body), http.StatusForbidden, "invalid_forge_client")
	}
	if res := send(r.path(), "reader", forgeCredential, jsonType, `{}`); res.status != http.StatusOK {
		t.Errorf("empty object: status %d, want 200: %s", res.status, res.body)
	}
}

// A manifest that can't be read or verified is a failure of the server, also when
// its index doesn't hold the registration.
func TestGetRegistrationUnverifiedManifest(t *testing.T) {
	r := newRegistrationEnv(t)
	before := read(t, r.env, r.repoID).Manifest
	r.openLate()
	late := registrationPath("app", latePull, firstVersionID, r.query())
	key := manifest.Key(r.repoID)

	for name, fault := range map[string]fake.Fault{
		"missing": fake.Fail(objectstore.ErrNotFound),
		"down":    fake.Fail(errors.New("store down")),
		"damaged": fake.Corrupt(),
	} {
		r.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fault})
		checkCode(t, name, getWithForge(r.env, late, "reader", forgeCredential), http.StatusInternalServerError, "")
	}
	if res := getWithForge(r.env, late, "reader", forgeCredential); res.status != http.StatusOK {
		t.Fatalf("intact manifest: status %d, want 200: %s", res.status, res.body)
	}

	// The older root is a complete index without latePull, but no entry signs it at
	// this seq.
	snap := read(t, r.env, r.repoID)
	snap.Manifest.Review.Root = before.GetReview().GetRoot()
	b, err := manifest.Encode(r.repoID, snap.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}
	for name, e := range map[string]*env{"running pod": r.env, "new pod": r.pod(reviewMarker, nil)} {
		checkCode(t, "older root, "+name, getWithForge(e, late, "reader", forgeCredential), http.StatusInternalServerError, "")
	}
}

// A node that can't be read or verified is a failure of the server.
func TestGetRegistrationDamagedIndex(t *testing.T) {
	r := newRegistrationEnv(t)
	root := read(t, r.env, r.repoID).Manifest.GetReview().GetRoot().GetKey()
	r.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 1, Fault: fake.Corrupt()})
	checkCode(t, "damaged root", getWithForge(r.env, r.path(), "reader", forgeCredential), http.StatusInternalServerError, "")
	if err := r.s.Delete(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	checkCode(t, "missing root", getWithForge(r.env, r.path(), "reader", forgeCredential), http.StatusInternalServerError, "")
}

// Neither credential reaches the log or a response, and the log names the cause
// that a response leaves out.
func TestGetRegistrationNoLeaks(t *testing.T) {
	const bearer = "bearer-secret-7f3a"
	r := newRegistrationEnv(t)
	var log lockedBuffer
	change := func(c *storageapi.Config) {
		c.Authn = tokens{bearer: registrationReaders["reader"]}
		c.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	e, restored := r.pod(reviewMarker, change), r.pod(restoredMarker, change)
	var out strings.Builder
	for _, res := range []response{
		getWithForge(e, r.path(), bearer, forgeCredential),
		getWithForge(e, r.path(), bearer, "forge:"+secret(3)),
		getWithForge(e, r.path(), bearer, "narrow:"+secret(2)),
		getWithForge(e, r.path(), "x"+bearer, forgeCredential),
		getWithForge(restored, r.path(), bearer, forgeCredential),
	} {
		out.Write(res.body)
	}
	logged := log.String()
	for _, want := range []string{forgeclient.ErrCredential.Error(), forgeclient.ErrRepository.Error(), "the pod's marker isn't the manifest's"} {
		if !strings.Contains(logged, want) {
			t.Errorf("the log lacks %q:\n%s", want, logged)
		}
	}
	out.WriteString(logged)
	for _, s := range []string{bearer, secret(1), secret(2), secret(3)} {
		if strings.Contains(out.String(), s) {
			t.Errorf("log or response holds %q:\n%s", s, out.String())
		}
	}
}
