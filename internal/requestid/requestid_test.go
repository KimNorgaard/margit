package requestid_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/ulid"
)

// serve runs one request through Middleware and returns the ID the handler
// saw and the response.
func serve(t *testing.T, header string) (string, *httptest.ResponseRecorder) {
	t.Helper()
	var seen string
	h := requestid.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = requestid.FromContext(r.Context())
	}))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	if header != "" {
		r.Header.Set(requestid.Header, header)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return seen, w
}

func TestMiddleware(t *testing.T) {
	id, w := serve(t, "")
	if !ulid.Valid(id) {
		t.Fatalf("request ID %q isn't a ULID", id)
	}
	if got := w.Header().Get(requestid.Header); got != id {
		t.Errorf("%s = %q, want %q", requestid.Header, got, id)
	}
	if other, _ := serve(t, ""); other == id {
		t.Errorf("two requests got the same ID %q", id)
	}
}

func TestMiddlewareIgnoresClientID(t *testing.T) {
	const client = "01JF0000000000000000000001"
	id, w := serve(t, client)
	if id == client || w.Header().Get(requestid.Header) == client {
		t.Errorf("the client's %s was used", requestid.Header)
	}
}

func TestFromContextEmpty(t *testing.T) {
	if id := requestid.FromContext(t.Context()); id != "" {
		t.Errorf("FromContext = %q, want empty", id)
	}
}

// logged logs one line with ctx through a LogHandler, after with is applied,
// and returns its attributes.
func logged(t *testing.T, ctx context.Context, with func(*slog.Logger) *slog.Logger) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	log := with(slog.New(requestid.LogHandler{Handler: slog.NewJSONHandler(&buf, nil)}))
	log.InfoContext(ctx, "x")
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLogHandler(t *testing.T) {
	var ctx context.Context
	requestid.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	id := requestid.FromContext(ctx)

	same := func(l *slog.Logger) *slog.Logger { return l }
	if got := logged(t, ctx, same)["request_id"]; got != id {
		t.Errorf("request_id = %v, want %q", got, id)
	}
	if m := logged(t, ctx, func(l *slog.Logger) *slog.Logger { return l.With("a", 1) }); m["request_id"] != id || m["a"] == nil {
		t.Errorf("after With: %v, want request_id %q and a", m, id)
	}
	g, ok := logged(t, ctx, func(l *slog.Logger) *slog.Logger { return l.WithGroup("g") })["g"].(map[string]any)
	if !ok || g["request_id"] != id {
		t.Errorf("after WithGroup: group g = %v, want request_id %q", g, id)
	}
	if _, ok := logged(t, t.Context(), same)["request_id"]; ok {
		t.Error("request_id logged without a request ID")
	}
}
