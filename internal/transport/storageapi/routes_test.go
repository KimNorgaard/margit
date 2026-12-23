package storageapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	deny := authz.Func(func(_ context.Context, _ authn.Principal, act authz.Action, _ authz.Resource) (bool, error) {
		checked = append(checked, act)
		return false, nil
	})
	s := fake.New(nil)
	// The claim doesn't decode, so the item is checked as private.
	if _, err := s.Put(t.Context(), "names/acme/app", strings.NewReader("claim"), 5, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	h := New(Config{Store: s, Guard: wal.NewGuard(s, nil), Names: names.NewCache(s), Authn: authn.Anonymous, Authz: deny, Log: slog.New(slog.DiscardHandler), ReadSlots: make(chan struct{}, 1)})
	if len(routes) == 0 {
		t.Fatal("no routes")
	}
	for _, rt := range routes {
		method, path, ok := strings.Cut(rt.pattern, " ")
		if !ok || !strings.HasPrefix(path, "/-/api/v1/") {
			t.Errorf("%q: pattern needs a method and a path under /-/api/v1/", rt.pattern)
			continue
		}
		if rt.serve == nil || rt.act == 0 || rt.kind == 0 || rt.caller == 0 {
			t.Errorf("%q: missing handler, action, kind or caller", rt.pattern)
			continue
		}
		path = strings.NewReplacer("{org}", "acme", "{repo}", "app", "{ref...}", "heads/main", "{path...}", "docs", "{oid}", strings.Repeat("a", 40), "{seq}", "1", "{id}", "01JF0000000000000000000000").Replace(path)
		checked = nil
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader("{}")))
		switch {
		case rt.caller == signedIn:
			// An anonymous caller is refused before any lookup or check.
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

// TestReadSelfRoute fails for any other route that declares ReadSelf, because
// the built-in authorizer grants it to every signed-in caller.
func TestReadSelfRoute(t *testing.T) {
	found := false
	for _, rt := range routes {
		if rt.act != authz.ReadSelf {
			continue
		}
		if rt.pattern != "GET /-/api/v1/caller" {
			t.Errorf("%q declares ReadSelf", rt.pattern)
			continue
		}
		found = true
		if rt.kind != host || rt.caller != signedIn {
			t.Errorf("%q: kind %d and caller %d, want the host and a signed-in caller", rt.pattern, rt.kind, rt.caller)
		}
	}
	if !found {
		t.Error("the caller route doesn't declare ReadSelf")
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
