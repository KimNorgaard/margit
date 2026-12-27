package storageapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// Responses that wait for slow clients share one bound. A large response past
// it gets 429, a small one still goes out, and the room comes back when the
// slow client leaves.
func TestWaitingResponsesBound(t *testing.T) {
	e := newEnv(t, builtin.New())
	e.org("acme")
	src := e.source(e.repo("acme", "app", false))
	blob := src.blob("x")
	lines := make([]string, 2500)
	for i := range lines {
		lines[i] = fmt.Sprintf("100644 blob %s\t%04d%s", blob, i, strings.Repeat("n", 3000))
	}
	src.push("refs/heads/main", src.commit(src.tree(lines...)))
	const large = "/-/api/v1/repos/acme/app/tree"

	size := int64(len(e.do("GET", large, "appreader", "").body))
	defer storageapi.SetMaxWaiting(size * 3 / 2)()

	// The slow client reads the headers and nothing more. The rest is far
	// larger than the socket buffers.
	req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+large, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer appreader")
	slow, err := (&http.Transport{}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Body.Close() }()
	if slow.StatusCode != http.StatusOK {
		t.Fatalf("slow client got %d", slow.StatusCode)
	}

	r := e.do("GET", large, "appreader", "")
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "10" || !r.close {
		t.Fatalf("large response past the bound = %d, Retry-After %q, close %v, want 429, 10 and a closed connection",
			r.status, r.header.Get("Retry-After"), r.close)
	}
	var msg storageapiv1.Error
	if err := json.Unmarshal(r.body, &msg); err != nil || msg.Message == "" {
		t.Fatalf("429 body %s isn't an error: %v", r.body, err)
	}
	if r := e.do("GET", "/-/api/v1/repos/acme/app", "appreader", ""); r.status != http.StatusOK {
		t.Errorf("small response past the bound = %d, want 200", r.status)
	}

	_ = slow.Body.Close()
	deadline := time.Now().Add(10 * time.Second)
	for e.do("GET", large, "appreader", "").status != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatal("the room didn't come back after the slow client left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A patch past the bound is refused after its commits are known.
func TestWaitingPatchRefused(t *testing.T) {
	c := newComparison(t)
	big := c.src.commit(c.src.tree("100644 blob "+c.src.blob(strings.Repeat("0123456789abcdef\n", 512<<10/17))+"\tbig"), c.mb)
	c.src.push("refs/heads/big", big)
	defer storageapi.SetMaxWaiting(0)()

	for _, path := range []string{"/-/api/v1/repos/acme/app/compare?base=" + c.b1 + "&head=" + big, filePatchPath + fileQuery(c.b1, big, "big", "")} {
		r := c.get(t, path, "text/plain")
		if r.status != http.StatusTooManyRequests {
			t.Errorf("%s: status %d, want 429", path, r.status)
		}
		c.wantPatchCommits(t, r)
	}
}
