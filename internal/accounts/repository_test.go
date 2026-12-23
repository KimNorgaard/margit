package accounts_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	errDown   = fmt.Errorf("%w: down", accounts.ErrArchiveUnavailable)
	errRecord = errors.New("archive record differs")
)

// archive stores whole generations in a bucket of its own.
type archive struct {
	verifier interface {
		accounts.Verifier
		audit.Verifier
	}
	st   *fake.Store
	down bool
	// lossy makes Export report success without a write.
	lossy bool
}

func archiveKey(gen uint64) string { return fmt.Sprintf("accounts/%s/%s/%020d", id(1), id(2), gen) }

// record returns the length-prefixed intent of g, then its envelope.
func record(g accounts.Generation) ([]byte, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(g.Intent)
	return append(protowire.AppendBytes(nil, b), g.Envelope...), err
}

// recordEnvelope returns the envelope in record b and the directory it holds.
func recordEnvelope(b []byte) ([]byte, *margitv1.AccountDirectory, error) {
	_, n := protowire.ConsumeBytes(b)
	if n < 0 {
		return nil, nil, errRecord
	}
	se, d := &margitv1.SignedAccountDirectory{}, &margitv1.AccountDirectory{}
	if err := proto.Unmarshal(b[n:], se); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errRecord, err)
	}
	if err := proto.Unmarshal(se.GetDirectory(), d); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errRecord, err)
	}
	return b[n:], d, nil
}

// get returns the record of generation gen.
func (a *archive) get(ctx context.Context, gen uint64) ([]byte, error) {
	if a.down {
		return nil, errDown
	}
	o, err := a.st.Get(ctx, archiveKey(gen), "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", accounts.ErrArchiveUnavailable, err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", accounts.ErrArchiveUnavailable, err)
	}
	return b, nil
}

// walk follows the digests from g back to generation first, and returns that
// generation without its intent.
func (a *archive) walk(ctx context.Context, g accounts.Generation, first, startGeneration uint64) (accounts.Generation, error) {
	d, current := g.Directory, g.Envelope
	for d.GetGeneration() > first {
		gen := d.GetGeneration() - 1
		b, err := a.get(ctx, gen)
		if err != nil {
			return accounts.Generation{}, err
		}
		env, prev, err := recordEnvelope(b)
		if err != nil {
			return accounts.Generation{}, err
		}
		sum := sha512.Sum384(env)
		if !bytes.Equal(sum[:], d.GetPreviousSha384()) || prev.GetGeneration() != gen {
			return accounts.Generation{}, errRecord
		}
		pc, nc := config(prev), config(d)
		pc.StartGeneration, nc.StartGeneration = startGeneration, startGeneration
		if _, err := accounts.VerifySuccessor(ctx, a.verifier, accounts.Signed{Config: pc, Envelope: env}, accounts.Signed{Config: nc, Envelope: current}); err != nil {
			return accounts.Generation{}, fmt.Errorf("%w: %w", errRecord, err)
		}
		d, current = prev, env
	}
	return accounts.Generation{Directory: d, Envelope: current}, nil
}

func (a *archive) CheckHistory(ctx context.Context, g accounts.Generation, startGeneration uint64) error {
	first, err := a.walk(ctx, g, startGeneration, startGeneration)
	if err != nil {
		return err
	}
	if m := first.Directory.GetMutation(); m != initialize && m != recovery {
		return errRecord
	}
	return nil
}

func (a *archive) CheckGap(ctx context.Context, from, g accounts.Generation, startGeneration uint64) error {
	if err := a.Preflight(ctx, from, g.Directory); err != nil {
		return err
	}
	first, err := a.walk(ctx, g, from.Directory.GetGeneration(), startGeneration)
	if err != nil {
		return err
	}
	if !bytes.Equal(first.Envelope, from.Envelope) {
		return errRecord
	}
	return nil
}

func (a *archive) Preflight(ctx context.Context, g accounts.Generation, _ *margitv1.AccountDirectory) error {
	if err := a.Confirm(ctx, g); err != nil {
		return err
	}
	d, err := accounts.Decode(ctx, a.verifier, config(g.Directory), g.Envelope)
	if err != nil {
		return fmt.Errorf("%w: %w", errRecord, err)
	}
	event := g.Intent.GetEvent()
	if err := a.verifier.Verify(ctx, signing.ScopeAudit, audit.Message(event), g.Intent.GetSignatures()); err != nil {
		return fmt.Errorf("%w: %w", errRecord, err)
	}
	e := &margitv1.AuditEvent{}
	if err := proto.Unmarshal(event, e); err != nil {
		return fmt.Errorf("%w: %w", errRecord, err)
	}
	if err := accounts.MatchIntent(e, d); err != nil {
		return fmt.Errorf("%w: %w", errRecord, err)
	}
	return nil
}

func (a *archive) Export(ctx context.Context, g accounts.Generation) error {
	if a.down {
		return errDown
	}
	if a.lossy {
		return nil
	}
	b, err := record(g)
	if err != nil {
		return err
	}
	_, err = a.st.Put(ctx, archiveKey(g.Directory.GetGeneration()), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly())
	if errors.Is(err, objectstore.ErrPreconditionFailed) {
		return a.Confirm(ctx, g)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", accounts.ErrArchiveUnavailable, err)
	}
	return nil
}

func (a *archive) Confirm(ctx context.Context, g accounts.Generation) error {
	want, err := record(g)
	if err != nil {
		return err
	}
	got, err := a.get(ctx, g.Directory.GetGeneration())
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return errRecord
	}
	return nil
}

// bucket is a live bucket, its archive and the options of the pods that share
// them.
type bucket struct {
	st   *fake.Store
	arch *archive
	opts accounts.Options
}

func newBucket(t *testing.T) *bucket {
	t.Helper()
	b := &bucket{st: fake.New(now), arch: &archive{st: fake.New(now)}}
	b.opts = accounts.Options{
		Store:    b.st,
		Signer:   signingtest.Signer(),
		Verifier: signingtest.Verifier(t, fake.New(now)),
		Archive:  b.arch,
		Config:   config(directory(initialize)),
		Now:      now,
	}
	b.arch.verifier = b.opts.Verifier
	return b
}

// pod returns a repository with nothing cached.
func (b *bucket) pod(t *testing.T) *accounts.Repository {
	t.Helper()
	r, err := accounts.New(b.opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// initialized returns a pod that initialized b, and the first generation.
func (b *bucket) initialized(t *testing.T) (*accounts.Repository, accounts.Snapshot) {
	t.Helper()
	r := b.pod(t)
	s, err := r.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	return r, s
}

// read returns the object at key, or nil if it is missing.
func read(t *testing.T, st *fake.Store, key string) []byte {
	t.Helper()
	o, err := st.Get(t.Context(), key, "")
	if errors.Is(err, objectstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// overwrite puts b at key, whatever is there.
func overwrite(t *testing.T, st *fake.Store, key string, b []byte) {
	t.Helper()
	cond := objectstore.CreateOnly()
	if o, err := st.Get(t.Context(), key, ""); err == nil {
		cond = objectstore.IfMatch(o.Version)
	}
	if _, err := st.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), cond); err != nil {
		t.Fatal(err)
	}
}

func events(t *testing.T, st *fake.Store) int {
	t.Helper()
	n := 0
	for _, err := range st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

func load(t *testing.T, r *accounts.Repository) *margitv1.AccountDirectory {
	t.Helper()
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return s.Directory()
}

func bindTo(sub string) accounts.Change { return accounts.Change{Mutation: bind, Subject: sub} }

func subjects(d *margitv1.AccountDirectory) string {
	out := ""
	for _, b := range d.GetBindings() {
		out += b.GetSubject() + " "
	}
	return out
}

func TestNew(t *testing.T) {
	b := newBucket(t)
	noArchive, badConfig := b.opts, b.opts
	noArchive.Archive = nil
	badConfig.Config.Epoch = ""
	for name, o := range map[string]accounts.Options{"no archive": noArchive, "bad config": badConfig} {
		if _, err := accounts.New(o); !errors.Is(err, accounts.ErrConfig) {
			t.Errorf("%s: got %v, want ErrConfig", name, err)
		}
	}
}

// Reading or replacing never creates a directory.
func TestMissing(t *testing.T) {
	b := newBucket(t)
	r := b.pod(t)
	if _, err := r.Load(t.Context()); !errors.Is(err, accounts.ErrMissing) {
		t.Errorf("Load: got %v, want ErrMissing", err)
	}
	if _, err := r.Replace(t.Context(), operator, accounts.Snapshot{}, bindTo("alice")); !errors.Is(err, accounts.ErrCorrupt) {
		t.Errorf("Replace of a zero snapshot: got %v, want ErrCorrupt", err)
	}
	if read(t, b.st, accounts.Key) != nil {
		t.Error("created a directory")
	}
	checkNoEvents(t, "missing directory", b.st)
}

func TestInitialize(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	d := s.Directory()
	if d.GetGeneration() != 1 || len(d.GetBindings()) != 0 {
		t.Errorf("got %v", d)
	}
	_, e, err := audit.Read(t.Context(), b.st, b.opts.Verifier, audit.Prefix+d.GetEventId())
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.MatchIntent(e, d); err != nil {
		t.Error(err)
	}
	if read(t, b.arch.st, archiveKey(1)) == nil {
		t.Error("generation 1 isn't in the archive")
	}

	live := read(t, b.st, accounts.Key)
	if _, err := r.Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrConflict) {
		t.Errorf("second Initialize: got %v, want ErrConflict", err)
	}
	if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != 1 {
		t.Error("the second Initialize wrote something")
	}
}

// Initialize can't start at the generation of a recovery.
func TestInitializeLaterGeneration(t *testing.T) {
	b := newBucket(t)
	b.opts.Config.StartGeneration = 2
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrMismatch) {
		t.Errorf("got %v, want ErrMismatch", err)
	}
	checkNoEvents(t, "later generation", b.st)
}

func TestReplace(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	clients := &margitv1.AccountClients{Browser: "web2", Cli: "cli"}
	for i, ch := range []accounts.Change{
		bindTo("bob"), bindTo("alice"), {Mutation: resign}, bindTo("carol"), {Mutation: setClients, Clients: clients},
	} {
		var err error
		s, err = r.Replace(t.Context(), operator, s, ch)
		if err != nil {
			t.Fatalf("%s: %v", ch.Mutation, err)
		}
		gen := uint64(i) + 2
		if got := s.Directory().GetGeneration(); got != gen {
			t.Errorf("%s: generation %d, want %d", ch.Mutation, got, gen)
		}
		if read(t, b.arch.st, archiveKey(gen)) == nil {
			t.Errorf("generation %d isn't in the archive", gen)
		}
	}
	if got := subjects(s.Directory()); got != "alice bob carol " {
		t.Errorf("subjects %q", got)
	}

	// The old configuration no longer names the directory.
	if _, err := r.Load(t.Context()); !errors.Is(err, accounts.ErrMismatch) {
		t.Errorf("old clients: got %v, want ErrMismatch", err)
	}
	b.opts.Config = config(s.Directory())
	if got := load(t, b.pod(t)); !proto.Equal(got, s.Directory()) {
		t.Errorf("another pod got %v, want %v", got, s.Directory())
	}
}

// An invalid change leaves no audit event.
func TestReplaceRejects(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	s, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
	if err != nil {
		t.Fatal(err)
	}
	live, before := read(t, b.st, accounts.Key), events(t, b.st)
	account := s.Directory().GetBindings()[0].GetAccountId()
	for name, tt := range map[string]struct {
		actor wal.Actor
		ch    accounts.Change
	}{
		"bound subject":       {operator, bindTo("alice")},
		"no subject":          {operator, bindTo("")},
		"long subject":        {operator, bindTo(string(bytes.Repeat([]byte("a"), accounts.MaxSubjectSize+1)))},
		"subject not UTF-8":   {operator, bindTo("\xff")},
		"resign with subject": {operator, accounts.Change{Mutation: resign, Subject: "bob"}},
		"resign with clients": {operator, accounts.Change{Mutation: resign, Clients: &margitv1.AccountClients{}}},
		"no clients":          {operator, accounts.Change{Mutation: setClients}},
		"no mutation":         {operator, accounts.Change{}},
		"initialize":          {operator, accounts.Change{Mutation: initialize}},
		"recover":             {operator, accounts.Change{Mutation: recovery}},
		"suspend":             {operator, accounts.Change{Mutation: suspend, AccountID: account}},
		"reactivate":          {operator, accounts.Change{Mutation: reactivate, AccountID: account, Suspension: id(50)}},
		"no actor":            {wal.Actor{}, bindTo("bob")},
	} {
		if _, err := r.Replace(t.Context(), tt.actor, s, tt.ch); !errors.Is(err, accounts.ErrIntent) {
			t.Errorf("%s: got %v, want ErrIntent", name, err)
		}
	}
	if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
		t.Error("a rejected change wrote something")
	}
}

// newFullBucket returns a bucket whose live directory has no room for another
// binding. Its one audit event is the intent of that directory.
func newFullBucket(t *testing.T) *bucket {
	t.Helper()
	b := newBucket(t)
	d := directory(recovery)
	d.Bindings = fullBindings(t)
	b.opts.Config = config(d)
	event, err := accounts.WriteIntent(t.Context(), audit.NewWriter(b.st, signingtest.Signer(), now), operator, intent(recovery))
	if err != nil {
		t.Fatal(err)
	}
	d.EventId = event
	env, err := accounts.Encode(signingtest.Signer(), b.opts.Config, d)
	if err != nil {
		t.Fatal(err)
	}
	overwrite(t, b.st, accounts.Key, env)
	return b
}

// A full directory refuses a bind without an event and still takes a re-sign.
func TestReplaceFull(t *testing.T) {
	b := newFullBucket(t)
	r := b.pod(t)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, accounts.ErrFull) {
		t.Errorf("bind: got %v, want ErrFull", err)
	}
	if n := events(t, b.st); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
	if _, err := r.Replace(t.Context(), operator, s, accounts.Change{Mutation: resign}); err != nil {
		t.Errorf("resign: %v", err)
	}
}

// Without its audit event, a write isn't sent.
func TestAuditFails(t *testing.T) {
	boom := errors.New("boom")
	failAudit := fake.Rule{Op: fake.OpPut, Key: "audit/*", Fault: fake.Fail(boom)}

	b := newBucket(t)
	b.st.Add(failAudit)
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, boom) {
		t.Errorf("Initialize: got %v, want boom", err)
	}
	if read(t, b.st, accounts.Key) != nil {
		t.Error("initialized without an event")
	}

	b = newBucket(t)
	r, s := b.initialized(t)
	live := read(t, b.st, accounts.Key)
	b.st.Add(failAudit)
	if _, err := r.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, boom) {
		t.Errorf("Replace: got %v, want boom", err)
	}
	if !bytes.Equal(read(t, b.st, accounts.Key), live) {
		t.Error("replaced without an event")
	}
}

// A signer that no pod trusts must not replace a readable directory.
func TestUntrustedSigner(t *testing.T) {
	b := newBucket(t)
	trusted := b.opts.Signer
	b.opts.Signer = signingtest.NewSigner(t)
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("Initialize: got %v, want ErrSignature", err)
	}
	if read(t, b.st, accounts.Key) != nil {
		t.Error("published an untrusted directory")
	}

	untrusted := b.pod(t)
	b.opts.Signer = trusted
	r, s := b.initialized(t)
	if _, err := untrusted.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, signing.ErrSignature) {
		t.Errorf("Replace: got %v, want ErrSignature", err)
	}
	if got := load(t, r).GetGeneration(); got != 1 {
		t.Errorf("generation %d, want 1", got)
	}
}

// A write that landed is recognized when its reply is lost.
func TestLostReply(t *testing.T) {
	b := newBucket(t)
	b.st.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Fault: fake.DropResponse()})
	r, s := b.initialized(t)
	for _, sub := range []string{"alice", "bob"} {
		var err error
		s, err = r.Replace(t.Context(), operator, s, bindTo(sub))
		if err != nil {
			t.Fatalf("%s: %v", sub, err)
		}
	}
	if got := subjects(load(t, b.pod(t))); got != "alice bob " {
		t.Errorf("subjects %q", got)
	}
}

func TestUnknownOutcome(t *testing.T) {
	lost := fake.Fail(objectstore.ErrUnknownOutcome)

	// The write doesn't land, and isn't sent again.
	b := newBucket(t)
	b.st.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: lost})
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Errorf("Initialize: got %v, want ErrUnknownOutcome", err)
	}
	if read(t, b.st, accounts.Key) != nil {
		t.Error("Initialize sent the write again")
	}

	r, s := b.initialized(t)
	b.st.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: lost})
	if _, err := r.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Errorf("Replace: got %v, want ErrUnknownOutcome", err)
	}
	if got := load(t, r).GetGeneration(); got != 1 {
		t.Errorf("generation %d, want 1", got)
	}

	// The write lands, and neither its reply nor the reread arrives.
	boom := errors.New("boom")
	b.st.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Times: 1, Fault: fake.DropResponse()})
	b.st.Add(fake.Rule{Op: fake.OpGet, Key: accounts.Key, Times: 1, Fault: fake.Fail(boom)})
	_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
	if !errors.Is(err, accounts.ErrUnknownOutcome) || !errors.Is(err, boom) {
		t.Errorf("failed reread: got %v, want ErrUnknownOutcome and boom", err)
	}
	if read(t, b.arch.st, archiveKey(2)) != nil {
		t.Error("exported an unconfirmed write")
	}
	if got := subjects(load(t, r)); got != "alice " {
		t.Errorf("subjects %q", got)
	}
	if read(t, b.arch.st, archiveKey(2)) == nil {
		t.Error("Load didn't export generation 2")
	}
}

// A store that refuses a write without sending it leaves nothing unknown.
func TestWriteNotSent(t *testing.T) {
	boom := errors.New("boom")
	b := newBucket(t)
	b.st.Add(fake.Rule{Op: fake.OpPut, Key: accounts.Key, Fault: fake.Fail(boom)})
	_, err := b.pod(t).Initialize(t.Context(), operator)
	if !errors.Is(err, boom) || errors.Is(err, accounts.ErrUnknownOutcome) {
		t.Errorf("got %v, want boom with a known outcome", err)
	}
}

// Pods race to bind one subject from the same snapshot.
func TestCompetingBinds(t *testing.T) {
	const pods = 4
	b := newBucket(t)
	_, s := b.initialized(t)
	var (
		wg   sync.WaitGroup
		rs   [pods]*accounts.Repository
		won  [pods]accounts.Snapshot
		errs [pods]error
	)
	for i := range pods {
		rs[i] = b.pod(t)
		wg.Go(func() { won[i], errs[i] = rs[i].Replace(t.Context(), operator, s, bindTo("alice")) })
	}
	wg.Wait()

	live := load(t, b.pod(t))
	wins := 0
	for i, err := range errs {
		switch {
		case err == nil:
			wins++
			if !proto.Equal(won[i].Directory(), live) {
				t.Errorf("pod %d won with %v, live is %v", i, won[i].Directory(), live)
			}
		case !errors.Is(err, accounts.ErrConflict):
			t.Errorf("pod %d: got %v, want ErrConflict", i, err)
		}
		if got := load(t, rs[i]); !proto.Equal(got, live) {
			t.Errorf("pod %d loads %v, want %v", i, got, live)
		}
	}
	if wins != 1 || live.GetGeneration() != 2 || subjects(live) != "alice " {
		t.Errorf("%d wins, live is %v", wins, live)
	}

	// Each loser left an intent, and nothing in the archive.
	if n := events(t, b.st); n != pods+1 {
		t.Errorf("%d events, want %d", n, pods+1)
	}
	if !bytes.HasSuffix(read(t, b.arch.st, archiveKey(2)), read(t, b.st, accounts.Key)) {
		t.Error("the archive doesn't hold the winner")
	}

	// A loser with another subject starts again from the winner.
	fresh, err := rs[0].Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rs[0].Replace(t.Context(), operator, fresh, bindTo("bob")); err != nil {
		t.Error(err)
	}
}

func TestCompetingInitialize(t *testing.T) {
	b := newBucket(t)
	first := b.pod(t)
	b.opts.Store = &interrupted{Store: b.st, before: func() {
		if _, err := first.Initialize(t.Context(), operator); err != nil {
			t.Errorf("first: %v", err)
		}
	}}
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrConflict) {
		t.Errorf("got %v, want ErrConflict", err)
	}
	if got := load(t, first).GetGeneration(); got != 1 {
		t.Errorf("generation %d, want 1", got)
	}
}

// interrupted runs before and after around each write of the directory. With
// after set, it also loses the reply.
type interrupted struct {
	*fake.Store
	before, after func()
}

func (s *interrupted) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if key == accounts.Key && s.before != nil {
		s.before()
	}
	v, err := s.Store.Put(ctx, key, body, size, cond)
	if key == accounts.Key && s.after != nil {
		s.after()
		return "", objectstore.ErrUnknownOutcome
	}
	return v, err
}

// A write whose reply is lost can be replaced before its reread. The binding is
// then found in the later generation.
func TestLostReplySuperseded(t *testing.T) {
	b := newBucket(t)
	other, s := b.initialized(t)
	b.opts.Store = &interrupted{Store: b.st, after: func() {
		cur, err := other.Load(t.Context())
		if err != nil {
			t.Errorf("other: %v", err)
			return
		}
		if _, err := other.Replace(t.Context(), operator, cur, bindTo("bob")); err != nil {
			t.Errorf("other: %v", err)
		}
	}}
	r := b.pod(t)
	if _, err := r.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, accounts.ErrConflict) {
		t.Errorf("got %v, want ErrConflict", err)
	}
	if d := load(t, r); d.GetGeneration() != 3 || subjects(d) != "alice bob " {
		t.Errorf("got %v", d)
	}
}

// Objects that don't verify are refused by a read and by the reread of a
// refused write.
func TestUnverified(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	tampered := read(t, b.st, accounts.Key)
	tampered = append(bytes.Clone(tampered[:len(tampered)-1]), tampered[len(tampered)-1]^1)
	for name, tt := range map[string]struct {
		object []byte
		want   error
	}{
		"tampered":     {tampered, signing.ErrSignature},
		"over MaxSize": {make([]byte, accounts.MaxSize+1), accounts.ErrCorrupt},
	} {
		overwrite(t, b.st, accounts.Key, tt.object)
		if _, err := r.Load(t.Context()); !errors.Is(err, tt.want) {
			t.Errorf("%s: Load: got %v, want %v", name, err, tt.want)
		}
		_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
		if !errors.Is(err, accounts.ErrUnknownOutcome) || !errors.Is(err, tt.want) {
			t.Errorf("%s: Replace: got %v, want ErrUnknownOutcome and %v", name, err, tt.want)
		}
		if !bytes.Equal(read(t, b.st, accounts.Key), tt.object) {
			t.Errorf("%s: Replace changed the object", name)
		}
	}
}

func TestArchiveOutage(t *testing.T) {
	b := newBucket(t)
	b.arch.down = true
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrArchive) {
		t.Errorf("Initialize: got %v, want ErrArchive", err)
	}
	if _, err := b.pod(t).Load(t.Context()); !errors.Is(err, accounts.ErrArchive) {
		t.Errorf("Load: got %v, want ErrArchive", err)
	}

	// Any pod finishes the export.
	b.arch.down = false
	warm := b.pod(t)
	s, err := warm.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// A pod that confirmed the generation still reads it, but writes nothing.
	b.arch.down = true
	load(t, warm)
	before := events(t, b.st)
	if _, err := warm.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, accounts.ErrArchive) || !errors.Is(err, accounts.ErrArchiveUnavailable) {
		t.Errorf("Replace: got %v, want ErrArchive and ErrArchiveUnavailable", err)
	}
	load(t, warm)
	if events(t, b.st) != before {
		t.Error("Replace wrote an event")
	}
	if _, err := b.pod(t).Load(t.Context()); !errors.Is(err, accounts.ErrArchive) {
		t.Errorf("cold pod: got %v, want ErrArchive", err)
	}
	b.arch.down = false
	if got := load(t, warm).GetGeneration(); got != 1 {
		t.Errorf("generation %d, want 1", got)
	}
}

// The archive fails after the preflight read, so the write lands unexported.
func TestArchiveFailsAfterWrite(t *testing.T) {
	b := newBucket(t)
	_, s := b.initialized(t)
	b.opts.Store = &interrupted{Store: b.st, before: func() { b.arch.down = true }}
	r := b.pod(t)
	if _, err := r.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, accounts.ErrArchive) {
		t.Errorf("Replace: got %v, want ErrArchive", err)
	}
	if _, err := r.Load(t.Context()); !errors.Is(err, accounts.ErrArchive) {
		t.Errorf("Load: got %v, want ErrArchive", err)
	}
	b.arch.down = false
	if got := subjects(load(t, r)); got != "alice " {
		t.Errorf("subjects %q", got)
	}
}

func TestArchiveRecord(t *testing.T) {
	// Export alone doesn't count as a confirmation.
	b := newBucket(t)
	b.arch.lossy = true
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrArchive) {
		t.Errorf("lossy export: got %v, want ErrArchive", err)
	}

	b = newBucket(t)
	r, s := b.initialized(t)
	overwrite(t, b.arch.st, archiveKey(1), []byte("other"))
	if _, err := r.Replace(t.Context(), operator, s, bindTo("alice")); !errors.Is(err, errRecord) {
		t.Errorf("changed record: got %v, want errRecord", err)
	}
	if _, err := b.pod(t).Load(t.Context()); !errors.Is(err, errRecord) {
		t.Errorf("changed record, cold pod: got %v, want errRecord", err)
	}
}

// damages are the ways to damage the record of generation 1, and the error each
// one causes.
var damages = map[string]struct {
	do   func(*testing.T, *bucket)
	want error
}{
	"changed": {func(t *testing.T, b *bucket) {
		t.Helper()
		overwrite(t, b.arch.st, archiveKey(1), []byte("other"))
	}, errRecord},
	"lost": {func(t *testing.T, b *bucket) {
		t.Helper()
		if err := b.arch.st.Delete(t.Context(), archiveKey(1)); err != nil {
			t.Fatal(err)
		}
	}, objectstore.ErrNotFound},
}

// checkRejected fails t unless err reports a damaged record.
func checkRejected(t *testing.T, name string, err, want error) {
	t.Helper()
	if !errors.Is(err, accounts.ErrArchive) || !errors.Is(err, want) || errors.Is(err, accounts.ErrArchiveUnavailable) {
		t.Errorf("%s: got %v, want ErrArchive and %v", name, err, want)
	}
}

// A changed or lost record stops a pod that confirmed it earlier, for good.
func TestArchiveRejected(t *testing.T) {
	for name, tt := range damages {
		t.Run(name, func(t *testing.T) {
			b := newBucket(t)
			r, s := b.initialized(t)
			live, before := read(t, b.st, accounts.Key), events(t, b.st)
			original := read(t, b.arch.st, archiveKey(1))
			tt.do(t, b)
			damaged := read(t, b.arch.st, archiveKey(1))

			_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
			checkRejected(t, "Replace", err, tt.want)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load", err, tt.want)
			if !bytes.Equal(read(t, b.arch.st, archiveKey(1)), damaged) {
				t.Error("Load exported the record again")
			}

			// Neither an outage nor a repaired record ends the rejection.
			b.arch.down = true
			_, err = r.Load(t.Context())
			checkRejected(t, "Load in an outage", err, tt.want)
			b.arch.down = false
			overwrite(t, b.arch.st, archiveKey(1), original)
			_, err = r.Load(t.Context())
			checkRejected(t, "Load after repair", err, tt.want)
			_, err = r.Replace(t.Context(), operator, s, bindTo("alice"))
			checkRejected(t, "Replace after repair", err, tt.want)
			if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
				t.Error("a rejected pod wrote something")
			}
		})
	}
}

// hookedSigner runs before ahead of each signature.
type hookedSigner struct {
	accounts.Signer
	before func()
}

func (s *hookedSigner) Sign(msg []byte) ([]*margitv1.Signature, error) {
	if s.before != nil {
		s.before()
	}
	return s.Signer.Sign(msg)
}

// A rejection that another call finds after the preflight of a write stops that
// write.
func TestArchiveRejectedBeforeWrite(t *testing.T) {
	for name, at := range map[string]int{"audit event": 1, "directory": 2} {
		t.Run(name, func(t *testing.T) {
			b := newBucket(t)
			signer := &hookedSigner{Signer: b.opts.Signer}
			b.opts.Signer = signer
			r, s := b.initialized(t)
			live := read(t, b.st, accounts.Key)

			signatures := 0
			signer.before = func() {
				signatures++
				if signatures != at {
					return
				}
				overwrite(t, b.arch.st, archiveKey(1), []byte("other"))

				// This call fails in its preflight, so it signs nothing.
				_, err := r.Replace(t.Context(), operator, s, bindTo("bob"))
				checkRejected(t, "concurrent Replace", err, errRecord)
			}
			_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
			checkRejected(t, "Replace", err, errRecord)
			if signatures != 2 {
				t.Errorf("%d signatures, want 2", signatures)
			}
			if !bytes.Equal(read(t, b.st, accounts.Key), live) {
				t.Error("wrote the directory after the rejection")
			}
		})
	}
}

// grow binds three subjects after generation 1, and returns generation 4.
func grow(t *testing.T, r *accounts.Repository, s accounts.Snapshot) accounts.Snapshot {
	t.Helper()
	for _, sub := range []string{"alice", "bob", "carol"} {
		var err error
		s, err = r.Replace(t.Context(), operator, s, bindTo(sub))
		if err != nil {
			t.Fatalf("%s: %v", sub, err)
		}
	}
	return s
}

func deleteRecord(t *testing.T, b *bucket, gen uint64) {
	t.Helper()
	if err := b.arch.st.Delete(t.Context(), archiveKey(gen)); err != nil {
		t.Fatal(err)
	}
}

// Without a contiguous history from the pinned start, a pod neither exports nor
// uses nor replaces a generation.
func TestArchiveHistory(t *testing.T) {
	for name, tt := range map[string]struct {
		do   func(*testing.T, *bucket)
		want error
	}{
		"empty archive": {func(_ *testing.T, b *bucket) { b.arch.st = fake.New(now) }, objectstore.ErrNotFound},
		"wrong archive": {func(t *testing.T, b *bucket) {
			t.Helper()
			other := newBucket(t)
			r, s := other.initialized(t)
			grow(t, r, s)
			b.arch.st = other.arch.st

			// The live generation has no record that would conflict.
			deleteRecord(t, b, 4)
		}, errRecord},
		"missing middle": {func(t *testing.T, b *bucket) {
			t.Helper()
			deleteRecord(t, b, 2)
		}, objectstore.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBucket(t)
			r, s := b.initialized(t)
			behind := b.pod(t)
			load(t, behind)
			s = grow(t, r, s)
			tt.do(t, b)
			live, before := read(t, b.st, accounts.Key), events(t, b.st)
			archived := read(t, b.arch.st, archiveKey(4))

			_, err := b.pod(t).Load(t.Context())
			checkRejected(t, "cold Load", err, tt.want)
			_, err = behind.Load(t.Context())
			checkRejected(t, "Load after a gap", err, tt.want)
			if !bytes.Equal(read(t, b.arch.st, archiveKey(4)), archived) {
				t.Error("exported a generation without its history")
			}

			// The snapshot comes from the pod that wrote it.
			_, err = b.pod(t).Replace(t.Context(), operator, s, bindTo("dave"))
			if !errors.Is(err, accounts.ErrArchive) || errors.Is(err, accounts.ErrArchiveUnavailable) {
				t.Errorf("cold Replace: got %v, want a rejection", err)
			}
			if !bytes.Equal(read(t, b.st, accounts.Key), live) || events(t, b.st) != before {
				t.Error("a rejected pod wrote something")
			}
		})
	}
}

// A cold pod exports a live generation whose history is complete.
func TestArchiveHistoryComplete(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	grow(t, r, s)
	want := read(t, b.arch.st, archiveKey(4))
	deleteRecord(t, b, 4)
	if got := load(t, b.pod(t)).GetGeneration(); got != 4 {
		t.Errorf("generation %d, want 4", got)
	}
	if !bytes.Equal(read(t, b.arch.st, archiveKey(4)), want) {
		t.Error("the export differs from the first one")
	}
}

// heldArchive holds the reply of its first Confirm until release is closed.
type heldArchive struct {
	*archive
	held             atomic.Bool
	reached, release chan struct{}
}

func (a *heldArchive) Confirm(ctx context.Context, g accounts.Generation) error {
	err := a.archive.Confirm(ctx, g)
	if a.held.CompareAndSwap(false, true) {
		close(a.reached)
		<-a.release
	}
	return err
}

// heldLoad starts a Load on a new pod and returns once the archive has confirmed
// the generation, but before the pod knows. finish completes the Load.
func (b *bucket) heldLoad(t *testing.T) (r *accounts.Repository, finish func() error) {
	t.Helper()
	a := &heldArchive{archive: b.arch, reached: make(chan struct{}), release: make(chan struct{})}
	b.opts.Archive = a
	r = b.pod(t)
	done := make(chan error, 1)
	go func(r *accounts.Repository) {
		_, err := r.Load(t.Context())
		done <- err
	}(r)
	select {
	case <-a.reached:
	case err := <-done:
		t.Fatalf("Load ended before its confirmation: %v", err)
	}
	return r, func() error {
		close(a.release)
		return <-done
	}
}

// A confirmation read before the damage and delivered after the rejection
// doesn't make the generation usable.
func TestArchiveRejectedDuringLoad(t *testing.T) {
	for name, tt := range damages {
		t.Run(name, func(t *testing.T) {
			b := newBucket(t)
			_, s := b.initialized(t)
			r, finish := b.heldLoad(t)
			tt.do(t, b)
			_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
			checkRejected(t, "Replace", err, tt.want)
			checkRejected(t, "delayed Load", finish(), tt.want)
			_, err = r.Load(t.Context())
			checkRejected(t, "later Load", err, tt.want)
		})
	}
}

// A delayed confirmation of an older generation doesn't replace a newer one, so
// the newer one stays readable in an outage.
func TestDelayedConfirmation(t *testing.T) {
	b := newBucket(t)
	other, s := b.initialized(t)
	r, finish := b.heldLoad(t)
	if _, err := other.Replace(t.Context(), operator, s, bindTo("alice")); err != nil {
		t.Fatal(err)
	}
	if got := load(t, r).GetGeneration(); got != 2 {
		t.Errorf("generation %d, want 2", got)
	}
	if err := finish(); err != nil {
		t.Errorf("delayed Load: %v", err)
	}
	b.arch.down = true
	if got := load(t, r).GetGeneration(); got != 2 {
		t.Errorf("in an outage: generation %d, want 2", got)
	}
}

// replaceFirst puts another valid envelope of generation 1 in both buckets, and
// returns a function that puts the first one back.
func replaceFirst(t *testing.T, b *bucket, d *margitv1.AccountDirectory) (undo func()) {
	t.Helper()
	live, archived := read(t, b.st, accounts.Key), read(t, b.arch.st, archiveKey(1))

	// Signatures are randomized, so this envelope differs.
	env, err := accounts.Encode(b.opts.Signer, b.opts.Config, proto.CloneOf(d))
	if err != nil {
		t.Fatal(err)
	}
	overwrite(t, b.st, accounts.Key, env)
	overwrite(t, b.arch.st, archiveKey(1), append(bytes.TrimSuffix(bytes.Clone(archived), live), env...))
	return func() {
		overwrite(t, b.st, accounts.Key, live)
		overwrite(t, b.arch.st, archiveKey(1), archived)
	}
}

// Two confirmed envelopes of one generation contradict each other, even if both
// buckets agree on the second one. The pod that saw both stops for good.
func TestConfirmedGenerationReplaced(t *testing.T) {
	t.Run("cached", func(t *testing.T) {
		b := newBucket(t)
		r, s := b.initialized(t)
		undo := replaceFirst(t, b, s.Directory())
		_, err := r.Load(t.Context())
		checkRejected(t, "Load", err, accounts.ErrArchiveConflict)
		load(t, b.pod(t))
		undo()
		_, err = r.Load(t.Context())
		checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
	})
	t.Run("concurrent", func(t *testing.T) {
		b := newBucket(t)
		_, s := b.initialized(t)
		r, finish := b.heldLoad(t)
		replaceFirst(t, b, s.Directory())
		load(t, r)
		checkRejected(t, "delayed Load", finish(), accounts.ErrArchiveConflict)
		_, err := r.Load(t.Context())
		checkRejected(t, "later Load", err, accounts.ErrArchiveConflict)
	})

	// The archive outage would otherwise hide what the snapshot already shows.
	t.Run("snapshot in an outage", func(t *testing.T) {
		b := newBucket(t)
		r, s := b.initialized(t)
		undo := replaceFirst(t, b, s.Directory())
		other, err := b.pod(t).Load(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		b.arch.down = true
		_, err = r.Replace(t.Context(), operator, other, bindTo("alice"))
		checkRejected(t, "Replace", err, accounts.ErrArchiveConflict)
		b.arch.down = false
		undo()
		_, err = r.Load(t.Context())
		checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
	})

	// The reread after the refused write is the only read of the replacement.
	t.Run("before a write", func(t *testing.T) {
		b := newBucket(t)
		_, s := b.initialized(t)
		var undo func()
		b.opts.Store = &interrupted{Store: b.st, before: func() { undo = replaceFirst(t, b, s.Directory()) }}
		r := b.pod(t)
		load(t, r)
		_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
		if !errors.Is(err, accounts.ErrUnknownOutcome) || !errors.Is(err, accounts.ErrArchiveConflict) {
			t.Errorf("Replace: got %v, want ErrUnknownOutcome and ErrArchiveConflict", err)
		}
		undo()
		_, err = r.Load(t.Context())
		checkRejected(t, "Load after repair", err, accounts.ErrArchiveConflict)
	})
}

// A pod refuses a live directory older than one it confirmed, whichever
// operation confirmed it, and never writes on top of one.
func TestRollback(t *testing.T) {
	b := newBucket(t)
	writer, first := b.initialized(t)
	old := read(t, b.st, accounts.Key)
	last := grow(t, writer, first)
	newest := read(t, b.st, accounts.Key)

	// These pods confirm generation 4 with a write, a read and the preflight of a
	// write that conflicts.
	reader, preflight := b.pod(t), b.pod(t)
	load(t, reader)
	overwrite(t, b.st, accounts.Key, old)
	if _, err := preflight.Replace(t.Context(), operator, last, bindTo("dave")); err == nil {
		t.Error("replaced a generation that isn't live")
	}
	for name, r := range map[string]*accounts.Repository{"Replace": writer, "Load": reader, "preflight": preflight} {
		if _, err := r.Load(t.Context()); !errors.Is(err, accounts.ErrRollback) {
			t.Errorf("%s: Load: got %v, want ErrRollback", name, err)
		}

		// The restored bytes have the version of the first snapshot, so the CAS
		// itself would succeed.
		if _, err := r.Replace(t.Context(), operator, first, bindTo("dave")); !errors.Is(err, accounts.ErrConflict) {
			t.Errorf("%s: Replace: got %v, want ErrConflict", name, err)
		}
		got, err := r.GetOrBind(t.Context(), operator, issuer, "dave")
		checkRefused(t, name+": GetOrBind", got, err, accounts.ErrRollback)
	}
	if !bytes.Equal(read(t, b.st, accounts.Key), old) {
		t.Error("wrote on top of the old directory")
	}

	// A lost directory can't be initialized again either.
	if err := b.st.Delete(t.Context(), accounts.Key); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrConflict) {
		t.Errorf("Initialize: got %v, want ErrConflict", err)
	}

	overwrite(t, b.st, accounts.Key, newest)
	if got := load(t, reader).GetGeneration(); got != 4 {
		t.Errorf("restored: generation %d, want 4", got)
	}
}

// A hung read of the audit intent ends without a deadline from the caller.
func TestLoadHungIntent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBucket(t)
		b.initialized(t)
		b.st.Add(fake.Rule{Op: fake.OpGet, Key: "audit/*", Times: 1, Fault: fake.Delay(time.Hour)})
		r := b.pod(t)
		start := time.Now()
		_, err := r.Load(t.Context())
		if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took != 10*time.Second {
			t.Errorf("got %v after %v, want DeadlineExceeded after 10s", err, took)
		}
		load(t, r)
	})
}

// A generation without its audit event isn't exported or used.
func TestLoadWithoutIntent(t *testing.T) {
	b := newBucket(t)
	b.arch.down = true
	if _, err := b.pod(t).Initialize(t.Context(), operator); !errors.Is(err, accounts.ErrArchive) {
		t.Fatalf("got %v, want ErrArchive", err)
	}
	b.arch.down = false
	for o, err := range b.st.List(t.Context(), audit.Prefix, "") {
		if err != nil {
			t.Fatal(err)
		}
		if err := b.st.Delete(t.Context(), o.Key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.pod(t).Load(t.Context()); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
	if read(t, b.arch.st, archiveKey(1)) != nil {
		t.Error("exported a generation without its intent")
	}
}

func TestCanceled(t *testing.T) {
	b := newBucket(t)
	r, s := b.initialized(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Load(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Load: got %v, want Canceled", err)
	}
	if _, err := r.Replace(ctx, operator, s, bindTo("alice")); !errors.Is(err, context.Canceled) {
		t.Errorf("Replace: got %v, want Canceled", err)
	}
	if got := load(t, r).GetGeneration(); got != 1 {
		t.Errorf("generation %d, want 1", got)
	}
}

func TestWarmArchiveGap(t *testing.T) {
	b := newBucket(t)
	warm, s := b.initialized(t)
	other := b.pod(t)
	if _, err := other.Replace(t.Context(), operator, s, bindTo("alice")); err != nil {
		t.Fatal(err)
	}
	deleteRecord(t, b, 2)
	deleteRecord(t, b, 1)
	_, err := warm.Load(t.Context())
	checkRejected(t, "warm load", err, objectstore.ErrNotFound)
	if read(t, b.arch.st, archiveKey(2)) != nil {
		t.Error("exported without the predecessor")
	}
}

type auditReadHook struct {
	*fake.Store
	before func()
}

func (s *auditReadHook) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	if strings.HasPrefix(key, audit.Prefix) && s.before != nil {
		f := s.before
		s.before = nil
		f()
	}
	return s.Store.Get(ctx, key, version)
}

func TestRejectedBeforeExport(t *testing.T) {
	b := newBucket(t)
	_, s := b.initialized(t)
	store := &auditReadHook{Store: b.st}
	b.opts.Store = store
	r := b.pod(t)
	store.before = func() {
		deleteRecord(t, b, 1)
		_, err := r.Replace(t.Context(), operator, s, bindTo("alice"))
		checkRejected(t, "replace", err, objectstore.ErrNotFound)
	}
	_, err := r.Load(t.Context())
	checkRejected(t, "load", err, objectstore.ErrNotFound)
	if read(t, b.arch.st, archiveKey(1)) != nil {
		t.Error("recreated a record after rejection")
	}
}

func TestWarmArchiveRejectsLostBinding(t *testing.T) {
	b := newBucket(t)
	warm, s := b.initialized(t)
	bound, err := warm.Replace(t.Context(), operator, s, bindTo("alice"))
	if err != nil {
		t.Fatal(err)
	}
	next, err := b.pod(t).Replace(t.Context(), operator, bound, accounts.Change{Mutation: resign})
	if err != nil {
		t.Fatal(err)
	}
	// The signed intent for a re-sign names no binding. Removing a binding
	// leaves the intent and predecessor digest intact but invalidates replay.
	bad := proto.CloneOf(next.Directory())
	bad.Bindings = nil
	env, err := accounts.Encode(signingtest.Signer(), b.opts.Config, bad)
	if err != nil {
		t.Fatal(err)
	}
	overwrite(t, b.st, accounts.Key, env)
	deleteRecord(t, b, 3)
	_, err = warm.Load(t.Context())
	checkRejected(t, "load", err, accounts.ErrSuccessor)
	_, err = b.pod(t).Load(t.Context())
	checkRejected(t, "cold load", err, accounts.ErrSuccessor)
	if read(t, b.arch.st, archiveKey(3)) != nil {
		t.Error("exported a re-sign that dropped a binding")
	}
}
