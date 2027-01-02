package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authn/oidc"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const sessionMarker = "initial-" + markerULID

// sessionPerson is the account state and the access of alice. Each check of her
// session calls Accepts once.
type sessionPerson struct {
	account   string
	suspended bool
	denied    bool

	// lacks, if set, is one action that the authorizer denies her.
	lacks authz.Action

	checks int
	// at runs ahead of check number when, counted from 1.
	when int
	at   func()

	// gone, if set, suspends her once it returns true.
	gone func() bool
}

func (p *sessionPerson) Accepts(context.Context, string, time.Time) (string, bool, error) {
	p.checks++
	if p.checks == p.when {
		p.at()
	}
	return p.account, !p.suspended && (p.gone == nil || !p.gone()), nil
}

func (p *sessionPerson) LookupHuman(context.Context, string) (string, error) { return p.account, nil }

func (*sessionPerson) Active(_ context.Context, ids []string) ([]string, error) { return ids, nil }

func (*sessionPerson) CountApprovals(context.Context, reviewindex.MergeReview) (int, error) {
	return 0, errors.New("no session route counts approvals")
}

func (p *sessionPerson) Check(ctx context.Context, sub authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
	if p.denied || p.lacks != 0 && act == p.lacks {
		return false, nil
	}
	return builtin.New().Check(ctx, sub, accountID, act, res)
}

// casStore calls before ahead of each manifest CAS of a pod.
type casStore struct {
	*fake.Store
	key    string
	before func()
}

func (s *casStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == s.key {
		s.before()
	}
	return s.Store.Put(ctx, key, body, size, cond)
}

// nodeStore sets read once a review node has been read.
type nodeStore struct {
	objectstore.Getter
	read *atomic.Bool
}

func (s nodeStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Getter.Get(ctx, key, v)
	if err == nil && strings.Contains(key, "/review/") {
		s.read.Store(true)
	}
	return o, err
}

// markingGit returns a Runner that creates file once merge-base, the last git command
// of an attempt, has succeeded.
func markingGit(t *testing.T, file string) *gitexec.Runner {
	t.Helper()
	r := gitexectest.Runner()
	exe := filepath.Join(t.TempDir(), "sandbox")
	script := fmt.Sprintf("#!/bin/sh\n%s \"$@\" || exit\nfor a; do if [ \"$a\" = merge-base ]; then : >%s; fi; done\n", gitexectest.ShellQuote(r.Exe), gitexectest.ShellQuote(file))
	if err := os.WriteFile(exe, []byte(script), 0o700); /* #nosec G306 -- The stand-in must be executable, and only its owner gets access. */ err != nil {
		t.Fatal(err)
	}
	r.Exe = exe
	return r
}

// registerPod is a pod with review on acme/app, whose dev is one commit ahead of
// main.
type registerPod struct {
	t         *testing.T
	srv       *httptest.Server
	st        *fake.Store
	idp       *forgeIdP
	alice     *sessionPerson
	repo      string
	main, dev string

	// next is the child of dev. The repository has it, but no branch reaches it.
	next string

	// casing counts the CASes. The first loses to another commit if race is set.
	casing int
	race   bool

	// gitRan names a file that exists once git has compared the branches, and
	// nodeRead is set once the pod has read a review node.
	gitRan   string
	nodeRead atomic.Bool
}

// newRegisterPod starts the pod. change edits its options.
func newRegisterPod(t *testing.T, change ...func(*podOptions)) *registerPod {
	t.Helper()
	p := &registerPod{t: t, idp: newForgeIdP(t), st: newSessionStore(t), alice: &sessionPerson{account: "01ARYZ6S41TSV4RRFFQ69G5FA0"}, gitRan: filepath.Join(t.TempDir(), "ran")}
	p.repo = createApp(t, p.st)
	p.push(wal.Actor{})
	waltest.EnableReview(t, p.st, signingtest.Signer(), p.repo, sessionMarker)

	file := withAutomatic(clientsJSON(strings.Repeat("\x07", 32)), `["`+markerRepo+`"]`)
	clients, err := loadForgeClients(writeFile(t, "clients", strings.ReplaceAll(file, markerRepo, p.repo)))
	if err != nil {
		t.Fatal(err)
	}
	o := podOptions{
		log: slog.New(slog.DiscardHandler),
		setup: func(f *authSetup) {
			f.checker, f.lookup = p.alice, p.alice
			if f.scopeMap, err = oidc.ParseScopeMap([]byte(`{"dev": ["acme/app:write"]}`), builtin.CheckScope); err != nil {
				t.Fatal(err)
			}
		},
		change: []func(*storageapi.Config){func(c *storageapi.Config) {
			s := &casStore{p.st, manifest.Key(p.repo), func() {
				if p.casing++; p.casing == 1 && p.race {
					p.commit()
				}
			}}
			c.Guard = wal.NewGuard(nodeStore{p.st, &p.nodeRead}, signingtest.Verifier(t, fake.New(nil)))
			c.WAL = wal.NewWriter(s, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{p.repo: sessionMarker})
			c.Cache, c.Git = cache.New(t.TempDir(), p.st, c.Guard, cache.Options{}), markingGit(t, p.gitRan)
			c.Authz = p.alice
			setForgeClients(c, clients)
		}},
	}
	for _, f := range change {
		f(&o)
	}
	p.srv = policyPod(t, p.idp, p.st, o)
	return p
}

// push gives acme/app its two branches and the commit next. dev adds a file. If review is on, by introduced
// both commits.
func (p *registerPod) push(by wal.Actor) {
	p.t.Helper()
	dir := p.t.TempDir()
	git := func(stdin string, args ...string) string {
		p.t.Helper()
		cmd := exec.CommandContext(p.t.Context(), "git", args...)
		cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
		cmd.Env = append(os.Environ(), "GIT_DIR="+dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.Output()
		if err != nil {
			p.t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "-q", "--bare")
	tree := git("", "mktree")
	p.main = git("", "commit-tree", tree, "-m", "main")
	blob := git("hello\n", "hash-object", "-w", "--stdin")
	p.dev = git("", "commit-tree", git("100644 blob "+blob+"\thello.txt\n", "mktree"), "-m", "dev", "-p", p.main)
	p.next = git("", "commit-tree", p.dev+"^{tree}", "-m", "next", "-p", p.dev)
	base := filepath.Join(p.t.TempDir(), "p")
	name := base + "-" + git(p.next+"\n", "pack-objects", "-q", "--revs", base)
	data, err := os.ReadFile(name + ".pack") // #nosec G304 -- The test wrote the file.
	if err != nil {
		p.t.Fatal(err)
	}
	index, err := os.ReadFile(name + ".idx") // #nosec G304 -- The test wrote the file.
	if err != nil {
		p.t.Fatal(err)
	}
	updates := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/dev"), NewOid: p.dev}, {Ref: []byte("refs/heads/main"), NewOid: p.main}}
	review := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return []wal.IntroducedCommit{{OID: p.main}, {OID: p.dev}}, nil
	}}
	if _, err := p.writer().PushReview(p.t.Context(), by, p.repo, p.read(), updates, &wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil, review); err != nil {
		p.t.Fatal(err)
	}
}

// writer writes as another pod does.
func (p *registerPod) writer() *wal.Writer {
	return wal.NewWriter(p.st, wal.NewGuard(p.st, signingtest.Verifier(p.t, fake.New(nil))), signingtest.Signer(), time.Now).
		WithReviewMarkers(map[string]string{p.repo: sessionMarker})
}

func (p *registerPod) read() manifest.Snapshot {
	p.t.Helper()
	snap, err := manifest.Read(p.t.Context(), p.st, p.repo)
	if err != nil {
		p.t.Fatal(err)
	}
	return snap
}

// commit flips the visibility, which alice's access doesn't depend on.
func (p *registerPod) commit() {
	v := margitv1.Visibility_VISIBILITY_PUBLIC
	if manifest.Public(p.read().Manifest.GetVisibility()) {
		v = margitv1.Visibility_VISIBILITY_PRIVATE
	}
	if _, err := p.writer().SetVisibility(p.t.Context(), wal.Actor{}, p.repo, p.read(), v); err != nil {
		p.t.Error(err)
	}
}

// post sends in to a session route with the forge credential, if set.
func (p *registerPod) post(path string, in map[string]any, forge string) reply {
	p.t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		p.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), http.MethodPost, p.srv.URL+path, bytes.NewReader(b))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+forgeSecret(1))
	req.Header.Set("Content-Type", "application/json")
	if forge != "" {
		req.Header.Set(forgeclient.Header, forge)
	}
	return send(p.t, p.srv, req)
}

type sessionRegistration struct {
	path string
	body map[string]any
}

// registrations returns a request to each route. The second registers a later version
// of the first one's pull request.
func (p *registerPod) registrations() []sessionRegistration {
	version := func(id string) map[string]any {
		return map[string]any{
			"digest": digestOf("x"), "org": "acme", "repo": "app", "account_id": p.alice.account,
			"repository_id": p.repo, "marker": sessionMarker, "pull_request_id": "01ARYZ6S41TSV4RRFFQ69G5FA1", "version_id": id,
			"source_oid": p.dev, "target_oid": p.main, "merge_base": p.main,
		}
	}
	first := version("01ARYZ6S41TSV4RRFFQ69G5FA2")
	first["source_ref_raw"], first["target_ref_raw"] = []byte("refs/heads/dev"), []byte("refs/heads/main")
	return []sessionRegistration{{"/-/sessions/register-pull-request", first}, {"/-/sessions/register-version", version("01ARYZ6S41TSV4RRFFQ69G5FA3")}}
}

func (r sessionRegistration) as(session string) map[string]any {
	b := maps.Clone(r.body)
	b["id"] = session
	return b
}

// A session registers without a token that can write. Every attempt asks for the
// session, the account and Write again, also when the registration exists, so losing
// any of them stops a registration before its CAS and a retry after it.
func TestSessionRegistration(t *testing.T) {
	forge := "forge:" + forgeSecret(7)
	p := newRegisterPod(t)
	var session string
	losses := map[string]struct {
		lose, restore func()
		status        int
		body          string
	}{
		"logged out": {func() {
			if err := client.NewSessions(p.srv.URL, forgeSecret(1), p.srv.Client()).End(t.Context(), session, digestOf("x")); err != nil {
				t.Error(err)
			}
		}, func() {}, http.StatusUnauthorized, "invalid session"},
		"suspended":       {func() { p.alice.suspended = true }, func() { p.alice.suspended = false }, http.StatusUnauthorized, "invalid session"},
		"no write access": {func() { p.alice.denied = true }, func() { p.alice.denied = false }, http.StatusForbidden, `"code":"write_denied"`},
		"no account":      {func() { p.alice.account = "" }, func() { p.alice.account = "01ARYZ6S41TSV4RRFFQ69G5FA0" }, http.StatusForbidden, `"code":"write_denied"`},
		"another account": {func() { p.alice.account = markerULID }, func() { p.alice.account = "01ARYZ6S41TSV4RRFFQ69G5FA0" }, http.StatusForbidden, `"code":"write_denied"`},
	}
	// refuse loses the access at each check up to last.
	refuse := func(r sessionRegistration, last int) {
		t.Helper()
		for name, l := range losses {
			for when := 1; when <= last; when++ {
				session = newWriteSession(t, p.srv, p.idp, true)
				seq := p.read().Manifest.GetSeq()
				p.alice.checks, p.alice.when, p.alice.at, p.casing, p.race = 0, when, l.lose, 0, last == 5
				got := p.post(r.path, r.as(session), forge)
				p.alice.when = 0
				l.restore()
				if got.status != l.status || !strings.Contains(got.body, l.body) || strings.Contains(got.body, "source_oid") {
					t.Errorf("%s, %s at check %d: %d %s, want %d with %s", r.path, name, when, got.status, got.body, l.status, l.body)
				}
				// The other write commits once, and the registration never does.
				if lost := max(0, (when-2)/2); p.casing != lost || p.read().Manifest.GetSeq() != seq+uint64(lost) {
					t.Errorf("%s, %s at check %d: %d CASes and seq %d after %d", r.path, name, when, p.casing, p.read().Manifest.GetSeq(), seq)
				}
			}
		}
		p.race = false
	}

	for _, r := range p.registrations() {
		refuse(r, 5)

		session = newWriteSession(t, p.srv, p.idp, true)
		for name, tc := range map[string]struct {
			session, forge string
			body           string
		}{
			"no forge credential":   {session, "", "invalid_forge_client"},
			"session secret":        {session, "forge:" + forgeSecret(1), "invalid_forge_client"},
			"created without write": {newWriteSession(t, p.srv, p.idp, false), forge, "write_denied"},
		} {
			if got := p.post(r.path, r.as(tc.session), tc.forge); got.status != http.StatusForbidden || !strings.Contains(got.body, tc.body) {
				t.Errorf("%s, %s: %d %s, want 403 with %s", r.path, name, got.status, got.body, tc.body)
			}
		}

		// The first CAS loses, and the second attempt registers.
		p.casing, p.race = 0, true
		got := p.post(r.path, r.as(session), forge)
		p.race = false
		if got.status != http.StatusOK || p.casing != 2 || !strings.Contains(got.body, `"author_account_id":"`+p.alice.account+`"`) || strings.Contains(got.body, "token") {
			t.Fatalf("%s: %d %s after %d CASes, want a registration by alice after 2", r.path, got.status, got.body, p.casing)
		}
		seq := p.read().Manifest.GetSeq()
		o, err := p.st.Get(t.Context(), p.read().Manifest.GetEntries()[len(p.read().Manifest.GetEntries())-1].GetKey(), "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(o.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte(session)) || !bytes.Contains(raw, []byte(p.alice.account)) || !bytes.Contains(raw, []byte(authn.HumanSubject(p.idp.URL, "alice"))) {
			t.Errorf("%s: the entry lacks the session's ID, account or subject", r.path)
		}

		// A retry after a new sign-in returns the same registration, but only with access.
		refuse(r, 3)
		if again := p.post(r.path, r.as(newWriteSession(t, p.srv, p.idp, true)), forge); again.status != http.StatusOK || again.body != got.body {
			t.Errorf("%s again: %d %s, want %s", r.path, again.status, again.body, got.body)
		}
		if now := p.read().Manifest.GetSeq(); now != seq {
			t.Errorf("%s again: seq %d, want %d", r.path, now, seq)
		}
	}
}

// pkg/client and the routes agree on the requests, the answers and the codes.
func TestSessionRegistrationClient(t *testing.T) {
	p := newRegisterPod(t)
	sessions := client.NewSessions(p.srv.URL, forgeSecret(1), p.srv.Client())
	by := func(credential string) client.SessionRegistration {
		return client.SessionRegistration{ID: newWriteSession(t, p.srv, p.idp, true), Digest: digestOf("x"), Org: "acme", Repo: "app", Credential: credential}
	}
	forge, subject := "forge:"+forgeSecret(7), authn.HumanSubject(p.idp.URL, "alice")
	first := storageapiv1.Registration{
		RepositoryId: p.repo, Marker: sessionMarker, PullRequestId: "01ARYZ6S41TSV4RRFFQ69G5FA1",
		VersionId: "01ARYZ6S41TSV4RRFFQ69G5FA2", FirstVersionId: "01ARYZ6S41TSV4RRFFQ69G5FA2",
		OpenerAccountId: p.alice.account, OpenerSubject: subject, AuthorAccountId: p.alice.account, AuthorSubject: subject,
		SourceRefRaw: []byte("refs/heads/dev"), TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: p.dev, TargetOid: p.main, MergeBase: p.main,
	}
	later := first
	later.VersionId = "01ARYZ6S41TSV4RRFFQ69G5FA3"

	refused := func(name string, err error, unknown bool, status int, code string) {
		t.Helper()
		e, ok := errors.AsType[*client.Error](err)
		if errors.Is(err, client.ErrOutcomeUnknown) != unknown || !ok || e.StatusCode != status || e.Code != code {
			t.Errorf("%s: %v, want status %d with code %q and an unknown outcome: %t", name, err, status, code, unknown)
		}
	}
	refused("version of an unregistered pull request", sessions.RegisterVersion(t.Context(), by(forge), later), false, http.StatusNotFound, client.CodeNotRegistered)

	for name, call := range map[string]struct {
		send func(context.Context, client.SessionRegistration, storageapiv1.Registration) error
		want storageapiv1.Registration
	}{"open": {sessions.RegisterPullRequest, first}, "version": {sessions.RegisterVersion, later}} {
		refused(name+", wrong forge credential", call.send(t.Context(), by("forge:"+forgeSecret(1)), call.want), true, http.StatusForbidden, client.CodeInvalidForgeClient)
		p.alice.denied = true
		refused(name+", no write access", call.send(t.Context(), by(forge), call.want), true, http.StatusForbidden, client.CodeWriteDenied)
		p.alice.denied = false
		ended := by(forge)
		if err := sessions.End(t.Context(), ended.ID, ended.Digest); err != nil {
			t.Fatal(err)
		}
		refused(name+", ended session", call.send(t.Context(), ended, call.want), true, http.StatusUnauthorized, "")
	}

	if err := sessions.RegisterPullRequest(t.Context(), by(forge), first); err != nil {
		t.Fatal(err)
	}
	if err := sessions.RegisterVersion(t.Context(), by(forge), later); err != nil {
		t.Fatal(err)
	}

	// Another session of the same person gets the registration that exists, and the
	// session's read token finds it.
	seq := p.read().Manifest.GetSeq()
	again := by(forge)
	if err := sessions.RegisterVersion(t.Context(), again, later); err != nil {
		t.Error(err)
	}
	if now := p.read().Manifest.GetSeq(); now != seq {
		t.Errorf("sent again: seq %d, want %d", now, seq)
	}
	tok, err := sessions.Token(t.Context(), again.ID, again.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.New(p.srv.URL, nil, p.srv.Client()).WithToken(tok).GetRegistration(t.Context(), "acme", "app", forge, later); err != nil {
		t.Error(err)
	}

	moved := later
	moved.SourceOid = p.main
	refused("other values", sessions.RegisterVersion(t.Context(), by(forge), moved), false, http.StatusConflict, client.CodeRegistrationMismatch)
}

// Access that is lost while git runs, or while the index is read for a registration
// that exists, stops the commit and the answer. Git and the read themselves take the
// access away, so a check that comes too early finds it and fails the test.
func TestSessionRegistrationLateCheck(t *testing.T) {
	forge := "forge:" + forgeSecret(7)
	p := newRegisterPod(t)
	gitRan := func() bool {
		_, err := os.Stat(p.gitRan)
		return err == nil
	}
	for _, r := range p.registrations() {
		lose := func(name string, during func() bool) {
			t.Helper()
			body := r.as(newWriteSession(t, p.srv, p.idp, true))
			before := p.read().Version
			if err := os.RemoveAll(p.gitRan); err != nil {
				t.Fatal(err)
			}
			p.nodeRead.Store(false)
			p.casing, p.alice.gone = 0, during
			got := p.post(r.path, body, forge)
			p.alice.gone = nil
			if !during() {
				t.Errorf("%s, %s: it never happened", r.path, name)
			}
			if got.status != http.StatusUnauthorized || !strings.Contains(got.body, "invalid session") || strings.Contains(got.body, "source_oid") {
				t.Errorf("%s, %s: %d %s, want 401 without a registration", r.path, name, got.status, got.body)
			}
			if p.casing != 0 || p.read().Version != before {
				t.Errorf("%s, %s: %d CASes, want none and the same manifest", r.path, name, p.casing)
			}
		}
		lose("git", gitRan)
		if got := p.post(r.path, r.as(newWriteSession(t, p.srv, p.idp, true)), forge); got.status != http.StatusOK {
			t.Fatalf("%s: %d %s, want a registration", r.path, got.status, got.body)
		}
		lose("lookup", p.nodeRead.Load)
		if gitRan() {
			t.Errorf("%s: git ran for a registration that exists", r.path)
		}
	}
}
