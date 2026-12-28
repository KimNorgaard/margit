package eventbridge

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// event is what the test receiver got.
type event struct {
	id   string
	push pushEvent
}

// receiver is a webhook endpoint that checks signatures and can fail on
// purpose.
type receiver struct {
	t      *testing.T
	secret []byte
	srv    *httptest.Server

	mu     sync.Mutex
	events []event
	fail   int
	calls  int

	// onCall, when set, runs on every request.
	onCall func()
}

func newReceiver(t *testing.T, secret string) *receiver {
	t.Helper()
	r := &receiver{t: t, secret: []byte(secret)}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.calls++
		if r.onCall != nil {
			r.onCall()
		}
		if r.fail > 0 {
			r.fail--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if req.Header.Get("X-Hub-Signature-256") != signature(r.secret, b) {
			t.Errorf("bad signature on %s", b)
		}
		var p pushEvent
		if err := json.Unmarshal(b, &p); err != nil {
			t.Errorf("payload %s: %v", b, err)
		}
		r.events = append(r.events, event{req.Header.Get("X-GitHub-Delivery"), p})
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *receiver) got() []event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]event(nil), r.events...)
}

func (r *receiver) webhook(name string, repos ...string) Webhook {
	return Webhook{Name: name, URL: r.srv.URL, Repos: repos, secret: r.secret}
}

// clock is a fake clock that tests move by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// env is a bucket that holds the repository acme/app, with a writer whose entry times come
// from a clock the test moves.
type env struct {
	t      *testing.T
	s      *fake.Store
	ks     *fake.Store
	w      *wal.Writer
	clock  *clock
	repoID string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, s: fake.New(nil), ks: fake.New(nil), clock: &clock{t: time.Now()}}
	e.w = wal.NewWriter(e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), e.clock.now)
	e.repoID = e.addRepo("acme", "app")
	return e
}

// addRepo creates and names the repository org/name, and returns its ID.
func (e *env) addRepo(org, name string) string {
	e.t.Helper()
	id := ulid.New(time.Now())
	if _, err := e.w.Create(e.t.Context(), wal.Actor{}, id, org, name, []byte("refs/heads/main")); err != nil {
		e.t.Fatal(err)
	}
	b, err := names.Encode(&margitv1.NameClaim{SchemaVersion: names.SchemaVersion, RepoId: id})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), names.Key(org, name), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) push(updates ...*margitv1.RefUpdate) uint64 {
	e.t.Helper()
	return e.pushTo(e.repoID, updates...)
}

func (e *env) pushTo(repoID string, updates ...*margitv1.RefUpdate) uint64 {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	snap, err = e.w.Push(e.t.Context(), wal.Actor{}, repoID, snap, updates, nil, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap.Manifest.GetSeq()
}

func (e *env) bridge(hooks ...Webhook) *Bridge {
	return New(Config{
		Store:     e.s,
		Verifier:  signingtest.Verifier(e.t, e.ks),
		Webhooks:  hooks,
		Sender:    NewSender("test"),
		PublicURL: "https://git.example.com",
		Log:       slog.New(slog.DiscardHandler),
		Now:       e.clock.now,
	})
}

// sweep runs one sweep of b and waits until its queues are empty.
func (e *env) sweep(b *Bridge) {
	e.t.Helper()
	if !b.hold(e.t.Context()) {
		e.t.Fatal("the bridge doesn't hold the lease")
	}
	b.startSenders(e.t.Context())
	b.sweep(e.t.Context())
	b.senders.Wait()
}

// nudge nudges b for acme/app and waits until its queues are empty.
func (e *env) nudge(b *Bridge) {
	b.startSenders(e.t.Context())
	b.Nudge(e.repoID, "acme", "app")
	b.senders.Wait()
}

func (e *env) delivered() map[string]uint64 {
	e.t.Helper()
	c, _, err := readCursor(e.t.Context(), e.s, e.repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	return c.GetDelivered()
}

func create(ref, oid string) *margitv1.RefUpdate {
	return &margitv1.RefUpdate{Ref: []byte(ref), NewOid: oid}
}

func TestDeliver(t *testing.T) {
	e := newEnv(t)
	seq := e.push(create("refs/heads/main", oidA), create("refs/tags/v1", oidB))
	r := newReceiver(t, "s3cret")
	b := e.bridge(r.webhook("tekton", "acme/*"))
	e.sweep(b)

	got := r.got()
	if len(got) != 2 || got[0].push.Ref != "refs/heads/main" || got[1].push.Ref != "refs/tags/v1" {
		t.Fatalf("events = %+v, want main then v1", got)
	}
	if got[0].id != EventID(e.repoID, seq, []byte("refs/heads/main")) {
		t.Errorf("event ID = %s", got[0].id)
	}
	if p := got[0].push; !p.Created || p.After != oidA || p.Repository.FullName != "acme/app" || !p.Repository.Private {
		t.Errorf("payload = %+v", p)
	}
	if d := e.delivered(); d["tekton"] != seq {
		t.Fatalf("cursor = %v, want tekton at %d", d, seq)
	}

	e.sweep(b)
	if n := len(r.got()); n != 2 {
		t.Fatalf("a second sweep sent %d events, want none new", n-2)
	}
	next := e.push(&margitv1.RefUpdate{Ref: []byte("refs/heads/main"), OldOid: oidA, NewOid: oidB})
	e.sweep(b)
	if got := r.got(); len(got) != 3 || got[2].push.Before != oidA || got[2].push.After != oidB {
		t.Fatalf("events = %+v, want the update last", got)
	}
	if d := e.delivered(); d["tekton"] != next {
		t.Fatalf("cursor = %v, want tekton at %d", d, next)
	}
}

func TestStartSkipsOldEntries(t *testing.T) {
	e := newEnv(t)
	e.clock.add(-2 * startAge)
	e.push(create("refs/heads/old", oidA))
	e.clock.add(2*startAge - time.Minute)
	e.push(create("refs/heads/new", oidB))
	e.clock.add(time.Minute)

	r := newReceiver(t, "s")
	e.sweep(e.bridge(r.webhook("flux", "acme/app")))
	if got := r.got(); len(got) != 1 || got[0].push.Ref != "refs/heads/new" {
		t.Fatalf("events = %+v, want only the push younger than an hour", got)
	}
}

// pushAfterManifest pushes and delivers once, right after a manifest read.
type pushAfterManifest struct {
	*fake.Store
	key string
	do  func()
}

func (s *pushAfterManifest) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := s.Store.Get(ctx, key, v)
	if do := s.do; key == s.key && do != nil {
		s.do = nil
		do()
	}
	return o, err
}

// A push that another pod commits and delivers between a sweep's reads of the
// manifest and the cursor puts the cursor ahead of the manifest the sweep
// read, and is no reason to warn.
func TestNoWarningForConcurrentPush(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/one", oidA))
	r := newReceiver(t, "s")
	hook := r.webhook("tekton", "acme/app")
	br := e.bridge(hook)
	e.sweep(br)

	var log bytes.Buffer
	br.cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	s := &pushAfterManifest{Store: e.s, key: manifest.Key(e.repoID), do: func() {
		e.push(create("refs/heads/two", oidA))
		e.nudge(e.bridge(hook))
	}}
	br.cfg.Store = s
	e.sweep(br)
	if n := len(r.got()); s.do != nil || n != 2 {
		t.Fatalf("%d events, want the second push delivered during the sweep", n)
	}
	if log.Len() > 0 {
		t.Fatalf("log = %s, want nothing", log.String())
	}
}

// TestRestoredManifest puts an older manifest back, below the cursor. New
// pushes send no event and each sweep warns, until the operator deletes the
// cursor, as docs/recovery.md says.
func TestRestoredManifest(t *testing.T) {
	e := newEnv(t)
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.add(2 * startAge)
	e.push(create("refs/heads/one", oidA))
	e.push(create("refs/heads/two", oidA))
	r := newReceiver(t, "s")
	br := e.bridge(r.webhook("tekton", "acme/app"))
	e.sweep(br)
	if n := len(r.got()); n != 2 {
		t.Fatalf("%d events, want 2", n)
	}

	now, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifest.Encode(e.repoID, snap.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.repoID), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(now.Version)); err != nil {
		t.Fatal(err)
	}
	// The pods restart, so they accept the lower seq.
	e.w = wal.NewWriter(e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), e.clock.now)
	e.push(create("refs/heads/three", oidB))
	var log bytes.Buffer
	br.cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	e.sweep(br)
	if n := len(r.got()); n != 2 {
		t.Fatalf("%d events, want the push skipped while the cursor is ahead", n)
	}
	if !strings.Contains(log.String(), "repo=acme/app repo_id="+e.repoID+" webhook=tekton cursor=3 seq=2") {
		t.Fatalf("log = %s, want a warning that the cursor is ahead", log.String())
	}
	log.Reset()
	if err := e.s.Delete(t.Context(), CursorKey(e.repoID)); err != nil {
		t.Fatal(err)
	}
	e.sweep(br)
	if got := r.got(); len(got) != 3 || got[2].push.Ref != "refs/heads/three" {
		t.Fatalf("events = %+v, want the push after the restore", got)
	}
	if log.Len() > 0 {
		t.Fatalf("log = %s, want no warning once the cursor is gone", log.String())
	}
}

func TestRetryAfterBackoff(t *testing.T) {
	e := newEnv(t)
	seq := e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	r.fail = 2
	b := e.bridge(r.webhook("tekton", "acme/app"))

	e.sweep(b)
	if len(r.got()) != 0 {
		t.Fatal("a failed delivery counted")
	}
	// The create entry before the push sends no event, so it counts as
	// delivered.
	if d := e.delivered()["tekton"]; d != seq-1 {
		t.Fatalf("cursor = %v, want tekton at %d, short of the failed push", e.delivered(), seq-1)
	}

	e.sweep(b)
	if r.callCount() != 1 {
		t.Fatalf("%d calls, want no retry before the backoff", r.callCount())
	}
	e.clock.add(minBackoff)
	e.sweep(b)
	if r.callCount() != 2 || len(r.got()) != 0 {
		t.Fatalf("%d calls, want a second failed try", r.callCount())
	}
	e.clock.add(minBackoff)
	e.sweep(b)
	if r.callCount() != 2 {
		t.Fatal("the backoff didn't double")
	}
	e.clock.add(minBackoff)
	e.sweep(b)
	if len(r.got()) != 1 || e.delivered()["tekton"] != seq {
		t.Fatalf("events %d, cursor %v, want the event delivered at last", len(r.got()), e.delivered())
	}
}

// TestFirstDeliveryFailsThenRestart checks that a webhook whose first
// delivery fails gets the event from a new pod more than an hour later. The
// repository is older than an hour, so the push is the only entry above the
// start.
func TestFirstDeliveryFailsThenRestart(t *testing.T) {
	e := newEnv(t)
	e.clock.add(2 * startAge)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	r.fail = 1
	b := e.bridge(r.webhook("tekton", "acme/app"))
	e.sweep(b)
	if err := b.lease.Release(t.Context()); err != nil {
		t.Fatal(err)
	}

	e.clock.add(2 * startAge)
	e.sweep(e.bridge(r.webhook("tekton", "acme/app")))
	if got := r.got(); len(got) != 1 || got[0].push.Ref != "refs/heads/main" {
		t.Fatalf("events = %+v, want the push that failed first", got)
	}
}

func TestFailingWebhookDelaysOnlyItself(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	down, up := newReceiver(t, "a"), newReceiver(t, "b")
	down.fail = 100
	e.sweep(e.bridge(down.webhook("down", "acme/app"), up.webhook("up", "acme/*")))
	if len(up.got()) != 1 {
		t.Fatalf("the working webhook got %d events, want 1", len(up.got()))
	}
}

// A receiver URL can hold a token in its path, so a failed delivery logs the
// webhook's name only, and never the secret or the body.
func TestFailedDeliveryLogHidesURL(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s3cret-hook")
	r.fail = 100
	w := r.webhook("flux", "acme/app")
	w.URL += "/hook/t0ken"
	b := e.bridge(w)
	var buf bytes.Buffer
	b.cfg.Log = slog.New(slog.NewTextHandler(&buf, nil))
	e.sweep(b)
	if !strings.Contains(buf.String(), "flux") || strings.Contains(buf.String(), "t0ken") {
		t.Fatalf("log = %q, want the webhook's name and not its URL", buf.String())
	}
	if strings.Contains(buf.String(), "s3cret-hook") || strings.Contains(buf.String(), oidA) {
		t.Fatalf("log = %q, want neither the secret nor the body", buf.String())
	}
}

func TestUnmatchedRepository(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	e.sweep(e.bridge(r.webhook("tekton", "other/*", "acme/app2")))
	if r.callCount() != 0 {
		t.Fatal("a webhook got events of a repository it doesn't match")
	}
	if _, _, err := readCursor(t.Context(), e.s, e.repoID); err == nil {
		t.Fatal("an unmatched repository got a cursor")
	}
}

func TestUnverifiedEntryNotDelivered(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/app"))
	// Trusts a key ID that signed nothing.
	b.cfg.Verifier = signing.NewVerifier(e.ks, []string{strings.Repeat("0", 94) + "ff"}, nil)
	e.sweep(b)
	if r.callCount() != 0 {
		t.Fatal("an entry that doesn't verify was delivered")
	}
	if _, _, err := readCursor(t.Context(), e.s, e.repoID); err == nil {
		t.Fatal("a cursor was written without verified entries")
	}
}

func TestCursorSchemaVersion(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	b, err := proto.Marshal(&margitv1.Cursor{SchemaVersion: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), CursorKey(e.repoID), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	r := newReceiver(t, "s")
	e.sweep(e.bridge(r.webhook("tekton", "acme/app")))
	if r.callCount() != 0 {
		t.Fatal("delivered past a cursor of an unknown schema version")
	}
}

func TestOnlyLeaseHolderSweeps(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b1, b2 := e.bridge(r.webhook("a", "acme/app")), e.bridge(r.webhook("a", "acme/app"))
	if !b1.hold(t.Context()) {
		t.Fatal("the first bridge didn't take the lease")
	}
	if b2.hold(t.Context()) {
		t.Fatal("the second bridge took a held lease")
	}
	e.clock.add(lease.RenewEvery)
	if !b1.hold(t.Context()) {
		t.Fatal("the holder lost the lease while renewing")
	}
	e.clock.add(lease.TTL)
	if b2.hold(t.Context()) {
		t.Fatal("the second bridge took a renewed lease at first sight")
	}
}

func TestRun(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/main", oidA))
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/app"))
	b.cfg.Now = time.Now
	b.lease = lease.New(e.s, LeaseKey, bytes.Repeat([]byte{1}, 16), time.Now)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	for deadline := time.Now().Add(5 * time.Second); len(r.got()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("Run delivered nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	o, err := e.s.Get(t.Context(), LeaseKey, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	raw, _ := io.ReadAll(o.Body)
	l, err := lease.Decode(raw)
	if err != nil || len(l.GetHolder()) != 0 {
		t.Fatalf("lease after Run = %v, %v, want free", l, err)
	}
}

func TestSortedEntries(t *testing.T) {
	refs := []*margitv1.ObjectRef{
		{Key: "repos/" + repoID + "/wal/00000000000000000003-x"},
		{Key: "repos/" + repoID + "/wal/00000000000000000002-y"},
	}
	got, err := sortedEntries(repoID, refs, 3)
	if err != nil || len(got) != 2 || got[0].seq != 2 || got[1].seq != 3 {
		t.Fatalf("sortedEntries = %v, %v", got, err)
	}
	for _, key := range []string{"repos/other/wal/00000000000000000001-x", "repos/" + repoID + "/wal/x-y", "repos/" + repoID + "/wal/1"} {
		if _, err := sortedEntries(repoID, []*margitv1.ObjectRef{{Key: key}}, 1); err == nil {
			t.Errorf("sortedEntries accepted %q", key)
		}
	}
}

// TestStopsWhenLeaseLost checks that a sweep sends nothing once its lease
// has passed its deadline, even inside an entry, and that the cursor doesn't
// pass an entry it delivered only in part. Stopping is no failure.
func TestStopsWhenLeaseLost(t *testing.T) {
	e := newEnv(t)
	first := e.push(create("refs/heads/a", oidA))
	e.push(create("refs/heads/b", oidB), create("refs/heads/c", oidB))
	r := newReceiver(t, "s")
	r.onCall = func() {
		if r.calls == 2 {
			e.clock.add(lease.Validity)
		}
	}
	b := e.bridge(r.webhook("tekton", "acme/app"))
	e.sweep(b)
	if got := r.got(); len(got) != 2 || got[1].push.Ref != "refs/heads/b" {
		t.Fatalf("events = %+v, want a and b", got)
	}
	if d := e.delivered()["tekton"]; d != first {
		t.Fatalf("cursor at %d, want %d", d, first)
	}
	if rt := b.retries[retryKey{e.repoID, "tekton"}]; rt.delay != 0 {
		t.Fatal("stopping counted as a failure")
	}
}

// TestProgressResetsBackoff checks that a webhook that accepts an entry and
// then fails starts its backoff again from the minimum.
func TestProgressResetsBackoff(t *testing.T) {
	e := newEnv(t)
	first := e.push(create("refs/heads/a", oidA))
	e.push(create("refs/heads/b", oidB))
	r := newReceiver(t, "s")
	r.onCall = func() {
		if r.calls == 2 {
			r.fail = 1
		}
	}
	b := e.bridge(r.webhook("tekton", "acme/app"))
	b.retries[retryKey{e.repoID, "tekton"}] = retry{next: e.clock.now(), delay: maxBackoff}
	e.sweep(b)
	if d := e.delivered()["tekton"]; d != first {
		t.Fatalf("cursor at %d, want %d", d, first)
	}
	if rt := b.retries[retryKey{e.repoID, "tekton"}]; rt.delay != minBackoff {
		t.Fatalf("backoff = %v, want %v after progress", rt.delay, minBackoff)
	}
}

// TestUnreadableNewestEntry checks that an entry that fails verification
// blocks no earlier entry, even while a new webhook can't find its start.
func TestUnreadableNewestEntry(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/a", oidA))
	old, added := newReceiver(t, "o"), newReceiver(t, "n")
	b := e.bridge(old.webhook("old", "acme/app"))
	e.sweep(b)
	e.push(create("refs/heads/b", oidB))
	e.push(create("refs/heads/c", oidB))
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	newest := snap.Manifest.GetEntries()[len(snap.Manifest.GetEntries())-1].GetKey()
	o, err := e.s.Get(t.Context(), newest, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.s.Put(t.Context(), newest, bytes.NewReader([]byte("junk")), 4, objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}

	b.cfg.Webhooks = append(b.cfg.Webhooks, added.webhook("added", "acme/app"))
	e.sweep(b)
	if got := old.got(); len(got) != 2 || got[1].push.Ref != "refs/heads/b" {
		t.Fatalf("old got %+v, want a and b", got)
	}
	if added.callCount() != 0 {
		t.Fatal("a webhook without a start got events")
	}
}

// TestPanicDelaysOnlyItsWebhook checks that a delivery that panics counts as
// a failure with backoff, and the other webhook still gets its events.
func TestPanicDelaysOnlyItsWebhook(t *testing.T) {
	e := newEnv(t)
	seq := e.push(create("refs/heads/main", oidA))
	bad, good := newReceiver(t, "a"), newReceiver(t, "b")
	b := e.bridge(bad.webhook("bad", "acme/app"), good.webhook("good", "acme/app"))
	send := b.sendEvent
	b.sendEvent = func(ctx context.Context, w Webhook, id string, body []byte) error {
		if w.Name == "bad" {
			panic("boom")
		}
		return send(ctx, w, id, body)
	}

	e.sweep(b)
	if len(good.got()) != 1 || e.delivered()["good"] != seq {
		t.Fatalf("good got %d events, cursor %v", len(good.got()), e.delivered())
	}
	if e.delivered()["bad"] == seq {
		t.Fatal("a panicked delivery counted")
	}
	if rt := b.retries[retryKey{e.repoID, "bad"}]; rt.delay != minBackoff {
		t.Fatalf("backoff after a panic = %v, want %v", rt.delay, minBackoff)
	}

	b.sendEvent = send
	e.clock.add(minBackoff)
	e.sweep(b)
	if len(bad.got()) != 1 || e.delivered()["bad"] != seq {
		t.Fatalf("bad got %d events after the panic, cursor %v", len(bad.got()), e.delivered())
	}
}

// TestStopsOnShutdown checks that a sweep sends nothing after its context
// ends, and doesn't count that as a failure.
func TestStopsOnShutdown(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/a", oidA), create("refs/heads/b", oidB))
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/app"))
	if !b.hold(t.Context()) {
		t.Fatal("the bridge doesn't hold the lease")
	}
	ctx, cancel := context.WithCancel(t.Context())
	r.onCall = cancel
	b.startSenders(ctx)
	b.sweep(ctx)
	b.senders.Wait()
	if n := r.callCount(); n != 1 {
		t.Fatalf("%d calls, want none after shutdown began", n)
	}
	if rt := b.retries[retryKey{e.repoID, "tekton"}]; rt.delay != 0 {
		t.Fatal("shutdown counted as a failure")
	}
	if b.keep(ctx) || b.hold(ctx) {
		t.Fatal("the bridge would go on sweeping after shutdown")
	}
	if d := e.delivered()["tekton"]; d != 1 {
		t.Fatalf("cursor at %d, want the create entry before shutdown recorded", d)
	}
}

// TestEachCursorWriteHasItsOwnTimeout checks that a pass longer than the
// write timeout still records what it delivered.
func TestEachCursorWriteHasItsOwnTimeout(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/a", oidA))
	last := e.push(create("refs/heads/b", oidB))
	slow, fast := newReceiver(t, "s"), newReceiver(t, "f")
	slow.onCall = func() { time.Sleep(150 * time.Millisecond) }
	b := e.bridge(slow.webhook("slow", "acme/app"), fast.webhook("fast", "acme/app"))
	b.writeTimeout = 100 * time.Millisecond
	e.sweep(b)
	if d := e.delivered(); d["slow"] != last || d["fast"] != last {
		t.Fatalf("cursor = %v, want both at %d", d, last)
	}
}

// TestCursorWriteFailureKeepsGoing checks that a cursor write that fails
// still sets the webhook's backoff and serves the next webhook.
func TestCursorWriteFailureKeepsGoing(t *testing.T) {
	e := newEnv(t)
	e.push(create("refs/heads/a", oidA))
	w1, w2 := newReceiver(t, "1"), newReceiver(t, "2")
	b := e.bridge(w1.webhook("w1", "acme/app"), w2.webhook("w2", "acme/app"))
	b.writeTimeout = 50 * time.Millisecond
	e.sweep(b)
	e.push(create("refs/heads/b", oidB))
	e.push(create("refs/heads/c", oidB))
	w1.onCall = func() {
		if w1.calls == 3 {
			w1.fail = 1
		}
	}
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: CursorKey(e.repoID), Fault: fake.Fail(errors.New("store down"))})
	e.sweep(b)
	if _, ok := b.retries[retryKey{e.repoID, "w1"}]; !ok {
		t.Fatal("w1 failed without a backoff")
	}
	if n := len(w2.got()); n != 3 {
		t.Fatalf("w2 got %d events, want 3", n)
	}
}

// TestStartNewUnknownSchema checks that a cursor that turns out to have an
// unknown schema version while new webhooks start lets no webhook go on.
func TestStartNewUnknownSchema(t *testing.T) {
	e := newEnv(t)
	b := e.bridge()
	raw, err := proto.Marshal(&margitv1.Cursor{SchemaVersion: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), CursorKey(e.repoID), bytes.NewReader(raw), int64(len(raw)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	p := &pass{b: b, repo: Repo{ID: e.repoID}, keep: func() bool { return true }}
	c := &margitv1.Cursor{SchemaVersion: CursorSchemaVersion, Delivered: map[string]uint64{"old": 1}}
	if _, hooks, ok := p.startNew(t.Context(), c, []Webhook{{Name: "old"}, {Name: "added"}}); len(hooks) != 0 || !ok {
		t.Fatalf("hooks = %v, %v, want none and going on", hooks, ok)
	}
}

// TestNudge checks that a nudged pod without the lease sends the newest entry
// to each webhook that has the rest, and leaves the others to the sweep.
func TestNudge(t *testing.T) {
	e := newEnv(t)
	r1, r2 := newReceiver(t, "1"), newReceiver(t, "2")
	holder := e.bridge()
	if !holder.hold(t.Context()) {
		t.Fatal("the holder didn't take the lease")
	}
	b := e.bridge(r1.webhook("w1", "acme/app"), r2.webhook("w2", "acme/*"))
	if _, err := advance(t.Context(), e.s, e.repoID, map[string]uint64{"w1": 1, "w2": 1}); err != nil {
		t.Fatal(err)
	}

	seq := e.push(create("refs/heads/a", oidA))
	e.nudge(b)
	if len(r1.got()) != 1 || len(r2.got()) != 1 || e.delivered()["w1"] != seq || e.delivered()["w2"] != seq {
		t.Fatalf("got %d and %d events, cursor %v, want the push delivered", len(r1.got()), len(r2.got()), e.delivered())
	}

	// w2 falls behind, so its next push waits for the sweep. w1 gets both.
	r2.fail = 1
	e.push(create("refs/heads/b", oidB))
	e.nudge(b)
	e.push(create("refs/heads/c", oidB))
	e.clock.add(minBackoff)
	e.nudge(b)
	if n1, n2 := len(r1.got()), r2.callCount(); n1 != 3 || n2 != 2 {
		t.Fatalf("w1 got %d events and w2 %d calls, want 3 and 2", n1, n2)
	}
}

// TestNudgeNeverBlocks checks that a nudge returns while a send hangs, and that
// repeated nudges queue a repository once.
func TestNudgeNeverBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		b := e.bridge(Webhook{Name: "tekton", Repos: []string{"acme/app"}})
		if _, err := advance(t.Context(), e.s, e.repoID, map[string]uint64{"tekton": 1}); err != nil {
			t.Fatal(err)
		}
		e.push(create("refs/heads/main", oidA))
		release := make(chan struct{})
		b.sendEvent = func(context.Context, Webhook, string, []byte) error {
			<-release
			return nil
		}
		b.startSenders(t.Context())
		for range 100 {
			b.Nudge(e.repoID, "acme", "app")
			b.Nudge("other", "acme", "app")
		}
		synctest.Wait()
		if n := len(b.queues["tekton"].jobs); n != 1 {
			t.Errorf("%d jobs queued behind the hanging send, want 1", n)
		}
		close(release)
		b.senders.Wait()
	})
}

// TestRunNudge checks that Run delivers a nudged push long before the next
// sweep.
func TestRunNudge(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/app"))
	b.cfg.Now = time.Now
	b.lease = lease.New(e.s, LeaseKey, bytes.Repeat([]byte{1}, 16), time.Now)
	if _, err := advance(t.Context(), e.s, e.repoID, map[string]uint64{"tekton": 1}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// The first sweep finds nothing, so a delivery now comes from the nudge.
	time.Sleep(100 * time.Millisecond)
	e.push(create("refs/heads/main", oidA))
	b.Nudge(e.repoID, "acme", "app")
	for deadline := time.Now().Add(SweepEvery / 2); len(r.got()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("no delivery within half a sweep")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunRenewsBetweenSweeps checks that an idle holder whose renew fails
// renews again before its deadline, and doesn't wait for its next sweep.
func TestRunRenewsBetweenSweeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		b := e.bridge(Webhook{Name: "tekton", Repos: []string{"acme/app"}})
		b.cfg.Now = time.Now
		b.lease = lease.New(e.s, LeaseKey, bytes.Repeat([]byte{1}, 16), time.Now)
		var mu sync.Mutex
		var sent []string
		b.sendEvent = func(_ context.Context, _ Webhook, id string, _ []byte) error {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, id)
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			b.Run(ctx)
			close(done)
		}()
		defer func() {
			cancel()
			<-done
		}()

		// The first renew in the second sweep lands, but neither its reply
		// nor the read-back arrives. The second gets a 412 and can't read
		// back either.
		time.Sleep(SweepEvery - time.Second)
		e.s.Add(fake.Rule{Op: fake.OpPut, Key: LeaseKey, Times: 1, Fault: fake.DropResponse()})
		e.s.Add(fake.Rule{Op: fake.OpGet, Key: LeaseKey, Times: 2, Fault: fake.Fail(errors.New("read failed"))})

		// The third sweep, after the deadline of the first, delivers a new
		// push only if the bridge still holds the lease.
		time.Sleep(SweepEvery + 2*time.Second)
		mu.Lock()
		before := len(sent)
		mu.Unlock()
		e.push(create("refs/heads/main", oidA))
		time.Sleep(SweepEvery)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if len(sent) == before {
			t.Fatal("no delivery after a failed renew")
		}
	})
}

// runUntilDeadline runs b with a fresh lease and fails unless ended reports
// the end of a hanging call by the lease's deadline.
func runUntilDeadline(t *testing.T, b *Bridge, ended <-chan time.Time) {
	t.Helper()
	b.cfg.Now = time.Now
	b.lease = lease.New(b.cfg.Store, LeaseKey, bytes.Repeat([]byte{1}, 16), time.Now)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		b.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	start := time.Now()
	select {
	case at := <-ended:
		if d := at.Sub(start); d > lease.Validity {
			t.Fatalf("the call ended %v after the sweep began, past the deadline", d)
		}
	case <-time.After(time.Hour):
		t.Fatal("the call went on past the deadline")
	}
}

// TestSendStopsAtDeadline checks that a send in flight ends at the lease's
// deadline when no renew lands.
func TestSendStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		e.push(create("refs/heads/main", oidA))
		b := e.bridge(Webhook{Name: "tekton", Repos: []string{"acme/app"}})
		ended := make(chan time.Time, 1)
		b.sendEvent = func(ctx context.Context, _ Webhook, _ string, _ []byte) error {
			<-ctx.Done()
			select {
			case ended <- time.Now():
			default:
			}
			return ctx.Err()
		}
		e.s.Add(fake.Rule{Op: fake.OpPut, Key: LeaseKey, Skip: 1, Fault: fake.Fail(errors.New("store down"))})
		runUntilDeadline(t, b, ended)
	})
}

// stallingStore holds each WAL entry read until its context ends.
type stallingStore struct {
	*fake.Store
	ended chan time.Time
}

func (s *stallingStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if !strings.Contains(key, "/wal/") {
		return s.Store.Get(ctx, key, ifNoneMatch)
	}
	<-ctx.Done()
	select {
	case s.ended <- time.Now():
	default:
	}
	return nil, ctx.Err()
}

// TestStartSearchReadTimeout checks that an entry read that hangs during the
// start search for a new webhook ends.
func TestStartSearchReadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		e.push(create("refs/heads/main", oidA))
		b := e.bridge(Webhook{Name: "tekton", Repos: []string{"acme/app"}})
		s := &stallingStore{Store: e.s, ended: make(chan time.Time, 1)}
		b.cfg.Store = s
		runUntilDeadline(t, b, s.ended)
	})
}

// commitBare commits an entry whose body is a case no release defines, so a
// reader decodes it without a body, and returns its seq.
func (e *env) commitBare() uint64 {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, e.repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	next.Seq++
	raw, err := proto.Marshal(&margitv1.Entry{Seq: next.GetSeq(), RepoId: e.repoID, Time: timestamppb.New(e.clock.now())})
	if err != nil {
		e.t.Fatal(err)
	}
	raw = protowire.AppendBytes(protowire.AppendTag(raw, 97, protowire.BytesType), []byte("from a newer release"))
	var bare margitv1.Entry
	if err := proto.Unmarshal(raw, &bare); err != nil {
		e.t.Fatal(err)
	}
	eb, err := wal.Encode(&bare, signingtest.Signer())
	if err != nil {
		e.t.Fatal(err)
	}
	key := fmt.Sprintf("repos/%s/wal/%020d-%s", e.repoID, next.GetSeq(), ulid.New(e.clock.now()))
	if _, err := e.s.Put(e.t.Context(), key, bytes.NewReader(eb), int64(len(eb)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
	h := sha512.Sum384(eb)
	next.Entries = append(next.Entries, &margitv1.ObjectRef{Key: key, Size: uint64(len(eb)), Sha384: h[:]})
	mb, err := manifest.Encode(e.repoID, next)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), manifest.Key(e.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
		e.t.Fatal(err)
	}
	return next.GetSeq()
}

func TestSkipsOtherEntries(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.sweep(b)

	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, e.repoID, snap, margitv1.Visibility_VISIBILITY_PUBLIC); err != nil {
		t.Fatal(err)
	}
	bare := e.commitBare()
	e.sweep(b)
	if n := r.callCount(); n != 0 {
		t.Fatalf("sent %d events for entries that aren't pushes", n)
	}
	if d := e.delivered(); d["flux"] != bare {
		t.Fatalf("cursor = %v, want flux at %d", d, bare)
	}

	seq := e.push(create("refs/heads/main", oidA))
	e.sweep(b)
	if got := r.got(); len(got) != 1 || got[0].id != EventID(e.repoID, seq, []byte("refs/heads/main")) {
		t.Fatalf("events = %+v, want only the push", got)
	}
}

// swapAutomatic replaces the entry at seq, which the manifest must hold, with a signed
// registration of an automatic version from at. It returns a function that puts the
// old manifest back.
func (e *env) swapAutomatic(seq uint64, at time.Time) (restore func()) {
	e.t.Helper()
	put := func(key string, b []byte, cond objectstore.Condition) {
		e.t.Helper()
		if _, err := e.s.Put(e.t.Context(), key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
			e.t.Fatal(err)
		}
	}
	putManifest := func(m *margitv1.Manifest) {
		e.t.Helper()
		snap, err := manifest.Read(e.t.Context(), e.s, e.repoID)
		if err != nil {
			e.t.Fatal(err)
		}
		b, err := manifest.Encode(e.repoID, m)
		if err != nil {
			e.t.Fatal(err)
		}
		put(manifest.Key(e.repoID), b, objectstore.IfMatch(snap.Version))
	}

	// wal.Encode signs no automatic version.
	raw, err := proto.Marshal(&margitv1.Entry{
		Seq: seq, RepoId: e.repoID, Time: timestamppb.New(at), Actor: "forge:client-7", RequestId: ulid.New(at),
		Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: &margitv1.RegisterAutomaticVersion{
			PullRequestId: ulid.New(at), VersionId: ulid.New(at),
			Version: &margitv1.ReviewAutomaticVersion{
				ForgeClientId: "client-7", PreviousVersionId: ulid.New(at), SourceSeq: seq - 1, SourceOid: oidA, TargetOid: oidB, MergeBase: oidB,
			},
		}},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	sigs, err := signingtest.Signer().Sign(wal.Message(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	b, err := proto.Marshal(&margitv1.SignedEntry{Entry: raw, Signatures: sigs})
	if err != nil {
		e.t.Fatal(err)
	}
	prefix := fmt.Sprintf("repos/%s/wal/%020d-", e.repoID, seq)
	h := sha512.Sum384(b)
	ref := &margitv1.ObjectRef{Key: prefix + ulid.New(at), Size: uint64(len(b)), Sha384: h[:]}
	put(ref.GetKey(), b, objectstore.CreateOnly())
	if _, _, err := wal.Read(e.t.Context(), e.s, signingtest.Verifier(e.t, e.ks), e.repoID, ref); err != nil {
		e.t.Fatalf("the entry must be valid on its own: %v", err)
	}

	snap, err := manifest.Read(e.t.Context(), e.s, e.repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	i := slices.IndexFunc(next.GetEntries(), func(r *margitv1.ObjectRef) bool { return strings.HasPrefix(r.GetKey(), prefix) })
	next.Entries[i] = ref
	putManifest(next)
	return func() {
		e.t.Helper()
		putManifest(snap.Manifest)
	}
}

// TestAutomaticVersionNotSkipped checks that neither a delivery nor the search for a
// start gets past an automatic version in the log of a version 4 manifest, which
// can't have one. Once the right entry is back, its events are sent.
func TestAutomaticVersionNotSkipped(t *testing.T) {
	for name, tc := range map[string]struct {
		added  bool // The webhook has no cursor value yet.
		folded bool // A checkpoint holds the entry.
	}{
		"delivery":                  {},
		"delivery, in a checkpoint": {folded: true},
		"start":                     {added: true},
		"start, in a checkpoint":    {added: true, folded: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			policy := &margitv1.RefPolicy{Revision: ulid.New(e.clock.now()), Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: 1}}}
			if m := waltest.SetRefPolicy(t, e.s, signingtest.Signer(), e.repoID, policy).Manifest; m.GetSchemaVersion() != manifest.RefPolicySchemaVersion {
				t.Fatalf("manifest version %d, want 4", m.GetSchemaVersion())
			}
			r := newReceiver(t, "s")
			b := e.bridge(r.webhook("flux", "acme/app"))
			at := e.clock.now()
			if tc.added {
				// Old enough to be the start.
				at = at.Add(-2 * startAge)
			} else {
				e.sweep(b)
			}
			lost := e.push(create("refs/heads/a", oidA))
			last := e.push(create("refs/heads/b", oidB))
			restore := e.swapAutomatic(lost, at)
			if tc.folded {
				e.fold(int(lost))
			}

			e.sweep(b)
			if n := r.callCount(); n != 0 {
				t.Errorf("sent %d events, want none past the damaged entry", n)
			}
			if tc.added {
				if _, _, err := readCursor(t.Context(), e.s, e.repoID); !errors.Is(err, objectstore.ErrNotFound) {
					t.Errorf("cursor read = %v, want no cursor", err)
				}
			} else if d := e.delivered()["flux"]; d != lost-1 {
				t.Errorf("cursor at %d, want %d, below the damaged entry", d, lost-1)
			}

			restore()
			e.clock.add(minBackoff)
			e.sweep(b)
			if got := r.got(); len(got) != 2 || got[0].push.Ref != "refs/heads/a" || got[1].push.Ref != "refs/heads/b" {
				t.Errorf("events = %+v, want both pushes", got)
			}
			if d := e.delivered()["flux"]; d != last {
				t.Errorf("cursor at %d, want %d", d, last)
			}
		})
	}
}

// fold moves the oldest n entries of the manifest into a new checkpoint, as
// compaction does.
func (e *env) fold(n int) {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, e.repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	next.Checkpoint = e.putCheckpoint(next.GetEntries()[:n], next.GetCheckpoint())
	next.Entries = next.GetEntries()[n:]
	mb, err := manifest.Encode(e.repoID, next)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.s.Put(e.t.Context(), manifest.Key(e.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) putCheckpoint(entries []*margitv1.ObjectRef, previous *margitv1.ObjectRef) *margitv1.ObjectRef {
	e.t.Helper()
	cb, err := checkpoint.Encode(&margitv1.Checkpoint{
		SchemaVersion: checkpoint.SchemaVersion,
		RepoId:        e.repoID,
		Entries:       entries,
		Previous:      previous,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	key := checkpoint.Key(e.repoID, ulid.New(time.Now()))
	if _, err := e.s.Put(e.t.Context(), key, bytes.NewReader(cb), int64(len(cb)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
	h := sha512.Sum384(cb)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(cb)), Sha384: h[:]}
}

// TestDeliverThroughCheckpoints checks that entries folded into the
// checkpoint chain are still delivered, in order, when the manifest lists
// none of them.
func TestDeliverThroughCheckpoints(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.sweep(b)
	e.push(create("refs/heads/a", oidA))
	e.push(create("refs/heads/b", oidA))
	e.fold(2)
	last := e.push(create("refs/heads/c", oidA))
	e.fold(2)

	e.sweep(b)
	got := r.got()
	if len(got) != 3 || got[0].push.Ref != "refs/heads/a" || got[1].push.Ref != "refs/heads/b" || got[2].push.Ref != "refs/heads/c" {
		t.Fatalf("events = %+v, want a, b and c", got)
	}
	if d := e.delivered(); d["flux"] != last {
		t.Fatalf("cursor = %v, want flux at %d", d, last)
	}
}

// TestMissingEntriesNotSkipped checks that a chain that doesn't reach the
// cursor delivers nothing, because skipping the gap would lose events.
func TestMissingEntriesNotSkipped(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.sweep(b)
	e.push(create("refs/heads/a", oidA))
	e.push(create("refs/heads/b", oidA))
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}

	// The first sweep delivered seq 1. The manifest lists only seq 3, and no
	// checkpoint holds seq 2.
	next := proto.CloneOf(snap.Manifest)
	next.Entries = next.GetEntries()[2:]
	mb, err := manifest.Encode(e.repoID, next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}

	e.sweep(b)
	if n := r.callCount(); n != 0 {
		t.Fatalf("%d events sent past a gap, want none", n)
	}
	if d := e.delivered(); d["flux"] != 1 {
		t.Fatalf("cursor = %v, want flux at 1", d)
	}
}

// TestUnreadableCheckpoint checks that a checkpoint that fails its size and
// hash check stops delivery to the webhook that needs it.
func TestUnreadableCheckpoint(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.sweep(b)
	e.push(create("refs/heads/a", oidA))
	e.fold(2)
	e.push(create("refs/heads/b", oidA))
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	key := snap.Manifest.GetCheckpoint().GetKey()
	o, err := e.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.s.Put(t.Context(), key, bytes.NewReader([]byte("junk")), 4, objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}

	e.sweep(b)
	if n := r.callCount(); n != 0 {
		t.Fatalf("%d events sent without the checkpoint, want none", n)
	}
	if d := e.delivered(); d["flux"] != 1 {
		t.Fatalf("cursor = %v, want flux at 1", d)
	}
}

// TestStartThroughCheckpoints checks that a new webhook's start search
// reads down the chain when every entry the manifest lists is young.
func TestStartThroughCheckpoints(t *testing.T) {
	e := newEnv(t)
	e.clock.add(-2 * startAge)
	e.push(create("refs/heads/old", oidA))
	e.fold(2)
	e.clock.add(2*startAge - time.Minute)
	e.push(create("refs/heads/new", oidB))
	e.fold(1)
	e.push(create("refs/heads/newer", oidB))
	e.clock.add(time.Minute)

	r := newReceiver(t, "s")
	e.sweep(e.bridge(r.webhook("flux", "acme/app")))
	if got := r.got(); len(got) != 2 || got[0].push.Ref != "refs/heads/new" || got[1].push.Ref != "refs/heads/newer" {
		t.Fatalf("events = %+v, want only the pushes younger than an hour", got)
	}
}

// TestStartUnreadableCheckpoint checks that a new webhook gets no start, and
// no events, when its start search needs a checkpoint it can't read.
func TestStartUnreadableCheckpoint(t *testing.T) {
	e := newEnv(t)
	e.fold(1)
	e.push(create("refs/heads/a", oidA))
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	key := snap.Manifest.GetCheckpoint().GetKey()
	o, err := e.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.s.Put(t.Context(), key, bytes.NewReader([]byte("junk")), 4, objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}

	r := newReceiver(t, "s")
	e.sweep(e.bridge(r.webhook("flux", "acme/app")))
	if n := r.callCount(); n != 0 {
		t.Fatalf("%d events sent, want none", n)
	}
	if _, _, err := readCursor(t.Context(), e.s, e.repoID); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("cursor read = %v, want no cursor", err)
	}
}

// TestCheckpointReadOnlyWhenNeeded checks that a webhook whose next entry is
// in the manifest gets it without the checkpoint chain.
func TestCheckpointReadOnlyWhenNeeded(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.push(create("refs/heads/a", oidA))
	e.sweep(b)
	e.fold(2)
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	key := snap.Manifest.GetCheckpoint().GetKey()
	o, err := e.s.Get(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()
	if _, err := e.s.Put(t.Context(), key, bytes.NewReader([]byte("junk")), 4, objectstore.IfMatch(o.Version)); err != nil {
		t.Fatal(err)
	}

	e.sweep(b)
	if _, ok := b.retries[retryKey{e.repoID, "flux"}]; ok {
		t.Fatal("a sweep with nothing to deliver read the checkpoint")
	}
	last := e.push(create("refs/heads/b", oidA))
	e.sweep(b)
	if got := r.got(); len(got) != 2 || got[1].push.Ref != "refs/heads/b" {
		t.Fatalf("events = %+v, want a then b", got)
	}
	if d := e.delivered(); d["flux"] != last {
		t.Fatalf("cursor = %v, want flux at %d", d, last)
	}
}

// TestManifestGap checks that a manifest missing an entry below its seq
// delivers nothing past the gap.
func TestManifestGap(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.sweep(b)
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	next.Seq++
	mb, err := manifest.Encode(e.repoID, next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}
	e.push(create("refs/heads/a", oidA))

	e.sweep(b)
	if n := r.callCount(); n != 0 {
		t.Fatalf("%d events sent past a gap, want none", n)
	}
}

// TestOverlappingCheckpoint checks that a checkpoint that repeats an entry
// the manifest lists delivers nothing.
func TestOverlappingCheckpoint(t *testing.T) {
	e := newEnv(t)
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("flux", "acme/app"))
	e.sweep(b)
	e.push(create("refs/heads/a", oidA))
	e.push(create("refs/heads/b", oidA))
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	next.Checkpoint = e.putCheckpoint(next.GetEntries(), nil)
	next.Entries = next.GetEntries()[2:]
	mb, err := manifest.Encode(e.repoID, next)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}

	e.sweep(b)
	if n := r.callCount(); n != 0 {
		t.Fatalf("%d events sent from an overlapping checkpoint, want none", n)
	}
}

// TestStartNewStopsWhenLeaseLost checks that losing the lease during the
// start search stops every webhook of the pass, not only the new ones.
func TestStartNewStopsWhenLeaseLost(t *testing.T) {
	e := newEnv(t)
	e.fold(1)
	e.push(create("refs/heads/a", oidA))
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := sortedEntries(e.repoID, snap.Manifest.GetEntries(), snap.Manifest.GetSeq())
	if err != nil {
		t.Fatal(err)
	}
	p := &pass{
		b: e.bridge(), repo: Repo{ID: e.repoID}, seq: snap.Manifest.GetSeq(),
		entries: entries, older: snap.Manifest.GetCheckpoint(),
		keep: func() bool { return false },
	}
	c := &margitv1.Cursor{Delivered: map[string]uint64{"old": 1}}
	if _, hooks, ok := p.startNew(t.Context(), c, []Webhook{{Name: "old"}, {Name: "new"}}); len(hooks) != 0 || ok {
		t.Fatalf("after a lost lease: hooks = %v, %v, want none and stop", hooks, ok)
	}
}

// TestStartShortChain checks that a new webhook gets no start when the
// entries it can reach don't go back to entry 1.
func TestStartShortChain(t *testing.T) {
	for _, cut := range []int{1, 2} {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			e := newEnv(t)
			e.push(create("refs/heads/a", oidA))
			snap, err := manifest.Read(t.Context(), e.s, e.repoID)
			if err != nil {
				t.Fatal(err)
			}
			next := proto.CloneOf(snap.Manifest)
			next.Entries = next.GetEntries()[cut:]
			mb, err := manifest.Encode(e.repoID, next)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.Put(t.Context(), manifest.Key(e.repoID), bytes.NewReader(mb), int64(len(mb)), objectstore.IfMatch(snap.Version)); err != nil {
				t.Fatal(err)
			}

			r := newReceiver(t, "s")
			e.sweep(e.bridge(r.webhook("flux", "acme/app")))
			if _, _, err := readCursor(t.Context(), e.s, e.repoID); !errors.Is(err, objectstore.ErrNotFound) {
				t.Fatalf("cursor read = %v, want no cursor", err)
			}
		})
	}
}

// TestExtendStopsWhenLeaseLost checks that the chain walk stops once the
// lease is gone.
func TestExtendStopsWhenLeaseLost(t *testing.T) {
	e := newEnv(t)
	e.fold(1)
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	p := &pass{b: e.bridge(), repo: Repo{ID: e.repoID}, older: snap.Manifest.GetCheckpoint(), keep: func() bool { return false }}
	if err := p.extend(t.Context(), 1); !errors.Is(err, errStopped) {
		t.Fatalf("extend = %v, want errStopped", err)
	}
}

func TestContiguous(t *testing.T) {
	refs := func(seqs ...uint64) []seqRef {
		out := make([]seqRef, 0, len(seqs))
		for _, n := range seqs {
			out = append(out, seqRef{seq: n})
		}
		return out
	}
	for _, tc := range []struct {
		entries []seqRef
		end     uint64
		ok      bool
	}{
		{nil, 3, true},
		{refs(2, 3), 3, true},
		{refs(1, 2, 3), 3, true},
		{refs(2, 3), 4, false},
		{refs(1, 3), 3, false},
		{refs(2, 2, 3), 3, false},
		{refs(0, 1, 2), 2, false},
		{refs(1, 2, 3), 2, false},
	} {
		if err := contiguous(tc.entries, tc.end); (err == nil) != tc.ok {
			t.Errorf("contiguous(%v, %d) = %v, want ok %v", tc.entries, tc.end, err, tc.ok)
		}
	}
}

// TestSweepStopsWhenStartSearchStops checks that a repository whose start
// search loses the lease tells the sweep to stop.
func TestSweepStopsWhenStartSearchStops(t *testing.T) {
	e := newEnv(t)
	e.fold(1)
	e.push(create("refs/heads/a", oidA))
	b := e.bridge()
	b.hold(t.Context())

	// The lease runs out while the start search reads the newest entry.
	b.cfg.Store = &hookStore{Store: e.s, onGet: func(key string) {
		if strings.Contains(key, "/wal/") {
			e.clock.add(lease.Validity)
		}
	}}
	if b.sweepRepo(t.Context(), target{org: "acme", repo: "app", hooks: []Webhook{{Name: "flux"}}}) {
		t.Fatal("the sweep went on after the start search lost the lease")
	}
}

// hookStore calls onGet before each Get.
type hookStore struct {
	*fake.Store
	onGet func(key string)
}

func (s *hookStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	s.onGet(key)
	return s.Store.Get(ctx, key, ifNoneMatch)
}

// gateStore counts manifest reads in flight. Once want of them are in flight
// at the same time it lets them all go, so a sweep with fewer workers than
// want waits for the timeout.
type gateStore struct {
	*fake.Store
	want int

	mu       sync.Mutex
	inFlight int
	peak     int
	open     chan struct{}
}

func (s *gateStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	if !strings.HasSuffix(key, "/manifest") {
		return s.Store.Get(ctx, key, ifNoneMatch)
	}
	s.mu.Lock()
	s.inFlight++
	s.peak = max(s.peak, s.inFlight)
	if s.inFlight >= s.want {
		select {
		case <-s.open:
		default:
			close(s.open)
		}
	}
	s.mu.Unlock()
	select {
	case <-s.open:
	case <-time.After(5 * time.Second):
	}
	s.mu.Lock()
	s.inFlight--
	s.mu.Unlock()
	return s.Store.Get(ctx, key, ifNoneMatch)
}

// TestSweepWorkers checks that a sweep reads as many repositories at once as
// it has workers, and one at a time with one worker.
func TestSweepWorkers(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			e := newEnv(t)
			for i := range 4 {
				e.addRepo("acme", fmt.Sprint("r", i))
			}
			r := newReceiver(t, "s")
			b := e.bridge(r.webhook("tekton", "acme/*"))
			b.cfg.Workers = workers
			s := &gateStore{Store: e.s, want: workers, open: make(chan struct{})}
			b.cfg.Store = s

			// No senders run, because their turns read manifests too.
			b.hold(t.Context())
			b.sweep(t.Context())
			if s.peak != workers {
				t.Fatalf("%d manifest reads at once with %d workers", s.peak, workers)
			}
		})
	}
}

// TestSweepWorkersKeepOrder checks that each webhook gets each repository's
// events in sequence order, and every cursor reaches the end, when workers
// deliver several repositories at once.
func TestSweepWorkersKeepOrder(t *testing.T) {
	e := newEnv(t)
	repos := map[string]string{"acme/app": e.repoID}
	for i := range 7 {
		name := fmt.Sprint("r", i)
		repos["acme/"+name] = e.addRepo("acme", name)
	}
	last := map[string]uint64{}
	for i := range 3 {
		for name, id := range repos {
			last[name] = e.pushTo(id, create(fmt.Sprint("refs/heads/b", i), oidA))
		}
	}
	r := newReceiver(t, "s")
	b := e.bridge(r.webhook("tekton", "acme/*"))
	b.cfg.Workers = 4
	e.sweep(b)

	got := map[string][]string{}
	for _, ev := range r.got() {
		name := ev.push.Repository.FullName
		got[name] = append(got[name], ev.push.Ref)
	}
	want := []string{"refs/heads/b0", "refs/heads/b1", "refs/heads/b2"}
	for name, id := range repos {
		if !slices.Equal(got[name], want) {
			t.Errorf("%s got %q, want %q", name, got[name], want)
		}
		c, _, err := readCursor(t.Context(), e.s, id)
		if err != nil || c.GetDelivered()["tekton"] != last[name] {
			t.Errorf("%s cursor = %v, %v, want %d", name, c.GetDelivered(), err, last[name])
		}
	}
}

// TestRestoreForgetsProgressInsideEntry checks that what a webhook accepted of
// an entry carries over to no other entry with its sequence number, which a
// manifest put back gives to the next push.
func TestRestoreForgetsProgressInsideEntry(t *testing.T) {
	e := newEnv(t)
	snap, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.add(2 * startAge)
	updates, _ := refs(e.repoID, 3)
	e.push(updates...)
	b := e.bridge(Webhook{Name: "w", Repos: []string{"acme/app"}})
	s := &sends{on: func(n int) error {
		if n == 2 {
			return errors.New("down")
		}
		return nil
	}}
	b.sendEvent = s.send
	e.sweep(b)
	if len(s.ids) != 2 || e.delivered()["w"] != 1 {
		t.Fatalf("%d events and cursor at %d, want 2 events of entry 2 and the cursor at 1", len(s.ids), e.delivered()["w"])
	}

	now, err := manifest.Read(t.Context(), e.s, e.repoID)
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Encode(e.repoID, snap.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Put(t.Context(), manifest.Key(e.repoID), bytes.NewReader(m), int64(len(m)), objectstore.IfMatch(now.Version)); err != nil {
		t.Fatal(err)
	}
	e.w = wal.NewWriter(e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), e.clock.now)
	want := make([]string, 0, 3)
	for i := range 3 {
		ref := fmt.Sprintf("refs/heads/c%03d", i)
		updates[i] = create(ref, oidB)
		want = append(want, EventID(e.repoID, 2, []byte(ref)))
	}
	e.push(updates...)

	s.ids, s.on = nil, nil
	e.clock.add(minBackoff)
	e.sweep(b)
	if !slices.Equal(s.ids, want) {
		t.Fatalf("events = %q, want every event of the new entry 2, %q", s.ids, want)
	}
}

// TestStartEdges checks that an entry exactly startAge old can be the start,
// and that the start search works when compaction left the manifest without
// entries.
func TestStartEdges(t *testing.T) {
	for _, folded := range []bool{false, true} {
		t.Run(fmt.Sprint("folded=", folded), func(t *testing.T) {
			e := newEnv(t)
			seq := e.push(create("refs/heads/old", oidA))
			if folded {
				e.fold(2)
			}
			e.clock.add(startAge)
			r := newReceiver(t, "s")
			e.sweep(e.bridge(r.webhook("flux", "acme/app")))
			if got := r.got(); len(got) != 0 {
				t.Fatalf("events = %+v, want none before the start", got)
			}
			if d := e.delivered()["flux"]; d != seq {
				t.Fatalf("start = %d, want %d", d, seq)
			}
		})
	}
}
