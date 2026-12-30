package main

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// reviewEmail is the email claim of every ID token. It differs from sub unless a test uses
// it as both.
const reviewEmail = "person@example.com"

var hiddenInput = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)

// reviewHost has an account directory in automatic mode and a repository with review enabled.
type reviewHost struct {
	*registerPod
	b       accountBootstrap
	clients string
}

func emptyReviewHost(t *testing.T) *reviewHost {
	t.Helper()
	idp := newForgeIdP(t)
	idp.claims = map[string]any{"email": reviewEmail, "email_verified": true}
	b, live, _ := newServedDirectory(t, idp)
	h := &reviewHost{registerPod: &registerPod{t: t, idp: idp, st: live}, b: b}
	h.repo = createApp(t, live)
	h.clients = writeFile(t, "clients", strings.Replace(clientsJSON(strings.Repeat("\x07", 32)), markerRepo, h.repo, 1))
	waltest.EnableReview(t, live, signingtest.Signer(), h.repo, sessionMarker)
	return h
}

// carol has pushed and registered a pull request. alice has no account yet.
func newReviewHost(t *testing.T, alice string) *reviewHost {
	t.Helper()
	h := emptyReviewHost(t)
	idp := h.idp
	idp.subject = func(audience string) string {
		if audience == "forge" {
			return "carol"
		}
		return alice
	}
	h.srv = h.pod(h.b, h.st)

	// Her first sign-in binds carol, and the push needs her account.
	session := newWriteSession(t, h.srv, idp, true)
	carol := wal.Actor{Subject: authn.HumanSubject(idp.URL, "carol"), AccountID: h.binding("carol").GetAccountId()}
	h.push(carol)
	h.alice = &sessionPerson{account: carol.AccountID}
	r := h.registrations()[0]
	if got := h.post(r.path, r.as(session), "forge:"+forgeSecret(7)); got.status != http.StatusOK {
		t.Fatalf("register: %d %s", got.status, got.body)
	}
	return h
}

// pod starts another pod, which uses the account directory through b and writes to
// repositories through st. change edits its configuration.
func (h *reviewHost) pod(b accountBootstrap, st store, change ...func(*storageapi.Config)) *httptest.Server {
	h.t.Helper()
	return policyPod(h.t, h.idp, h.st, h.options(b, st, change...))
}

// options returns the options of pod.
func (h *reviewHost) options(b accountBootstrap, st store, change ...func(*storageapi.Config)) podOptions {
	t := h.t
	t.Helper()
	clients, err := loadForgeClients(h.clients)
	if err != nil {
		t.Fatal(err)
	}
	return podOptions{
		log: slog.New(slog.DiscardHandler), forgeURL: reviewForge,
		setup: func(f *authSetup) {
			if err := f.useAccounts(t.Context(), b, accounts.ModeAutomatic); err != nil {
				t.Fatal(err)
			}
			if f.scopeMap, err = oidc.ParseScopeMap([]byte(`{"dev": ["acme/app:write"]}`), builtin.CheckScope); err != nil {
				t.Fatal(err)
			}
		},
		change: append([]func(*storageapi.Config){func(c *storageapi.Config) {
			c.Guard = wal.NewGuard(st, signingtest.Verifier(t, fake.New(nil)))
			c.WAL = wal.NewWriter(st, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{h.repo: sessionMarker})
			c.Cache, c.Git = cache.New(t.TempDir(), st, c.Guard, cache.Options{}), gitexectest.Runner()
			c.ForgeClients = clients
		}}, change...),
	}
}

// binding returns the account binding of subject, or nil.
func (h *reviewHost) binding(subject string) *margitv1.AccountBinding {
	h.t.Helper()
	var found *margitv1.AccountBinding
	for _, b := range loadPinned(h.t, h.b).Directory().GetBindings() {
		if b.GetSubject() == subject {
			if found != nil {
				h.t.Errorf("%s has two accounts", subject)
			}
			found = b
		}
	}
	return found
}

// confirmed returns the cookie of a callback and the confirmation in it.
func (h *reviewHost) confirmed(callback reply) (*http.Cookie, *margitv1.ReviewConfirmation) {
	h.t.Helper()
	c := replyCookie(callback, reviewCookie)
	if callback.status != http.StatusSeeOther || callback.location != "/-/review/confirm" || c == nil {
		h.t.Fatalf("callback: %d to %q, want the page\n%s", callback.status, callback.location, callback.body)
	}
	keys, err := token.LoadKeys(tokenKeyDir)
	if err != nil {
		h.t.Fatal(err)
	}
	rc, err := token.OpenConfirmation(keys, c.Value, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	return c, rc
}

// approvalFields returns the hidden fields on an approval page.
func approvalFields(page reply) url.Values {
	form := url.Values{}
	for _, m := range hiddenInput.FindAllStringSubmatch(page.body, -1) {
		form.Add(m[1], html.UnescapeString(m[2]))
	}
	return form
}

// approvals returns the approvals in the log.
func (h *reviewHost) approvals() []*margitv1.Entry {
	h.t.Helper()
	var found []*margitv1.Entry
	for _, ref := range h.read().Manifest.GetEntries() {
		_, e, err := wal.Read(h.t.Context(), h.st, signingtest.Verifier(h.t, fake.New(nil)), h.repo, ref)
		if err != nil {
			h.t.Fatal(err)
		}
		if e.GetApprove() != nil {
			found = append(found, e)
		}
	}
	return found
}

// submit posts form to srv as a browser does from the page.
func (h *reviewHost) submit(srv *httptest.Server, c *http.Cookie, form url.Values) reply {
	h.t.Helper()
	req := newRequest(h.t, http.MethodPost, srv.URL+"/-/review/confirm", form)
	req.Header.Set("Origin", "null")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(c)
	return send(h.t, srv, req)
}

// deafStore commits the first write of key once armed is set, but its pod never learns
// that. The writer would retry any other failed read for a minute.
type deafStore struct {
	*fake.Store
	key         string
	armed, deaf atomic.Bool
}

func (s *deafStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if key == s.key && err == nil && s.armed.Load() {
		s.deaf.Store(true)
		return "", objectstore.ErrUnknownOutcome
	}
	return v, err
}

func (s *deafStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == s.key && s.deaf.Load() {
		return nil, manifest.ErrSchemaVersion
	}
	return s.Store.Get(ctx, key, v)
}

// One approval passes through four pods. alice sees the version that carol registered,
// the pod that commits her approval can't tell her so, and another pod returns the
// receipt.
//
// The pod of the link checks nothing later, because its copy of the account directory can
// be from before alice had an account.
func TestReviewApproval(t *testing.T) {
	h := newReviewHost(t, "alice")
	deaf := &deafStore{Store: h.st, key: manifest.Key(h.repo)}
	callback, first, second := h.pod(h.b, h.st), h.pod(h.b, deaf), h.pod(h.b, h.st)
	got := h.signInToApprove(callback)
	c, rc := h.confirmed(got)
	alice, account := authn.HumanSubject(h.idp.URL, "alice"), h.binding("alice").GetAccountId()

	page := h.get(first.URL+got.location, c)
	body := html.UnescapeString(page.body)
	form := approvalFields(page)
	want := url.Values{
		"form_token": {rc.GetFormToken()}, "operation_id": {rc.GetOperationId()}, "account_id": {account}, "marker": {sessionMarker},
		"repository_id": {h.repo}, "pull_request_id": {"01ARYZ6S41TSV4RRFFQ69G5FA1"}, "version_id": {"01ARYZ6S41TSV4RRFFQ69G5FA2"},
		"source_ref_raw": {"cmVmcy9oZWFkcy9kZXY="}, "target_ref_raw": {"cmVmcy9oZWFkcy9tYWlu"},
		"source_oid": {h.dev}, "target_oid": {h.main}, "merge_base": {h.main}, "latest_withdrawal_seq": {"0"},
	}
	if page.status != http.StatusOK || form.Encode() != want.Encode() {
		t.Fatalf("page: %d with the form\n%v, want\n%v\n%s", page.status, form, want, page.body)
	}
	for name, shown := range map[string]string{
		"Account ID": account, "Subject": alice, "Repository": "acme/app", "Repository ID": h.repo,
		"Pull request ID": "01ARYZ6S41TSV4RRFFQ69G5FA1", "Version ID": "01ARYZ6S41TSV4RRFFQ69G5FA2",
		"Source branch": "refs/heads/dev", "Source commit": h.dev, "Target branch": "refs/heads/main", "Target commit": h.main, "Merge base": h.main,
	} {
		if !strings.Contains(body, `<th scope="row">`+name+`</th><td><code>`+shown+`</code>`) {
			t.Errorf("the page doesn't show %s %q", name, shown)
		}
	}
	if !strings.Contains(body, "+hello") || strings.Contains(body, reviewEmail) {
		t.Errorf("want the patch and no email address\n%s", page.body)
	}

	// The approval commits on the first pod.
	seq := h.read().Manifest.GetSeq() + 1
	deaf.armed.Store(true)
	if r := h.submit(first, c, form); r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "unknown whether") {
		t.Errorf("lost outcome: %d\n%s", r.status, r.body)
	}
	committed := h.read()
	if committed.Manifest.GetSeq() != seq {
		t.Fatalf("seq %d, want the approval at %d", committed.Manifest.GetSeq(), seq)
	}
	if r := h.submit(second, c, form); r.status != http.StatusOK || !strings.Contains(r.body, fmt.Sprintf("as entry %d of", seq)) {
		t.Errorf("same form on another pod: %d, want the receipt of entry %d\n%s", r.status, seq, r.body)
	}
	if r := h.get(second.URL+got.location, c); r.status != http.StatusOK || !strings.Contains(r.body, "already counts") || strings.Contains(r.body, "<form") {
		t.Errorf("page after the approval: %d\n%s", r.status, r.body)
	}
	if h.read().Version != committed.Version {
		t.Error("sending the form again or reloading the page changed the manifest")
	}

	entries := committed.Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	approval := &margitv1.Approve{
		OperationId: rc.GetOperationId(), RequestDigest: e.GetApprove().GetRequestDigest(),
		PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FA1", VersionId: "01ARYZ6S41TSV4RRFFQ69G5FA2",
		SourceRef: []byte("refs/heads/dev"), TargetRef: []byte("refs/heads/main"), SourceOid: h.dev, TargetOid: h.main, MergeBase: h.main,
		Approval: &margitv1.ReviewApproval{ReviewerSubject: alice, TokenId: rc.GetTokenId(), CredentialIssuedAt: rc.GetIssuedAt()},
	}
	if !proto.Equal(e.GetApprove(), approval) || e.GetRepoId() != h.repo || e.GetSeq() != seq ||
		e.GetActor() != alice || e.GetActorAccountId() != account || e.GetActorTokenId() != rc.GetTokenId() {
		t.Errorf("entry %v, want alice's %v", e, approval)
	}

	// The ID in the only grant is the one to revoke. A new pod has no old copy of the
	// revocations.
	grants := h.grants()
	if len(grants) != 1 || grants[0].GetTokenId() != e.GetActorTokenId() {
		t.Fatalf("grants %v, want one for token %s", grants, e.GetActorTokenId())
	}
	if err := token.RevokeID(t.Context(), h.st, grants[0].GetTokenId(), time.Now()); err != nil {
		t.Fatal(err)
	}
	revoked := h.pod(h.b, h.st)
	for name, r := range map[string]reply{"page": h.get(revoked.URL+got.location, c), "form": h.submit(revoked, c, form)} {
		if r.status != http.StatusBadRequest || !strings.Contains(r.body, "no valid sign-in") {
			t.Errorf("%s after the revocation: %d\n%s", name, r.status, r.body)
		}
	}
}

// Registering a version, signing in to the forge, signing in to storage and opening the
// page record no approval. Submitting the form of the page records one.
func TestReviewApprovalOnlyOnSubmit(t *testing.T) {
	h := newReviewHost(t, "alice")
	registered := h.read().Version
	unapproved := func(after string) {
		t.Helper()
		if got := h.approvals(); len(got) != 0 || h.read().Version != registered {
			t.Fatalf("%s: approvals %v, or another commit", after, got)
		}
	}
	unapproved("registration")

	h.idp.subject = func(string) string { return "alice" }
	newWriteSession(t, h.srv, h.idp, true)
	account := h.binding("alice").GetAccountId()
	if account == "" {
		t.Fatal("alice has no account after her sign-in to the forge")
	}
	unapproved("sign-in to the forge")

	got := h.signInToApprove(h.srv)
	c, rc := h.confirmed(got)
	unapproved("sign-in to storage")

	page := h.get(h.srv.URL+got.location, c)
	form := approvalFields(page)
	if page.status != http.StatusOK || form.Get("operation_id") != rc.GetOperationId() {
		t.Fatalf("page: %d, want the form\n%s", page.status, page.body)
	}
	unapproved("page")

	if r := h.submit(h.srv, c, form); r.status != http.StatusOK {
		t.Fatalf("form: %d\n%s", r.status, r.body)
	}
	if got := h.approvals(); len(got) != 1 || got[0].GetApprove().GetOperationId() != rc.GetOperationId() ||
		got[0].GetActorAccountId() != account || got[0].GetActorTokenId() != rc.GetTokenId() {
		t.Errorf("approvals %v, want only the one that alice confirmed", got)
	}
}

// carol registers a second version without moving a branch, so both versions have the same
// refs and commits and neither is stale. alice opens the pages of both and submits one
// form. Only that version has her approval, whichever of the two it is.
// See docs/adr/0086-approval-attestations.md and docs/adr/0091-browser-approval.md.
func TestReviewApprovalSameCommits(t *testing.T) {
	const older, newer = "01ARYZ6S41TSV4RRFFQ69G5FA2", "01ARYZ6S41TSV4RRFFQ69G5FA3"
	for name, tc := range map[string]struct{ approved, other string }{
		"older version": {older, newer},
		"newer version": {newer, older},
	} {
		t.Run(name, func(t *testing.T) {
			h := newReviewHost(t, "alice")
			second := h.registrations()[1]
			if r := h.post(second.path, second.as(newWriteSession(t, h.srv, h.idp, true)), "forge:"+forgeSecret(7)); r.status != http.StatusOK {
				t.Fatalf("register the second version: %d %s", r.status, r.body)
			}
			registered := h.read().Version

			// open signs alice in for one version and returns its page.
			open := func(version string) (*http.Cookie, reply) {
				t.Helper()
				callback := h.followApproval(strings.Replace(h.approveURL(), older, version, 1), h.srv)
				c, _ := h.confirmed(callback)
				page := h.get(h.srv.URL+callback.location, c)
				if page.status != http.StatusOK || !strings.Contains(page.body, "<code>"+version+"</code>") {
					t.Fatalf("page: %d, want version %s\n%s", page.status, version, page.body)
				}
				return c, page
			}

			_, page := open(tc.other)
			unsent := approvalFields(page)
			c, page := open(tc.approved)
			form := approvalFields(page)
			if form.Get("version_id") != tc.approved || unsent.Get("version_id") != tc.other {
				t.Fatalf("forms for versions %q and %q, want %q and %q", form.Get("version_id"), unsent.Get("version_id"), tc.approved, tc.other)
			}
			for _, field := range []string{"source_ref_raw", "target_ref_raw", "source_oid", "target_oid", "merge_base"} {
				if form.Get(field) == "" || form.Get(field) != unsent.Get(field) {
					t.Errorf("%s: %q and %q, want the same value for both versions", field, form.Get(field), unsent.Get(field))
				}
			}
			if h.read().Version != registered {
				t.Error("opening the pages changed the manifest")
			}

			if r := h.submit(h.srv, c, form); r.status != http.StatusOK {
				t.Fatalf("form: %d\n%s", r.status, r.body)
			}
			approved := h.read().Version

			// The page answers from the review index, and the log has the entries.
			if _, page := open(tc.approved); !strings.Contains(page.body, "already counts") || strings.Contains(page.body, "<form") {
				t.Errorf("approved version: want no form and an approval that counts\n%s", page.body)
			}
			if _, page := open(tc.other); strings.Contains(page.body, "already counts") || approvalFields(page).Get("version_id") != tc.other {
				t.Errorf("other version: want its form and no approval\n%s", page.body)
			}
			if got := h.approvals(); len(got) != 1 || got[0].GetApprove().GetVersionId() != tc.approved ||
				got[0].GetActorAccountId() != h.binding("alice").GetAccountId() {
				t.Errorf("approvals %v, want only alice's of version %s", got, tc.approved)
			}
			if h.read().Version != approved {
				t.Error("opening the pages again changed the manifest")
			}
		})
	}
}

// overtakenStore calls before ahead of the first write of the account directory.
type overtakenStore struct {
	*fake.Store
	before func()
	done   atomic.Bool
}

func (s *overtakenStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == accounts.Key && !s.done.Swap(true) {
		s.before()
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

// overtaken returns h.b for a pod whose first binding loses its race to bob's.
func (h *reviewHost) overtaken() accountBootstrap {
	h.t.Helper()
	other, err := accounts.NewResolver(served(h.t, h.b), accounts.ModeAutomatic)
	if err != nil {
		h.t.Fatal(err)
	}
	b := h.b
	b.live = &overtakenStore{Store: h.st, before: func() {
		if _, err := other.SignIn(h.t.Context(), h.idp.URL, "bob", ulid.New(time.Now())); err != nil {
			h.t.Error(err)
		}
	}}
	return b
}

// A first sign-in for an approval binds alice and writes one grant, also if somebody
// else's first sign-in overtakes it. Neither kind of event says what she wanted to
// approve or holds her email claim. An address that is also her sub stays in the subject.
func TestReviewFirstSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		sub     string
		intents int
	}{
		"first try":        {"alice", 1},
		"lost race":        {"alice", 2},
		"email is the sub": {reviewEmail, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newReviewHost(t, tc.sub)
			b := h.b
			if tc.intents == 2 {
				b = h.overtaken()
			}
			if h.binding(tc.sub) != nil {
				t.Fatal("alice has an account before she signs in")
			}
			srv := h.pod(b, h.st)
			got := h.signInToApprove(srv)
			c, rc := h.confirmed(got)
			alice, binding := authn.HumanSubject(h.idp.URL, tc.sub), h.binding(tc.sub)
			account := binding.GetAccountId()
			if r := h.get(srv.URL+got.location, c); account == "" || r.status != http.StatusOK || !strings.Contains(r.body, account) {
				t.Errorf("page: %d, want alice's account %q\n%s", r.status, account, r.body)
			}

			private := []string{h.repo, rc.GetPullRequestId(), rc.GetVersionId(), rc.GetOperationId(), rc.GetFormToken(), c.Value}
			if tc.sub != reviewEmail {
				private = append(private, reviewEmail)
			}

			// The binding names the intent that won. The order of the events doesn't show it,
			// because ULIDs from the same millisecond aren't ordered.
			var intents, won, grants int
			for _, e := range auditEvents(t, h.st) {
				if e.GetRequestId() != got.requestID {
					if e.GetReviewGrant() != nil || e.GetActor() == alice {
						t.Errorf("event %v of another request", e)
					}
					continue
				}
				want := &margitv1.AuditEvent{Id: e.GetId(), Time: e.GetTime(), Actor: alice, RequestId: got.requestID}
				if i := e.GetAccountDirectoryIntent(); i != nil {
					intents++
					if e.GetId() == binding.GetEventId() && i.GetAccountId() == account {
						won++
					}
					want.Body = &margitv1.AuditEvent_AccountDirectoryIntent{AccountDirectoryIntent: &margitv1.AccountDirectoryIntent{
						DirectoryId: h.b.config.DirectoryID, Epoch: h.b.config.Epoch, Generation: i.GetGeneration(), WriterToken: i.GetWriterToken(),
						Mutation: margitv1.AccountMutation_ACCOUNT_MUTATION_BIND, Issuer: h.idp.URL, Subject: tc.sub, AccountId: i.GetAccountId(),
					}}
				} else {
					grants++
					want.Body = &margitv1.AuditEvent_ReviewGrant{ReviewGrant: &margitv1.ReviewGrant{
						TokenId: rc.GetTokenId(), Subject: alice, Scopes: []string{"acme/app:write"},
						Expires: timestamppb.New(rc.GetIssuedAt().AsTime().Add(30 * time.Minute)),
						Purpose: margitv1.ReviewGrantPurpose_REVIEW_GRANT_PURPOSE_APPROVAL,
					}}
				}

				// proto.Equal compares unknown fields too, so the event holds nothing else.
				if !proto.Equal(e, want) {
					t.Errorf("event\n%v, want\n%v", e, want)
				}
				raw, err := proto.Marshal(e)
				if err != nil {
					t.Fatal(err)
				}
				for _, value := range private {
					if bytes.Contains(raw, []byte(value)) {
						t.Errorf("event %v holds %q", e, value)
					}
				}
			}
			if grants != 1 || intents != tc.intents || won != 1 {
				t.Errorf("%d grants, %d intents and %d of them for the binding %v, want 1, %d and 1", grants, intents, won, binding, tc.intents)
			}
		})
	}
}
