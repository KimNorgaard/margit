package authn_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
)

func TestRefusalLog(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	l := authn.NewRefusalLog(slog.New(slog.NewTextHandler(&buf, nil)), func() time.Time { return now })
	lines := func() []string {
		defer buf.Reset()
		return strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	}
	alice := authn.Principal{Subject: "alice", TokenID: "T1"}
	junk := fmt.Errorf("%w: not a margit token", authn.ErrUnauthenticated)

	l.Denied(t.Context(), "/p", "", authn.Principal{})
	if buf.Len() != 0 {
		t.Errorf("an anonymous request was logged: %s", buf.String())
	}

	// A flood of junk is cut, and a real token still gets its line.
	for range 100 {
		l.Unauthenticated(t.Context(), "/junk", junk)
	}
	if got := lines(); len(got) != 60 || !strings.Contains(got[0], "level=WARN") || !strings.Contains(got[0], "route=/junk") {
		t.Errorf("%d lines for 100 refusals, first %q, want 60", len(got), got[0])
	}
	l.Denied(t.Context(), "/a/b", "", alice)
	if got := lines(); len(got) != 1 || !strings.HasSuffix(got[0], `msg="request denied" route=/a/b subject=alice token_id=T1`) {
		t.Errorf("denied request: %q", got)
	}
	l.Denied(t.Context(), "/a/b", "R1", alice)
	if got := lines(); len(got) != 1 || !strings.HasSuffix(got[0], `msg="request denied" route=/a/b repo=R1 subject=alice token_id=T1`) {
		t.Errorf("denied request for a repository: %q", got)
	}
	refused := &authn.RefusedError{Subject: "alice", TokenID: "T1", Reason: "is revoked"}
	if got := refused.Error(); got != "token T1 is revoked" {
		t.Errorf("error %q", got)
	}
	l.Unauthenticated(t.Context(), "/a/b", errors.Join(authn.ErrUnauthenticated, refused))
	if got := lines(); len(got) != 1 || !strings.HasSuffix(got[0], `msg="credentials refused" route=/a/b reason="is revoked" subject=alice token_id=T1`) {
		t.Errorf("revoked token: %q", got)
	}

	// One token's flood leaves room for another token.
	for range 100 {
		l.Denied(t.Context(), "/a/b", "", authn.Principal{Subject: "bob", TokenID: "T2"})
	}
	if got := lines(); len(got) != 10 {
		t.Errorf("%d lines for 100 requests with one token, want 10", len(got))
	}
	l.Denied(t.Context(), "/a/b", "", alice)
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], "subject=alice") {
		t.Errorf("another token after a flood: %q", got)
	}

	now = now.Add(time.Minute)
	for range 2 {
		l.Unauthenticated(t.Context(), "/junk", junk)
	}
	if got := lines(); len(got) != 2 || !strings.HasSuffix(got[0], "suppressed=40") || strings.Contains(got[1], "suppressed") {
		t.Errorf("lines of the next minute: %q, want the first to count 40 suppressed", got)
	}
}
