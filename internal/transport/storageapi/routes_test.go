package storageapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
)

// TestRoutesWrapped sends an anonymous request to every route, with an
// authorizer that denies and records each check. A route that reaches its
// handler without a check, or checks another action than it declares, fails.
// The store holds acme/app, so a per-item route has an item to check.
func TestRoutesWrapped(t *testing.T) {
	var checked []authz.Action
	deny := authz.Func(func(_ context.Context, _ authn.Principal, _ string, act authz.Action, _ authz.Resource) (bool, error) {
		checked = append(checked, act)
		return false, nil
	})
	s := fake.New(nil)
	// The claim doesn't decode, so the item is checked as private.
	if _, err := s.Put(t.Context(), "names/acme/app", strings.NewReader("claim"), 5, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	h := New(Config{GiteaStatus: true, Store: s, Guard: wal.NewGuard(s, nil), Names: names.NewCache(s), Authn: authn.Anonymous, Authz: deny, Log: slog.New(slog.DiscardHandler), ReadSlots: make(chan struct{}, 1)})
	if len(routes) == 0 {
		t.Fatal("no routes")
	}
	for _, rt := range routes {
		method, path, ok := strings.Cut(rt.pattern, " ")
		if !ok || !strings.HasPrefix(path, "/-/api/v1/") && !giteaRoute(rt.pattern) {
			t.Errorf("%q: pattern needs a method and a known API path", rt.pattern)
			continue
		}
		// Without a principal there is no action to check.
		if rt.serve == nil || (rt.act == 0) != rt.caller.byForge() || rt.kind == 0 || rt.caller == 0 {
			t.Errorf("%q: missing handler, action, kind or caller", rt.pattern)
			continue
		}
		path = strings.NewReplacer("{org}", "acme", "{repo}", "app", "{ref...}", "heads/main", "{path...}", "docs", "{oid}", strings.Repeat("a", 40), "{commit}", strings.Repeat("a", 40), "{sha}", strings.Repeat("a", 40), "{seq}", "1", "{id}", "01JF0000000000000000000000", "{pull_request_id}", "01JF0000000000000000000000", "{version_id}", "01JF0000000000000000000000", "{fingerprint}", strings.Repeat("a", 43), "{operation_id}", "01JF0000000000000000000000").Replace(path)
		checked = nil
		w := httptest.NewRecorder()
		body := "{}"
		if method == http.MethodGet {
			body = ""
		}
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
		switch {
		case rt.caller == signedIn, rt.caller.byForge():
			// A caller without credentials is refused before any lookup or check.
			if w.Code != http.StatusUnauthorized || len(checked) != 0 {
				t.Errorf("%q: status %d, checks %v, want 401 before any check", rt.pattern, w.Code, checked)
			}
		case rt.kind == perItem:
			// The denied item is left out, and the list is empty.
			if w.Code != http.StatusOK || len(checked) != 1 || checked[0] != rt.act || strings.Contains(w.Body.String(), "app") {
				t.Errorf("%q: status %d, checks %v, body %s, want 200 after one check of %v", rt.pattern, w.Code, checked, w.Body, rt.act)
			}
		default:
			if w.Code != http.StatusUnauthorized || len(checked) != 1 || checked[0] != rt.act {
				t.Errorf("%q: status %d, checks %v, want 401 after one check of %v", rt.pattern, w.Code, checked, rt.act)
			}
		}
	}
}

// stubAuthn answers every request with p and err.
type stubAuthn struct {
	p   authn.Principal
	err error
}

func (s stubAuthn) Authenticate(*http.Request) (authn.Principal, string, error) {
	return s.p, "", s.err
}

// TestPathsNotLogged refuses and fails a request to every route, and checks
// that each log line names the route's pattern and nothing from the path. The
// recorder has no read deadline, so closeUnread logs a line for each request.
func TestPathsNotLogged(t *testing.T) {
	const marker = "7f3a"
	fill := strings.NewReplacer("{org}", "org-"+marker, "{repo}", "repo-"+marker, "{ref...}", "heads/"+marker, "{path...}", marker+"%0Aforged", "{oid}", marker, "{commit}", marker, "{sha}", marker, "{seq}", marker, "{id}", marker, "{pull_request_id}", marker, "{version_id}", marker, "{fingerprint}", marker, "{operation_id}", marker)
	alice := authn.Principal{Subject: "alice", TokenID: "T1"}
	revoked := &authn.RefusedError{Subject: "alice", TokenID: "T1", Reason: "is revoked"}
	for name, a := range map[string]stubAuthn{
		"fails":   {err: errors.New("revocations unreadable")},
		"refused": {err: fmt.Errorf("%w: %w", authn.ErrUnauthenticated, revoked)},
		"denied":  {p: alice},
	} {
		send := func(method, path string) string {
			var log strings.Builder
			s := fake.New(nil)
			h := New(Config{GiteaStatus: true, Store: s, Guard: wal.NewGuard(s, nil), Names: names.NewCache(s), Authn: a, Authz: authz.DenyAll, Log: slog.New(slog.NewTextHandler(&log, nil)), ReadSlots: make(chan struct{}, 1)})
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader("{}")))
			return log.String()
		}
		check := func(route, got string) {
			t.Helper()
			for line := range strings.Lines(got) {
				if !strings.Contains(line, "route="+route+" ") {
					t.Errorf("%s: line %q, want route=%s", name, line, route)
				}
			}
			if got == "" || strings.Contains(got, marker) || strings.Contains(got, "forged") {
				t.Errorf("%s: %s: log %q, want lines without the path", name, route, got)
			}
		}
		for _, rt := range routes {
			method, path, _ := strings.Cut(rt.pattern, " ")
			got := send(method, fill.Replace(path))
			check(fmt.Sprintf("%q", rt.pattern), got)

			// A list checks each item and denies none here, because it is empty. A
			// route for the forge alone never learns who sent a token.
			if name != "fails" && !rt.caller.byForge() && (name != "denied" || rt.kind != perItem) && !strings.Contains(got, "subject=alice token_id=T1") {
				t.Errorf("%s: %q: log %q, want the subject and token ID", name, rt.pattern, got)
			}
		}
		check(unmatched, send(http.MethodPost, "/-/api/v1/"+marker+"%0Aforged"))
	}
}

// TestErrorLineBreaksEscaped decodes the JSON record, so it sees the value
// before the log handler's own escaping.
func TestErrorLineBreaksEscaped(t *testing.T) {
	var log strings.Builder
	h := &handler{Config: Config{Log: slog.New(slog.NewJSONHandler(&log, nil))}}
	w := httptest.NewRecorder()
	h.fail(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/api/v1/caller", nil), errors.New("read a\r\nb\nc\rd: store down"))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status %d, want 500", w.Code)
	}
	var rec struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(log.String()), &rec); err != nil {
		t.Fatalf("log %q: %v", log.String(), err)
	}
	if want := `read a\r\nb\nc\rd: store down`; rec.Error != want {
		t.Errorf("error %q, want %q", rec.Error, want)
	}
}

// TestReadSelfRoute fails for any other route that declares ReadSelf, because
// the built-in authorizer grants it to every signed-in caller.
func TestReadSelfRoute(t *testing.T) {
	var got []string
	for _, rt := range routes {
		if rt.act != authz.ReadSelf {
			continue
		}
		got = append(got, rt.pattern)
		if rt.kind != host || rt.caller != signedIn {
			t.Errorf("%q: kind %d and caller %d, want the host and a signed-in caller", rt.pattern, rt.kind, rt.caller)
		}
	}
	if want := []string{"GET /api/v1/version", "GET /-/api/v1/caller"}; !slices.Equal(got, want) {
		t.Errorf("ReadSelf routes %q, want %q", got, want)
	}
}

// TestWriteSelfRoutes fails for any other route that declares WriteSelf, because
// the built-in authorizer grants it to everyone who can write to a repository.
func TestWriteSelfRoutes(t *testing.T) {
	var got []string
	for _, rt := range routes {
		if rt.act == authz.WriteSelf {
			got = append(got, rt.pattern)
			if rt.caller != signedIn {
				t.Errorf("%q: caller %d, want a signed-in one", rt.pattern, rt.caller)
			}
		}
	}
	want := []string{"GET /-/api/v1/signer-keys", "POST /-/api/v1/signer-keys", "DELETE /-/api/v1/signer-keys/{fingerprint}"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestUseCaseErrorConflict covers the rows no request can reach on demand: a
// manifest that changed between the use case's read and its CAS, an unknown
// outcome whose read-back failed, and an error the table doesn't list.
func TestUseCaseErrorConflict(t *testing.T) {
	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	for err, want := range map[error]int{
		fmt.Errorf("setvisibility: acme/app: %w", wal.ErrConflict):                      http.StatusConflict,
		errors.New("something else"):                                                    http.StatusInternalServerError,
		fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, objectstore.ErrNotFound): http.StatusServiceUnavailable,
		fmt.Errorf("%w: read back: %w", wal.ErrUnknownOutcome, wal.ErrStale):            http.StatusServiceUnavailable,
	} {
		w := httptest.NewRecorder()
		h.useCaseError(w, httptest.NewRequestWithContext(t.Context(), "PATCH", "/-/api/v1/repos/acme/app", nil), err)
		if w.Code != want {
			t.Errorf("%v: status %d, want %d", err, w.Code, want)
		}
	}
}
