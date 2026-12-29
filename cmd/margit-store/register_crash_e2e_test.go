//go:build e2e

package main

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"google.golang.org/protobuf/proto"
)

// crashRoots names a PEM file with the only roots that a child process trusts.
const crashRoots = "MARGIT_TEST_ROOTS"

// serve has no flag for the roots of its IdP and account archive, and Go reads
// SSL_CERT_FILE on Linux only by default. The child also needs
// GODEBUG=x509usefallbackroots=1.
func init() {
	file := os.Getenv(crashRoots)
	if file == "" {
		return
	}
	b, err := os.ReadFile(file)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(b) {
		panic("no certificate in " + crashRoots)
	}
	x509.SetFallbackRoots(roots)
}

// archiveServer serves st as the bucket "backup" of the account archive, with a
// COMPLIANCE retention on every object. The local stores differ in their support
// for Object Lock, and serve takes only an https archive.
func archiveServer(t *testing.T, st *fake.Store) *httptest.Server {
	t.Helper()
	refuse := func(w http.ResponseWriter, status int, code string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<Error><Code>"+code+"</Code></Error>")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/backup/")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("object-lock"):
			_, _ = io.WriteString(w, lockConfig("COMPLIANCE"))
		case r.Method == http.MethodGet:
			o, err := st.Get(r.Context(), key, "")
			if errors.Is(err, objectstore.ErrNotFound) {
				refuse(w, http.StatusNotFound, "NoSuchKey")
				return
			}
			if err != nil {
				refuse(w, http.StatusInternalServerError, "InternalError")
				return
			}
			defer func() { _ = o.Body.Close() }()
			for k, v := range lockHeader("COMPLIANCE", testRetainedUntil.Format(time.RFC3339)) {
				w.Header()[k] = v
			}
			w.Header().Set("ETag", string(o.Version))
			w.Header().Set("Content-Length", strconv.FormatInt(o.Size, 10))
			_, _ = io.Copy(w, o.Body)
		case r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*":
			b, err := io.ReadAll(r.Body)
			if err != nil {
				refuse(w, http.StatusBadRequest, "IncompleteBody")
				return
			}
			v, err := st.Put(r.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
			if errors.Is(err, objectstore.ErrPreconditionFailed) {
				refuse(w, http.StatusPreconditionFailed, "PreconditionFailed")
				return
			}
			if err != nil {
				refuse(w, http.StatusInternalServerError, "InternalError")
				return
			}
			w.Header().Set("ETag", string(v))
		default:
			refuse(w, http.StatusNotImplemented, "NotImplemented")
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// registrant is a person with an account at a forge.
type registrant struct{ subject, accountID string }

// withAccounts returns the seed, which has markers, with accounts for alice and
// bob, and flags that turn on accounts and the forge client in every pod.
func (s *crashSeed) withAccounts(t *testing.T) (seeded *crashSeed, alice, bob registrant) {
	t.Helper()
	r := *s
	_, store := s.store(t)
	idp, backup := newForgeIdP(t), fake.New(nil)
	archive := archiveServer(t, backup)
	b := accountBootstrap{
		live: store, archive: fakeArchive{Store: backup}, signer: s.signer, verifier: signing.NewVerifier(store, trustedIDs(t), nil),
		config: accounts.Config{
			DirectoryID: ulid.New(time.Now()), Epoch: ulid.New(time.Now()), StartGeneration: 1,
			Issuer: idp.URL, BrowserClientID: "web", CLIClientID: "cli", ForgeClientID: "forge",
		},
	}
	if _, err := served(t, b).Initialize(t.Context(), wal.Actor{Subject: operator}); err != nil {
		t.Fatal(err)
	}
	alice = registrant{authn.HumanSubject(idp.URL, "alice"), bindAlice(t, b)}
	resolver, err := accounts.NewResolver(served(t, b), accounts.ModeRestricted)
	if err != nil {
		t.Fatal(err)
	}
	bob.subject = authn.HumanSubject(idp.URL, "bob")
	if bob.accountID, err = resolver.Preprovision(t.Context(), idp.URL, "bob"); err != nil {
		t.Fatal(err)
	}
	r.load(t, store)

	// All httptest servers share one certificate.
	roots := writeFile(t, "roots.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: idp.Certificate().Raw})))
	r.env = []string{crashRoots + "=" + roots, "GODEBUG=x509usefallbackroots=1"}
	r.flags = []string{
		"-public-url=https://git.example.com", "-oidc-issuer=" + idp.URL, "-oidc-client-id=web", "-oidc-cli-client-id=cli",
		"-oidc-client-secret-file=" + writeFile(t, "oidc-secret", "s3cret\n"),
		"-oidc-scope-map=" + writeFile(t, "scope-map.json", `{"dev": ["acme/*:read"]}`), "-token-issue-key-id=" + tokenKeyID(t),
		"-oidc-forge-client-id=forge", "-session-secret-file=" + writeFile(t, "session-secret", forgeSecret(1)),
		"-account-pin-file=" + pinFile(t, formatPin(b.config)), "-archive-endpoint=" + archive.URL, "-archive-bucket=backup", "-archive-region=eu-north-1",
		"-archive-credentials-file=" + credentialsFile(t, "[default]\naws_access_key_id = ARCHIVE\naws_secret_access_key = "+archiveSecret+"\n"),
		"-forge-clients-file=" + writeFile(t, "clients.json", strings.Replace(clientsJSON(strings.Repeat("\x07", 32)), markerRepo, s.repoID, 1)),
	}
	return &r, alice, bob
}

const crashPullRequest = "01JF00000000000000000000P1"

// registration is a request to register a version, and the answer to it.
type registration struct {
	path string
	body any
	want storageapiv1.Registration
}

// first returns the registration of the seed's pull request, with its source at next.
func (by registrant) first(s *crashSeed) registration {
	source, target := cmp.Or(s.source, "refs/heads/dev"), cmp.Or(s.target, "refs/heads/main")
	want := storageapiv1.Registration{
		RepositoryId: s.repoID, Marker: crashMarker, PullRequestId: cmp.Or(s.pullRequest, crashPullRequest),
		VersionId: "01JF00000000000000000000V1", FirstVersionId: "01JF00000000000000000000V1",
		OpenerAccountId: by.accountID, OpenerSubject: by.subject, AuthorAccountId: by.accountID, AuthorSubject: by.subject,
		SourceRef: source, SourceRefRaw: []byte(source), TargetRef: target, TargetRefRaw: []byte(target),
		SourceOid: s.next, TargetOid: s.base, MergeBase: s.base,
	}
	return registration{want: want, body: storageapiv1.RegisterPullRequestRequest{
		RepositoryId: want.RepositoryId, Marker: want.Marker, PullRequestId: want.PullRequestId, VersionId: want.VersionId,
		SourceRefRaw: want.SourceRefRaw, TargetRefRaw: want.TargetRefRaw,
		SourceOid: want.SourceOid, TargetOid: want.TargetOid, MergeBase: want.MergeBase,
	}}
}

// later returns the registration of the next version of that pull request, with dev
// at last.
func (by registrant) later(s *crashSeed) registration {
	want := by.first(s).want
	want.VersionId, want.SourceOid = "01JF00000000000000000000V2", s.last
	return registration{path: "/" + want.PullRequestId + "/versions", want: want, body: storageapiv1.RegisterVersionRequest{
		RepositoryId: want.RepositoryId, Marker: want.Marker, VersionId: want.VersionId,
		SourceOid: want.SourceOid, TargetOid: want.TargetOid, MergeBase: want.MergeBase,
	}}
}

// reviewRequest returns a request by a person, with a new access token, to the review
// routes of the pod at addr. The body is nil for a GET.
func (e *crashEnv) reviewRequest(by registrant, addr, path string, body any) *http.Request {
	e.Helper()
	method, b := http.MethodGet, []byte(nil)
	if body != nil {
		var err error
		method = http.MethodPost
		if b, err = json.Marshal(body); err != nil {
			e.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(e.Context(), method, "http://"+addr+"/-/api/v1/repos/acme/widgets/review/pull-requests"+path, bytes.NewReader(b))
	if err != nil {
		e.Fatal(err)
	}
	tok, _ := accountToken(e.T, by.subject, time.Now(), "acme/widgets:write")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set(forgeclient.Header, "forge:"+forgeSecret(7))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// roundTrip returns the status and the body of the reply to req.
func roundTrip(req *http.Request) (int, []byte, error) {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// checkAnswer sends req and checks that the answer is exactly want. If want is a
// func() any, its result is what the answer must be, and it runs after the answer.
func (e *crashEnv) checkAnswer(req *http.Request, want any) {
	e.Helper()
	status, b, err := roundTrip(req)
	if err != nil || status != http.StatusOK {
		e.Fatalf("%s %s: %d %s, %v", req.Method, req.URL.Path, status, b, err)
	}
	if after, ok := want.(func() any); ok {
		want = after()
	}
	got := reflect.New(reflect.TypeOf(want))
	if err := json.Unmarshal(b, got.Interface()); err != nil {
		e.Fatal(err)
	}
	if got := got.Elem().Interface(); !reflect.DeepEqual(got, want) {
		e.Fatalf("%s %s = %+v, want %+v", req.Method, req.URL.Path, got, want)
	}
}

// checkRefused sends req and checks the status and the code of the refusal.
func (e *crashEnv) checkRefused(req *http.Request, want int, code string) {
	e.Helper()
	status, b, err := roundTrip(req)
	if err != nil {
		e.Fatal(err)
	}
	var got storageapiv1.Error
	if err := json.Unmarshal(b, &got); status != want || err != nil || got.Code == nil || *got.Code != code {
		e.Fatalf("%s %s: %d %s, %v, want %d with the code %s", req.Method, req.URL.Path, status, b, err, want, code)
	}
}

// lookup returns the request for a registration by its exact IDs.
func (e *crashEnv) lookup(by registrant, addr string, r storageapiv1.Registration) *http.Request {
	e.Helper()
	q := url.Values{"repository_id": {r.RepositoryId}, "marker": {r.Marker}}
	return e.reviewRequest(by, addr, "/"+r.PullRequestId+"/versions/"+r.VersionId+"?"+q.Encode(), nil)
}

// checkOneCommit checks that the manifest is before with one more entry, a new root of
// a complete review index and the branches in moved updated, and nothing else.
func (e *crashEnv) checkOneCommit(before *margitv1.Manifest, moved ...*margitv1.RefUpdate) {
	e.Helper()
	got, want := e.manifest().Manifest, proto.CloneOf(before)
	n := len(before.GetEntries())
	if len(got.GetEntries()) != n+1 || proto.Equal(got.GetReview().GetRoot(), before.GetReview().GetRoot()) {
		e.Fatalf("the manifest has %d entries and index root %v, want %d and a new root", len(got.GetEntries()), got.GetReview().GetRoot(), n+1)
	}
	want.Seq++
	want.Review.ThroughSeq, want.Review.Root = want.GetSeq(), got.GetReview().GetRoot()
	want.Entries = append(want.Entries, got.GetEntries()[n])
	for _, u := range moved {
		i := slices.IndexFunc(want.GetRefs(), func(r *margitv1.Ref) bool { return bytes.Equal(r.GetName(), u.GetRef()) })
		if i < 0 || want.GetRefs()[i].GetOid() != u.GetOldOid() {
			e.Fatalf("%s wasn't at %s before the commit", u.GetRef(), u.GetOldOid())
		}
		want.Refs[i].Oid = u.GetNewOid()
	}

	// Every write has its own token and checksum.
	want.WriterToken, want.Sha384 = got.GetWriterToken(), got.GetSha384()
	if !proto.Equal(got, want) {
		e.Fatalf("the commit changed more or less than the log, the index and %v, with seq %d and review state %v, want %d and %v", moved, got.GetSeq(), got.GetReview(), want.GetSeq(), want.GetReview())
	}
}

// checkNoWrites checks that no pod has sent a write to a repository since start.
func (e *crashEnv) checkNoWrites(start time.Time) {
	e.Helper()
	e.proxiesMu.Lock()
	defer e.proxiesMu.Unlock()
	for name, p := range e.proxies {
		for _, r := range p.Log() {
			if r.Start.After(start) && (r.Op == faultproxy.OpPut || r.Op == faultproxy.OpDelete) && strings.HasPrefix(r.Key, "repos/") {
				e.Fatalf("%s wrote %s for a request that was answered or refused before", name, r.Key)
			}
		}
	}
}

// reviewCrash is a fault at one write of a commit that has no pack.
type reviewCrash struct {
	name string
	rule faultproxy.Rule

	// applied holds the store's reply instead of the request, and lost drops it
	// and leaves the pod alive. landed says that the commit lands.
	applied, lost, landed bool
}

// reviewCrashes returns a kill before and after the store applied each write, and the
// loss of the store's reply to each.
func reviewCrashes() []reviewCrash {
	writes := map[string]faultproxy.Rule{"leaf": nodePutAt(0), "root": nodePutAt(1), "entry": entryPut, "manifest": manifestCAS}
	points := make([]reviewCrash, 0, 3*len(writes))
	for name, r := range writes {
		points = append(points,
			reviewCrash{name: "before " + name, rule: r},
			reviewCrash{name: "after " + name, rule: r, applied: true, landed: name == "manifest"},
			reviewCrash{name: "lost " + name + " reply", rule: r, lost: true, landed: name == "manifest"},
		)
	}
	return points
}

// sendFault sends req to the child with the fault p. want is the answer of a pod that
// commits. It returns the address of the pod that the client asks next.
func (e *crashEnv) sendFault(p reviewCrash, req *http.Request, want any) string {
	e.Helper()
	if p.lost {
		p.rule.Times, p.rule.Fault = 1, faultproxy.DropResponse()
		e.proxy.Add(p.rule)
		if p.landed {
			e.checkAnswer(req, want)
		} else if status, b, err := roundTrip(req); err != nil || status != http.StatusInternalServerError {
			e.Fatalf("%s after a lost reply: %d %s, %v, want 500", req.URL.Path, status, b, err)
		}
		e.checkLostReply(p.landed)
		return e.addr
	}
	e.proxy.Add(e.hold(p.rule, p.applied))
	e.crashDuring(func() {
		// The pod answers only if it never reached the crash point.
		if status, _, err := roundTrip(req); err == nil {
			e.Errorf("the pod answered %d", status)
		}
	})

	// Before the retry, so the manifest is the one that the crash left.
	e.checkCache(e.seed.base)
	return e.second
}

// crashReview sends req to the child with the fault p, and checks that the manifest
// has the commit only if it landed. want is the answer of a pod that commits, and moved
// what the commit does to the branches. It returns the address of the pod that the
// client asks next.
func (e *crashEnv) crashReview(p reviewCrash, req *http.Request, want any, moved ...*margitv1.RefUpdate) string {
	e.Helper()
	before := e.manifest()
	addr := e.sendFault(p, req, want)
	if p.landed {
		e.checkOneCommit(before.Manifest, moved...)
	} else if e.manifest().Version != before.Version {
		e.Fatal("the manifest changed without a commit")
	}
	return addr
}

// crashRegister kills a pod before and after the store applied each write of the
// first and of a later registration, or loses the store's reply to one. The forge
// then looks the registration up by its IDs and sends the same request again, through
// the other pod if the first one is dead. It must exist once, with every earlier
// record unchanged.
func crashRegister(t *testing.T, seed *crashSeed) {
	t.Helper()
	seed, by, _ := seed.withAccounts(t)
	for _, later := range []bool{false, true} {
		version := map[bool]string{false: "first ", true: "later "}[later]
		for _, p := range reviewCrashes() {
			t.Run(seed.name("register "+version+p.name), func(t *testing.T) {
				t.Parallel()
				e := newCrashEnv(t, seed, "")
				push := func(oid string) {
					mustGit(t, seed.work, "push", "-q", seed.url(e.second), oid+":refs/heads/dev")
				}
				push(seed.next)
				reg := by.first(seed)
				registered := []storageapiv1.Registration{reg.want}
				if later {
					e.checkAnswer(e.reviewRequest(by, e.second, reg.path, reg.body), reg.want)
					push(seed.last)
					reg = by.later(seed)
					registered = append(registered, reg.want)
				}
				e.startFilled()
				before := e.manifest()

				addr := e.crashReview(p, e.reviewRequest(by, e.addr, reg.path, reg.body), reg.want)
				if p.landed {
					e.checkAnswer(e.lookup(by, addr, reg.want), reg.want)
				} else {
					e.checkRefused(e.lookup(by, addr, reg.want), http.StatusNotFound, "not_registered")
					e.checkAnswer(e.reviewRequest(by, addr, reg.path, reg.body), reg.want)
					e.checkOneCommit(before.Manifest)
				}

				// It exists now, so the same request writes nothing, not even an orphan.
				replay := time.Now()
				e.checkAnswer(e.reviewRequest(by, addr, reg.path, reg.body), reg.want)
				e.checkNoWrites(replay)

				if p.lost {
					e.verify(seed.base)
				} else {
					// It restarts the pod and moves main, which makes the version stale.
					e.recover(seed.base)
				}
				for _, pod := range []string{e.second, e.addr} {
					for _, want := range registered {
						e.checkAnswer(e.lookup(by, pod, want), want)
					}
				}
			})
		}
	}
}
