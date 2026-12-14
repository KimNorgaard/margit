package smarthttp_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

// slotEnv serves acme/widgets, with a commit on main, with one read slot.
func slotEnv(t *testing.T) (*env, chan struct{}) {
	t.Helper()
	reads := make(chan struct{}, 1)
	a := allow
	a.reads = reads
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	return e, reads
}

func cloneAsync(t *testing.T, url string) <-chan error {
	t.Helper()
	res := make(chan error, 1)
	go func() {
		out, err := gitErr(t, "", "clone", "-q", url, filepath.Join(t.TempDir(), "c"))
		if err != nil {
			err = fmt.Errorf("%w: %s", err, out)
		}
		res <- err
	}()
	return res
}

// With every read slot held, a fetch waits, and succeeds once a slot frees.
func TestFetchWaitsForReadSlot(t *testing.T) {
	e, reads := slotEnv(t)
	reads <- struct{}{}
	res := cloneAsync(t, e.url+"/acme/widgets")
	notDone(t, res, "the clone")
	<-reads
	if err := <-res; err != nil {
		t.Fatalf("clone after a slot freed: %v", err)
	}
}

// With every read slot held past the wait, a fetch fails, and the server
// answers 429 with Retry-After.
func TestFetchRefusedWhenReadsFull(t *testing.T) {
	defer smarthttp.SetReadWait(200 * time.Millisecond)()
	e, reads := slotEnv(t)
	reads <- struct{}{}
	defer func() { <-reads }()
	if err := <-cloneAsync(t, e.url+"/acme/widgets"); err == nil {
		t.Fatal("a clone succeeded with every read slot held")
	}
	get, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.url+"/acme/widgets/info/refs?service=git-upload-pack", nil)
	if err != nil {
		t.Fatal(err)
	}
	post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url+"/acme/widgets/git-upload-pack", strings.NewReader("0000"))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Content-Type", requestType)
	for _, req := range []*http.Request{get, post} {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "10" || !resp.Close {
			t.Fatalf("%s %s = %d, Retry-After %q, close %v, want 429, 10 and a closed connection",
				req.Method, req.URL.Path, resp.StatusCode, resp.Header.Get("Retry-After"), resp.Close)
		}
	}
}

// A push, its advertisement included, takes no read slot.
func TestPushTakesNoReadSlot(t *testing.T) {
	defer smarthttp.SetReadWait(200 * time.Millisecond)()
	e, reads := slotEnv(t)
	w := work(t, e.url+"/acme/widgets")
	reads <- struct{}{}
	defer func() { <-reads }()
	if err := <-pushAsync(t, w); err != nil {
		t.Fatalf("push with every read slot held: %v", err)
	}
}

// A fetch that reconciles, and one that waits for the exclusive lock behind
// it, hold no read slot, so reads of other repositories go on.
func TestReconcileTakesNoReadSlot(t *testing.T) {
	e, reads := slotEnv(t)
	a := allow
	a.reads = reads
	cold := e.serve(a)
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Times: 2, Fault: fake.Delay(time.Second)})
	first := cloneAsync(t, cold+"/acme/widgets")
	time.Sleep(200 * time.Millisecond)
	second := cloneAsync(t, cold+"/acme/widgets")
	time.Sleep(200 * time.Millisecond)
	select {
	case reads <- struct{}{}:
		<-reads
	default:
		t.Fatal("a fetch holds a read slot while it reconciles or waits for the lock")
	}
	for _, res := range []<-chan error{first, second} {
		if err := <-res; err != nil {
			t.Fatalf("clone: %v", err)
		}
	}
}
