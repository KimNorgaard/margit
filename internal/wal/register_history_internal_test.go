package wal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anishathalye/porcupine"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	otherPullRequestID = "01ARYZ6S41TSV4RRFFQ69G5FP2"

	// A client's number completes each of these ULIDs.
	clientAccount = "01ARYZ6S41TSV4RRFFQ69G5FC"
	clientVersion = "01ARYZ6S41TSV4RRFFQ69G5FW"

	registerClients = 4
)

// regOp is a registration, of a pull request with its first version or of a later
// one.
type regOp struct {
	first                bool
	pullRequest, version string
	account              string
}

func (o regOp) subject() string { return registerer + o.account }

func (o regOp) reviewVersion() *margitv1.ReviewVersion {
	v := registeredVersion()
	v.AuthorAccountId, v.AuthorSubject = o.account, o.subject()
	return v
}

func (o regOp) reviewPullRequest() *margitv1.ReviewPullRequest {
	p := registration().GetPullRequest()
	p.OpenerAccountId, p.OpenerSubject, p.FirstVersionId = o.account, o.subject(), o.version
	return p
}

func (o regOp) send(ctx context.Context, w *Writer, snap manifest.Snapshot, reads *ReviewReads) error {
	a := Actor{Subject: o.subject(), AccountID: o.account}
	var err error
	if o.first {
		_, err = w.RegisterPullRequest(ctx, a, reviewRepo, snap, &margitv1.RegisterPullRequest{
			PullRequestId: o.pullRequest, PullRequest: o.reviewPullRequest(), FirstVersion: o.reviewVersion(),
		}, reads)
	} else {
		_, err = w.RegisterVersion(ctx, a, reviewRepo, snap, &margitv1.RegisterVersion{
			PullRequestId: o.pullRequest, VersionId: o.version, Version: o.reviewVersion(),
		}, reads)
	}
	return err
}

// taken reports whether log already holds an ID that o registers.
func (o regOp) taken(log []regOp) bool {
	return slices.ContainsFunc(log, func(l regOp) bool {
		return l.pullRequest == o.pullRequest && (o.first || l.version == o.version)
	})
}

func hasPullRequest(log []regOp, id string) bool {
	return regOp{first: true, pullRequest: id}.taken(log)
}

// regIn is a read of the log, or the registration op on a snapshot whose log has
// base registrations.
type regIn struct {
	read bool
	op   regOp
	base int
}

type regResult string

const (
	regOK         regResult = "ok"
	regConflict   regResult = "conflict"
	regRegistered regResult = "registered"
	regUnknown    regResult = "unknown"

	// regFailed is a registration that stopped before its CAS.
	regFailed regResult = "failed"
)

// regOut is the log that a read saw, or the result of a registration.
type regOut struct {
	log    []regOp
	result regResult
}

// registerModel is the log as a list that only an append on its current end
// changes, and that holds each ID once.
func registerModel(initial []regOp) porcupine.Model {
	return porcupine.Model{
		Init: func() any { return initial },
		Step: func(state, in, out any) (bool, any) {
			log, lok := state.([]regOp)
			i, iok := in.(regIn)
			o, ook := out.(regOut)
			if !lok || !iok || !ook {
				return false, state
			}
			if i.read {
				return slices.Equal(o.log, log), log
			}
			lands := i.base == len(log) && !i.op.taken(log) && (i.op.first || hasPullRequest(log, i.op.pullRequest))
			switch o.result {
			case regOK:
				return lands, append(slices.Clip(log), i.op)
			case regConflict:
				return i.base != len(log), log
			case regRegistered:
				return i.op.taken(log), log
			case regFailed:
				return true, log
			case regUnknown:
				// It returns at the end of the history, so the checker can also place
				// it after the last read, where nothing sees whether it landed.
				if lands {
					return true, append(slices.Clip(log), i.op)
				}
				return true, log
			}
			return false, log
		},
		Equal: func(a, b any) bool {
			x, xok := a.([]regOp)
			y, yok := b.([]regOp)
			return xok && yok && slices.Equal(x, y)
		},
	}
}

// indexRecords returns every record in the index of m except those of refs. The
// index must be complete and whole.
func indexRecords(ctx context.Context, s objectstore.Getter, m *margitv1.Manifest) (map[string]reviewindex.Record, error) {
	root, through := m.GetReview().GetRoot(), m.GetReview().GetThroughSeq()
	if through != m.GetSeq() {
		return nil, fmt.Errorf("the index is complete up to seq %d, and the manifest has seq %d", through, m.GetSeq())
	}

	// Walk checks every node against its reference, which the decoders don't.
	if err := reviewindex.Walk(ctx, s, reviewindex.Tree{RepoID: reviewRepo, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, func(string) error { return nil }); err != nil {
		return nil, fmt.Errorf("review index: %w", err)
	}

	ref, err := reviewindex.RefKey(refName(0))
	if err != nil {
		return nil, err
	}
	get := func(key string) ([]byte, error) {
		o, err := s.Get(ctx, key, "")
		if err != nil {
			return nil, err
		}
		defer func() { _ = o.Body.Close() }()
		return io.ReadAll(o.Body)
	}
	b, err := get(root.GetKey())
	if err != nil {
		return nil, err
	}
	n, err := reviewindex.DecodeRoot(b, reviewRepo)
	if err != nil {
		return nil, err
	}
	records := map[string]reviewindex.Record{}
	for nodes := []*reviewindex.Node{n}; len(nodes) > 0; {
		n, nodes = nodes[0], nodes[1:]
		for _, r := range n.Records {
			if r.Key[0] != ref[0] {
				records[string(r.Key)] = r
			}
		}
		for i, c := range n.Children {
			if b, err = get(c.GetNode().GetKey()); err != nil {
				return nil, err
			}
			child, err := n.DecodeChild(i, b)
			if err != nil {
				return nil, err
			}
			nodes = append(nodes, child)
		}
	}
	return records, nil
}

// replayRegistrations returns the registrations in the signed entries of m, which
// follow the one that storeReview wrote. The entries must have consecutive seqs up
// to m's, and the index must hold exactly their records, with the same values.
func replayRegistrations(ctx context.Context, s objectstore.Getter, v Verifier, m *margitv1.Manifest) ([]regOp, error) {
	records, err := indexRecords(ctx, s, m)
	if err != nil {
		return nil, err
	}
	take := func(key []byte, err error) (reviewindex.Record, error) {
		if err != nil {
			return reviewindex.Record{}, err
		}
		r, ok := records[string(key)]
		if !ok {
			return r, fmt.Errorf("no record for %q", key)
		}
		delete(records, string(key))
		return r, nil
	}
	seq := m.GetSeq() - uint64(len(m.GetEntries()))
	var log []regOp
	for i, ref := range m.GetEntries() {
		_, e, err := Read(ctx, s, v, reviewRepo, ref)
		if err != nil {
			return nil, err
		}
		if seq++; e.GetSeq() != seq {
			return nil, fmt.Errorf("entry %d has seq %d, want %d", i, e.GetSeq(), seq)
		}
		if i == 0 {
			continue
		}

		op := regOp{account: e.GetActorAccountId()}
		var version *margitv1.ReviewVersion
		if r := e.GetRegisterPullRequest(); r != nil {
			op.first, op.pullRequest, op.version, version = true, r.GetPullRequestId(), r.GetPullRequest().GetFirstVersionId(), r.GetFirstVersion()
			rec, err := take(reviewindex.PullRequestKey(op.pullRequest))
			if err != nil {
				return nil, err
			}
			p, err := reviewindex.DecodePullRequest(rec)
			if err != nil {
				return nil, err
			}
			if !proto.Equal(p, r.GetPullRequest()) || !proto.Equal(p, op.reviewPullRequest()) {
				return nil, fmt.Errorf("seq %d: record %v, entry %v and actor %s disagree", seq, p, r.GetPullRequest(), op.account)
			}
		} else {
			r := e.GetRegisterVersion()
			op.pullRequest, op.version, version = r.GetPullRequestId(), r.GetVersionId(), r.GetVersion()
		}
		rec, err := take(reviewindex.VersionKey(op.pullRequest, op.version))
		if err != nil {
			return nil, err
		}
		got, err := reviewindex.DecodeVersion(rec)
		if err != nil {
			return nil, err
		}
		if rec.Seq != seq || !proto.Equal(got, version) || !proto.Equal(got, op.reviewVersion()) {
			return nil, fmt.Errorf("seq %d: record %v at seq %d, entry %v and actor %s disagree", seq, got, rec.Seq, version, op.account)
		}
		log = append(log, op)
	}
	if len(records) > 0 {
		return nil, fmt.Errorf("%d records without an entry", len(records))
	}
	return log, nil
}

var errPodCrashed = fmt.Errorf("%w: pod crashed", objectstore.ErrUnknownOutcome)

// podCrash is the point where client 0 dies, its first Put of a key that contains
// at. With applied set, that Put lands and only its reply is lost.
type podCrash struct {
	at      string
	applied bool

	// reached is closed once the pod is dead and its last Put landed or never will.
	reached chan struct{}
	landed  bool
}

// podStore is the store of one pod. Every request of a dead pod fails. The pods
// that survive hold their CAS until the crash, so all of them race the dead one from
// the same snapshot.
type podStore struct {
	*slowStore
	crash *podCrash
	dies  bool
	kill  context.CancelFunc

	mu   sync.Mutex
	dead bool
}

func (s *podStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	if s.crash == nil {
		return s.slowStore.Put(ctx, key, body, size, cond)
	}
	if !s.dies {
		if key == manifest.Key(reviewRepo) {
			select {
			case <-s.crash.reached:
			case <-ctx.Done():
			}
		}
		return s.slowStore.Put(ctx, key, body, size, cond)
	}

	s.mu.Lock()
	was := s.dead
	s.dead = was || strings.Contains(key, s.crash.at)
	now := s.dead
	s.mu.Unlock()
	if !now {
		return s.slowStore.Put(ctx, key, body, size, cond)
	}
	if !was {
		if s.crash.applied {
			// The request already left, so nothing in the pod can stop it.
			_, err := s.slowStore.Put(context.WithoutCancel(ctx), key, body, size, cond)
			s.crash.landed = err == nil
		}
		close(s.crash.reached)
		s.kill()
	}
	return "", errPodCrashed
}

func (s *podStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	s.mu.Lock()
	dead := s.dead
	s.mu.Unlock()
	if dead {
		return nil, errPodCrashed
	}
	return s.slowStore.Get(ctx, key, v)
}

// callHistory records calls on a clock that counts them, so calls that take no time
// in a synctest bubble still have an order.
type callHistory struct {
	clock atomic.Int64
	mu    sync.Mutex
	ops   []porcupine.Operation
}

// record adds a call that began at call and ends now, or never if its outcome is
// unknown.
func (h *callHistory) record(client int, in, out any, unknown bool, call int64) {
	ret := h.clock.Add(1)
	if unknown {
		ret = math.MaxInt64
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ops = append(h.ops, porcupine.Operation{ClientId: client, Input: in, Output: out, Call: call, Return: ret})
}

// check fails the test unless the calls are linearizable under m.
func (h *callHistory) check(t *testing.T, m porcupine.Model) {
	t.Helper()
	res, info := porcupine.CheckOperationsVerbose(m, h.ops, time.Minute)
	if res == porcupine.Ok {
		return
	}

	// Kept with go test -artifacts.
	path := t.ArtifactDir() + "/history.html"
	if err := porcupine.VisualizePath(m, info, path); err == nil {
		t.Logf("history written to %s", path)
	}
	t.Fatalf("history is %s", res)
}

// regHistory is the history of registrations.
type regHistory struct{ callHistory }

func (h *regHistory) add(client int, in regIn, out regOut, call int64) {
	h.record(client, in, out, out.result == regUnknown, call)
}

// results returns the results of o, in order.
func (h *regHistory) results(o regOp) []regResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	var got []regResult
	for _, op := range h.ops {
		in, iok := op.Input.(regIn)
		out, ook := op.Output.(regOut)
		if iok && ook && !in.read && in.op == o {
			got = append(got, out.result)
		}
	}
	return got
}

// newPod returns a writer without memory of any earlier one.
func newPod(t *testing.T, s writerStore) *Writer {
	t.Helper()
	return NewWriter(s, NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now).WithReviewMarkers(podMarkers(podMarker))
}

type writerStore interface {
	objectstore.Getter
	objectstore.Putter
}

// tryRegister reads the log and sends op once on it, as a caller of the writer does,
// and records both calls.
func tryRegister(ctx context.Context, w *Writer, v Verifier, h *regHistory, client int, op regOp) (regResult, error) { //nolint:revive // argument-limit: test helper.
	call := h.clock.Add(1)
	snap, err := w.guard.Read(ctx, reviewRepo)
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}
	log, err := replayRegistrations(ctx, w.guard.g, v, snap.Manifest)
	if err != nil {
		return "", fmt.Errorf("replay: %w", err)
	}
	h.add(client, regIn{read: true}, regOut{log: log}, call)

	reads := w.ReviewReads()
	key, err := reviewindex.PullRequestKey(op.pullRequest)
	if err != nil {
		return "", err
	}
	_, found, err := reads.Lookup(ctx, reviewRepo, snap.Manifest, key)
	if err != nil || found != hasPullRequest(log, op.pullRequest) {
		return "", fmt.Errorf("lookup = %t, %w, and the log is %v", found, err, log)
	}
	if !op.first && !found {
		return "", fmt.Errorf("no pull request for %v", op)
	}

	call = h.clock.Add(1)
	err = op.send(ctx, w, snap, reads)
	var res regResult
	switch {
	case err == nil:
		res = regOK
	case errors.Is(err, ErrUnknownOutcome):
		res = regUnknown
	case errors.Is(err, ErrConflict):
		res = regConflict
	case errors.Is(err, reviewindex.ErrRegistered):
		res = regRegistered
	case errors.Is(err, errPodCrashed), errors.Is(err, context.Canceled):
		// After its CAS, the writer reports an unknown outcome instead.
		res = regFailed
	default:
		return "", fmt.Errorf("register: %w", err)
	}
	h.add(client, regIn{op: op, base: len(log)}, regOut{result: res}, call)
	return res, nil
}

// raceRegistrations runs clients that first all register contested from one
// snapshot, each as its own account, and then race first and later registrations. A
// client sends each one until it is registered, by whomever. With crash set, client 0
// dies and goes on as a new pod. It returns the final log and the history, which it
// has checked against the model.
func raceRegistrations(t *testing.T, contested regOp, crash *podCrash, faults ...fake.Fault) ([]regOp, *regHistory) {
	t.Helper()
	h := &regHistory{}
	var initial, final []regOp
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		if !contested.first {
			op := regOp{first: true, pullRequest: contested.pullRequest, version: firstVersionID, account: alice}
			if err := op.send(t.Context(), w, snap, nil); err != nil {
				t.Fatal(err)
			}
			initial = []regOp{op}
		}
		for i, f := range faults {
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Skip: i, Times: 1, Fault: f})
		}
		v := signingtest.Verifier(t, fake.New(time.Now))
		if crash != nil {
			crash.reached = make(chan struct{})
		}

		var wg sync.WaitGroup
		for c := range registerClients {
			account := fmt.Sprint(clientAccount, c)
			later := regOp{pullRequest: pullRequestID, version: laterVersionID, account: account}

			// The same version ID in another pull request.
			other := regOp{first: true, pullRequest: otherPullRequestID, version: firstVersionID, account: account}
			ops := []regOp{contested, later, other, {pullRequest: otherPullRequestID, version: fmt.Sprint(clientVersion, c), account: account}}
			ops[0].account = account
			switch {
			case !contested.first:
				// The contested one is the later version.
				ops = slices.Delete(ops, 1, 2)
			case c%2 == 1:
				ops[1], ops[2] = ops[2], ops[1]
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pod := newPod(t, &podStore{slowStore: s, crash: crash, dies: c == 0, kill: cancel})
			wg.Go(func() {
				for _, op := range ops {
					for {
						res, err := tryRegister(ctx, pod, v, h, c, op)
						if err != nil {
							t.Errorf("client %d: %v", c, err)
							return
						}
						if res == regOK || res == regRegistered {
							break
						}
						if ctx.Err() != nil {
							// A new pod takes a moment to start, so the others are ahead.
							time.Sleep(time.Second)
							ctx, pod = t.Context(), newPod(t, s)
						}
					}
				}
			})
		}
		wg.Wait()

		// The last read is from another new pod.
		call := h.clock.Add(1)
		back, err := newPod(t, s).guard.Read(t.Context(), reviewRepo)
		if err != nil {
			t.Fatal(err)
		}
		if final, err = replayRegistrations(t.Context(), s, v, back.Manifest); err != nil {
			t.Fatal(err)
		}
		h.add(registerClients, regIn{read: true}, regOut{log: final}, call)
	})
	if t.Failed() {
		t.FailNow()
	}

	t.Logf("final log %v", final)
	h.check(t, registerModel(initial))

	// Two pull requests with their first versions, the contested later version and
	// one version of each client.
	if want := 3 + registerClients; len(final) != want {
		t.Errorf("%d registrations in the log, want %d: %v", len(final), want, final)
	}
	return final, h
}

func contestedRegistrations() map[string]regOp {
	return map[string]regOp{
		"pull request": {first: true, pullRequest: pullRequestID, version: firstVersionID},
		"version":      {pullRequest: pullRequestID, version: laterVersionID},
	}
}

// Concurrent registrations of the same and of other IDs are linearizable, also when
// the store loses replies.
func TestRegisterLinearizable(t *testing.T) {
	for name, contested := range contestedRegistrations() {
		t.Run(name, func(t *testing.T) {
			_, h := raceRegistrations(t, contested, nil,
				fake.DropResponse(),
				fake.FailAfter(objectstore.ErrPreconditionFailed),
				fake.FailAfter(objectstore.ErrUnknownOutcome),
				fake.Fail(objectstore.ErrUnknownOutcome),
				fake.DelayReply(time.Hour),
				fake.Delay(time.Hour),
			)
			counts := map[regResult]int{}
			for c := range registerClients {
				contested.account = fmt.Sprint(clientAccount, c)
				for _, r := range h.results(contested) {
					counts[r]++
				}
			}
			if counts[regOK] != 1 || counts[regConflict] == 0 || counts[regRegistered] != registerClients-1 {
				t.Errorf("results %v, want one winner, conflicts, and the ID taken for the others", counts)
			}
		})
	}
}

// A pod dies at each kind of upload of a registration that others race. The new pod
// that sends the registration again finds it if the CAS had landed, and otherwise
// loses to another client.
func TestRegisterCrash(t *testing.T) {
	for name, contested := range contestedRegistrations() {
		for step, at := range map[string]string{"node": "/review/", "entry": "/wal/", "manifest": "/manifest"} {
			for _, applied := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s applied=%t", name, step, applied), func(t *testing.T) {
					crash := &podCrash{at: at, applied: applied}
					log, h := raceRegistrations(t, contested, crash)
					if crash.landed != applied {
						t.Fatalf("the last upload landed: %t, want %t", crash.landed, applied)
					}

					contested.account = clientAccount + "0"
					first := regFailed
					if step == "manifest" {
						first = regUnknown
					}
					if got := h.results(contested); len(got) < 2 || got[0] != first || got[len(got)-1] != regRegistered {
						t.Errorf("results of the pod that died: %v, want %s and then %s", got, first, regRegistered)
					}

					i := 0
					if !contested.first {
						i = 1
					}
					if won := log[i] == contested; won != (step == "manifest" && applied) {
						t.Errorf("the first registration is %v, so the pod that died won: %t", log[i], won)
					}
				})
			}
		}
	}
}
