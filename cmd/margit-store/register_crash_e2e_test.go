//go:build e2e

package main

import (
	"bytes"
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

// registrant is alice, who has an account, at a forge.
type registrant struct{ subject, accountID string }

// withAccounts returns the seed, which has review state, with an account for alice,
// and flags that turn on accounts and the forge client in every pod.
func (s *crashSeed) withAccounts(t *testing.T) (*crashSeed, registrant) {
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
	by := registrant{authn.HumanSubject(idp.URL, "alice"), bindAlice(t, b)}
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
	return &r, by
}

const crashPullRequest = "01JF00000000000000000000P1"

// registration is a request to register a version, and the answer to it.
type registration struct {
	path string
	body any
	want storageapiv1.Registration
}

// first returns the registration of a pull request from dev, at next, to main.
func (by registrant) first(s *crashSeed) registration {
	source, target := "refs/heads/dev", "refs/heads/main"
	want := storageapiv1.Registration{
		RepositoryId: s.repoID, Marker: crashMarker, PullRequestId: crashPullRequest,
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

// reviewRequest returns a request by alice, with a new access token, to the review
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

// checkAnswer sends req and checks that the answer is exactly want.
func (e *crashEnv) checkAnswer(req *http.Request, want storageapiv1.Registration) {
	e.Helper()
	status, b, err := roundTrip(req)
	if err != nil || status != http.StatusOK {
		e.Fatalf("%s %s: %d %s, %v", req.Method, req.URL.Path, status, b, err)
	}
	var got storageapiv1.Registration
	if err := json.Unmarshal(b, &got); err != nil {
		e.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		e.Fatalf("%s %s = %+v, want %+v", req.Method, req.URL.Path, got, want)
	}
}

// lookup returns the request for a registration by its exact IDs.
func (e *crashEnv) lookup(by registrant, addr string, r storageapiv1.Registration) *http.Request {
	e.Helper()
	q := url.Values{"repository_id": {r.RepositoryId}, "marker": {r.Marker}}
	return e.reviewRequest(by, addr, "/"+r.PullRequestId+"/versions/"+r.VersionId+"?"+q.Encode(), nil)
}

// checkOneCommit checks that the manifest is before with one more entry and a new
// root of a complete review index, and nothing else.
func (e *crashEnv) checkOneCommit(before *margitv1.Manifest) {
	e.Helper()
	got, want := e.manifest().Manifest, proto.CloneOf(before)
	n := len(before.GetEntries())
	if len(got.GetEntries()) != n+1 || proto.Equal(got.GetReview().GetRoot(), before.GetReview().GetRoot()) {
		e.Fatalf("the manifest has %d entries and index root %v, want %d and a new root", len(got.GetEntries()), got.GetReview().GetRoot(), n+1)
	}
	want.Seq++
	want.Review.ThroughSeq, want.Review.Root = want.GetSeq(), got.GetReview().GetRoot()
	want.Entries = append(want.Entries, got.GetEntries()[n])

	// Every write has its own token and checksum.
	want.WriterToken, want.Sha384 = got.GetWriterToken(), got.GetSha384()
	if !proto.Equal(got, want) {
		e.Fatalf("the registration changed more than the log and the index, with seq %d and review state %v, want %d and %v", got.GetSeq(), got.GetReview(), want.GetSeq(), want.GetReview())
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
				e.Fatalf("%s wrote %s for a registration that exists", name, r.Key)
			}
		}
	}
}

// crashRegister kills a pod before and after the store applied each write of the
// first and of a later registration, or loses the store's reply to one. The forge then looks the registration up by its IDs and sends the
// same request again, through the other pod if the first one is dead. It must exist
// once, with every earlier record unchanged.
func crashRegister(t *testing.T, seed *crashSeed) {
	t.Helper()
	seed, by := seed.withAccounts(t)
	type point struct {
		name string
		rule faultproxy.Rule

		// applied holds the store's reply instead of the request, and lost drops it
		// and leaves the pod alive. landed says that the registration commits.
		applied, lost, landed bool
	}
	writes := map[string]faultproxy.Rule{"leaf": nodePutAt(0), "root": nodePutAt(1), "entry": entryPut, "manifest": manifestCAS}
	points := make([]point, 0, 3*len(writes))
	for name, r := range writes {
		points = append(points,
			point{name: "before " + name, rule: r},
			point{name: "after " + name, rule: r, applied: true, landed: name == "manifest"},
			point{name: "lost " + name + " reply", rule: r, lost: true, landed: name == "manifest"},
		)
	}
	for _, later := range []bool{false, true} {
		version := map[bool]string{false: "first ", true: "later "}[later]
		for _, p := range points {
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

				// The pod that the forge asks after the fault.
				addr := e.second
				req := e.reviewRequest(by, e.addr, reg.path, reg.body)
				switch {
				case p.lost:
					addr = e.addr
					p.rule.Times, p.rule.Fault = 1, faultproxy.DropResponse()
					e.proxy.Add(p.rule)
					if p.landed {
						e.checkAnswer(req, reg.want)
					} else if status, b, err := roundTrip(req); err != nil || status != http.StatusInternalServerError {
						t.Fatalf("register after a lost reply: %d %s, %v, want 500", status, b, err)
					}
					e.checkLostReply(p.landed)
				default:
					e.proxy.Add(e.hold(p.rule, p.applied))
					e.crashDuring(func() {
						// The pod answers only if it never reached the crash point.
						if status, _, err := roundTrip(req); err == nil {
							t.Errorf("the pod answered %d", status)
						}
					})

					// Before the retry, so the manifest is the one that the crash left.
					e.checkCache(seed.base)
				}

				if p.landed {
					e.checkOneCommit(before.Manifest)
					e.checkAnswer(e.lookup(by, addr, reg.want), reg.want)
				} else {
					if e.manifest().Version != before.Version {
						t.Fatal("the manifest changed without a commit")
					}
					status, b, err := roundTrip(e.lookup(by, addr, reg.want))
					if err != nil || status != http.StatusNotFound {
						t.Fatalf("look up a registration that didn't commit: %d %s, %v", status, b, err)
					}
					var absent storageapiv1.Error
					if err := json.Unmarshal(b, &absent); err != nil || absent.Code == nil || *absent.Code != "not_registered" {
						t.Fatalf("look up a registration that didn't commit: %s, %v, want the code not_registered", b, err)
					}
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
