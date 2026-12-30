package storageapi_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// The tests in this file run the routes of the forge that open and refresh a pull
// request, and its merges, on PostgreSQL, against the real routes and WAL of storage
// (docs/adr/0102-registration-manifest-cap.md, docs/adr/0092-browser-merge.md). They
// are here because no package below internal/transport may import storage's routes.

const (
	forgePulls = pulls.PathPrefix + "repos/acme/app/pulls"

	// topicRef is a branch that JSON can hold, unlike featureRef.
	topicRef = "refs/heads/topic"
	mainRef  = "refs/heads/main"
)

var forgeKey = [32]byte{1}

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

// carolDirectory binds carol only.
type carolDirectory struct{}

func (carolDirectory) LookupHuman(_ context.Context, principal string) (string, error) {
	if principal != carol {
		return "", accounts.ErrUnbound
	}
	return carolID, nil
}

// forgeEnv is registrationEnv with topicRef and the forge's database.
type forgeEnv struct {
	*registrationEnv
	db *sql.DB

	// entries is how many of the manifest's entries are from before the test's own
	// requests, and versions is how many versions the setup published.
	entries, versions int
}

// forgePod is a pod of the forge with a pod of storage of its own. It is the
// transport between the two.
type forgePod struct {
	handler http.Handler
	client  *client.Client // without a token
	storage string         // host and port

	// sends has the body of each request to register, and answers has the status and
	// the error code of each answer to one.
	sends, answers []string

	// lookups has the version and the status of each answer to a request for a
	// registration.
	lookups []string

	// merges has the status and the error code of each answer to a merge, and afterMerge
	// is after for a merge.
	merges     []string
	afterMerge func() error

	// before runs once, ahead of the next request to register, and after runs once
	// storage has answered it. afterLookup is after for a request for a registration.
	// An error loses the request or the answer.
	before, after, afterLookup func() error
}

func lost() error { return errors.New("connection lost") }

func once(f *func() error) error {
	run := *f
	*f = nil
	if run == nil {
		return nil
	}
	return run()
}

func (p *forgePod) RoundTrip(r *http.Request) (*http.Response, error) {
	path, registration := strings.CutPrefix(r.URL.Path, registerPath)
	send := registration && r.Method == http.MethodPost
	merge := r.Method == http.MethodPost && r.URL.Path == mergesPath
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = "http", p.storage, ""
	if send {
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		p.sends = append(p.sends, string(body))
		if err := once(&p.before); err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || !registration && !merge {
		return res, err
	}
	answered := &p.after
	if send || merge {
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			return nil, err
		}
		res.Body = io.NopCloser(bytes.NewReader(body))
		var refusal struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(body, &refusal); err != nil {
			return nil, err
		}
		answer := strings.TrimSpace(fmt.Sprintf("%d %s", res.StatusCode, refusal.Code))
		if merge {
			p.merges = append(p.merges, answer)
			answered = &p.afterMerge
		} else {
			p.answers = append(p.answers, answer)
		}
	} else {
		version := strings.Replace(strings.TrimPrefix(path, "/"), "/versions/", "/", 1)
		p.lookups = append(p.lookups, fmt.Sprintf("%s %d", version, res.StatusCode))
		answered = &p.afterLookup
	}
	if err := once(answered); err != nil {
		_ = res.Body.Close()
		return nil, err
	}
	return res, nil
}

// pod starts a pod of the forge and one of storage. change, if set, adjusts the
// configuration of storage.
func (f *forgeEnv) pod(change func(*storageapi.Config)) *forgePod {
	f.t.Helper()
	e := f.registering(func(c *storageapi.Config) {
		c.Accounts, c.AccountStates = carolDirectory{}, &states{}
		c.ReviewerSecrets = [][]byte{bytes.Repeat([]byte{4}, 32)}
		if change != nil {
			change(c)
		}
	})
	p := &forgePod{storage: strings.TrimPrefix(e.srv.URL, "http://")}

	// The client sends credentials only to an https URL.
	p.client = client.New("https://git.example", nil, &http.Client{Transport: p})
	p.handler = pulls.NewHandler(f.db, p.client, secret(4), forgeCredential, forgeKey, true, false, slog.New(slog.DiscardHandler))
	return p
}

// stalePod is a pod whose storage calls pause in its first request to register, once
// the attempt has read the manifest that it commits on.
func (f *forgeEnv) stalePod(pause func()) *forgePod {
	f.t.Helper()
	return f.pod(func(c *storageapi.Config) {
		checks := 0
		c.Authn = authnAccount(func(r *http.Request) (authn.Principal, string, error) {
			if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, registerPath) {
				// The route checks once, and the attempt before and after its read.
				if checks++; checks == 3 {
					pause()
				}
			}
			return registrants.Authenticate(r)
		})
	})
}

// forgeWrite is a request to open, to refresh or to merge, by carol.
type forgeWrite struct{ path, body, intent string }

func (w forgeWrite) send(ctx context.Context, p *forgePod, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, w.path, strings.NewReader(w.body))
	r.Header.Set("Authorization", "Bearer "+carolToken)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", key)
	r.Header.Set("Margit-Write-Intent", w.intent)
	rec := httptest.NewRecorder()
	p.handler.ServeHTTP(rec, r)
	return rec
}

// start is send in another goroutine.
func (w forgeWrite) start(ctx context.Context, p *forgePod, key string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- w.send(ctx, p, key) }()
	return done
}

// waitFor waits until the request of done has reached a point, and fails the test if
// the request ends first.
func waitFor(t *testing.T, name string, reached <-chan struct{}, done <-chan *httptest.ResponseRecorder) {
	t.Helper()
	select {
	case <-reached:
	case rec := <-done:
		t.Fatalf("%s: not reached before the answer %d: %s", name, rec.Code, rec.Body)
	}
}

// published is what a 201 shows of a pull request.
type published struct {
	ID      string `json:"id"`
	Version struct {
		ID        string `json:"id"`
		SourceOID string `json:"source_oid"`
	} `json:"version"`
}

// name is the registration's name in the result of registered.
func (p published) name() string { return p.ID + "/" + p.Version.ID }

// want sends w and checks the status. The result is empty for any but a 201.
func (w forgeWrite) want(t *testing.T, p *forgePod, key string, status int) published {
	t.Helper()
	return wantAnswer(t, key, w.send(t.Context(), p, key), status)
}

func wantAnswer(t *testing.T, name string, rec *httptest.ResponseRecorder, status int) published {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("%s: status %d, want %d: %s", name, rec.Code, status, rec.Body)
	}
	var got published
	if status == http.StatusCreated {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.ID == "" || got.Version.ID == "" {
			t.Fatalf("%s: %v in %s", name, err, rec.Body)
		}
	}
	return got
}

// eachForgeWrite runs f in a new repository and database for a request to open and
// one to refresh. The pull request to refresh is registered, and its source branch
// has moved.
func eachForgeWrite(t *testing.T, run func(t *testing.T, f *forgeEnv, w forgeWrite)) {
	t.Helper()
	for _, name := range []string{"open", "refresh"} {
		t.Run(name, func(t *testing.T) {
			db := newForgeDatabase(t)
			f := &forgeEnv{registrationEnv: newRegistrationEnv(t), db: db}
			f.move(topicRef, f.second.SourceOid)
			intent := pulls.WriteIntent(forgeKey, carolID, f.repoID)
			w := forgeWrite{forgePulls, `{"title":"Add search","source_ref":"` + topicRef + `","target_ref":"` + mainRef + `"}`, intent}
			if name == "refresh" {
				pr := w.want(t, f.pod(nil), "setup", http.StatusCreated)
				w.path, w.body = forgePulls+"/"+pr.ID+"/versions", `{"version_id":"`+pr.Version.ID+`"}`
				f.move(topicRef, f.first.SourceOid)
				f.versions = 1
			}
			f.entries = len(read(t, f.env, f.repoID).Manifest.GetEntries())
			run(t, f, w)
		})
	}
}

// tip returns the commit of a branch, or "".
func (f *forgeEnv) tip(branch string) string {
	f.t.Helper()
	for _, ref := range read(f.t, f.env, f.repoID).Manifest.GetRefs() {
		if string(ref.GetName()) == branch {
			return ref.GetOid()
		}
	}
	return ""
}

func (f *forgeEnv) move(branch, oid string) {
	f.t.Helper()
	if err := f.push(&margitv1.RefUpdate{Ref: []byte(branch), OldOid: f.tip(branch), NewOid: oid}); err != nil {
		f.t.Fatal(err)
	}
}

// compact makes room as the maintenance holder does, by folding every entry into a
// checkpoint. It moves no ref. registered doesn't read checkpoints, so nothing may
// have registered since the setup.
func (f *forgeEnv) compact() {
	f.t.Helper()
	if got := f.registered(); len(got) != 0 {
		f.t.Fatalf("the WAL registers %q before the compaction, want nothing", got)
	}
	c := compact.New(f.s, gitexectest.Runner(), f.t.TempDir(), time.Now)
	snap, err := c.Compact(f.t.Context(), f.repoID, read(f.t, f.env, f.repoID).Manifest.GetSeq(), true)
	if err != nil {
		f.t.Fatal(err)
	}
	if n := len(snap.Manifest.GetEntries()); n != 0 {
		f.t.Fatalf("the compaction left %d entries, want none", n)
	}
	f.entries = 0
}

// registered names the registration in each entry of the manifest that registers one,
// since the setup.
func (f *forgeEnv) registered() []string {
	f.t.Helper()
	var names []string
	for _, ref := range read(f.t, f.env, f.repoID).Manifest.GetEntries()[f.entries:] {
		_, e, err := wal.Read(f.t.Context(), f.s, signingtest.Verifier(f.t, fake.New(nil)), f.repoID, ref)
		if err != nil {
			f.t.Fatal(err)
		}
		if p := e.GetRegisterPullRequest(); p != nil {
			names = append(names, p.GetPullRequestId()+"/"+p.GetPullRequest().GetFirstVersionId())
		}
		if v := e.GetRegisterVersion(); v != nil {
			names = append(names, v.GetPullRequestId()+"/"+v.GetVersionId())
		}
	}
	return names
}

// wantState checks the registrations in the WAL, and how many versions the forge
// has published, both since the setup.
func (f *forgeEnv) wantState(name string, versions int, registered ...string) {
	f.t.Helper()
	if got := f.registered(); !slices.Equal(got, registered) {
		f.t.Errorf("%s: the WAL registers %q, want %q", name, got, registered)
	}
	var n int
	if err := f.db.QueryRowContext(f.t.Context(), `SELECT count(*) FROM margit_collaboration.pull_request_versions`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	if n-f.versions != versions {
		f.t.Errorf("%s: %d versions published, want %d", name, n-f.versions, versions)
	}
}

func wantSends(t *testing.T, name string, p *forgePod, want int) {
	t.Helper()
	if len(p.sends) != want {
		t.Errorf("%s: %d requests to register, want %d", name, len(p.sends), want)
	}
}

func wantLookups(t *testing.T, name string, p *forgePod, want ...string) {
	t.Helper()
	if !slices.Equal(p.lookups, want) {
		t.Errorf("%s: lookups %q, want %q", name, p.lookups, want)
	}
}

func wantAnswers(t *testing.T, name string, p *forgePod, want ...string) {
	t.Helper()
	if !slices.Equal(p.answers, want) {
		t.Errorf("%s: storage answered %q, want %q", name, p.answers, want)
	}
}

// pending names the only pending registration, as registered does.
func (f *forgeEnv) pending() string {
	f.t.Helper()
	var name string
	if err := f.db.QueryRowContext(f.t.Context(), `
SELECT pull_request_id || '/' || version_id
FROM margit_collaboration.pull_request_registrations
WHERE state = 'pending'`).Scan(&name); err != nil {
		f.t.Fatal(err)
	}
	return name
}

// Storage commits a registration and its answer is lost. A retry on other pods
// publishes that registration without another entry, although the branch has moved
// and the manifest has no room for a new one. It publishes nothing until it gets
// storage's answer to the lookup.
func TestForgeRegistrationLostReply(t *testing.T) {
	eachForgeWrite(t, func(t *testing.T, f *forgeEnv, w forgeWrite) {
		t.Helper()
		first := f.pod(nil)
		first.after = lost
		source := f.tip(topicRef)
		w.want(t, first, "key-1", http.StatusServiceUnavailable)
		wantSends(t, "lost reply", first, 1)
		registered := f.registered()
		if len(registered) != 1 {
			t.Fatalf("the WAL registers %q, want one version", registered)
		}
		f.wantState("lost reply", 0, registered...)

		f.move(topicRef, f.second.MergeBase)
		f.fill()
		second := f.pod(nil)
		second.afterLookup = lost
		w.want(t, second, "key-1", http.StatusServiceUnavailable)
		f.wantState("lost lookup", 0, registered...)
		for range 2 {
			got := w.want(t, second, "key-1", http.StatusCreated)
			if got.name() != registered[0] || got.Version.SourceOID != source {
				t.Errorf("published %+v, want %s at %s", got, registered[0], source)
			}
		}
		wantSends(t, "retries", second, 0)
		wantLookups(t, "retries", second, registered[0]+" 200", registered[0]+" 200")
		f.wantState("retries", 1, registered...)
	})
}

// A full manifest ends an attempt only if no earlier send can still register the
// version. Otherwise each retry looks the version up and sends the recorded values
// again, also while the branches are at other commits, until storage registers it.
func TestForgeRegistrationManifestTooLarge(t *testing.T) {
	eachForgeWrite(t, func(t *testing.T, f *forgeEnv, w forgeWrite) {
		t.Helper()
		p := f.pod(nil)
		source, target := f.tip(topicRef), f.tip(mainRef)
		f.fill()
		w.want(t, p, "key-1", http.StatusConflict)
		f.room()
		w.want(t, p, "key-1", http.StatusConflict)
		wantSends(t, "refused", p, 1)
		f.wantState("refused", 0)

		// The forge can't tell that this request never reached storage.
		p.before = lost
		w.want(t, p, "key-2", http.StatusServiceUnavailable)
		version := f.pending()
		wantLookups(t, "unknown outcome", p)
		f.fill()
		w.want(t, p, "key-2", http.StatusServiceUnavailable)
		wantSends(t, "refused after an unknown outcome", p, 3)
		wantLookups(t, "refused after an unknown outcome", p, version+" 404")
		f.wantState("refused after an unknown outcome", 0)

		// Storage registers only commits that the branches are at.
		f.room()
		f.move(topicRef, f.second.MergeBase)
		f.move(mainRef, f.second.MergeBase)
		w.want(t, p, "key-2", http.StatusServiceUnavailable)
		wantSends(t, "branches moved", p, 4)
		wantLookups(t, "branches moved", p, version+" 404", version+" 404")
		f.wantState("branches moved", 0)

		f.move(topicRef, source)
		f.move(mainRef, target)
		if got := w.want(t, p, "key-2", http.StatusCreated); got.name() != version || got.Version.SourceOID != source {
			t.Errorf("published %+v, want %s at %s", got, version, source)
		}
		wantSends(t, "branches back", p, 5)
		wantLookups(t, "branches back", p, version+" 404", version+" 404", version+" 404")
		wantAnswers(t, "branches back", p, "409 manifest_too_large", "409 manifest_too_large", "409 registration_refused", "200")
		for i, body := range p.sends[2:] {
			if body != p.sends[1] {
				t.Errorf("resend %d is %s, want the first one of the key, %s", i+1, body, p.sends[1])
			}
		}
		f.wantState("branches back", 1, version)
	})
}

// Storage pauses the first send after it has read a full manifest, and a second pod
// registers the version once a deleted branch or a compaction has made room. The first
// send is then still refused for the manifest that it read. The refusal ends nothing,
// and the second pod publishes its own answer whether it comes before the refusal is
// recorded or after. A retry then returns that version without another send.
func TestForgeRegistrationRefusedAfterOther(t *testing.T) {
	for name, tt := range map[string]struct {
		before bool // the second pod publishes before the refusal
		room   func(*forgeEnv)
	}{
		"published before":            {true, (*forgeEnv).room},
		"published after":             {false, (*forgeEnv).room},
		"compacted, published before": {true, (*forgeEnv).compact},
		"compacted, published after":  {false, (*forgeEnv).compact},
	} {
		t.Run(name, func(t *testing.T) {
			eachForgeWrite(t, func(t *testing.T, f *forgeEnv, w forgeWrite) {
				t.Helper()
				read, resume := make(chan struct{}), make(chan struct{})
				resumeFirst := sync.OnceFunc(func() { close(resume) })
				defer resumeFirst()
				first := f.stalePod(func() {
					close(read)
					<-resume
				})
				registered, release := make(chan struct{}), make(chan struct{})
				releaseSecond := sync.OnceFunc(func() { close(release) })
				defer releaseSecond()
				second := f.pod(nil)
				second.after = func() error {
					close(registered)
					<-release
					return nil
				}

				f.fill()
				firstDone := w.start(t.Context(), first, "key-1")
				waitFor(t, "first pod's read", read, firstDone)
				version := f.pending()
				tt.room(f)
				secondDone := w.start(t.Context(), second, "key-1")
				waitFor(t, "second pod's registration", registered, secondDone)
				f.wantState("registered", 0, version)

				wantSecond := func() {
					t.Helper()
					releaseSecond()
					if got := wantAnswer(t, "second pod", <-secondDone, http.StatusCreated); got.name() != version {
						t.Errorf("second pod: published %s, want %s", got.name(), version)
					}
					f.wantState("second pod", 1, version)
				}
				if tt.before {
					wantSecond()
					resumeFirst()
					if got := wantAnswer(t, "first pod", <-firstDone, http.StatusCreated); got.name() != version {
						t.Errorf("first pod: published %s, want %s", got.name(), version)
					}
				} else {
					resumeFirst()
					wantAnswer(t, "first pod", <-firstDone, http.StatusServiceUnavailable)
					if got := f.pending(); got != version {
						t.Errorf("first pod: %s is pending, want %s", got, version)
					}
					f.wantState("first pod", 0, version)
					wantSecond()
				}

				if got := w.want(t, first, "key-1", http.StatusCreated); got.name() != version {
					t.Errorf("retry: published %s, want %s", got.name(), version)
				}
				wantSends(t, "first pod", first, 1)
				wantAnswers(t, "first pod", first, "409 manifest_too_large")
				wantLookups(t, "first pod", first)
				wantSends(t, "second pod", second, 1)
				wantAnswers(t, "second pod", second, "200")
				wantLookups(t, "second pod", second, version+" 404")
				f.wantState("retry", 1, version)
			})
		})
	}
}

// Storage holds the first send right before its CAS, for a manifest that had room.
// The manifest fills up, and a second pod finds no registration and is refused. That
// leaves the attempt to the held send, which loses its CAS and checks the size again.
// If that send registers the version and its answer is lost, a retry finds it.
func TestForgeRegistrationRefusedWhileHeld(t *testing.T) {
	for name, tt := range map[string]struct {
		room   bool         // before the release
		after  func() error // of the held send
		status int          // of the held request
	}{
		"held send registers":  {true, lost, http.StatusServiceUnavailable},
		"held send is refused": {false, nil, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			eachForgeWrite(t, func(t *testing.T, f *forgeEnv, w forgeWrite) {
				t.Helper()

				// Most of the filling comes first, because storage tries again only within
				// 10 seconds of the start of the held request.
				f.fill()
				f.room()
				arrived, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				held := f.pod(func(c *storageapi.Config) {
					f.racing(c, sync.OnceFunc(func() {
						close(arrived)
						<-release
					}))
				})
				held.after = tt.after
				done := w.start(t.Context(), held, "key-1")
				waitFor(t, "held CAS", arrived, done)

				f.fill()
				second := f.pod(nil)
				w.want(t, second, "key-1", http.StatusServiceUnavailable)
				wantSends(t, "second pod", second, 1)
				version := f.pending()
				wantLookups(t, "second pod", second, version+" 404")
				f.wantState("held", 0)

				if tt.room {
					f.room()
				}
				unblock()
				if rec := <-done; rec.Code != tt.status {
					t.Errorf("held request: status %d, want %d: %s", rec.Code, tt.status, rec.Body)
				}
				if !tt.room {
					w.want(t, second, "key-1", http.StatusConflict)
					wantSends(t, "retry", second, 1)
					wantLookups(t, "retry", second, version+" 404")
					f.wantState("retry", 0)
					return
				}
				f.wantState("lost reply", 0, version)
				if got := w.want(t, second, "key-1", http.StatusCreated); got.name() != version {
					t.Errorf("retry: published %s, want %s", got.name(), version)
				}
				wantSends(t, "retry", second, 1)
				wantLookups(t, "retry", second, version+" 404", version+" 200")
				f.wantState("retry", 1, version)
			})
		})
	}
}

// Storage pauses the first send after it has read a full manifest. A second pod looks
// the version up, sends it once there is room, and is held right before its CAS. The
// first send is then refused, which ends nothing, because the second can still commit
// although a lookup finds nothing. The held CAS lands if nothing else has committed.
// If the manifest fills up first, the second refusal ends the attempt.
func TestForgeRegistrationRefusedBeforeHeld(t *testing.T) {
	for name, full := range map[string]bool{"held send registers": false, "held send is refused": true} {
		t.Run(name, func(t *testing.T) {
			eachForgeWrite(t, func(t *testing.T, f *forgeEnv, w forgeWrite) {
				t.Helper()
				read, resume := make(chan struct{}), make(chan struct{})
				resumeFirst := sync.OnceFunc(func() { close(resume) })
				defer resumeFirst()
				first := f.stalePod(func() {
					close(read)
					<-resume
				})
				arrived, release := make(chan struct{}), make(chan struct{})
				releaseSecond := sync.OnceFunc(func() { close(release) })
				defer releaseSecond()
				second := f.pod(func(c *storageapi.Config) {
					f.racing(c, sync.OnceFunc(func() {
						close(arrived)
						<-release
					}))
				})
				if !full {
					second.after = lost
				}

				f.fill()
				firstDone := w.start(t.Context(), first, "key-2")
				waitFor(t, "first pod's read", read, firstDone)
				version := f.pending()
				f.room()
				secondDone := w.start(t.Context(), second, "key-2")
				waitFor(t, "second pod's CAS", arrived, secondDone)

				resumeFirst()
				wantAnswer(t, "first pod", <-firstDone, http.StatusServiceUnavailable)
				wantAnswers(t, "first pod", first, "409 manifest_too_large")
				wantLookups(t, "first pod", first)
				pullRequest, versionID, _ := strings.Cut(version, "/")
				lookup := func() response {
					return getWithForge(f.env, registrationPath("app", pullRequest, versionID, f.query()), "reader", forgeCredential)
				}
				checkCode(t, "lookup after the refusal", lookup(), http.StatusNotFound, "not_registered")
				if got := f.pending(); got != version {
					t.Errorf("after the refusal, %s is pending, want %s", got, version)
				}
				f.wantState("after the refusal", 0)

				status := http.StatusServiceUnavailable
				if full {
					f.fill()
					status = http.StatusConflict
				}
				releaseSecond()
				wantAnswer(t, "second pod", <-secondDone, status)

				// A pod's goroutine writes its records until its request ends.
				wantLookups(t, "second pod", second, version+" 404")
				wantSends(t, "first pod", first, 1)
				wantSends(t, "second pod", second, 1)
				if !slices.Equal(second.sends, first.sends) {
					t.Errorf("second pod sent %q, want the first pod's %q", second.sends, first.sends)
				}

				retry := f.pod(nil)
				if full {
					wantAnswers(t, "second pod", second, "409 manifest_too_large")
					f.room()
					w.want(t, retry, "key-2", http.StatusConflict)
					wantSends(t, "retry", retry, 0)
					wantLookups(t, "retry", retry)
					f.wantState("retry", 0)
					return
				}
				wantAnswers(t, "second pod", second, "200")
				f.wantState("lost reply", 0, version)
				if got := lookup(); got.status != http.StatusOK {
					t.Errorf("lookup after the release: status %d, want 200: %s", got.status, got.body)
				}
				if got := w.want(t, retry, "key-2", http.StatusCreated); got.name() != version {
					t.Errorf("retry: published %s, want %s", got.name(), version)
				}
				wantSends(t, "retry", retry, 0)
				wantLookups(t, "retry", retry, version+" 200")
				f.wantState("retry", 1, version)
			})
		})
	}
}

// forgeMerge is a registered pull request that carol opened with bob's commit, into a
// branch that needs one approval, and carol's request to merge it.
type forgeMerge struct {
	*mergeEnv
	f     *forgeEnv
	pull  published
	merge forgeWrite
}

func newForgeMerge(t *testing.T) *forgeMerge {
	t.Helper()
	db := newForgeDatabase(t)
	x := &forgeMerge{mergeEnv: newMergeEnv(t)}
	x.setPolicy(&margitv1.RefPolicyRule{RequiredApprovals: 1})
	x.f = &forgeEnv{registrationEnv: x.registrationEnv, db: db}
	open := forgeWrite{
		forgePulls, `{"title":"Add search","source_ref":"refs/heads/proposal","target_ref":"` + releaseRef + `"}`,
		pulls.WriteIntent(forgeKey, carolID, x.repoID),
	}
	x.pull = open.want(t, x.pod(), "open", http.StatusCreated)
	x.merge = forgeWrite{forgePulls + "/" + x.pull.ID + "/merge", `{"version_id":"` + x.pull.Version.ID + `"}`, open.intent}
	return x
}

// pod is a pod of the forge with one of storage that enforces the policy.
func (x *forgeMerge) pod() *forgePod {
	x.t.Helper()
	return x.f.pod(func(c *storageapi.Config) { c.Admit, c.Refs = policy.New(builtin.New()), policy.RefChecker{} })
}

func (x *forgeMerge) approve() {
	x.t.Helper()
	path := registerPath + "/" + x.pull.ID + "/versions/" + x.pull.Version.ID + "/approvals"
	if r := sendJSON(x.f.registering(nil), path, "alice", x.approval(1, 0)); r.status != http.StatusOK {
		x.t.Fatalf("approve: status %d: %s", r.status, r.body)
	}
}

func (x *forgeMerge) send(p *forgePod, key string) *httptest.ResponseRecorder {
	return x.merge.send(x.t.Context(), p, key)
}

func wantRefusal(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	if rec.Code != status || !strings.Contains(rec.Body.String(), message) {
		t.Errorf("%s: got %d %s, want %d with %q", name, rec.Code, rec.Body, status, message)
	}
}

// merged sends the merge to p and checks that the answer is the merged pull request.
func (x *forgeMerge) merged(name string, p *forgePod, key string) {
	x.t.Helper()
	rec := x.send(p, key)
	var got struct {
		published
		State string `json:"state"`
	}
	if rec.Code != http.StatusOK {
		x.t.Fatalf("%s: status %d, want 200: %s", name, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.State != "merged" || got.name() != x.pull.name() {
		x.t.Errorf("%s: got %s, %v, want %s merged", name, rec.Body, err, x.pull.name())
	}
}

// state checks the state of the pull request in the forge.
func (x *forgeMerge) state(name, want string) {
	x.t.Helper()
	if got, err := pulls.Get(x.t.Context(), x.f.db, x.repoID, x.pull.ID); err != nil || got.State != want || !got.Registered {
		x.t.Fatalf("%s: got %+v, %v, want the registered pull request %s", name, got, err, want)
	}
}

// operation returns what the forge recorded for the key of a merge.
func (x *forgeMerge) operation(key string) (pulls.MergeOperation, error) {
	return pulls.ReplayMerge(x.t.Context(), x.f.db, pulls.MergeRequest{
		Version: pulls.VersionRef{RepositoryID: x.repoID, PullRequestID: x.pull.ID, VersionID: x.pull.Version.ID},
		Actor:   pulls.Actor{AccountID: carolID}, IdempotencyKey: key,
	})
}

func (x *forgeMerge) pending(key string) pulls.MergeOperation {
	x.t.Helper()
	op, err := x.operation(key)
	if err != nil || op.State != "pending" {
		x.t.Fatalf("%s: got %+v, %v, want a pending merge", key, op, err)
	}
	return op
}

func (x *forgeMerge) recoverOn(p *forgePod, op pulls.MergeOperation) error {
	return pulls.RecoverMerge(x.t.Context(), x.f.db, p.client, forgeCredential, op)
}

// committed checks that the last entry is the merge of key by carol, and that it moved
// the target.
func (x *forgeMerge) committed(key string) {
	x.t.Helper()
	if got := x.release(); got != x.source {
		x.t.Errorf("the target is at %s after the merge, want %s", got, x.source)
	}
	op, err := x.operation(key)
	if err != nil {
		x.t.Fatal(err)
	}
	entry := lastEntry(x.t, x.s, x.repoID)
	if entry.GetPush().GetMerge().GetOperationId() != op.Binding.OperationId || entry.GetActor() != carol || entry.GetActorAccountId() != carolID {
		x.t.Errorf("entry %v, want the merge %s by carol", entry, op.Binding.OperationId)
	}
}

// wantMerges checks storage's answers to the merges that p has sent.
func wantMerges(t *testing.T, name string, p *forgePod, want ...string) {
	t.Helper()
	if !slices.Equal(p.merges, want) {
		t.Errorf("%s: storage answered the merges %q, want %q", name, p.merges, want)
	}
}

// Neither a stale intent value nor a registration that storage doesn't confirm, as after
// a restore, reserves a merge or uses the key.
func TestForgeMergeNotReserved(t *testing.T) {
	x := newForgeMerge(t)
	x.approve()
	p := x.pod()
	restored := x.f.pod(func(c *storageapi.Config) {
		c.WAL = c.WAL.WithReviewMarkers(map[string]string{x.repoID: restoredMarker})
	})
	stale := x.merge
	stale.intent = pulls.WriteIntent([32]byte{2}, carolID, x.repoID)
	x.unchanged("refused", func() {
		wantRefusal(t, "stale intent value", stale.send(t.Context(), p, "merge-1"), http.StatusConflict, "intent value is stale")
		wantRefusal(t, "after a restore", x.send(restored, "merge-1"), http.StatusConflict, "doesn't confirm the registration")
	})
	if op, err := x.operation("merge-1"); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("got %+v, %v, want an unused key", op, err)
	}
	x.state("refused", "open")
	wantMerges(t, "stale intent value", p)
	wantMerges(t, "after a restore", restored)

	x.merged("same key", p, "merge-1")
	wantMerges(t, "same key", p, "200")
	x.committed("merge-1")
}

// Storage refuses carol's merge without an approval, and recovery cancels it after its
// deadline. No retry sends it again, not even once alice has approved. A merge with a new
// key then commits, and a retry on another pod gets the same answer.
func TestForgeMerge(t *testing.T) {
	x := newForgeMerge(t)
	p := x.pod()
	const pending, canceled = "the merge is pending", "the merge was canceled"
	x.unchanged("without an approval", func() {
		wantRefusal(t, "without an approval", x.send(p, "merge-1"), http.StatusServiceUnavailable, pending)
		wantRefusal(t, "retry", x.send(p, "merge-1"), http.StatusServiceUnavailable, pending)
		if e, ok := errors.AsType[*client.Error](x.recoverOn(p, x.pending("merge-1"))); !ok || e.Code != client.CodeReceiptNotFound {
			t.Errorf("recovery before the deadline: got %v, want no receipt", e)
		}
		wantRefusal(t, "another key", x.send(p, "merge-2"), http.StatusConflict, "a merge of the pull request is pending")
	})
	wantMerges(t, "without an approval", p, "409 "+client.CodeMergeRefused)
	x.state("without an approval", "merging")

	if _, err := x.f.db.ExecContext(t.Context(), `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if err := x.recoverOn(p, x.pending("merge-1")); err != nil {
		t.Fatalf("recovery after the deadline: %v", err)
	}
	x.state("after the cancellation", "open")

	x.approve()
	x.unchanged("canceled merge after the approval", func() {
		wantRefusal(t, "canceled merge after the approval", x.send(p, "merge-1"), http.StatusConflict, canceled)
	})
	if got := x.release(); got != x.target {
		t.Errorf("the target is at %s before the merge, want %s", got, x.target)
	}

	x.merged("new key", p, "merge-2")
	wantMerges(t, "new key", p, "409 "+client.CodeMergeRefused, "200")
	x.committed("merge-2")
	x.state("new key", "merged")
	other := x.pod()
	x.unchanged("retries", func() {
		x.merged("retry on another pod", other, "merge-2")
		wantRefusal(t, "canceled merge after the commit", x.send(other, "merge-1"), http.StatusConflict, canceled)
	})
	wantMerges(t, "retries", other)
}

// Storage commits the merge and the forge loses its reply. No retry sends it again, on
// the same pod or on another. Recovery on another pod gets the receipt with only the row
// and the forge credential, and the same request then succeeds.
func TestForgeMergeLostReply(t *testing.T) {
	x := newForgeMerge(t)
	x.approve()
	first, second := x.pod(), x.pod()
	first.afterMerge = lost
	const pending = "the merge is pending"
	wantRefusal(t, "lost reply", x.send(first, "merge-1"), http.StatusServiceUnavailable, pending)
	x.committed("merge-1")
	x.state("lost reply", "merging")

	x.unchanged("recovery", func() {
		wantRefusal(t, "retry", x.send(first, "merge-1"), http.StatusServiceUnavailable, pending)
		wantRefusal(t, "retry on another pod", x.send(second, "merge-1"), http.StatusServiceUnavailable, pending)
		if err := x.recoverOn(second, x.pending("merge-1")); err != nil {
			t.Fatalf("recovery of the lost receipt: %v", err)
		}
		x.state("recovery", "merged")
		x.merged("retry after the recovery", first, "merge-1")
		x.merged("retry after the recovery on another pod", second, "merge-1")
	})
	wantMerges(t, "first pod", first, "200")
	wantMerges(t, "second pod", second)
}

// The GET of a pull request shows a branch that moved away and back, from storage's own
// record and comparison, and shows nothing without the permission.
func TestForgeMatchedMovement(t *testing.T) {
	f := &forgeEnv{registrationEnv: newRegistrationEnv(t), db: newForgeDatabase(t)}
	source, target := f.second.SourceOid, f.tip(mainRef)
	f.move(topicRef, source)
	permitted := true
	p := f.pod(func(c *storageapi.Config) {
		c.AutomaticVersions = func(client, repoID string) bool {
			return permitted && strings.HasPrefix(forgeCredential, client+":") && repoID == f.repoID
		}
	})
	p.handler = pulls.NewHandler(f.db, p.client, secret(4), forgeCredential, forgeKey, true, true, slog.New(slog.DiscardHandler))
	w := forgeWrite{forgePulls, `{"title":"Add search","source_ref":"` + topicRef + `","target_ref":"` + mainRef + `"}`, pulls.WriteIntent(forgeKey, carolID, f.repoID)}
	pr := w.want(t, p, "open", http.StatusCreated)

	want := func(name, outdated, sourceMoved, targetMoved string) {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, forgePulls+"/"+pr.ID, nil)
		r.Header.Set("Authorization", "Bearer "+carolToken)
		rec := httptest.NewRecorder()
		p.handler.ServeHTTP(rec, r)
		fields := `"outdated":` + outdated + `,"source_moved":` + sourceMoved + `,"target_moved":` + targetMoved + `,"fast_forward":"rebase_needed","fast_forward_reason":null`
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fields) {
			t.Errorf("%s: got %d %s, want %s", name, rec.Code, rec.Body, fields)
		}
		page, err := pulls.ReadPull(t.Context(), f.db, p.client.WithToken(carolToken), pulls.AskMoved(p.client, forgeCredential),
			pulls.PageRequest{Org: "acme", Repo: "app", ID: pr.ID})
		if err != nil || strconv.FormatBool(page.Outdated) != outdated || strconv.FormatBool(page.Refreshable) != outdated {
			t.Errorf("%s: got the page %+v, %v, want outdated and refreshable %s", name, page, err, outdated)
		}
	}
	want("no move", "false", "null", "null")
	f.move(topicRef, f.first.SourceOid)
	f.move(topicRef, source)
	want("source away and back", "true", "true", "null")
	f.move(mainRef, f.first.SourceOid)
	f.move(mainRef, target)
	want("target away and back", "true", "true", "true")
	permitted = false
	want("no permission", "false", "null", "null")
}
