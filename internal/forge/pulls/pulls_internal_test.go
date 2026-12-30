package pulls

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// Nothing listens at the storage URL, so a request that gets a slot is a 503
// with another message.
func TestHandlerBusy(t *testing.T) {
	h, ok := NewHandler(nil, client.New("https://127.0.0.1:1", nil, nil), "", "", [32]byte{1}, false, false, slog.New(slog.DiscardHandler)).(*handler)
	if !ok {
		t.Fatal("NewHandler returned another type")
	}
	for range maxRequests {
		h.slots <- struct{}{}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, PathPrefix+"repos/acme/app/pulls/x", nil)
	r.Header.Set("Authorization", "Bearer x")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if want := `{"message":"the server is busy, try again later"}`; w.Code != http.StatusServiceUnavailable || w.Body.String() != want {
		t.Errorf("status %d, %s, want 503, %s", w.Code, w.Body, want)
	}
	if len(h.slots) != maxRequests {
		t.Errorf("%d slots taken, want %d", len(h.slots), maxRequests)
	}
}

// The database holds digests in this encoding, so a retry of an older request
// must still match.
func TestOpenDigest(t *testing.T) {
	want := sha512.Sum384([]byte("open\x00refs/heads/topic\x00refs/heads/main\x00Add search"))
	got := OpenRequest{Title: "Add search", SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main"}.digest()
	if !bytes.Equal(got, want[:]) {
		t.Errorf("got %x, want %x", got, want)
	}

	// An open from before descriptions must match the first form.
	want = sha512.Sum384([]byte("open\x00refs/heads/topic\x00refs/heads/main\x00Add search\x00Why"))
	got = OpenRequest{Title: "Add search", Description: "Why", SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main"}.digest()
	if !bytes.Equal(got, want[:]) {
		t.Errorf("with a description: got %x, want %x", got, want)
	}
}

// As in TestOpenDigest.
func TestEditDigest(t *testing.T) {
	want := sha512.Sum384([]byte("description\x00pull\x0012\x00Why"))
	got := EditRequest{RepositoryID: "repository", PullRequestID: "pull", Revision: 12, Description: "Why"}.digest()
	if !bytes.Equal(got, want[:]) {
		t.Errorf("got %x, want %x", got, want)
	}
}

// As in TestOpenDigest.
func TestCloseDigest(t *testing.T) {
	want := sha512.Sum384([]byte("close\x00pull\x00version"))
	got := CloseRequest{Version: VersionRef{RepositoryID: "repository", PullRequestID: "pull", VersionID: "version"}}.digest()
	if !bytes.Equal(got, want[:]) {
		t.Errorf("got %x, want %x", got, want)
	}
}

// As in TestOpenDigest.
func TestRefreshDigest(t *testing.T) {
	want := sha512.Sum384([]byte("refresh\x00pull\x00version"))
	got := RefreshRequest{Version: VersionRef{RepositoryID: "repository", PullRequestID: "pull", VersionID: "version"}, SourceOID: "x"}.digest()
	if !bytes.Equal(got, want[:]) {
		t.Errorf("got %x, want %x", got, want)
	}
}

// As in TestOpenDigest. The names and the login can differ in a retry.
func TestMergeDigest(t *testing.T) {
	want := sha512.Sum384([]byte("merge\x00pull\x00version"))
	r := MergeRequest{
		Version: VersionRef{RepositoryID: "repository", PullRequestID: "pull", VersionID: "version"},
		Actor:   Actor{AccountID: "account", Subject: "subject"}, Org: "org", Repo: "repo", ForgeClientID: "forge",
	}
	if got := r.digest(); !bytes.Equal(got, want[:]) {
		t.Errorf("got %x, want %x", got, want)
	}
}

// The API's limits on refs keep every binding below the limit, so no request can
// show this.
func TestCheckBinding(t *testing.T) {
	b := &margitv1.MergeBinding{SourceRef: make([]byte, 3000)}
	b.TargetRef = make([]byte, maxBinding-proto.Size(b)-3) // The tag and the length take 3 bytes.
	if n, err := proto.Size(b), checkBinding(b); n != maxBinding || err != nil {
		t.Errorf("%d bytes: got %v, want no error at %d", n, err, maxBinding)
	}
	b.TargetRef = append(b.TargetRef, 0)
	if n, err := proto.Size(b), checkBinding(b); n != maxBinding+1 || !errors.Is(err, ErrBindingTooLarge) {
		t.Errorf("%d bytes: got %v, want ErrBindingTooLarge", n, err)
	}
}

// As in TestOpenDigest. The first form is older than replies, so it has no
// field for the parent.
func TestCommentDigest(t *testing.T) {
	r := CommentRequest{Version: VersionRef{RepositoryID: "repository", PullRequestID: "pull", VersionID: "version"}, Body: "Why?"}
	want := sha512.Sum384([]byte("comment\x00pull\x00version\x00Why?"))
	if got := r.digest(); !bytes.Equal(got, want[:]) {
		t.Errorf("comment: got %x, want %x", got, want)
	}
	r.ParentID = "parent"
	want = sha512.Sum384([]byte("reply\x00pull\x00version\x00parent\x00Why?"))
	if got := r.digest(); !bytes.Equal(got, want[:]) {
		t.Errorf("reply: got %x, want %x", got, want)
	}
	r.ParentID = ""
	r.Position = Position{Path: "a/\xff", Side: "old", Line: 12}
	want = sha512.Sum384([]byte("line-comment\x00pull\x00version\x00a/\xff\x00old\x0012\x00Why?"))
	if got := r.digest(); !bytes.Equal(got, want[:]) {
		t.Errorf("line comment: got %x, want %x", got, want)
	}
}

func TestNewID(t *testing.T) {
	// The form that the tables require.
	form := regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	for ms, want := range map[int64]string{
		0:             "0000000000",
		1469918176385: "01ARYZ6S41",
		1<<48 - 1:     "7ZZZZZZZZZ",
	} {
		at := time.UnixMilli(ms)
		a, b := newID(at), newID(at)
		if !form.MatchString(a) || a[:10] != want {
			t.Errorf("%d ms: got %q, want a ULID that starts with %s", ms, a, want)
		}
		if a == b {
			t.Errorf("%d ms: got %q twice", ms, a)
		}
	}
}

// A caller who lost access during the publication doesn't learn that somebody
// closed or refreshed the pull request.
func TestRefreshedSuperseded(t *testing.T) {
	const repositoryID, otherID = "01JR0000000000000000000001", "01JR0000000000000000000002"
	for name, tt := range map[string]struct {
		status int
		id     string
		want   int // 0 is an error without a refusal, which becomes a 503
	}{
		"access":             {http.StatusOK, repositoryID, http.StatusConflict},
		"lost access":        {http.StatusForbidden, "", http.StatusForbidden},
		"repository hidden":  {http.StatusNotFound, "", http.StatusNotFound},
		"another repository": {http.StatusOK, otherID, 0},
	} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reads++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"id":"` + tt.id + `"}`))
			}))
			defer srv.Close()

			c := call{client: client.New(srv.URL, nil, srv.Client()), org: "acme", repo: "app"}
			pr, err := c.refreshed(t.Context(), repositoryID, PullRequest{}, ErrSuperseded)
			got := 0
			if ref, ok := errors.AsType[*refusal](err); ok {
				got = ref.status
			}
			if err == nil || pr != (PullRequest{}) || got != tt.want {
				t.Errorf("got %+v, %v, want no pull request and status %d", pr, err, tt.want)
			}
			if reads != 1 {
				t.Errorf("storage got %d requests, want 1", reads)
			}
		})
	}
}

// Each reason has a message of its own, and only a caller who can still read the
// repository gets it.
func TestStateAnswers(t *testing.T) {
	const repositoryID = "01JR0000000000000000000001"
	seen := map[string]error{}
	for _, reason := range []error{ErrClosed, ErrMerging, ErrMerged, ErrStale, ErrSuperseded} {
		for _, access := range []int{http.StatusOK, http.StatusForbidden} {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(access)
				_, _ = w.Write([]byte(`{"id":"` + repositoryID + `"}`))
			}))
			c := call{client: client.New(srv.URL, nil, srv.Client()), org: "acme", repo: "app"}
			pr, err := c.refreshed(t.Context(), repositoryID, PullRequest{}, reason)
			srv.Close()
			ref, ok := errors.AsType[*refusal](err)
			if !ok || pr != (PullRequest{}) {
				t.Fatalf("%v with access %d: got %+v, %v, want a refusal", reason, access, pr, err)
			}
			if want := errors.Is(reason, ErrMerging) && access == http.StatusOK; errors.Is(err, ErrMerging) != want {
				t.Errorf("%v with access %d: %v wraps ErrMerging: %t, want %t", reason, access, err, !want, want)
			}
			if access != http.StatusOK {
				if ref.status != access {
					t.Errorf("%v: got status %d, want %d", reason, ref.status, access)
				}
				continue
			}
			if other := seen[ref.message]; ref.status != http.StatusConflict || other != nil {
				t.Errorf("%v: got %d %q, want 409 and another message than %v", reason, ref.status, ref.message, other)
			}
			seen[ref.message] = reason
		}
	}
}
