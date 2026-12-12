// Package requestid gives every HTTP request a ULID, for log lines and audit
// records. See docs/adr/0026-audit-log.md.
package requestid

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
)

// Header is the response header that carries the request ID.
const Header = "X-Request-Id"

type key struct{}

// Middleware assigns each request a new ID, puts it in the request's context
// and sends it in the Header response header. It ignores a client's Header,
// so a client can't make two requests share an ID.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := ulid.New(time.Now())
		w.Header().Set(Header, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), key{}, id)))
	})
}

// FromContext returns the request ID in ctx, or "".
func FromContext(ctx context.Context) string {
	id, ok := ctx.Value(key{}).(string)
	if !ok {
		return ""
	}
	return id
}

// LogHandler adds a request_id attribute to records logged with a context
// that holds a request ID.
type LogHandler struct {
	slog.Handler
}

// Handle adds the request ID, if any, and passes r on.
func (h LogHandler) Handle(ctx context.Context, r slog.Record) error {
	if id := FromContext(ctx); id != "" {
		r.AddAttrs(slog.String("request_id", id))
	}
	return h.Handler.Handle(ctx, r)
}

// WithAttrs keeps the returned handler a LogHandler.
func (h LogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return LogHandler{h.Handler.WithAttrs(attrs)}
}

// WithGroup keeps the returned handler a LogHandler.
func (h LogHandler) WithGroup(name string) slog.Handler {
	return LogHandler{h.Handler.WithGroup(name)}
}
