package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
func archiveGeneration(t *testing.T, s accounts.Signer, d *margitv1.AccountDirectory) accounts.Generation {
	t.Helper()
	env, err := accounts.Encode(s, config(d), d)
	if err != nil {
		t.Fatal(err)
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
	event := marshal(t, &margitv1.AuditEvent{
		Id: d.GetEventId(), Actor: "operator",
		Body: &margitv1.AuditEvent_AccountDirectoryIntent{AccountDirectoryIntent: in},
	})
	sigs, err := s.Sign(audit.Message(event))
	if err != nil {
		t.Fatal(err)
	}
	return accounts.Generation{
		Directory: d, Envelope: env,
		Intent: &margitv1.SignedAuditEvent{Event: event, Signatures: sigs},
	}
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

// Only the trust given to the archive decides which old keys count.
func TestArchiveStoreRetiredKeys(t *testing.T) {
	old, cur := signingtest.NewSigner(t), signingtest.Signer()
	chain := storedChain(t, old, cur)
	st, ks := fake.New(now), fake.New(now)
	ids := func(s *signing.Signer) []string {
		if _, err := signing.Publish(t.Context(), ks, s.PublicKeys()); err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, 2)
		for _, k := range s.PublicKeys() {
			out = append(out, signing.KeyID(k))
		}
		return out
	}
	oldIDs, curIDs := ids(old), ids(cur)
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
	wantUnavailable(t, "absent after uncertain put", a.Export(t.Context(), chain[4]), objectstore.ErrUnknownOutcome)
}

type concurrentWrite struct{}

func (concurrentWrite) Error() string       { return "conditional write in progress" }
func (concurrentWrite) HTTPStatusCode() int { return 409 }
func (concurrentWrite) Unwrap() error       { return objectstore.ErrPreconditionFailed }

func TestArchiveStoreConcurrentExport(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	st.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: fake.Fail(concurrentWrite{})})
	wantUnavailable(t, "competing write", a.Export(t.Context(), chain[4]), objectstore.ErrPreconditionFailed)
	if err := a.Export(t.Context(), chain[4]); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveStoreLostAfterConflict(t *testing.T) {
	st, chain, o := filledArchive(t)
	a := newArchive(t, o)
	st.Add(fake.Rule{Op: fake.OpPut, Key: archiveKey(5), Times: 1, Fault: fake.Fail(objectstore.ErrPreconditionFailed)})
	wantRefused(t, "lost after conflict", a.Export(t.Context(), chain[4]), objectstore.ErrNotFound)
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
