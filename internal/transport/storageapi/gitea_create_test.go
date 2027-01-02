package storageapi_test

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/status"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	statusScope = "acme/app:status"
	statusBody  = `{"context":"ci/build","state":"warning"}`
)

func statusPath(oid string) string { return strings.Replace(giteaPost, giteaSHA, oid, 1) }

func TestGiteaCreate(t *testing.T) {
	e, tok := giteaEnv(t, statusScope)
	id := e.repo("acme", "app", false)
	s := e.source(id)
	sha := s.commit(s.tree("100644 blob " + s.blob("code") + "\tf"))
	s.push("refs/heads/main", sha)

	send := func(body, context, state string) response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.srv.URL+statusPath(sha), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "token "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(requestid.Header, aliceID)
		res := e.send(req)
		var got map[string]string
		res.decode(t, 201, &got)
		if !maps.Equal(got, map[string]string{"context": context, "status": state, "description": "", "target_url": ""}) {
			t.Fatalf("created: %v", got)
		}
		return res
	}
	res := send(statusBody, "ci/build", "warning")
	snap, err := status.Read(t.Context(), e.s, id, sha)
	if err != nil || len(snap.Statuses.GetRows()) != 1 {
		t.Fatalf("stored: %v, %v", snap, err)
	}
	row := snap.Statuses.GetRows()[0]
	if row.GetRequestId() != res.header.Get(requestid.Header) || row.GetRequestId() == aliceID ||
		!ulid.Valid(row.GetTokenId()) || row.GetReporterSubject() != "serviceaccount:reader" {
		t.Errorf("attribution: %v", row)
	}
	// Forgejo SDK v3.0.0 sends both optional fields even when empty.
	send(`{"state":"failure","target_url":"","description":"","context":"ci/check"}`, "ci/check", "failure")
	// Reporting a status on a private repository grants no read.
	checkCode(t, "read", e.do("GET", strings.Replace(giteaList, giteaSHA, sha, 1), tok, ""), 403, "")
}

func TestGiteaCreateAccess(t *testing.T) {
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		c.GiteaStatus, c.Authn = true, reporters
	})
	e.org("acme")
	e.repo("acme", "app", true)
	for _, token := range []string{"ci", "person", "reads", "admin", "other"} {
		checkCode(t, token, e.do("POST", giteaPost, token, "malformed"), 403, "")
	}
	checkCode(t, "anonymous", e.do("POST", giteaPost, "", "malformed"), 401, "")

	allow := authz.Func(func(_ context.Context, _ authn.Principal, _ string, a authz.Action, _ authz.Resource) (bool, error) {
		return a == authz.ReportStatus, nil
	})
	e = newEnvWith(t, allow, func(c *storageapi.Config) {
		c.GiteaStatus = true
		c.Authn = accountTokens{reporters.tokens, map[string]string{"renewed": aliceID}}
	})
	e.org("acme")
	e.repo("acme", "app", false)
	for _, token := range []string{"person", "opaque", "renewed"} {
		checkCode(t, token, e.do("POST", giteaPost, token, "malformed"), 403, "")
	}
	checkCode(t, "service", e.do("POST", giteaPost, "ci", "malformed"), 400, "")
	for _, header := range []string{"Authorization", "Sudo", "Margit-Forge-Client", "Margit-Reviewer-Client"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.srv.URL+giteaPost, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "token ci")
		req.Header.Add(header, "other")
		checkCode(t, header, e.send(req), 401, "")
	}
}

func statusReporter() authn.Principal {
	p := reporters.tokens["ci"]
	p.Scopes = []string{statusScope}
	return p
}

func TestGiteaCreateInput(t *testing.T) {
	b := newBrowseEnvWith(t, func(c *storageapi.Config) {
		c.GiteaStatus, c.Authn = true, tokens{"ci": statusReporter()}
	})
	path := statusPath(b.main)
	for _, sha := range []string{strings.ToUpper(giteaSHA), giteaSHA[:8], strings.Repeat("0", 40), giteaSHA, b.readme, b.docs} {
		checkCode(t, sha, b.do("POST", statusPath(sha), "ci", statusBody), 422, "")
	}
	for _, q := range []string{"?token=x", "?sudo=user", "?page=1", "?limit=0"} {
		checkCode(t, q, b.do("POST", path+q, "ci", statusBody), 422, "")
	}
	checkCode(t, "escaped path", b.do("POST", strings.Replace(path, "app", "a%70p", 1), "ci", statusBody), 404, "")
	checkCode(t, "media type", sendRaw(b.env, path, "ci", content{"text/plain", statusBody}), 415, "")
	checkCode(t, "too large", b.do("POST", path, "ci", strings.Repeat(" ", 65537)), 413, "")
	var fixed string
	for _, body := range []string{"null", "[1]", "{}{}", `{"private":1}`, `{"State":"ok"}`, `{"state":3}`, `{"context":"one","context":"two"}`, `{"context":"\ud800"}`} {
		res := b.do("POST", path, "ci", body)
		var got storageapiv1.Error
		res.decode(t, 400, &got)
		if fixed == "" {
			fixed = got.Message
		}
		if got.Message == "" || got.Message != fixed || strings.Contains(got.Message, "private") {
			t.Errorf("decoder error %q", got.Message)
		}
	}
	valid := fields{"context": "ci/build", "state": "warning"}
	for _, body := range []fields{
		{"context": "ci/build"},
		{"state": "success"},
		valid.with("state", "skipped"), valid.with("state", nil),
		valid.with("context", nil), valid.with("context", ""), valid.with("context", "x\n"), valid.with("context", strings.Repeat("x", 256)),
		valid.with("description", nil), valid.with("description", strings.Repeat("ä", 128)),
		valid.with("target_url", nil), valid.with("target_url", "file:///ci"), valid.with("target_url", "https://name@ci.invalid"),
		valid.with("target_url", "https://ci.invalid/?token=private"), valid.with("target_url", "https://ci.invalid/"+strings.Repeat("a", 1006)),
	} {
		checkCode(t, "invalid field", sendJSON(b.env, path, "ci", body), 422, "")
	}
	if _, err := status.Read(t.Context(), b.s, b.src.id, b.main); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("invalid report stored: %v", err)
	}
	for _, state := range []string{"pending", "success", "error", "failure", "warning"} {
		body := fields{"state": state, "context": strings.Repeat("x", 255), "description": strings.Repeat("ä", 127) + "x", "target_url": "https://ci.invalid/" + strings.Repeat("a", 1005)}
		var got storageapiv1.GiteaCommitStatus
		sendJSON(b.env, path, "ci", body).decode(t, 201, &got)
		if string(got.Status) != state || got.Context != body["context"] || got.Description != body["description"] || got.TargetUrl != body["target_url"] {
			t.Fatalf("unexpected result %+v", got)
		}
	}
}

// An ambiguous PUT may still land. Revocation then prevents a resend but
// cannot turn the outcome into a refusal or hide a confirmed write.
func TestGiteaCreateRecheck(t *testing.T) {
	for _, tc := range []struct {
		change string
		want   int
		code   string
	}{
		{"revoked", 401, ""},
		{"subject", 403, ""},
		{"token", 403, ""},
		{"denied", 403, ""},
		{"failed", 500, ""},
		{"revoked before resend", 503, "outcome_unknown"},
		{"lost reply", 201, ""},
	} {
		t.Run(tc.change, func(t *testing.T) {
			b := newBrowseEnvWith(t, func(c *storageapi.Config) {
				c.GiteaStatus = true
				s := &statusStore{c.Store, c.Store, c.Store, 0}
				c.Store = s
				c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
					p := statusReporter()
					if s.reads > 0 {
						switch tc.change {
						case "revoked":
							return authn.Principal{}, "", authn.ErrUnauthenticated
						case "subject":
							p.Subject = "serviceaccount:changed"
						case "token":
							p.TokenID = reporters.tokens["renewed"].TokenID
						case "denied":
							p.Scopes = nil
						case "failed":
							return authn.Principal{}, "", errors.New("private")
						default:
							if s.reads > 1 {
								return authn.Principal{}, "", authn.ErrUnauthenticated
							}
						}
					}
					return p, "", nil
				})
			})
			key := "compat/statuses/" + b.src.id + "/" + b.main
			switch tc.change {
			case "revoked before resend":
				b.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
			case "lost reply":
				b.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
			}
			res := b.do("POST", statusPath(b.main), "ci", statusBody)
			if tc.want == 201 {
				if res.status != 201 {
					t.Fatalf("status %d: %s", res.status, res.body)
				}
			} else {
				checkCode(t, tc.change, res, tc.want, tc.code)
			}
			if tc.want == 401 && res.header.Get("WWW-Authenticate") == "" {
				t.Error("missing challenge")
			}
			if tc.want != 201 {
				if _, err := status.Read(t.Context(), b.s, b.src.id, b.main); !errors.Is(err, objectstore.ErrNotFound) {
					t.Errorf("report stored: %v", err)
				}
			}
		})
	}
}

func TestGiteaCreateFailures(t *testing.T) {
	var log lockedBuffer
	slots := make(chan struct{}, 1)
	b := newBrowseEnvWith(t, func(c *storageapi.Config) {
		c.GiteaStatus, c.Authn = true, tokens{"ci": statusReporter()}
		c.ReadSlots = slots
		c.Log = slog.New(requestid.LogHandler{Handler: slog.NewTextHandler(&log, nil)})
	})
	path := statusPath(b.main)
	key := "compat/statuses/" + b.src.id + "/" + b.main
	send := func() response {
		return sendJSON(b.env, path, "ci", fields{"context": "ci/secret", "state": "success", "target_url": secretLink, "description": "private"})
	}
	defer storageapi.SetReadWait(50 * time.Millisecond)()
	slots <- struct{}{}
	busy := send()
	checkCode(t, "busy", busy, 429, "")
	if busy.header.Get("Retry-After") != "10" || !busy.close {
		t.Errorf("busy: %v", busy.header)
	}
	<-slots
	private := errors.New("private backend details")
	b.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(private)})
	checkCode(t, "store read", send(), 500, "")
	b.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(errors.Join(status.ErrCorrupt, private))})
	checkCode(t, "wrapped corruption", send(), 500, "")
	b.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.Fail(private)})
	checkCode(t, "store write", send(), 500, "")
	ok := send()
	if ok.status != 201 || len(slots) != 0 {
		t.Fatalf("status %d, slots %d", ok.status, len(slots))
	}
	b.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Truncate(0)})
	checkCode(t, "corrupt", send(), 500, "")
	b.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
	b.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Skip: 1, Times: 1, Fault: fake.Truncate(0)})
	unknown := send()
	checkCode(t, "lost reply and corrupt read-back", unknown, 503, "outcome_unknown")
	for _, cause := range []string{
		"status: store request failed: initial read", "status: store request failed: write",
		"status: corrupt: initial read", "status: outcome unknown: corrupt read-back",
	} {
		if !strings.Contains(log.String(), cause) {
			t.Errorf("log lacks failure cause %q", cause)
		}
	}
	for _, id := range []string{b.src.id, statusReporter().TokenID, ok.header.Get(requestid.Header), unknown.header.Get(requestid.Header)} {
		if !strings.Contains(log.String(), id) {
			t.Errorf("log lacks %q: %s", id, log.String())
		}
	}
	for _, secret := range []string{"private", "ci/secret", secretLink, b.main, ciSubject} {
		if strings.Contains(log.String()+string(unknown.body), secret) {
			t.Errorf("leaked %q", secret)
		}
	}
}
