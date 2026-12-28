package webui_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/transport/webui"
	"github.com/KimNorgaard/margit/pkg/client"
)

func TestCloneURL(t *testing.T) {
	srv := httptest.NewServer(newStorage())
	t.Cleanup(srv.Close)
	h := webui.New(client.New(srv.URL, nil, srv.Client()), nil, nil, "https://git.example.com", slog.New(slog.DiscardHandler))
	for target, repo := range map[string]string{
		"/acme/app": "app", "/acme/app/tree/?ref=refs/tags/v1": "app", "/acme/empty": "empty",
		"/acme/app/tree/src": "", "/acme/app/blob/README.md": "", "/acme/app/commits/": "",
	} {
		w, body := get(t, h, target)
		if w.Code != http.StatusOK || strings.Contains(body, "git.example.com") != (repo != "") || strings.Contains(body, "<script") {
			t.Errorf("%s: status %d:\n%s", target, w.Code, body)
		}
		if repo != "" {
			contains(t, body, `value="https://git.example.com/acme/`+repo+`.git" readonly>`)

			// The panel works without the script, which shows the button.
			contains(t, body, `title="Copy URL" hidden>`)
			contains(t, w.Body.String(), "menus.js")
		}
	}
	if _, body := get(t, start(t, newStorage()), "/acme/app"); strings.Contains(body, "Clone") {
		t.Errorf("a clone panel without an address:\n%s", body)
	}
}

func TestPushCommands(t *testing.T) {
	s := newStorage()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	h := webui.New(client.New(srv.URL, nil, srv.Client()), nil, nil, "https://git.example.com", slog.New(slog.DiscardHandler))
	const commands = "<code>git remote add origin https://git.example.com/acme/empty.git\ngit push -u origin HEAD:refs/heads/main</code>"
	_, body := get(t, h, "/acme/empty")
	contains(t, body, commands)
	if _, body := get(t, h, "/acme/app"); strings.Contains(body, "git push") {
		t.Errorf("a repository with commits shows how to push the first one:\n%s", body)
	}
	if _, body := get(t, start(t, s), "/acme/empty"); strings.Contains(body, "git push") {
		t.Errorf("commands without an address:\n%s", body)
	}

	// A shell would run a part of this name.
	for i := range s.repos {
		s.repos[i].DefaultBranch = "refs/heads/$(id)"
	}
	if w, body := get(t, h, "/acme/empty"); w.Code != http.StatusOK || strings.Contains(body, "git push") {
		t.Errorf("status %d with an unusual branch:\n%s", w.Code, body)
	}
}

// A visitor who isn't signed in gets a link to sign in, and the same page for a private
// repository as for a missing one.
func TestNotFoundSignIn(t *testing.T) {
	e := newAuthEnv(t)
	pod := e.pod(e.auth)
	const hint = `sign in</a> to see it.`
	private, body := get(t, pod, "/acme/secret")
	missing, other := get(t, pod, "/acme/nothing")
	contains(t, body, hint, `<a href="/-/login?to=%2Facme%2Fsecret">sign in</a>`)
	if body != strings.ReplaceAll(other, "nothing", "secret") || private.Code != http.StatusNotFound || missing.Code != http.StatusNotFound {
		t.Errorf("status %d and %d, and the pages differ: %v", private.Code, missing.Code, body != other)
	}
	b := browser{}
	e.signIn(t, b)
	if _, body := b.get(t, pod, "/acme/nothing"); strings.Contains(body, hint) {
		t.Error("a signed-in visitor is asked to sign in")
	}
	if _, body := get(t, start(t, newStorage()), "/acme/nothing"); strings.Contains(body, "/-/login") {
		t.Error("a link to sign in without the sign-in flags")
	}
}
