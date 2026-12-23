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

// Lines that RefusalLog writes a minute, of each kind and for each token.
const (
	refusalsPerMinute = 60
	refusalsPerToken  = 10
)

// RefusalLog logs refused requests, at most 60 a minute of each kind and 10 a
// minute for each token. Credentials that don't verify have a limit of their
// own, so neither junk nor one busy token hides the use of another token.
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

// Unauthenticated logs a request whose credentials failed with err, which must
// hold no credential. route is the server's pattern for the request, never its
// path, which the client chooses.
func (l *RefusalLog) Unauthenticated(ctx context.Context, route string, err error) {
	if e, ok := errors.AsType[*RefusedError](err); ok {
		l.write(ctx, &l.verified, e.TokenID, "credentials refused", "route", route, "reason", e.Reason, "subject", e.Subject, "token_id", e.TokenID)
		return
	}
	l.write(ctx, &l.junk, "", "credentials refused", "route", route, "reason", err.Error())
}

// Denied logs a request that p isn't allowed to make, with route as in
// Unauthenticated. repoID is the ID the server resolved for the repository, or
// empty if it resolved none. Anonymous requests are not logged, because git
// sends its first request without credentials.
func (l *RefusalLog) Denied(ctx context.Context, route, repoID string, p Principal) {
	if p.Anonymous() {
		return
	}
	args := []any{"route", route}
	if repoID != "" {
		args = append(args, "repo", repoID)
	}
	args = append(args, "subject", p.Subject, "token_id", p.TokenID)
	l.write(ctx, &l.verified, p.TokenID, "request denied", args...)
}

func (l *RefusalLog) write(ctx context.Context, b *budget, tokenID, msg string, args ...any) {
	l.mu.Lock()
	suppressed, ok := b.take(l.now(), tokenID)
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

	// tokens counts lines by token ID. Only written lines add to it, so it
	// holds at most refusalsPerMinute IDs.
	tokens map[string]int
}

// take reports whether a line may be written at now for tokenID, which is
// empty when no token verified. The first line of a
// minute gets the number of lines suppressed before it.
func (b *budget) take(now time.Time, tokenID string) (suppressed int, ok bool) {
	if now.Sub(b.start) >= time.Minute {
		suppressed = b.suppressed
		*b = budget{start: now, tokens: map[string]int{}}
	}
	if b.n == refusalsPerMinute || tokenID != "" && b.tokens[tokenID] == refusalsPerToken {
		b.suppressed++
		return 0, false
	}
	b.n++
	b.tokens[tokenID]++
	return suppressed, true
}
