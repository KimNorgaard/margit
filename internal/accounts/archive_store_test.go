package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var errArchiveDown = errors.New("archive down")

// archiveGeneration signs d and its intent with s.
func archiveGeneration(tb testing.TB, s accounts.Signer, d *margitv1.AccountDirectory) accounts.Generation {
	tb.Helper()
	encode := accounts.Encode
	if d.GetSchemaVersion() == accounts.SchemaVersion2 {
		encode = accounts.EncodeV2
	}
	env, err := encode(s, config(d), d)
	if err != nil {
		tb.Fatal(err)
	}
	in := &margitv1.AccountDirectoryIntent{
		DirectoryId: d.GetDirectoryId(),
		Epoch:       d.GetEpoch(),
		Generation:  d.GetGeneration(),
		WriterToken: d.GetWriterToken(),
		Mutation:    d.GetMutation(),
	}
	for _, b := range d.GetBindings() {
		if b.GetEventId() == d.GetEventId() {
			in.Issuer, in.Subject, in.AccountId = d.GetIssuer(), b.GetSubject(), b.GetAccountId()
		}
	}
	for _, st := range d.GetStates() {
		if st.GetEventId() == d.GetEventId() {
			in.AccountId = st.GetAccountId()
		}
	}
	return accounts.Generation{
		Directory: d, Envelope: env,
		Intent: signEvent(tb, s, &margitv1.AuditEvent{
			Id: d.GetEventId(), Actor: operator.Subject, ActorTokenId: operator.TokenID,
			Body: &margitv1.AuditEvent_AccountDirectoryIntent{AccountDirectoryIntent: in},
		}),
	}
}

func signEvent(tb testing.TB, s accounts.Signer, e *margitv1.AuditEvent) *margitv1.SignedAuditEvent {
	tb.Helper()
	event := marshal(tb, e)
	sigs, err := s.Sign(audit.Message(event))
	if err != nil {
		tb.Fatal(err)
	}
	return &margitv1.SignedAuditEvent{Event: event, Signatures: sigs}
}

// storedChain returns generations 1 to 5 of one epoch. old signs the first
// three, and cur the rest. Generation 3 changes the clients.
func storedChain(t *testing.T, old, cur accounts.Signer) []accounts.Generation {
	t.Helper()
	chain := make([]accounts.Generation, 1, 5)
	chain[0] = archiveGeneration(t, old, directory(initialize))
	for i, m := range []margitv1.AccountMutation{bind, setClients, resign, resign} {
		prev := chain[i]
		d := successor(prev.Directory, prev.Envelope, m)

		// The bind comes first, so its binding has the event ID that successor
		// sets.
		d.WriterToken = bytes.Repeat([]byte{byte(8 + i)}, 16)
		d.EventId = id(30 + i)
		s := old
		if d.GetGeneration() > 3 {
			s = cur
		}
		chain = append(chain, archiveGeneration(t, s, d))
	}
	return chain
}

func archiveRecord(t *testing.T, g accounts.Generation) []byte {
	t.Helper()
	b, err := accounts.EncodeRecord(g)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func archiveOptions(chain []accounts.Generation, st *fake.Store, v *signing.Verifier) accounts.ArchiveOptions {
	return accounts.ArchiveOptions{
		Store: st, Verifier: v, Config: config(chain[0].Directory),
		ClientChanges: []accounts.ClientChange{{Generation: 3, Clients: chain[2].Directory.GetClients()}},
	}
}

func newArchive(t *testing.T, o accounts.ArchiveOptions) *accounts.ArchiveStore {
	t.Helper()
	a, err := accounts.NewArchiveStore(o)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// filledArchive returns the options of an archive that holds every generation
// of the returned chain but the last, which is live.
func filledArchive(t *testing.T) (*fake.Store, []accounts.Generation, accounts.ArchiveOptions) {
	t.Helper()
	s := signingtest.Signer()
	chain := storedChain(t, s, s)
	st := fake.New(now)
	for _, g := range chain[:4] {
		setRecord(t, st, g.Directory.GetGeneration(), archiveRecord(t, g))
	}
	return st, chain, archiveOptions(chain, st, signingtest.Verifier(t, fake.New(now)))
}

// setRecord replaces the object of generation gen with b, or removes it if b is
// nil.
func setRecord(t *testing.T, st *fake.Store, gen uint64, b []byte) {
	t.Helper()
	if err := st.Delete(t.Context(), archiveKey(gen)); err != nil {
		t.Fatal(err)
	}
	if b == nil {
		return
	}
	if _, err := st.Put(t.Context(), archiveKey(gen), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
}

func getRecord(t *testing.T, st *fake.Store, gen uint64) []byte {
	t.Helper()
	o, err := st.Get(t.Context(), archiveKey(gen), "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(o.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// wantRefused checks for a definite refusal, and wantUnavailable for a
// transient failure.
func wantRefused(t *testing.T, name string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) || errors.Is(err, accounts.ErrArchiveUnavailable) {
		t.Errorf("%s: got %v, want a definite %v", name, err, want)
	}
}

func wantUnavailable(t *testing.T, name string, err, cause error) {
	t.Helper()
	if !errors.Is(err, accounts.ErrArchiveUnavailable) || !errors.Is(err, cause) {
		t.Errorf("%s: got %v, want ErrArchiveUnavailable wrapping %v", name, err, cause)
	}
}

func TestArchiveStore(t *testing.T) {
	s := signingtest.Signer()
	chain := storedChain(t, s, s)
	st := fake.New(now)
	a := newArchive(t, archiveOptions(chain, st, signingtest.Verifier(t, fake.New(now))))
	for _, g := range chain {
		gen := g.Directory.GetGeneration()

		// The record of g itself is still missing here.
		if err := a.CheckHistory(t.Context(), g, 1); err != nil {
			t.Errorf("generation %d: CheckHistory: %v", gen, err)
		}

		// The second export finds the same record.
		for range 2 {
			if err := a.Export(t.Context(), g); err != nil {
				t.Errorf("generation %d: Export: %v", gen, err)
			}
		}
		if err := a.Confirm(t.Context(), g); err != nil {
			t.Errorf("generation %d: Confirm: %v", gen, err)
		}
		if !bytes.Equal(getRecord(t, st, gen), archiveRecord(t, g)) {
			t.Errorf("generation %d: stored another record", gen)
		}
	}
}

func TestArchiveStoreExportLostReply(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	live := chain[4]
	for name, f := range map[string]fake.Fault{
		"reply lost":          fake.DropResponse(),
		"412 after the write": fake.FailAfter(objectstore.ErrPreconditionFailed),
	} {
		setRecord(t, st, 5, nil)
		st.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: f})
		if err := a.Export(t.Context(), live); err != nil {
			t.Errorf("%s: Export: %v", name, err)
		}
		if err := a.Confirm(t.Context(), live); err != nil {
			t.Errorf("%s: Confirm: %v", name, err)
		}
	}
}

func TestArchiveStoreConflict(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	live := chain[4]
	good := archiveRecord(t, live)

	// ECDSA signatures are randomized, so this is another valid envelope of the
	// same directory.
	other := archiveRecord(t, archiveGeneration(t, signingtest.Signer(), live.Directory))
	for name, b := range map[string][]byte{
		"other signatures": other,
		"empty":            {},
		"truncated":        good[:len(good)-1],
		"longer":           append(bytes.Clone(good), 0),
		"oversized":        make([]byte, accounts.MaxRecordSize+2),
	} {
		setRecord(t, st, 5, b)
		wantRefused(t, name+": Export", a.Export(t.Context(), live), accounts.ErrArchiveConflict)
		wantRefused(t, name+": Confirm", a.Confirm(t.Context(), live), accounts.ErrArchiveConflict)
		if !bytes.Equal(getRecord(t, st, 5), b) {
			t.Errorf("%s: Export overwrote the record", name)
		}
	}
}

// Every missing record is found, though the ones after it exist.
func TestArchiveStoreMissing(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	for _, g := range chain[:4] {
		gen := g.Directory.GetGeneration()
		setRecord(t, st, gen, nil)
		wantRefused(t, fmt.Sprintf("Confirm %d", gen), a.Confirm(t.Context(), g), objectstore.ErrNotFound)
		wantRefused(t, fmt.Sprintf("CheckHistory without %d", gen), a.CheckHistory(t.Context(), chain[4], 1), objectstore.ErrNotFound)
		setRecord(t, st, gen, archiveRecord(t, g))
	}
	if err := a.CheckHistory(t.Context(), chain[4], 1); err != nil {
		t.Errorf("restored history: %v", err)
	}
}

func TestArchiveStoreCheckHistoryRejects(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	records := make([][]byte, 0, 4)
	for _, g := range chain[:4] {
		records = append(records, archiveRecord(t, g))
	}

	// This generation 4 is a valid successor of generation 3, but the live
	// directory follows another one.
	fork := archiveRecord(t, archiveGeneration(t, signingtest.Signer(), chain[3].Directory))
	for name, tt := range map[string]struct {
		gen    uint64
		record []byte
		want   error
	}{
		"epoch starts with a delta":     {1, records[1], accounts.ErrRecord},
		"snapshot inside the epoch":     {2, records[0], accounts.ErrRecord},
		"record of a later generation":  {2, records[2], accounts.ErrSuccessor},
		"record of an older generation": {3, records[1], accounts.ErrSuccessor},
		"fork before the live one":      {4, fork, accounts.ErrSuccessor},
		"empty":                         {2, []byte{}, accounts.ErrRecord},
		"truncated":                     {3, records[2][:len(records[2])-1], accounts.ErrRecord},
		"oversized":                     {3, make([]byte, accounts.MaxRecordSize+2), accounts.ErrRecord},
	} {
		setRecord(t, st, tt.gen, tt.record)
		wantRefused(t, name, a.CheckHistory(t.Context(), chain[4], 1), tt.want)
		setRecord(t, st, tt.gen, records[tt.gen-1])
	}

	for i, good := range records {
		gen := uint64(i) + 1
		bad := bytes.Clone(good)
		bad[len(bad)/2] ^= 1
		setRecord(t, st, gen, bad)
		if err := a.CheckHistory(t.Context(), chain[4], 1); err == nil || errors.Is(err, accounts.ErrArchiveUnavailable) {
			t.Errorf("flipped bit in generation %d: got %v, want a definite error", gen, err)
		}
		setRecord(t, st, gen, good)
	}
}

func TestArchiveStorePin(t *testing.T) {
	_, chain, o := filledArchive(t)
	a := newArchive(t, o)
	wantRefused(t, "other start", a.CheckHistory(t.Context(), chain[4], 2), accounts.ErrConfig)

	other := directory(initialize)
	other.Epoch = id(90)
	g := archiveGeneration(t, signingtest.Signer(), other)
	wantRefused(t, "other epoch: CheckHistory", a.CheckHistory(t.Context(), g, 1), accounts.ErrMismatch)
	wantRefused(t, "other epoch: Export", a.Export(t.Context(), g), accounts.ErrMismatch)
	wantRefused(t, "other epoch: Confirm", a.Confirm(t.Context(), g), accounts.ErrMismatch)
	wantRefused(t, "no generation", a.CheckHistory(t.Context(), accounts.Generation{}, 1), accounts.ErrMismatch)

	// The parts of a generation must belong together.
	mixed := chain[4]
	mixed.Intent = chain[3].Intent
	wantRefused(t, "other intent", a.Export(t.Context(), mixed), accounts.ErrIntentMismatch)
}

func TestArchiveStoreClientChanges(t *testing.T) {
	_, chain, o := filledArchive(t)
	clients := chain[2].Directory.GetClients()
	for name, changes := range map[string][]accounts.ClientChange{
		"none":      nil,
		"too early": {{Generation: 2, Clients: clients}},
		"too late":  {{Generation: 4, Clients: clients}},
	} {
		o.ClientChanges = changes
		wantRefused(t, name, newArchive(t, o).CheckHistory(t.Context(), chain[4], 1), accounts.ErrMismatch)
	}
}

func TestNewArchiveStoreRejects(t *testing.T) {
	_, chain, good := filledArchive(t)
	clients := chain[2].Directory.GetClients()
	for name, change := range map[string]func(o *accounts.ArchiveOptions){
		"pin": func(o *accounts.ArchiveOptions) { o.Config.Epoch = "" },
		"change at start": func(o *accounts.ArchiveOptions) {
			o.ClientChanges = []accounts.ClientChange{{Generation: 1, Clients: clients}}
		},
		"no clients": func(o *accounts.ArchiveOptions) { o.ClientChanges = []accounts.ClientChange{{Generation: 3}} },
		"changes out of order": func(o *accounts.ArchiveOptions) {
			o.ClientChanges = []accounts.ClientChange{{Generation: 4, Clients: clients}, {Generation: 3, Clients: clients}}
		},
	} {
		o := good
		change(&o)
		if _, err := accounts.NewArchiveStore(o); !errors.Is(err, accounts.ErrConfig) {
			t.Errorf("%s: got %v, want ErrConfig", name, err)
		}
	}
}

// publishKeys adds the public keys of s to the key set in ks and returns their
// IDs.
func publishKeys(t *testing.T, ks *fake.Store, s *signing.Signer) []string {
	t.Helper()
	if _, err := signing.Publish(t.Context(), ks, s.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		out = append(out, signing.KeyID(k))
	}
	return out
}

// uncachedKey returns a second signer and a verifier that trusts it and
// signingtest.Signer. The verifier has cached only the keys of the latter, and its
// next read of the key set fails.
func uncachedKey(t *testing.T) (*signing.Verifier, *signing.Signer) {
	t.Helper()
	cur, other, ks := signingtest.Signer(), signingtest.NewSigner(t), fake.New(now)
	ids := slices.Concat(publishKeys(t, ks, cur), publishKeys(t, fake.New(now), other))
	v := signing.NewVerifier(ks, ids, nil)
	msg := []byte("cache the keys")
	sigs, err := cur.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.VerifyTrusted(t.Context(), msg, sigs); err != nil {
		t.Fatal(err)
	}
	publishKeys(t, ks, other)
	ks.Add(fake.Rule{Op: fake.OpGet, Times: 1, Fault: fake.Fail(errArchiveDown)})
	return v, other
}

// Only the trust given to the archive decides which old keys count.
func TestArchiveStoreRetiredKeys(t *testing.T) {
	old, cur := signingtest.NewSigner(t), signingtest.Signer()
	chain := storedChain(t, old, cur)
	st, ks := fake.New(now), fake.New(now)
	oldIDs, curIDs := publishKeys(t, ks, old), publishKeys(t, ks, cur)
	both := slices.Concat(oldIDs, curIDs)
	for _, g := range chain[:4] {
		setRecord(t, st, g.Directory.GetGeneration(), archiveRecord(t, g))
	}

	a := newArchive(t, archiveOptions(chain, st, signing.NewVerifier(ks, both, nil)))
	if err := a.CheckHistory(t.Context(), chain[4], 1); err != nil {
		t.Errorf("both signing pairs still trusted during rotation: %v", err)
	}
	a = newArchive(t, archiveOptions(chain, st, signing.NewVerifier(ks, curIDs, nil)))
	wantRefused(t, "retired key not trusted", a.CheckHistory(t.Context(), chain[4], 1), signing.ErrSignature)
	a = newArchive(t, archiveOptions(chain, st, signing.NewVerifier(ks, both, oldIDs)))
	wantRefused(t, "revoked key", a.CheckHistory(t.Context(), chain[4], 1), signing.ErrSignature)
}

func TestArchiveStoreOutage(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	live := chain[4]

	st.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(4), Times: 2, Fault: fake.Fail(errArchiveDown)})
	wantUnavailable(t, "Confirm", a.Confirm(t.Context(), chain[3]), errArchiveDown)
	wantUnavailable(t, "CheckHistory", a.CheckHistory(t.Context(), live, 1), errArchiveDown)

	// The same archive works again after the outage.
	if err := a.Confirm(t.Context(), chain[3]); err != nil {
		t.Errorf("Confirm after the outage: %v", err)
	}
	if err := a.CheckHistory(t.Context(), live, 1); err != nil {
		t.Errorf("CheckHistory after the outage: %v", err)
	}

	// The key set can fail on its own, which says nothing about the records.
	ks := fake.New(now)
	o.Verifier = signingtest.Verifier(t, ks)
	ks.Add(fake.Rule{Op: fake.OpGet, Fault: fake.Fail(errArchiveDown)})
	wantUnavailable(t, "key set", newArchive(t, o).CheckHistory(t.Context(), live, 1), errArchiveDown)
}

func TestArchiveStoreExportOutage(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)

	st.Add(fake.Rule{Op: fake.OpPut, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	err := a.Export(t.Context(), chain[4])
	wantUnavailable(t, "absent after uncertain put", err, objectstore.ErrUnknownOutcome)
	if errors.Is(err, accounts.ErrRecordLost) {
		t.Errorf("absent after uncertain put: got %v, which claims a loss", err)
	}
}

type concurrentWrite struct{}

func (concurrentWrite) Error() string       { return "conditional write in progress" }
func (concurrentWrite) HTTPStatusCode() int { return 409 }
func (concurrentWrite) Unwrap() error       { return objectstore.ErrPreconditionFailed }

func TestArchiveStoreConcurrentExport(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	st.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: fake.Fail(concurrentWrite{})})
	err := a.Export(t.Context(), chain[4])
	wantUnavailable(t, "competing write", err, objectstore.ErrPreconditionFailed)
	if errors.Is(err, accounts.ErrRecordLost) {
		t.Errorf("competing write: got %v, which claims a loss", err)
	}
	if err := a.Export(t.Context(), chain[4]); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveStoreLostAfterConflict(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	st.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)})
	err := a.Export(t.Context(), chain[4])
	wantRefused(t, "lost after conflict", err, objectstore.ErrNotFound)
	wantRefused(t, "lost after conflict", err, accounts.ErrRecordLost)
	if _, err := st.Get(t.Context(), archiveKey(5), ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("record recreated: %v", err)
	}
}

func TestArchiveStoreCanceled(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	wantUnavailable(t, "CheckHistory", a.CheckHistory(ctx, chain[4], 1), context.Canceled)
	wantUnavailable(t, "Export", a.Export(ctx, chain[4]), context.Canceled)
	wantUnavailable(t, "Confirm", a.Confirm(ctx, chain[3]), context.Canceled)
	if _, err := st.Get(t.Context(), archiveKey(5), ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("canceled Export: got %v, want no record", err)
	}
}

// bodyStore answers every Get with body.
type bodyStore struct {
	*fake.Store
	body io.Reader
}

func (s bodyStore) Get(context.Context, string, objectstore.Version) (*objectstore.Object, error) {
	return &objectstore.Object{Body: io.NopCloser(s.body), Version: "v"}, nil
}

// endless is a body without an end that counts the bytes read.
type endless struct{ n int }

func (e *endless) Read(p []byte) (int, error) {
	clear(p)
	e.n += len(p)
	return len(p), nil
}

func TestArchiveStoreBody(t *testing.T) {
	st, chain, o := filledArchive(t)
	last := chain[3]

	// Export gets a 412 first, because the record exists.
	for name, tt := range map[string]struct {
		call func(a *accounts.ArchiveStore) error
		want error
	}{
		"Export":       {func(a *accounts.ArchiveStore) error { return a.Export(t.Context(), last) }, accounts.ErrArchiveConflict},
		"Confirm":      {func(a *accounts.ArchiveStore) error { return a.Confirm(t.Context(), last) }, accounts.ErrArchiveConflict},
		"CheckHistory": {func(a *accounts.ArchiveStore) error { return a.CheckHistory(t.Context(), last, 1) }, accounts.ErrRecord},
	} {
		body := &endless{}
		o.Store = bodyStore{st, body}
		wantRefused(t, name, tt.call(newArchive(t, o)), tt.want)
		if body.n > accounts.MaxRecordSize+1 {
			t.Errorf("%s: read %d bytes", name, body.n)
		}
	}

	o.Store = bodyStore{st, iotest.ErrReader(errArchiveDown)}
	a := newArchive(t, o)
	wantUnavailable(t, "Confirm, broken body", a.Confirm(t.Context(), last), errArchiveDown)
	wantUnavailable(t, "CheckHistory, broken body", a.CheckHistory(t.Context(), last, 1), errArchiveDown)
}

// A new process checks the history that an earlier one exported, and refuses the
// live directory when a record is gone.
func TestArchiveStoreRepository(t *testing.T) {
	live, st := fake.New(now), fake.New(now)
	v := signingtest.Verifier(t, fake.New(now))
	c := config(directory(initialize))
	open := func() *accounts.Repository {
		r, err := accounts.New(accounts.Options{
			Store: live, Signer: signingtest.Signer(), Verifier: v, Config: c, Now: now,
			Archive: newArchive(t, accounts.ArchiveOptions{Store: st, Verifier: v, Config: c}),
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	cur, err := r.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"alice", "bob"} {
		if cur, err = r.Replace(t.Context(), operator, cur, accounts.Change{Mutation: bind, Subject: sub}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := open().Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if gen := got.Directory().GetGeneration(); gen != 3 {
		t.Errorf("loaded generation %d, want 3", gen)
	}

	setRecord(t, st, 2, nil)
	_, err = open().Load(t.Context())
	wantRefused(t, "gap", err, accounts.ErrArchive)
	wantRefused(t, "gap", err, objectstore.ErrNotFound)
}

// wrappedArchive exposes only the methods of Archive, as a decorator would. The
// Repository must run every check through them.
type wrappedArchive struct{ accounts.Archive }

// archivePod returns a repository with nothing cached that signs with s and
// trusts v, over a wrapped archive with options o.
func archivePod(t *testing.T, live *fake.Store, opts accounts.Options, o accounts.ArchiveOptions) *accounts.Repository {
	t.Helper()
	opts.Store, opts.Now, opts.Archive = live, now, wrappedArchive{newArchive(t, o)}
	r, err := accounts.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A pod can confirm a generation signed by a key that only the live verifier
// trusts. It must not extend that generation, because a cold pod would refuse
// the same history.
func TestWarmReplayTrust(t *testing.T) {
	old, cur := signingtest.NewSigner(t), signingtest.Signer()
	ks := fake.New(now)
	oldIDs, curIDs := publishKeys(t, ks, old), publishKeys(t, ks, cur)
	both := signing.NewVerifier(ks, slices.Concat(oldIDs, curIDs), nil)
	c := config(directory(initialize))
	for name, tt := range map[string]struct {
		// signers has one letter per generation, O for old and C for cur.
		signers string
		// confirmed is the generation the pods load before the later ones exist.
		confirmed int
	}{
		"start, next generation": {"OC", 1},
		"start, gap":             {"OCCC", 1},
		"later, next generation": {"COC", 2},
		"later, gap":             {"COCCC", 2},
	} {
		t.Run(name, func(t *testing.T) {
			live, st := fake.New(now), fake.New(now)
			rotating := accounts.ArchiveOptions{Store: st, Verifier: both, Config: c}
			strict := rotating
			strict.Verifier = signing.NewVerifier(ks, curIDs, nil)
			warm, trusting := archivePod(t, live, accounts.Options{Signer: cur, Verifier: both, Config: c}, strict), archivePod(t, live, accounts.Options{Signer: cur, Verifier: both, Config: c}, rotating)

			var s accounts.Snapshot
			for i, k := range tt.signers {
				signer := cur
				if k == 'O' {
					signer = old
				}
				w := archivePod(t, live, accounts.Options{Signer: signer, Verifier: both, Config: c}, rotating)
				var err error
				if i == 0 {
					s, err = w.Initialize(t.Context(), operator)
				} else {
					s, err = w.Replace(t.Context(), operator, s, accounts.Change{Mutation: resign})
				}
				if err != nil {
					t.Fatalf("generation %d: %v", i+1, err)
				}
				if i+1 == tt.confirmed {
					load(t, warm)
					load(t, trusting)
				}
			}
			last := s.Directory().GetGeneration()
			setRecord(t, st, last, nil)

			_, err := warm.Load(t.Context())
			checkRejected(t, "warm pod", err, signing.ErrSignature)
			_, err = archivePod(t, live, accounts.Options{Signer: cur, Verifier: both, Config: c}, strict).Load(t.Context())
			checkRejected(t, "cold pod", err, signing.ErrSignature)
			if read(t, st, archiveKey(last)) != nil {
				t.Error("exported a generation without a trusted history")
			}

			// During a rotation the archive trusts both signing pairs.
			if gen := load(t, trusting).GetGeneration(); gen != last {
				t.Errorf("archive that trusts both: generation %d, want %d", gen, last)
			}
		})
	}
}

// The archive checks a confirmed generation against its own client history,
// which can differ from the current clients that the pod checked.
func TestWarmReplayConfigMismatch(t *testing.T) {
	signer, v := signingtest.Signer(), signingtest.Verifier(t, fake.New(now))
	c := config(directory(initialize))
	for _, last := range []uint64{2, 4} {
		live, st := fake.New(now), fake.New(now)
		good := accounts.ArchiveOptions{Store: st, Verifier: v, Config: c}

		// This history is wrong only for generation 1.
		bad := good
		bad.Config.BrowserClientID = "other"
		bad.ClientChanges = []accounts.ClientChange{{Generation: 2, Clients: directory(initialize).GetClients()}}

		w, warm := archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, good), archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, bad)
		s, err := w.Initialize(t.Context(), operator)
		if err != nil {
			t.Fatal(err)
		}
		load(t, warm)
		for s.Directory().GetGeneration() < last {
			if s, err = w.Replace(t.Context(), operator, s, accounts.Change{Mutation: resign}); err != nil {
				t.Fatal(err)
			}
		}
		_, err = warm.Load(t.Context())
		checkRejected(t, fmt.Sprintf("warm pod at generation %d", last), err, accounts.ErrMismatch)
		_, err = archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, bad).Load(t.Context())
		checkRejected(t, fmt.Sprintf("cold pod at generation %d", last), err, accounts.ErrMismatch)
	}
}

// A write after a generation that the archive can't verify would leave a live
// directory that no pod can load.
func TestReplaceUntrustedByArchive(t *testing.T) {
	old, cur := signingtest.NewSigner(t), signingtest.Signer()
	live, st, ks := fake.New(now), fake.New(now), fake.New(now)
	oldIDs, curIDs := publishKeys(t, ks, old), publishKeys(t, ks, cur)
	both := signing.NewVerifier(ks, slices.Concat(oldIDs, curIDs), nil)
	c := config(directory(initialize))
	o := accounts.ArchiveOptions{Store: st, Verifier: both, Config: c}
	if _, err := archivePod(t, live, accounts.Options{Signer: old, Verifier: both, Config: c}, o).Initialize(t.Context(), operator); err != nil {
		t.Fatal(err)
	}

	o.Verifier = signing.NewVerifier(ks, curIDs, nil)
	r := archivePod(t, live, accounts.Options{Signer: cur, Verifier: both, Config: c}, o)
	s, err := r.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	before, n := read(t, live, accounts.Key), events(t, live)
	_, err = r.Replace(t.Context(), operator, s, bindTo("alice"))
	checkRejected(t, "Replace", err, signing.ErrSignature)
	if !bytes.Equal(read(t, live, accounts.Key), before) || events(t, live) != n {
		t.Error("wrote after a generation that the archive doesn't trust")
	}
}

// The archive learns new clients only after the generation that sets them.
func TestArchiveStoreReplaceClients(t *testing.T) {
	live, st := fake.New(now), fake.New(now)
	signer, v := signingtest.Signer(), signingtest.Verifier(t, fake.New(now))
	c := config(directory(initialize))
	o := accounts.ArchiveOptions{Store: st, Verifier: v, Config: c}
	r := archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, o)
	s, err := r.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	clients := &margitv1.AccountClients{Browser: "web2", Cli: "cli2"}
	for _, ch := range []accounts.Change{bindTo("alice"), {Mutation: setClients, Clients: clients}} {
		if s, err = r.Replace(t.Context(), operator, s, ch); err != nil {
			t.Fatalf("%s: %v", ch.Mutation, err)
		}
	}

	c = config(s.Directory())
	o.ClientChanges = []accounts.ClientChange{{Generation: 3, Clients: clients}}
	w, warm := archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, o), archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, o)
	load(t, warm)
	for _, sub := range []string{"bob", "carol"} {
		if s, err = w.Replace(t.Context(), operator, s, bindTo(sub)); err != nil {
			t.Fatalf("%s: %v", sub, err)
		}
	}
	if d := load(t, warm); d.GetGeneration() != 5 || subjects(d) != "alice bob carol " {
		t.Errorf("got %v", d)
	}
}

// A client change must match a history that already covers its generation. A
// warm pod must not accept what a cold pod refuses.
func TestArchiveStoreReplaceClientsListed(t *testing.T) {
	signer, v := signingtest.Signer(), signingtest.Verifier(t, fake.New(now))
	c := config(directory(initialize))
	clients := &margitv1.AccountClients{Browser: "web2", Cli: "cli2"}
	for name, tt := range map[string]struct {
		listed accounts.ClientChange
		want   error
	}{
		"same clients":        {accounts.ClientChange{Generation: 2, Clients: clients}, nil},
		"other clients":       {accounts.ClientChange{Generation: 2, Clients: &margitv1.AccountClients{Browser: "web3", Cli: "cli3"}}, accounts.ErrMismatch},
		"only a later change": {accounts.ClientChange{Generation: 3, Clients: clients}, accounts.ErrMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			live, st := fake.New(now), fake.New(now)
			o := accounts.ArchiveOptions{Store: st, Verifier: v, Config: c, ClientChanges: []accounts.ClientChange{tt.listed}}
			r := archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, o)
			s, err := r.Initialize(t.Context(), operator)
			if err != nil {
				t.Fatal(err)
			}
			_, warmErr := r.Replace(t.Context(), operator, s, accounts.Change{Mutation: setClients, Clients: clients})

			next := c
			next.BrowserClientID, next.CLIClientID, next.ForgeClientID = clients.GetBrowser(), clients.GetCli(), clients.GetForge()
			_, coldErr := archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: next}, o).Load(t.Context())
			if tt.want == nil {
				if warmErr != nil || coldErr != nil {
					t.Errorf("warm pod: %v, cold pod: %v", warmErr, coldErr)
				}
				return
			}
			if !errors.Is(warmErr, accounts.ErrIntent) || !errors.Is(warmErr, tt.want) {
				t.Fatalf("warm pod: %v, want invalid proposal", warmErr)
			}
			if _, err := r.Load(t.Context()); err != nil {
				t.Fatalf("invalid proposal disabled bound accounts: %v", err)
			}
			if _, err := archivePod(t, live, accounts.Options{Signer: signer, Verifier: v, Config: c}, o).Load(t.Context()); err != nil {
				t.Fatalf("rejected change invalidated the original directory: %v", err)
			}
			if coldErr == nil {
				t.Fatal("published conflicting clients")
			}
			if read(t, st, archiveKey(2)) != nil {
				t.Error("exported a generation that contradicts the client history")
			}
		})
	}
}

// getCounter counts the reads of each key.
type getCounter struct {
	*fake.Store
	gets map[string]int
}

func (s *getCounter) Get(ctx context.Context, key string, version objectstore.Version) (*objectstore.Object, error) {
	s.gets[key]++
	return s.Store.Get(ctx, key, version)
}

// warmBehind returns a pod that confirmed generation 3 while generation 6 is
// live, the archive it reads, and generation 5. The archive holds generations 1
// to 5, because the export of 6 is still missing.
func warmBehind(t *testing.T) (*accounts.Repository, *getCounter, *margitv1.AccountDirectory) {
	t.Helper()
	live, st := fake.New(now), &getCounter{Store: fake.New(now), gets: map[string]int{}}
	v := signingtest.Verifier(t, fake.New(now))
	c := config(directory(initialize))
	open := func() *accounts.Repository {
		return archivePod(t, live, accounts.Options{Signer: signingtest.Signer(), Verifier: v, Config: c}, accounts.ArchiveOptions{Store: st, Verifier: v, Config: c})
	}
	writer, warm := open(), open()
	cur, err := writer.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	var fifth *margitv1.AccountDirectory
	for _, sub := range []string{"alice", "bob", "carol", "dave", "erin"} {
		if cur, err = writer.Replace(t.Context(), operator, cur, bindTo(sub)); err != nil {
			t.Fatal(err)
		}
		switch cur.Directory().GetGeneration() {
		case 3:
			load(t, warm)
		case 5:
			fifth = cur.Directory()
		}
	}
	setRecord(t, st.Store, 6, nil)
	clear(st.gets)
	return warm, st, fifth
}

// checkGapReads fails t unless the pod read each record it needed once, and none
// from before the generation it had confirmed.
func checkGapReads(t *testing.T, st *getCounter) {
	t.Helper()
	want := map[string]int{archiveKey(3): 1, archiveKey(4): 1, archiveKey(5): 1, archiveKey(6): 1}
	if !maps.Equal(st.gets, want) {
		t.Errorf("archive reads %v, want %v", st.gets, want)
	}
}

// A warm pod reads only the generations it missed, however long the epoch is.
func TestWarmReplay(t *testing.T) {
	warm, st, _ := warmBehind(t)
	if d := load(t, warm); d.GetGeneration() != 6 || subjects(d) != "alice bob carol dave erin " {
		t.Errorf("got %v", d)
	}
	checkGapReads(t, st)
	getRecord(t, st.Store, 6)
}

// A transient failure neither rejects the archive nor loses the confirmed
// generation.
func TestWarmReplayOutage(t *testing.T) {
	for _, gen := range []uint64{3, 5} {
		warm, st, _ := warmBehind(t)
		st.Add(fake.Rule{Op: fake.OpGet, Key: archiveKey(gen), Times: 1, Fault: fake.Fail(errArchiveDown)})
		_, err := warm.Load(t.Context())
		wantUnavailable(t, fmt.Sprintf("generation %d", gen), err, errArchiveDown)

		clear(st.gets)
		load(t, warm)
		checkGapReads(t, st)
	}
}

// The live digest identifies the predecessor even when the archive cannot
// look up the key that signed its replacement.
func TestLoadConflictBeforeKeyOutage(t *testing.T) {
	for name, tt := range map[string]struct {
		predecessor int
		warm        bool
	}{
		"cold snapshot": {1, false},
		"cold delta":    {5, false},
		"warm delta":    {5, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFencedBuckets(t, 4)
			v, signer := uncachedKey(t)
			f.o.Verifier = v
			prev := f.chain[tt.predecessor-1]
			live := f.chain[1]
			if tt.predecessor == 5 {
				d := successor(prev.Directory, prev.Envelope, resign)
				d.EventId, d.WriterToken = id(50), bytes.Repeat([]byte{12}, 16)
				live = archiveGeneration(t, signingtest.Signer(), d)
			}
			if !tt.warm {
				f.setLive(t, live)
			}
			a, r := f.open(t)
			if tt.warm {
				load(t, r)
				f.setLive(t, live)
				f.arch.puts = 0
			}
			gen := prev.Directory.GetGeneration()
			setRecord(t, f.arch.Store, gen, archiveRecord(t, archiveGeneration(t, signer, prev.Directory)))
			_, err := r.Load(t.Context())
			checkRejected(t, "Load", err, accounts.ErrSuccessor)

			// A replay without the live digest still needs the unavailable key.
			_, err = a.ReplayFenced(t.Context())
			wantUnavailable(t, "ReplayFenced", err, errArchiveDown)
			setRecord(t, f.arch.Store, gen, archiveRecord(t, prev))
			_, err = r.Load(t.Context())
			checkRejected(t, "after repair", err, accounts.ErrSuccessor)
			f.checkPuts(t, 0)
			_, fresh := f.open(t)
			load(t, fresh)
		})
	}
}

// A record found by a replay ends the use of the older generation in version 1
// too, although the export after the replay fails.
func TestWarmReplayFound(t *testing.T) {
	live, st := fake.New(now), fake.New(now)
	signer, v := signingtest.Signer(), signingtest.Verifier(t, fake.New(now))
	c := config(directory(initialize))
	o := accounts.ArchiveOptions{Store: st, Verifier: v, Config: c}
	opts := accounts.Options{Signer: signer, Verifier: v, Config: c}
	w, warm := archivePod(t, live, opts, o), archivePod(t, live, opts, o)
	s, err := w.Initialize(t.Context(), operator)
	if err != nil {
		t.Fatal(err)
	}
	load(t, warm)
	first := read(t, live, accounts.Key)
	for _, sub := range []string{"alice", "bob"} {
		if s, err = w.Replace(t.Context(), operator, s, bindTo(sub)); err != nil {
			t.Fatal(err)
		}
	}

	setRecord(t, st, 3, nil)
	st.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(3), Times: 1, Fault: fake.Fail(errArchiveDown)})
	_, err = warm.Load(t.Context())
	wantUnavailable(t, "Load", err, errArchiveDown)
	overwrite(t, live, accounts.Key, first)
	wantLoadError(t, "rolled back", warm, accounts.ErrRollback)
}

func TestWarmReplayRejects(t *testing.T) {
	for name, tt := range map[string]struct {
		gen    uint64
		record func(t *testing.T, st *fake.Store, fifth *margitv1.AccountDirectory) []byte
		want   error
	}{
		"confirmed record lost": {3, nil, objectstore.ErrNotFound},
		"confirmed record changed": {3, func(t *testing.T, st *fake.Store, _ *margitv1.AccountDirectory) []byte {
			t.Helper()
			return getRecord(t, st, 2)
		}, accounts.ErrArchiveConflict},
		"first missed record lost": {4, nil, objectstore.ErrNotFound},
		"last missed record lost":  {5, nil, objectstore.ErrNotFound},
		"skipped generation": {4, func(t *testing.T, st *fake.Store, _ *margitv1.AccountDirectory) []byte {
			t.Helper()
			return getRecord(t, st, 5)
		}, accounts.ErrSuccessor},
		"truncated": {4, func(t *testing.T, st *fake.Store, _ *margitv1.AccountDirectory) []byte {
			t.Helper()
			b := getRecord(t, st, 4)
			return b[:len(b)-1]
		}, accounts.ErrRecord},
		// Re-signing the directory changes its digest even before the key check.
		"untrusted signature": {5, func(t *testing.T, _ *fake.Store, fifth *margitv1.AccountDirectory) []byte {
			t.Helper()
			return archiveRecord(t, archiveGeneration(t, signingtest.NewSigner(t), fifth))
		}, accounts.ErrSuccessor},
		// Keep the envelope digest so the replay reaches signature verification.
		"untrusted intent": {5, func(t *testing.T, st *fake.Store, fifth *margitv1.AccountDirectory) []byte {
			t.Helper()
			intent := archiveGeneration(t, signingtest.NewSigner(t), fifth).Intent
			return editRecord(t, getRecord(t, st, 5), func(r *margitv1.AccountArchiveRecord, _ *margitv1.AccountArchiveDelta) {
				r.Intent = marshal(t, intent)
			})
		}, signing.ErrSignature},

		// Signatures are randomized, so this generation 5 is valid and follows 4,
		// but the live directory follows another one.
		"fork before the live one": {5, func(t *testing.T, _ *fake.Store, fifth *margitv1.AccountDirectory) []byte {
			t.Helper()
			return archiveRecord(t, archiveGeneration(t, signingtest.Signer(), fifth))
		}, accounts.ErrSuccessor},
	} {
		t.Run(name, func(t *testing.T) {
			warm, st, fifth := warmBehind(t)
			good := getRecord(t, st.Store, tt.gen)
			var bad []byte
			if tt.record != nil {
				bad = tt.record(t, st.Store, fifth)
			}
			setRecord(t, st.Store, tt.gen, bad)
			_, err := warm.Load(t.Context())
			checkRejected(t, "Load", err, tt.want)
			if read(t, st.Store, archiveKey(6)) != nil {
				t.Error("exported a generation without its history")
			}

			// A repaired record doesn't end the rejection.
			setRecord(t, st.Store, tt.gen, good)
			_, err = warm.Load(t.Context())
			checkRejected(t, "Load after repair", err, tt.want)
		})
	}
}
