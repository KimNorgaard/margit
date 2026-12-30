package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/pkg/client"
)

// pollTransport records the paths of the poll requests, and fails the
// test if one has another credential than the forge's own.
type pollTransport struct {
	t          *testing.T
	next       http.RoundTripper
	credential string
	asked      []string
}

func (pt *pollTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	pt.asked = append(pt.asked, r.URL.Path)
	if got := r.Header.Values(forgeclient.Header); !slices.Equal(got, []string{pt.credential}) || r.Header["Authorization"] != nil || r.Header["Cookie"] != nil {
		pt.t.Errorf("%s has other credentials than that of the forge", r.URL.Path)
	}
	return pt.next.RoundTrip(r)
}

// pollStorage returns a client for the poll routes on pod p. The client has a person's
// token, which neither route may read.
func (p *registerPod) pollStorage(credential string) (*client.Client, *pollTransport) {
	pt := &pollTransport{t: p.t, next: p.srv.Client().Transport, credential: credential}
	storage := client.New(p.srv.URL, func(context.Context) (string, error) {
		p.t.Error("a question read the person's token")
		return "person", nil
	}, &http.Client{Transport: pt})
	return storage, pt
}

// permittedPod is newRegisterPod, whose client file gives the permission for automatic
// versions. The pod uses that permission only while permitted is true.
func permittedPod(t *testing.T) (p *registerPod, permitted *atomic.Bool) {
	t.Helper()
	permitted = &atomic.Bool{}
	permitted.Store(true)
	p = newRegisterPod(t, func(o *podOptions) {
		o.change = append(o.change, func(c *storageapi.Config) {
			granted := c.AutomaticVersions
			c.AutomaticVersions = func(clientID, repoID string) bool {
				return permitted.Load() && granted(clientID, repoID)
			}
		})
	})
	return p, permitted
}

// Storage's own route answers the question of a poll, and its refusals reach the poll as
// the client's errors, with no report.
func TestAskMovedStorage(t *testing.T) {
	p, permitted := permittedPod(t)
	enabled := p.read().Manifest.GetSeq()
	session := newWriteSession(t, p.srv, p.idp, true)
	forge := "forge:" + forgeSecret(7)
	regs := p.registrations()
	for _, r := range regs {
		if got := p.post(r.path, r.as(session), forge); got.status != http.StatusOK {
			t.Fatalf("%s: %d %s", r.path, got.status, got.body)
		}
	}
	ref := func(r sessionRegistration) pulls.VersionRef {
		return pulls.VersionRef{RepositoryID: p.repo, PullRequestID: fmt.Sprint(r.body["pull_request_id"]), VersionID: fmt.Sprint(r.body["version_id"])}
	}
	first, second := ref(regs[0]), ref(regs[1])
	scope := pulls.MovedScope{RepositoryID: p.repo, Org: "acme", Repo: "app", Marker: sessionMarker}
	storage, _ := p.pollStorage(forge)
	moved := pulls.AskMoved(storage, forge)

	before := p.read().Version
	report := func(name string, sourceMoved bool, sourceSeq uint64) {
		t.Helper()
		want := pulls.MovedReport{Marker: sessionMarker}
		for _, v := range []pulls.VersionRef{second, first} {
			want.Versions = append(want.Versions, pulls.MovedVersion{Version: v, SourceMoved: sourceMoved, SourceSeq: sourceSeq, TargetSeq: enabled})
		}
		if got, err := moved(t.Context(), scope, []pulls.VersionRef{second, first}); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, want)
		}
	}
	report("no move", false, enabled)
	if p.read().Version != before {
		t.Error("a question changed the manifest")
	}

	// The branch ends where it was, and has still moved.
	p.moveDev(p.dev, p.next)
	p.moveDev(p.next, p.dev)
	report("away and back", true, p.read().Manifest.GetSeq())

	refused := func(name, credential string, scope pulls.MovedScope, v pulls.VersionRef, status int, code string) {
		t.Helper()
		c, pt := p.pollStorage(credential)
		ask := pulls.AskMoved(c, credential)
		got, err := ask(t.Context(), scope, []pulls.VersionRef{first, v})
		if e, ok := errors.AsType[*client.Error](err); !ok || e.StatusCode != status || e.Code != code || !reflect.DeepEqual(got, pulls.MovedReport{}) {
			t.Errorf("%s: got %+v, %v, want only status %d with code %q", name, got, err, status, code)
		}
		if len(pt.asked) != 1 {
			t.Errorf("%s: %d requests, want 1", name, len(pt.asked))
		}
	}
	change := func(f func(*pulls.MovedScope)) pulls.MovedScope {
		s := scope
		f(&s)
		return s
	}
	refused("wrong secret", "forge:"+forgeSecret(8), scope, second, http.StatusUnauthorized, "")
	refused("another client", "other:"+forgeSecret(7), scope, second, http.StatusUnauthorized, "")
	refused("missing repository", forge, change(func(s *pulls.MovedScope) { s.Repo = "ghost" }), second, http.StatusForbidden, "")
	refused("name of another repository", forge, change(func(s *pulls.MovedScope) { s.RepositoryID = markerRepo }), second, http.StatusConflict, "")
	refused("another marker", forge, change(func(s *pulls.MovedScope) { s.Marker = "initial-" + markerRepo }), second, http.StatusConflict, "")
	refused("unregistered version", forge, scope, pulls.VersionRef{RepositoryID: p.repo, PullRequestID: first.PullRequestID, VersionID: markerRepo}, http.StatusNotFound, client.CodeNotRegistered)
	permitted.Store(false)
	refused("no permission", forge, scope, second, http.StatusForbidden, "")
}

// A round finds a move through storage's own route and publishes its version. Without the
// permission it records nothing, and a pull request whose repository name leads nowhere
// doesn't keep the other one from its version.
func TestSourcePollRoundStorage(t *testing.T) {
	const list = "/acme/app/pulls"
	db := newForgeDatabase(t)
	p, permitted := permittedPod(t)
	forge, _ := registeringForge(t, p, db, [32]byte{2})
	session := signIn(t, forge, forge)
	open := func(title string) pulls.PullRequest {
		t.Helper()
		form := wantForm(t, "list", browse(t, forge, list, nil, session), http.StatusOK, list)
		maps.Copy(form, url.Values{
			"title": {title}, "description": {""}, "source_ref": {"refs/heads/dev"}, "target_ref": {"refs/heads/main"},
		})
		w := browse(t, forge, list, form, session)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("open: status %d, want 303\n%s", w.Code, w.Body)
		}
		pr, err := pulls.Get(t.Context(), db, p.repo, strings.TrimPrefix(w.Header().Get("Location"), list+"/"))
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	pr, lost := open("Add search"), open("Add filters")
	if _, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET repo = 'ghost' WHERE id = $1`, lost.ID); err != nil {
		t.Fatal(err)
	}

	credential := "forge:" + forgeSecret(7)
	storage, pt := p.pollStorage(credential)
	register := pulls.RegisterAutomatic(storage, credential)
	var sent []pulls.AutomaticRequest
	poll := pulls.SourcePoll{ForgeClientID: "forge", Moved: pulls.AskMoved(storage, credential), Register: func(ctx context.Context, req pulls.AutomaticRequest) (pulls.AutomaticAnswer, error) {
		sent = append(sent, req)
		return register(ctx, req)
	}}
	const app, ghost = "/-/api/v1/repos/acme/app/review/moved-versions", "/-/api/v1/repos/acme/ghost/review/moved-versions"

	// round runs one round, in which refused questions fail, always with the one about the
	// ghost, and nothing else does.
	round := func(name string, refused, requests int, asked ...string) {
		t.Helper()
		pt.asked = nil
		err := poll.Round(t.Context(), db, 100)
		want := fmt.Sprintf("pulls: 1 pages or requests failed in a round of the source poll, the first: pulls: %d failures in a page of the source poll, the first: pulls: storage answered the moved versions request with status 403", refused)
		if err == nil || err.Error() != want {
			t.Errorf("%s: got %v, want %s", name, err, want)
		}
		slices.Sort(pt.asked)
		if !slices.Equal(pt.asked, asked) {
			t.Errorf("%s: asked %q, want %q", name, pt.asked, asked)
		}
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.automatic_version_requests`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != requests || len(sent) != requests {
			t.Errorf("%s: %d requests recorded and %d sent, want %d", name, n, len(sent), requests)
		}
	}
	round("no move", 1, 0, app, ghost)
	p.moveDev(p.dev, p.next)
	permitted.Store(false)
	round("no permission", 2, 0, app, ghost)
	permitted.Store(true)

	// The round asks again before the send and before the publication.
	seq := p.read().Manifest.GetSeq()
	round("move", 1, 1, app, app, app, "/-/api/v1/repos/acme/app/review/pull-requests/"+pr.ID+"/automatic-versions", ghost)
	if len(sent) != 1 {
		t.FailNow()
	}
	want := pulls.AutomaticRequest{
		RepositoryID: p.repo, PullRequestID: pr.ID, VersionID: sent[0].VersionID, PreviousVersionID: pr.Version.ID,
		SourceSeq: seq, Org: "acme", Repo: "app", Marker: sessionMarker, ForgeClientID: "forge",
	}
	if sent[0] != want {
		t.Errorf("sent %+v, want %+v", sent[0], want)
	}
	if got, err := pulls.Get(t.Context(), db, p.repo, pr.ID); err != nil || got.Version.ID != want.VersionID || got.Version.SourceOID != p.next || got.Version.TargetOID != p.main || got.Version.MergeBaseOID != p.main || got.Version.Author != (pulls.Actor{}) {
		t.Errorf("got %+v, %v, want the version %s at %s without an author", got, err, want.VersionID, p.next)
	}
	if got, err := pulls.Get(t.Context(), db, p.repo, lost.ID); err != nil || got.Version.ID != lost.Version.ID {
		t.Errorf("got %+v, %v, want the version %s", got, err, lost.Version.ID)
	}

	// Storage must recognize the published version on the next poll.
	round("already registered", 1, 1, app, ghost)
	if got := p.read().Manifest.GetSeq(); got != seq+1 {
		t.Errorf("manifest sequence %d, want one registration after %d", got, seq)
	}
}

// The original comment and approval stay on their version, even at identical tips.
func TestAutomaticVersionKeepsReviewHistory(t *testing.T) {
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")
	file := withAutomatic(clientsJSON(strings.Repeat("\x07", 32)), `["`+markerRepo+`"]`)
	clients, err := loadForgeClients(writeFile(t, "clients", strings.ReplaceAll(file, markerRepo, h.repo)))
	if err != nil {
		t.Fatal(err)
	}
	var cfg storageapi.Config
	h.srv = h.pod(h.b, h.st, func(c *storageapi.Config) {
		setForgeClients(c, clients)
		cfg = *c
	})

	pr := h.openRegistered(db)
	forge, _ := registeringForge(t, h.registerPod, db, [32]byte{2})
	h.idp.subject = func(string) string { return "alice" }
	session := signIn(t, forge, forge)
	cookie, _, shown := h.openApproval(forge, "/acme/app/pulls/"+pr.ID, session)
	if r := h.submit(h.srv, cookie, approvalFields(shown)); r.status != http.StatusOK {
		t.Fatalf("approval returned %d", r.status)
	}
	if n := h.countReviewers(cfg, pr); n != 1 {
		t.Fatalf("got %d reviewers before move", n)
	}
	ref := pulls.VersionRef{RepositoryID: h.repo, PullRequestID: pr.ID, VersionID: pr.Version.ID}
	note, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{Version: ref, Author: pr.Opener, IdempotencyKey: "comment-1", Body: "Check the proposed change"})
	if err != nil {
		t.Fatal(err)
	}

	h.moveDev(h.dev, h.next)
	h.moveDev(h.next, h.dev)
	seq := h.read().Manifest.GetSeq()
	credential := "forge:" + forgeSecret(7)
	storage, _ := h.pollStorage(credential)
	poll := pulls.SourcePoll{ForgeClientID: "forge", Moved: pulls.AskMoved(storage, credential), Register: pulls.RegisterAutomatic(storage, credential)}
	for range 2 {
		if err := poll.Round(t.Context(), db, 100); err != nil {
			t.Fatal(err)
		}
	}

	current, err := pulls.Get(t.Context(), db, h.repo, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	v := current.Version
	if v.ID == pr.Version.ID || v.SourceOID != pr.Version.SourceOID || v.TargetOID != pr.Version.TargetOID || v.Author != (pulls.Actor{}) || h.read().Manifest.GetSeq() != seq+1 {
		t.Fatal("expected exactly one new automatic registration with identical tips")
	}
	if n := h.countReviewers(cfg, current); n != 0 {
		t.Errorf("%d reviewers counted for the new version", n)
	}
	old := h.approvals()
	if len(old) != 1 || old[0].GetApprove().GetVersionId() != pr.Version.ID {
		t.Error("original approval missing")
	}
	for id, want := range map[string][]pulls.Comment{pr.Version.ID: {note}, v.ID: nil} {
		ref.VersionID = id
		comments, more, err := pulls.ListComments(t.Context(), db, ref, "", 10)
		if err != nil || more || !slices.Equal(comments, want) {
			t.Errorf("version %s: got %v, more %t, err %v, want %v", id, comments, more, err, want)
		}
	}
}
