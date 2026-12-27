package webui_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const reviewPath = "/acme/secret/pulls/" + pullID

// reviewPod returns a pod whose pull request page shows got or fails with err,
// a signed-in browser and the last request for a review.
func reviewPod(t *testing.T, got *webui.Review, err *error) (*authEnv, *pullStore, http.Handler, browser, *webui.DiffRequest) {
	t.Helper()
	e, s, b, last := newAuthEnv(t), newPullStore(), browser{}, &webui.DiffRequest{}
	s.details.VersionID = versionID
	read := readReview(got, err)
	e.auth.ReadReview = func(ctx context.Context, c *client.Client, r webui.DiffRequest) (webui.Review, error) {
		*last = r
		return read(ctx, c, r)
	}
	pod := e.pullPod(s)
	e.signIn(t, b)
	return e, s, pod, b, last
}

func readReview(got *webui.Review, err *error) func(context.Context, *client.Client, webui.DiffRequest) (webui.Review, error) {
	return func(context.Context, *client.Client, webui.DiffRequest) (webui.Review, error) { return *got, *err }
}

func newReview() *webui.Review {
	return &webui.Review{
		Changes: &storageapiv1.Comparison{AheadBy: 5, Commits: []storageapiv1.Commit{
			commit(5, "third <b>\n\nBody.", oid(4)), commit(4, "merge", oid(3), oid(1)), commit(3, "root"),
		}},
		Patch: []byte(smallPatch),
	}
}

func TestReview(t *testing.T) {
	var err error
	got := newReview()
	_, _, pod, b, last := reviewPod(t, got, &err)

	w, body := b.get(t, pod, reviewPath)
	want := webui.DiffRequest{Org: "acme", Repo: "secret", ID: pullID, Version: versionID}
	if w.Code != http.StatusOK || *last != want {
		t.Errorf("status %d, read %+v, want %+v", w.Code, *last, want)
	}
	contains(
		t, body, `<a href="`+reviewPath+`" aria-current="true">All commits</a>`, "2 older commits aren't listed.",
		"<bdi>third &lt;b&gt;</bdi>", `<a href="/acme/secret/commit/`+oid(4)+`"><code>`,
		`<a href="/acme/secret/blob/f?ref=`+oid(5)+`">View file</a>`, `<table class="unified"`, "Why?\nReally.</div>",
	)
	if strings.Contains(body, "Merge commit") || strings.Contains(body, "one by one") {
		t.Error("the page has a notice for a merge commit or a link for a large diff")
	}

	// One commit, with its own file links.
	page := href(t, body, "merge")
	want.Commit = oid(4)
	_, body = b.get(t, pod, page)
	if page != reviewPath+"?commit="+oid(4) || *last != want {
		t.Errorf("%s: read %+v, want %+v", page, *last, want)
	}
	contains(
		t, body, `<a href="`+page+`" aria-current="true"><bdi>merge</bdi></a>`, "<strong>Merge commit.</strong>",
		`<a href="`+reviewPath+`">All commits</a>`, `<a href="/acme/secret/blob/f?ref=`+oid(4)+`">View file</a>`,
	)

	got.Patch = nil
	_, body = b.get(t, pod, reviewPath+"?commit="+oid(3))
	contains(t, body, "no parent to compare with")
}

// Each link changes one choice and keeps the others, also the page of comments.
func TestReviewLinks(t *testing.T) {
	var err error
	_, s, pod, b, _ := reviewPod(t, newReview(), &err)
	s.next = "next"
	_, body := b.get(t, pod, reviewPath+"?commit="+oid(4)+"&cursor=c&diff=split&wrap=1&x=y")
	for label, want := range map[string]url.Values{
		"All commits":        {"cursor": {"c"}, "diff": {"split"}, "wrap": {"1"}},
		"merge":              {"commit": {oid(4)}, "cursor": {"c"}, "diff": {"split"}, "wrap": {"1"}},
		"third":              {"commit": {oid(5)}, "cursor": {"c"}, "diff": {"split"}, "wrap": {"1"}},
		"Unified":            {"commit": {oid(4)}, "cursor": {"c"}, "wrap": {"1"}},
		"Current discussion": {"commit": {oid(4)}, "diff": {"split"}, "wrap": {"1"}},
		"Newer":              {"commit": {oid(4)}, "cursor": {"next"}, "diff": {"split"}, "wrap": {"1"}},
	} {
		u, err := url.Parse(href(t, body, label))
		if err != nil || u.Path != reviewPath || u.Query().Encode() != want.Encode() {
			t.Errorf("%s links to %v, %v, want %s", label, u, err, want.Encode())
		}
	}

	// Unknown values aren't repeated in the link of every commit.
	_, body = b.get(t, pod, reviewPath+"?wrap=junk&diff=junk&path=junk&old_path=junk")
	if strings.Contains(body, "junk") {
		t.Error("a link repeats an unknown value")
	}
}

func TestReviewErrors(t *testing.T) {
	var err error
	got := newReview()
	e, s, pod, b, _ := reviewPod(t, got, &err)

	// The comments stay readable without a diff.
	all := *got
	for name, tt := range map[string]struct {
		review webui.Review
		want   string
		logged bool
		linked bool // to the changed files, which can be read one by one
	}{
		"can't compare": {webui.Review{Err: refused(422)}, "Compare them with git.", false, false},
		"large patch":   {webui.Review{Changes: all.Changes, Err: refused(422)}, "larger than 1 MiB", false, true},
		"busy":          {webui.Review{Err: refused(429)}, "can&#39;t be read right now", true, false},
		"outage":        {webui.Review{Changes: all.Changes, Err: errors.New("step failed")}, "can&#39;t be read right now", true, true},
		"not UTF-8":     {webui.Review{Changes: all.Changes, Patch: []byte("a\xff")}, "valid UTF-8", false, true},
		"no changes":    {webui.Review{Changes: all.Changes}, "No files are changed.", false, false},
	} {
		*got = tt.review
		e.logs.Reset()
		w, body := b.get(t, pod, reviewPath)
		if w.Code != http.StatusOK || showsPatch(body) || strings.Contains(e.logs.String(), "without a diff") != tt.logged {
			t.Errorf("%s: status %d, want 200 without a diff, log:\n%s", name, w.Code, e.logs.String())
		}
		contains(t, body, tt.want, "Why?\nReally.</div>")
		if linked := strings.Contains(body, `<a href="`+changesPath+`">Open the changed files`); linked != tt.linked {
			t.Errorf("%s: link to the changed files: %v", name, linked)
		}
	}

	*got = all
	for status, want := range map[int]int{401: 401, 403: 404, 404: 404, 429: 503} {
		err = refused(status)
		if w, body := b.get(t, pod, reviewPath); w.Code != want || strings.Contains(body, "Really.") {
			t.Errorf("review refused with %d: status %d, want %d without the record", status, w.Code, want)
		}
	}

	// The selected commit can be gone after a refresh.
	err = refused(http.StatusConflict)
	w, body := b.get(t, pod, reviewPath+"?commit="+oid(4))
	if got := href(t, body, "Show the current version"); w.Code != http.StatusNotFound || got != reviewPath {
		t.Errorf("unlisted commit: status %d, link to %q", w.Code, got)
	}

	err = nil
	calls := s.calls
	for _, query := range []string{"commit=", "commit=main", "commit=" + oid(4)[1:], "commit=" + oid(4) + "&commit=" + oid(4)} {
		if w, _ := b.get(t, pod, reviewPath+"?"+query); w.Code != http.StatusNotFound || s.calls != calls {
			t.Errorf("%s: status %d, %d reads, want 404 and none", query, w.Code, s.calls-calls)
		}
	}
}
