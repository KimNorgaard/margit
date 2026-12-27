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
