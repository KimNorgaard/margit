package authn

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// RefusedError is the reason a token whose MAC verified was refused, so its
// subject and ID can be trusted. An authenticator joins it to
// ErrUnauthenticated.
type RefusedError struct {
	Subject string
	TokenID string
	Reason  string
}

func (e *RefusedError) Error() string {
	return "token " + e.TokenID + " " + e.Reason
}

// refusalsPerMinute bounds the lines of each kind that RefusalLog writes.
const refusalsPerMinute = 60

// RefusalLog logs refused requests, at most 60 a minute of each kind.
// Credentials that don't verify have a limit of their own, so a client that
// sends junk can't hide the use of a real token.
type RefusalLog struct {
	log *slog.Logger
	now func() time.Time

	mu       sync.Mutex
	junk     budget
	verified budget
}

// NewRefusalLog returns a RefusalLog that writes to log.
func NewRefusalLog(log *slog.Logger, now func() time.Time) *RefusalLog {
	return &RefusalLog{log: log, now: now}
}

// Unauthenticated logs a request for path whose credentials failed with err,
// which must hold no credential.
func (l *RefusalLog) Unauthenticated(ctx context.Context, path string, err error) {
	if e, ok := errors.AsType[*RefusedError](err); ok {
		l.write(ctx, &l.verified, "credentials refused", "path", path, "reason", e.Reason, "subject", e.Subject, "token_id", e.TokenID)
		return
	}
	l.write(ctx, &l.junk, "credentials refused", "path", path, "reason", err.Error())
}

// Denied logs a request for path that p isn't allowed to make. Anonymous
// requests are not logged, because git sends its first request without
// credentials.
func (l *RefusalLog) Denied(ctx context.Context, path string, p Principal) {
	if p.Anonymous() {
		return
	}
	l.write(ctx, &l.verified, "request denied", "path", path, "subject", p.Subject, "token_id", p.TokenID)
}

func (l *RefusalLog) write(ctx context.Context, b *budget, msg string, args ...any) {
	l.mu.Lock()
	suppressed, ok := b.take(l.now())
	l.mu.Unlock()
	if !ok {
		return
	}
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	l.log.WarnContext(ctx, msg, args...)
}

// budget counts the lines of one kind in the minute from start.
type budget struct {
	start         time.Time
	n, suppressed int
}

// take reports whether a line may be written at now. The first line of a
// minute gets the number of lines suppressed before it.
func (b *budget) take(now time.Time) (suppressed int, ok bool) {
	if now.Sub(b.start) >= time.Minute {
		suppressed = b.suppressed
		*b = budget{start: now}
	}
	if b.n == refusalsPerMinute {
		b.suppressed++
		return 0, false
	}
	b.n++
	return suppressed, true
}
