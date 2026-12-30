// Package tracing records bounded request traces as specified in ADR 0130.
// A nil *Recorder and zero Trace and Span values do nothing.
package tracing

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	activeLimit = 64
	queueLimit  = 64
	spanLimit   = 128
)

// Recorder owns the active slots and the queue. Its lock protects the recording
// handles too. No consumer holds it while processing a sealed trace.
type Recorder struct {
	percent int
	queue   chan *recording

	mu      sync.Mutex
	active  int
	stopped bool
	dropped DropCounts

	stop    sync.Once
	stopErr error
	done    chan struct{}
	cancel  context.CancelFunc
}

// DropCounts excludes shutdown and export failures.
type DropCounts struct {
	ActiveLimit, SpanLimit, Sealed, QueueFull uint64
}

// Drops returns a consistent snapshot of the span counters.
func (r *Recorder) Drops() DropCounts {
	if r == nil {
		return DropCounts{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// A recording contains no caller-provided strings or references to a request.
// Every child has the same parent, including overlapping calls.
type recording struct {
	id       [16]byte
	root     span
	result   string
	failed   bool
	children [spanLimit - 1]span
	n        uint8
}

type span struct {
	id         [8]byte
	name       string
	start, end time.Time
}

// Trace is a handle to one sampled request. Copies refer to the same request.
type Trace struct {
	*request
	commitRequests bool
}

type request struct {
	owner     *Recorder
	data      *recording // detached at the seal, even if a span handle outlives the request
	used      [len(groups)]int
	excess    uint64
	discarded bool
}

type traceKey struct{}

// WithTrace attaches a sampled request to ctx. A zero Trace leaves ctx unchanged.
func WithTrace(ctx context.Context, tr Trace) context.Context {
	if tr.request == nil {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, tr)
}

// WithCommitRequests reserves store request slots for an entry upload, its
// manifest CAS and any read-backs. Other work keeps the original context.
func WithCommitRequests(ctx context.Context) context.Context {
	tr := FromContext(ctx)
	tr.commitRequests = true
	return WithTrace(ctx, tr)
}

// FromContext returns the request trace, or a zero Trace when none was attached.
func FromContext(ctx context.Context) Trace {
	if tr, ok := ctx.Value(traceKey{}).(Trace); ok {
		return tr
	}
	return Trace{}
}

// Span is a child whose slot was claimed when its step began.
type Span struct {
	request *request
	index   uint8
}

func newRecorder(percent int) (*Recorder, error) {
	if percent < 1 || percent > 100 {
		return nil, errors.New("tracing: sample percentage must be between 1 and 100")
	}
	return &Recorder{percent: percent, queue: make(chan *recording, queueLimit)}, nil
}

func sample(percent int) bool {
	// Two complete sets of 100 equiprobable values fit in a byte.
	var b [1]byte
	for {
		_, _ = rand.Read(b[:])
		if b[0] < 200 {
			return int(b[0]%100) < percent
		}
	}
}

func begin(name string) span {
	s := span{name: name, start: time.Now()}
	for s.id == [8]byte{} {
		_, _ = rand.Read(s.id[:])
	}
	return s
}

const (
	push         = "push"
	fetch        = "fetch"
	listRefs     = "ls_refs"
	approval     = "approval"
	merge        = "merge"
	forgeRequest = "forge.request"
	forgeMerge   = "forge.merge"
)

var roots = []string{push, fetch, approval, merge, "push.advertise", "fetch.advertise", forgeRequest}

// Start returns a zero Trace for disabled, unsampled, unknown or refused roots.
func (r *Recorder) Start(root string) Trace {
	if r == nil || r.queue == nil {
		return Trace{}
	}
	i := slices.Index(roots, root)
	if i < 0 || !sample(r.percent) {
		return Trace{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return Trace{}
	}
	if r.active == activeLimit {
		r.dropped.ActiveLimit++
		return Trace{}
	}
	r.active++
	data := &recording{root: begin(roots[i])}
	for data.id == [16]byte{} {
		_, _ = rand.Read(data.id[:])
	}
	return Trace{request: &request{owner: r, data: data}}
}

// Rename allows the two refinements learned after a request has started.
func (t Trace) Rename(name string) {
	if t.request == nil {
		return
	}
	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	if t.data == nil || t.owner.stopped {
		return
	}
	root := &t.data.root
	switch {
	case root.name == fetch && name == listRefs:
		root.name = listRefs
	case root.name == forgeRequest && name == forgeMerge:
		root.name = forgeMerge
	}
}

const (
	ordinary = iota
	git
	store
	commit
	publication
	cas
	forge
)

const storeRequest = "store.request"

// Match names to constants even on success. A short label could be a substring
// of a much larger request buffer containing sensitive data.
var groups = [...]struct {
	limit int
	names []string
}{
	ordinary: {18, []string{"queue.push_turn", "queue.push_slot", "queue.read_slot", "cache.wait", "reconcile"}},
	git: {25, []string{
		"git.cat-file", "git.diff", "git.for-each-ref", "git.fsck", "git.index-pack", "git.last-modified",
		"git.log", "git.ls-tree", "git.merge-base", "git.pack-objects", "git.receive-pack", "git.rev-list", "git.rev-parse", "git.upload-pack", "git.other",
	}},
	store:       {48, []string{storeRequest}},
	commit:      {24, nil},
	publication: {6, []string{"wal.publish"}},
	cas:         {6, []string{"manifest.cas"}},
	forge:       {spanLimit - 1, []string{"storage.call", "postgres.transaction"}},
}

// Step starts a direct child with an allowed name. Unknown names record nothing.
func (t Trace) Step(name string) Span {
	if t.request != nil {
		if t.commitRequests && name == storeRequest {
			return t.CommitRequest()
		}
		for group, g := range groups {
			if i := slices.Index(g.names, name); i >= 0 {
				return t.start(group, g.names[i])
			}
		}
	}
	return Span{}
}

// CommitRequest starts a store.request for an entry upload, a manifest CAS or
// its read-back. Pack and review node uploads use the ordinary store budget.
func (t Trace) CommitRequest() Span {
	if t.request == nil {
		return Span{}
	}
	return t.start(commit, storeRequest)
}

func (t Trace) start(group int, name string) Span {
	r := t.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || t.discarded {
		return Span{}
	}
	d := t.data
	if d == nil {
		r.dropped.Sealed++
		return Span{}
	}
	root := d.root.name
	if (group == forge) != (root == forgeRequest || root == forgeMerge) {
		return Span{}
	}
	if group >= commit && group <= cas && root != push && root != approval && root != merge {
		return Span{}
	}
	if t.used[group] == groups[group].limit || d.n == spanLimit-1 {
		// Defer accounting until we know this isn't a successful empty probe.
		t.excess++
		return Span{}
	}
	t.used[group]++
	index := d.n
	d.children[index] = begin(name)
	d.n++
	return Span{t.request, index}
}

// Transaction records the duration that the forge learns only after a
// PostgreSQL transaction ends, including the wait for a connection.
func (t Trace) Transaction(took time.Duration) {
	t.Step("postgres.transaction").finish(&took)
}

// End finishes the step once. The request may already have sealed its trace.
func (s Span) End() { s.finish(nil) }

func (s Span) finish(took *time.Duration) {
	t := s.request
	if t == nil {
		return
	}
	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	if t.data == nil || t.owner.stopped {
		return
	}
	child := &t.data.children[s.index]
	if child.end.IsZero() {
		child.end = time.Now()
		if took != nil {
			child.start = child.end.Add(-*took)
		}
	}
}

const resultError = "error"

var (
	pushResults   = []string{"committed", "conflict", "denied", "unknown_outcome", resultError, "busy", "rejected", "canceled"}
	fetchResults  = []string{"ok", "busy", "rejected", "canceled", resultError}
	reviewResults = []string{"committed", "replayed", "denied", "conflict", "unknown_outcome", resultError}
)

func allowedResult(root, result string) string {
	var allowed []string
	switch root {
	case push:
		allowed = pushResults
	case fetch, listRefs:
		allowed = fetchResults
	case approval, merge:
		allowed = reviewResults
	default:
		return ""
	}
	if i := slices.Index(allowed, result); i >= 0 {
		return allowed[i]
	}
	return resultError
}

// End seals and queues the trace once, without waiting for unfinished children
// or a free queue slot. A failed transfer can still have committed its push.
// An empty result on a successful push identifies the Git credential probe.
func (t Trace) End(result string, failed bool) {
	if t.request == nil {
		return
	}
	r := t.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	d := t.data
	if d == nil {
		return
	}
	t.data = nil
	r.active--
	if r.stopped {
		return
	}
	if d.root.name == push && result == "" && !failed {
		t.discarded = true
		return
	}
	d.root.end = time.Now()
	d.result = allowedResult(d.root.name, result)
	d.failed = failed
	r.dropped.SpanLimit += t.excess
	// An unfinished child has no interval to export. Count it once here,
	// regardless of when (or whether) its End runs.
	var complete uint8
	for _, child := range d.children[:d.n] {
		if !child.end.IsZero() {
			d.children[complete] = child
			complete++
		}
	}
	clear(d.children[complete:d.n])
	r.dropped.Sealed += uint64(d.n - complete)
	d.n = complete
	select {
	case r.queue <- d:
	default:
		r.dropped.QueueFull += uint64(1 + d.n)
	}
}
