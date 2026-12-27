package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// storageOrigin is the -public-url of every pod. The forge links to it, and sends its own
// requests to the pod's address.
const storageOrigin = "https://git.example.com"

// newForgeDatabase creates a database with the collaboration schema on the server
// that MARGIT_TEST_POSTGRES_DSN names, and drops it after the test.
func newForgeDatabase(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MARGIT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("MARGIT_TEST_POSTGRES_DSN names no PostgreSQL server")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	name := "margit_test_" + strings.ToLower(rand.Text())
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.WithoutCancel(t.Context()), "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})

	own := cfg.Copy()
	own.Database = name
	db := stdlib.OpenDB(*own)
	t.Cleanup(func() { _ = db.Close() })
	if err := collabdb.Bootstrap(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

// registerTransport carries the requests of one forge pod to storage. It counts the
// registrations, records the lookups of one with their status, and loses the answer to
// the next of either if lose is set.
type registerTransport struct {
	next    http.RoundTripper
	sends   int
	lookups []string
	lose    bool
}

func (rt *registerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := rt.next.RoundTrip(r)
	switch {
	case strings.HasPrefix(r.URL.Path, "/-/sessions/register-"):
		rt.sends++
	case strings.Contains(r.URL.Path, "/review/pull-requests/"):
		status := 0
		if err == nil {
			status = res.StatusCode
		}
		rt.lookups = append(rt.lookups, fmt.Sprintf("%s %s %d", r.Method, r.URL.RequestURI(), status))
	default:
		return res, err
	}
	if err == nil && rt.lose {
		rt.lose = false
		_ = res.Body.Close()
		return nil, errors.New("connection lost")
	}
	return res, err
}

// registeringForge returns a forge pod whose web UI has the forms to open and refresh
// on db, and the link to approve. The import rules keep the wiring of cmd/margit-forge
// out of reach, so this has the parts of it that they need.
func registeringForge(t *testing.T, p *registerPod, db *sql.DB, csrfKey [32]byte) (http.Handler, *registerTransport) {
	t.Helper()
	rt := &registerTransport{next: p.srv.Client().Transport}
	hc, credential := &http.Client{Transport: rt}, "forge:"+forgeSecret(7)
	auth := forgeAuth(t, p.idp)
	auth.CSRFKey, auth.Sessions = csrfKey, client.NewSessions(p.srv.URL, forgeSecret(1), hc)
	auth.StorageOrigin = storageOrigin

	// The page of the list has the form to open, whatever it lists.
	auth.ListPulls = func(context.Context, *client.Client, string, string, string) ([]webui.PullRequest, string, error) {
		return nil, "", nil
	}
	auth.ReadPull = func(ctx context.Context, c *client.Client, org, repo, id, cursor string) (*webui.PullDetails, string, error) {
		got, err := pulls.ReadPull(ctx, db, c, pulls.PageRequest{Org: org, Repo: repo, ID: id, Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		pr, v := got.PullRequest, got.PullRequest.Version
		return &webui.PullDetails{
			PullRequest:  webui.PullRequest{ID: pr.ID, Title: pr.Title, State: pr.State, CreatedAt: pr.CreatedAt, SourceRef: v.SourceRef, TargetRef: v.TargetRef},
			RepositoryID: pr.RepositoryID, VersionID: v.ID, Registered: pr.Registered,
			SourceOID: v.SourceOID, TargetOID: v.TargetOID, MergeBaseOID: v.MergeBaseOID, Outdated: got.Outdated,
		}, got.Next, nil
	}

	// Without it, there are no forms and a sign-in asks for no write access.
	auth.AddComment = func(ctx context.Context, c *client.Client, post webui.CommentPost) error {
		return pulls.PostComment(ctx, db, c, pulls.CommentPost(post))
	}
	auth.OpenPull = func(ctx context.Context, c *client.Client, post webui.OpenPost) (string, error) {
		return pulls.PostOpen(ctx, db, c, credential, pulls.OpenPost(post))
	}
	auth.RefreshPull = func(ctx context.Context, c *client.Client, post webui.RefreshPost) error {
		return pulls.PostRefresh(ctx, db, c, credential, pulls.RefreshPost(post))
	}
	return webui.New(client.New(p.srv.URL, nil, hc), &auth, nil, slog.New(slog.DiscardHandler)), rt
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]+)">`)

// wantForm checks the status of w and returns the hidden fields of its form that posts
// to path.
func wantForm(t *testing.T, name string, w *httptest.ResponseRecorder, status int, path string) url.Values {
	t.Helper()
	_, form, ok := strings.Cut(w.Body.String(), ` action="`+path+`" method="post">`)
	if w.Code != status || !ok {
		t.Fatalf("%s: status %d, want %d and a form for %s:\n%s", name, w.Code, status, path, w.Body)
	}
	form, _, _ = strings.Cut(form, "</form>")
	fields := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(form, -1) {
		fields.Set(m[1], m[2])
	}
	return fields
}

// moveDev moves dev to a commit that the repository has, as a push on another pod does.
func (p *registerPod) moveDev(from, to string) {
	p.t.Helper()
	review := wal.Review{Introduced: func(_ context.Context, m *margitv1.Manifest, _ []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		// main is the parent of the commit p.dev, so only a ref at p.dev reaches p.dev.
		atDev := func(r *margitv1.Ref) bool { return r.GetOid() == p.dev }
		if to != p.dev || slices.ContainsFunc(m.GetRefs(), atDev) {
			return nil, nil
		}
		return []wal.IntroducedCommit{{OID: to, Held: true}}, nil
	}}
	update := &margitv1.RefUpdate{Ref: []byte("refs/heads/dev"), OldOid: from, NewOid: to}
	if _, err := p.writer().PushReview(p.t.Context(), wal.Actor{}, p.repo, p.read(), []*margitv1.RefUpdate{update}, nil, nil, review); err != nil {
		p.t.Fatal(err)
	}
}

// Storage commits a registration for a form and its answer is lost. The visitor
// retries on another forge pod, whose CSRF key has been rotated, first with the old
// session and then after a new sign-in. Each makes the form token stale, which changes
// nothing and keeps the handle. The retry then looks the registration up. While that
// answer is lost too, nothing is published. With it, the forge publishes the version
// that storage has, once, although the branch has moved.
// See docs/adr/0090-browser-review-actions.md.
func TestBrowserRegistrationRetry(t *testing.T) {
	const list = "/acme/app/pulls"
	db := newForgeDatabase(t)
	p := newRegisterPod(t)
	first, lossy := registeringForge(t, p, db, [32]byte{2})
	second, retries := registeringForge(t, p, db, [32]byte{3})

	published := 0
	wantPublished := func(name string) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.pull_request_versions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != published || p.casing != 1 || lossy.sends != 1 || retries.sends != 0 {
			t.Errorf("%s: %d versions published after %d CASes, %d sends and %d by the other pod, want %d after 1, 1 and 0",
				name, n, p.casing, lossy.sends, retries.sends, published)
		}
	}

	// submit sends the form for path on page, and returns where its retries lead. dev
	// is at tip, and moves to next before the retries.
	submit := func(page, path string, values url.Values, tip, next string) (location string) {
		t.Helper()
		p.casing, lossy.sends, lossy.lose, retries.lookups = 0, 0, true, nil
		old := signIn(t, first, first)
		form := wantForm(t, "page", browse(t, first, page, nil, old), http.StatusOK, path)
		handle := maps.Clone(form)
		send := func(pod http.Handler, cookie *http.Cookie) *httptest.ResponseRecorder {
			t.Helper()
			maps.Copy(form, values)
			return browse(t, pod, path, form, cookie)
		}
		again := func(name string, w *httptest.ResponseRecorder, status int) {
			t.Helper()
			form = wantForm(t, name, w, status, path)
			for _, field := range []string{"idempotency_key", "context", "version_id"} {
				if form.Get(field) != handle.Get(field) {
					t.Fatalf("%s: %s %q, want %q", name, field, form.Get(field), handle.Get(field))
				}
			}
			wantPublished(name)
		}

		again("lost reply", send(first, old), http.StatusServiceUnavailable)
		var pending string
		if err := db.QueryRowContext(t.Context(), `
SELECT pull_request_id || '/' || version_id
FROM margit_collaboration.pull_request_registrations
WHERE state = 'pending'`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		p.moveDev(tip, next)

		again("rotated key", send(second, old), http.StatusForbidden)
		fresh := signIn(t, second, second)
		again("new sign-in", send(second, fresh), http.StatusForbidden)

		id, version, _ := strings.Cut(pending, "/")
		lookup := "GET /-/api/v1/repos/acme/app/review/pull-requests/" + id + "/versions/" + version + "?" +
			url.Values{"repository_id": {p.repo}, "marker": {sessionMarker}}.Encode() + " 200"
		wantLookups := func(name string, want ...string) {
			t.Helper()
			if !slices.Equal(retries.lookups, want) {
				t.Errorf("%s: lookups %q, want %q", name, retries.lookups, want)
			}
		}
		wantLookups("stale forms")
		retries.lose = true
		again("lost lookup", send(second, fresh), http.StatusServiceUnavailable)
		wantLookups("lost lookup", lookup)

		published++
		for _, name := range []string{"retry", "second retry"} {
			w := send(second, fresh)
			if location = w.Header().Get("Location"); w.Code != http.StatusSeeOther || location != list+"/"+id {
				t.Fatalf("%s: status %d to %q, want 303 to %s:\n%s", name, w.Code, location, id, w.Body)
			}
			pr, err := pulls.Get(t.Context(), db, p.repo, id)
			if err != nil || !pr.Registered || pr.ID+"/"+pr.Version.ID != pending || pr.Version.SourceOID != tip {
				t.Errorf("%s: got %+v, %v, want the registered %s at %s", name, pr, err, pending, tip)
			}
			wantPublished(name)

			// Once it is published, a retry has nothing to look up.
			wantLookups(name, lookup, lookup)
		}
		return location
	}

	pull := submit(list, list, url.Values{
		"title": {"Add search"}, "description": {""}, "source_ref": {"refs/heads/dev"}, "target_ref": {"refs/heads/main"},
	}, p.dev, p.main)

	// The moved branch makes the pull request outdated, so its page has a refresh form.
	if again := submit(pull, pull+"/versions", nil, p.main, p.dev); again != pull {
		t.Errorf("refresh leads to %s, want %s", again, pull)
	}
}

// dave refreshes a pull request and the forge publishes his version, but his browser
// loses the answer. alice then refreshes the same pull request. dave sends his form
// again on another forge pod and gets the first answer, although the version that it
// names is no longer current. alice's version stays, and storage gets no request to
// register or look up.
// See docs/adr/0090-browser-review-actions.md.
func TestBrowserRefreshRetryAfterOther(t *testing.T) {
	const list = "/acme/app/pulls"
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")
	first, sent := registeringForge(t, h.registerPod, db, [32]byte{2})
	second, retried := registeringForge(t, h.registerPod, db, [32]byte{2})
	as := func(person string) *http.Cookie {
		t.Helper()
		h.idp.subject = func(string) string { return person }
		return signIn(t, first, first)
	}
	post := func(name string, pod http.Handler, path string, form url.Values, session *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		w := browse(t, pod, path, form, session)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("%s: status %d, want 303\n%s", name, w.Code, w.Body)
		}
		return w
	}

	dave := as("dave")
	form := wantForm(t, "list", browse(t, first, list, nil, dave), http.StatusOK, list)
	maps.Copy(form, url.Values{
		"title": {"Add search"}, "description": {""}, "source_ref": {"refs/heads/dev"}, "target_ref": {"refs/heads/main"},
	})
	pull := post("open", first, list, form, dave).Header().Get("Location")
	id := strings.TrimPrefix(pull, list+"/")

	// current returns the pull request with its current version, after checking who
	// opened it, who added that version and at which commit.
	current := func(name, author, tip string) pulls.PullRequest {
		t.Helper()
		pr, err := pulls.Get(t.Context(), db, h.repo, id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		actor := func(person string) pulls.Actor {
			return pulls.Actor{AccountID: h.binding(person).GetAccountId(), Subject: authn.HumanSubject(h.idp.URL, person)}
		}
		if !pr.Registered || pr.Opener != actor("dave") || pr.Version.Author != actor(author) || pr.Version.SourceOID != tip {
			t.Fatalf("%s: got %+v, want dave's pull request with a registered version by %s at %s", name, pr, author, tip)
		}
		return pr
	}
	opened := current("open", "dave", h.dev)

	h.moveDev(h.dev, h.main)
	form = wantForm(t, "dave's page", browse(t, first, pull, nil, dave), http.StatusOK, pull+"/versions")
	lost := post("dave's refresh", first, pull+"/versions", form, dave)
	daves := current("dave's refresh", "dave", h.main)

	h.moveDev(h.main, h.dev)
	alice := as("alice")
	other := wantForm(t, "alice's page", browse(t, first, pull, nil, alice), http.StatusOK, pull+"/versions")
	if form.Get("version_id") != opened.Version.ID || other.Get("version_id") != daves.Version.ID {
		t.Fatalf("forms for %q and %q, want %q and %q", form.Get("version_id"), other.Get("version_id"), opened.Version.ID, daves.Version.ID)
	}
	post("alice's refresh", first, pull+"/versions", other, alice)
	alices := current("alice's refresh", "alice", h.dev)

	before := h.read().Version
	for _, name := range []string{"retry", "second retry"} {
		w := post(name, second, pull+"/versions", form, dave)
		if got := w.Header().Get("Location"); got != pull || got != lost.Header().Get("Location") || w.Body.String() != lost.Body.String() {
			t.Errorf("%s: redirect to %q with %q, want the lost answer, to %q with %q", name, got, w.Body, pull, lost.Body)
		}
		if got := current(name, "alice", h.dev); got != alices {
			t.Errorf("%s: got %+v, want %+v", name, got, alices)
		}
	}
	if h.read().Version != before || sent.sends != 3 || retried.sends != 0 || len(retried.lookups) != 0 {
		t.Errorf("the retries changed the manifest, or made %d sends and lookups %q after %d sends, want none after 3",
			retried.sends, retried.lookups, sent.sends)
	}

	var versions int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.pull_request_versions`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if versions != 3 {
		t.Errorf("%d versions published, want 3", versions)
	}

	// The log has each refresh once, in order and by its own author.
	var got []string
	for _, ref := range h.read().Manifest.GetEntries() {
		_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, ref)
		if err != nil {
			t.Fatal(err)
		}
		if r := e.GetRegisterVersion(); r != nil {
			got = append(got, strings.Join([]string{r.GetPullRequestId(), r.GetVersionId(), e.GetActorAccountId(), r.GetVersion().GetSourceOid()}, " "))
		}
	}
	line := func(v pulls.Version) string {
		return strings.Join([]string{id, v.ID, v.Author.AccountID, v.SourceOID}, " ")
	}
	if want := []string{line(daves.Version), line(alices.Version)}; !slices.Equal(got, want) {
		t.Errorf("versions in the log %q, want %q", got, want)
	}
}

var approveLink = regexp.MustCompile(`<a href="([^"]+)">Approve</a>`)

// carol pushes, dave opens a pull request with the form, and both dave and alice follow
// the link on its page to storage. Storage refuses dave as the opener, who introduced no
// commit, and records alice's approval of the version that the forge published.
// See docs/adr/0090-browser-review-actions.md and docs/adr/0091-browser-approval.md.
func TestBrowserOpenedPullApproval(t *testing.T) {
	const list = "/acme/app/pulls"
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")
	forge, _ := registeringForge(t, h.registerPod, db, [32]byte{2})
	person := "dave"
	h.idp.subject = func(string) string { return person }

	session := signIn(t, forge, forge)
	form := wantForm(t, "list", browse(t, forge, list, nil, session), http.StatusOK, list)
	maps.Copy(form, url.Values{
		"title": {"Add search"}, "description": {""}, "source_ref": {"refs/heads/dev"}, "target_ref": {"refs/heads/main"},
	})
	opened := browse(t, forge, list, form, session)
	pull := opened.Header().Get("Location")
	id, ok := strings.CutPrefix(pull, list+"/")
	if opened.Code != http.StatusSeeOther || !ok {
		t.Fatalf("open: status %d to %q, want 303 to the pull request\n%s", opened.Code, pull, opened.Body)
	}
	pr, err := pulls.Get(t.Context(), db, h.repo, id)
	if err != nil {
		t.Fatal(err)
	}
	dave := h.binding("dave").GetAccountId()
	if !pr.Registered || pr.Opener.AccountID != dave || dave == "" || dave == h.binding("carol").GetAccountId() {
		t.Fatalf("got %+v, want a registered pull request of dave's account %q", pr, dave)
	}

	// follow opens the link on the pull request's page and signs person in to storage. The
	// pod stands behind storageOrigin.
	follow := func() (*http.Cookie, *margitv1.ReviewConfirmation, reply) {
		t.Helper()
		page := browse(t, forge, pull, nil, session)
		m := approveLink.FindStringSubmatch(page.Body.String())
		if page.Code != http.StatusOK || m == nil {
			t.Fatalf("pull request: status %d, want 200 and a link to approve\n%s", page.Code, page.Body)
		}
		target, ok := strings.CutPrefix(html.UnescapeString(m[1]), storageOrigin+"/")
		if !ok {
			t.Fatalf("link to %s, want %s", m[1], storageOrigin)
		}
		callback := h.followApproval(h.srv.URL+"/"+target, h.srv)
		c, rc := h.confirmed(callback)
		return c, rc, h.get(h.srv.URL+callback.location, c)
	}

	before := h.read().Version
	_, _, page := follow()
	if page.status != http.StatusOK || !strings.Contains(page.body, dave) || !strings.Contains(page.body, "the reviewer opened the pull request") || strings.Contains(page.body, "<form") {
		t.Errorf("dave's page: %d, want the refusal of the opener and no form\n%s", page.status, page.body)
	}
	if h.read().Version != before {
		t.Error("dave's visit changed the manifest")
	}

	person = "alice"
	c, rc, page := follow()
	alice := h.binding("alice").GetAccountId()
	if page.status != http.StatusOK || !strings.Contains(page.body, alice) || !strings.Contains(page.body, `<a href="`+reviewForge+pull+`">`) {
		t.Fatalf("alice's page: %d, want account %q and a link back\n%s", page.status, alice, page.body)
	}
	if h.read().Version != before {
		t.Error("alice's visit changed the manifest before the form was sent")
	}
	if r := h.submit(h.srv, c, approvalFields(page)); r.status != http.StatusOK {
		t.Fatalf("approve: %d\n%s", r.status, r.body)
	}

	entries := h.read().Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	subject := authn.HumanSubject(h.idp.URL, "alice")
	want := &margitv1.Approve{
		OperationId: rc.GetOperationId(), RequestDigest: e.GetApprove().GetRequestDigest(), PullRequestId: id, VersionId: pr.Version.ID,
		SourceRef: []byte(pr.Version.SourceRef), TargetRef: []byte(pr.Version.TargetRef),
		SourceOid: h.dev, TargetOid: h.main, MergeBase: h.main,
		Approval: &margitv1.ReviewApproval{ReviewerSubject: subject, TokenId: rc.GetTokenId(), CredentialIssuedAt: rc.GetIssuedAt()},
	}
	if !proto.Equal(e.GetApprove(), want) || e.GetActor() != subject || e.GetActorAccountId() != alice || alice == dave {
		t.Errorf("entry %v, want alice's %v", e, want)
	}
}
