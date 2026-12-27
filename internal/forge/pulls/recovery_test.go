package pulls_test

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// manyMerges sends each request to the storage of the operation that it names.
type manyMerges []*mergeStorage

func (m manyMerges) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return // The pod was stopped during the request.
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	for _, s := range m {
		if id := s.op.Binding.OperationId; strings.Contains(r.URL.Path, id) || bytes.Contains(body, []byte(id)) {
			s.ServeHTTP(w, r)
			return
		}
	}
	refuse(http.StatusNotFound, "")(w, r)
}

// barrier holds the first lookup of every operation until all pods have sent one, so
// that they all recover it at once.
type barrier struct {
	pods int

	mu      sync.Mutex
	arrived map[string]map[int]bool // the pods, by operation
	all     map[string]chan struct{}
}

func (b *barrier) wait(ctx context.Context, op string, pod int) {
	b.mu.Lock()
	if b.all[op] == nil {
		b.arrived[op], b.all[op] = map[int]bool{}, make(chan struct{})
	}
	all := b.all[op]
	if !b.arrived[op][pod] {
		b.arrived[op][pod] = true
		if len(b.arrived[op]) == b.pods {
			close(all)
		}
	}
	b.mu.Unlock()
	select {
	case <-all:
	case <-ctx.Done():
	}
}

// pod runs a MergeRecovery with its own connections until stop, which waits for it.
func pod(t *testing.T, db *sql.DB, srv *httptest.Server) (stop func()) {
	t.Helper()
	c := client.New(srv.URL, func(context.Context) (string, error) {
		t.Error("the token source ran")
		return dispatchToken, nil
	}, srv.Client())
	r := pulls.NewMergeRecovery(db, c, mergeCredential, slog.New(slog.DiscardHandler))
	r.SetEvery(50 * time.Millisecond)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { r.Run(ctx) })
	stop = sync.OnceFunc(func() {
		cancel()
		wg.Wait()
	})
	t.Cleanup(stop)
	return stop
}

// waitPending waits until n merges are pending.
func waitPending(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		ops, _ := mustPending(t, db, pulls.MergeCursor{}, 100)
		if len(ops) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d merges are pending, want %d", len(ops), n)
		}
	}
}

// Three pods recover the same merges at once, which the barrier forces. Each merge gets the outcome that
// storage recorded, and those that storage can't end stay pending without delaying
// the others.
func TestMergeRecoveryPods(t *testing.T) {
	db, cfg := newDatabase(t)
	ops := reserveMerges(t, db, 9)
	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`)

	storages := make(manyMerges, len(ops))
	want := make([]string, len(ops)) // of the pull request
	for i, op := range ops {
		storages[i] = &mergeStorage{t: t, op: op}
		switch i % 3 {
		case 0: // As after a restore. The first in the order is one of these.
			storages[i].cancel = refuse(http.StatusConflict, client.CodeMergeRefused)
			want[i] = "merging"
		case 1:
			storages[i].hold(storageapiv1.Committed)
			want[i] = "merged"
		case 2:
			want[i] = "open"
		}
	}

	// No merge can be settled before every pod has asked for its receipt. Each pod has
	// its own server, which tells the barrier who asks.
	stops := make([]func(), 3)
	b := barrier{pods: len(stops), arrived: map[string]map[int]bool{}, all: map[string]chan struct{}{}}
	for i := range stops {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				b.wait(r.Context(), path.Base(r.URL.Path), i)
			}
			storages.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		stops[i] = pod(t, connect(t, cfg), srv)
	}
	waitPending(t, db, 3)
	for _, stop := range stops {
		stop()
	}

	for i, op := range ops {
		if got := mustGet(t, db, op.Binding.PullRequestId); got.State != want[i] || got.Version.ID != op.Binding.VersionId {
			t.Errorf("merge %d: the pull request is %s at %s, want %s at %s", i, got.State, got.Version.ID, want[i], op.Binding.VersionId)
		}
	}
}

// A pod stops during a cancellation whose reply it never reads. The merge stays
// pending, and the next pod finds the receipt.
func TestMergeRecoveryRestart(t *testing.T) {
	db, cfg := newDatabase(t)
	op := reserveNew(t, db, 1)
	exec(t, db, `UPDATE margit_collaboration.merge_operations SET deadline = now() - interval '1 second'`)
	s := &mergeStorage{t: t, op: op}
	recorded, release := make(chan struct{}), make(chan struct{})
	s.cancel = func(http.ResponseWriter, *http.Request) {
		s.hold(receiptCanceled)
		close(recorded)
		<-release
	}
	srv := httptest.NewTLSServer(manyMerges{s})
	defer srv.Close()
	defer close(release)

	stop := pod(t, connect(t, cfg), srv)
	select {
	case <-recorded:
	case <-time.After(30 * time.Second):
		t.Fatal("no cancellation")
	}
	stop()
	s.want("first pod", "get cancel")
	wantOperations(t, db, "pending")

	pod(t, connect(t, cfg), srv)
	waitPending(t, db, 0)
	s.want("second pod", "get")
	wantOperations(t, db, string(receiptCanceled))
	if got := mustGet(t, db, op.Binding.PullRequestId); got.State != "open" {
		t.Errorf("the pull request is %s, want open", got.State)
	}
}
