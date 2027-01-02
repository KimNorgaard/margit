package storageapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	checksPath = "/-/api/v1/repos/acme/app/review/checks"
	ciSubject  = "serviceaccount:ci"
	secretLink = "https://ci.example/run/hidden-7f3a"
)

// reporters authenticate the CI systems of acme/app, and callers who may not report.
var reporters = accountTokens{
	tokens{
		"ci":      {Subject: ciSubject, TokenID: "01JF0000000000000000000011", Scopes: []string{"acme/app:check", "acme/app:read"}},
		"renewed": {Subject: ciSubject, TokenID: "01JF0000000000000000000012", Scopes: []string{"acme/app:check", "acme/app:read"}},
		"lint":    {Subject: "serviceaccount:lint", TokenID: "01JF0000000000000000000013", Scopes: []string{"acme/*:check"}},
		"opaque":  {Subject: ciSubject, TokenID: "opaque", Scopes: []string{"acme/app:check"}},
		"admin":   {Subject: ciSubject, TokenID: "01JF0000000000000000000014", Scopes: []string{"acme/*:admin", "host:admin"}},
		"other":   {Subject: ciSubject, TokenID: "01JF0000000000000000000015", Scopes: []string{"acme/other:check"}},
		"person":  {Subject: alice, TokenID: "01JF0000000000000000000016", Scopes: []string{"acme/*:check", "acme/*:admin"}},
		"reads":   {Subject: carol, TokenID: "01JF0000000000000000000017", Scopes: []string{"acme/app:read"}},
	},
	map[string]string{"person": aliceID, "reads": carolID},
}

// checking is a pod where reporters can report.
func (r *registrationEnv) checking(change func(*storageapi.Config)) *env {
	r.t.Helper()
	return r.registering(func(c *storageapi.Config) {
		c.Authn = reporters
		if change != nil {
			change(c)
		}
	})
}

// report is a report by ci about the source commit of r.second.
func (r *registrationEnv) report(op int, after uint64, state string) fields {
	return fields{
		"repository_id": r.repoID, "marker": reviewMarker, "commit": r.second.SourceOid,
		"context": "ci/build", "state": state, "id": operation(op), "after": after,
	}
}

func checksOf(commit string, query ...string) string {
	return checksPath + "/" + commit + "?" + strings.Join(query, "&")
}

func (r *registrationEnv) checksPath(query ...string) string {
	return checksOf(r.second.SourceOid, append([]string{"repository_id=" + r.repoID}, query...)...)
}

// recorded fails the test unless res is the result of body by ci at the last seq, or at
// the given one, and returns its seq.
func (r *registrationEnv) recorded(name string, res response, body fields, at ...uint64) uint64 {
	r.t.Helper()
	if res.status != http.StatusOK {
		r.t.Fatalf("%s: status %d, want 200: %s", name, res.status, res.body)
	}
	text := func(field string) string {
		if v, ok := body[field]; ok {
			return fmt.Sprint(v)
		}
		return ""
	}
	after, err := strconv.ParseUint(fmt.Sprint(body["after"]), 10, 64)
	if err != nil {
		r.t.Fatal(err)
	}
	want := storageapiv1.CheckResult{
		Context: text("context"), Reporter: ciSubject, State: storageapiv1.CheckState(text("state")), Id: text("id"),
		After: after, Seq: read(r.t, r.env, r.repoID).Manifest.GetSeq(),
		Description: text("description"), TargetUrl: text("target_url"),
	}
	if len(at) > 0 {
		want.Seq = at[0]
	}
	var got storageapiv1.CheckResult
	res.decode(r.t, http.StatusOK, &got)
	if got != want {
		r.t.Errorf("%s: result %+v, want %+v", name, got, want)
	}
	return got.Seq
}

// results reads the results of the reported commit in one page.
func (r *registrationEnv) results(e *env, token string) []storageapiv1.CheckResult {
	r.t.Helper()
	var got storageapiv1.CheckResultList
	res := e.do("GET", r.checksPath("limit=100"), token, "")
	res.decode(r.t, http.StatusOK, &got)
	if got.Marker != reviewMarker || got.Results == nil || res.header.Get("Link") != "" {
		r.t.Errorf("list %s with Link %q, want the marker, a list and no next page", res.body, res.header.Get("Link"))
	}
	return got.Results
}

// A run reads the marker, reports pending and then its result. A newer run's pending
// keeps the older run's late success out, and a lost reply is found on another pod.
func TestCheckRoutes(t *testing.T) {
	r := newRegistrationEnv(t)
	e, other := r.checking(nil), r.checking(nil)
	if got := r.results(e, "ci"); len(got) != 0 {
		t.Fatalf("results %v, want none", got)
	}

	pending := r.report(1, 0, "pending").with("description", "run 1").with("target_url", "https://ci.example/1")
	res := sendJSON(e, checksPath, "ci", pending)
	first := r.recorded("pending", res, pending)
	entry := lastEntry(t, r.s, r.repoID)
	if entry.GetReportCheck().GetCommit() != r.second.SourceOid || entry.GetActor() != ciSubject || entry.GetActorAccountId() != "" ||
		entry.GetActorTokenId() != reporters.tokens["ci"].TokenID || entry.GetRequestId() != res.header.Get("X-Request-Id") {
		t.Errorf("entry %v, want a report by ci", entry)
	}

	// The client never got the reply, and has a renewed token by the time it asks again.
	r.unchanged("lost reply", func() {
		r.recorded("again on another pod", sendJSON(other, checksPath, "ci", pending), pending, first)
		r.recorded("again with a renewed token", sendJSON(other, checksPath, "renewed", pending), pending, first)
	})

	newer := r.report(2, first, "pending")
	second := r.recorded("newer run", sendJSON(other, checksPath, "ci", newer), newer)
	r.unchanged("older run", func() {
		checkCode(t, "late success", sendJSON(e, checksPath, "ci", r.report(3, first, "success")), http.StatusConflict, "check_conflict")
		checkCode(t, "replaced pending", sendJSON(e, checksPath, "ci", pending), http.StatusConflict, "check_conflict")
	})

	op, after := 10, second
	for _, state := range []string{"failure", "error", "skipped", "success"} {
		body := r.report(op, after, state)
		after = r.recorded(state, sendJSON(e, checksPath, "ci", body), body)
		op++
		if got := r.results(other, "reads"); len(got) != 1 || string(got[0].State) != state || got[0].Seq != after {
			t.Errorf("results %v, want %s at seq %d", got, state, after)
		}
	}

	// Another account's result with the same name stands next to it.
	lint := sendJSON(e, checksPath, "lint", r.report(20, 0, "failure"))
	if lint.status != http.StatusOK {
		t.Fatalf("lint: status %d: %s", lint.status, lint.body)
	}
	got := r.results(e, "ci")
	reported := make([]string, 0, len(got))
	for _, c := range got {
		reported = append(reported, c.Reporter+" "+string(c.State))
	}
	slices.Sort(reported)
	if want := []string{"serviceaccount:ci success", "serviceaccount:lint failure"}; !slices.Equal(reported, want) {
		t.Errorf("results %q, want %q", reported, want)
	}
}

// Only the scope check of a service account reports, and it is decided before the body is
// read. The scope reads nothing in a private repository.
func TestCheckPermissions(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.checking(nil)
	allowed := r.checking(func(c *storageapi.Config) {
		c.Authz = authz.Func(func(context.Context, authn.Principal, string, authz.Action, authz.Resource) (bool, error) {
			return true, nil
		})
	})
	body := r.report(1, 0, "success")
	r.unchanged("refused callers", func() {
		for token, want := range map[string]int{
			"": http.StatusUnauthorized, "nope": http.StatusUnauthorized,
			"admin": http.StatusForbidden, "other": http.StatusForbidden, "person": http.StatusForbidden, "reads": http.StatusForbidden,
		} {
			checkCode(t, "report as "+token, sendJSON(e, checksPath, token, body), want, "")
			checkCode(t, "malformed report as "+token, sendRaw(e, checksPath, token, content{"text/plain", "{"}), want, "")
		}
		checkCode(t, "token without an issue time", sendJSON(e, checksPath, "opaque", body), http.StatusForbidden, "")

		// The route doesn't depend on the authorizer to keep people out.
		checkCode(t, "person whom the authorizer allows", sendRaw(allowed, checksPath, "person", content{"text/plain", "{"}), http.StatusForbidden, "")
	})

	path := r.checksPath()
	for token, want := range map[string]int{
		"": http.StatusUnauthorized, "nope": http.StatusUnauthorized, "lint": http.StatusForbidden, "other": http.StatusForbidden,
		"ci": http.StatusOK, "admin": http.StatusOK, "reads": http.StatusOK,
	} {
		if res := e.do("GET", path, token, ""); res.status != want {
			t.Errorf("read as %q: status %d, want %d: %s", token, res.status, want, res.body)
		}
	}
	ghost := strings.Replace(path, "/app/", "/ghost/", 1)
	checkCode(t, "missing repository, no access", e.do("GET", ghost, "ci", ""), http.StatusForbidden, "")
	checkCode(t, "missing repository", e.do("GET", ghost, "admin", ""), http.StatusNotFound, "")

	r.setVisibility(margitv1.Visibility_VISIBILITY_PUBLIC)
	checkCode(t, "anonymous read of a public repository", e.do("GET", path, "", ""), http.StatusUnauthorized, "")
	if res := e.do("GET", path, "lint", ""); res.status != http.StatusOK {
		t.Errorf("read of a public repository: status %d, want 200: %s", res.status, res.body)
	}
}

func TestReportCheckBody(t *testing.T) {
	r := newRegistrationEnv(t)
	log := &lockedBuffer{}
	e := r.checking(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	valid := r.report(1, 0, "success").with("description", "d").with("target_url", secretLink)
	r.unchanged("refused bodies", func() {
		for name, tc := range map[string]struct {
			body content
			want int
		}{
			"text":      {content{"text/plain", `{}`}, http.StatusUnsupportedMediaType},
			"malformed": {content{"application/json", `{`}, http.StatusBadRequest},
			"empty":     {content{"application/json", `{}`}, http.StatusUnprocessableEntity},
			"large":     {content{"application/json", `{` + strings.Repeat(" ", 64<<10) + `}`}, http.StatusRequestEntityTooLarge},
		} {
			checkCode(t, name, sendRaw(e, checksPath, "ci", tc.body), tc.want, "")
		}
		for _, field := range []string{"reporter", "reporter_subject", "token_id", "seq", "Context"} {
			checkCode(t, "unknown "+field, sendJSON(e, checksPath, "ci", valid.with(field, "x")), http.StatusBadRequest, "")
		}
		for field := range valid {
			checkCode(t, "null "+field, sendJSON(e, checksPath, "ci", valid.with(field, nil)), http.StatusUnprocessableEntity, "")
			if field == "description" || field == "target_url" {
				continue
			}
			missing := maps.Clone(valid)
			delete(missing, field)
			checkCode(t, "no "+field, sendJSON(e, checksPath, "ci", missing), http.StatusUnprocessableEntity, "")
		}
		for name, tc := range map[string]struct {
			field string
			value any
			want  int
		}{
			"after as text":     {"after", "0", http.StatusBadRequest},
			"negative after":    {"after", -1, http.StatusBadRequest},
			"fraction":          {"after", 1.5, http.StatusBadRequest},
			"state as a number": {"state", 2, http.StatusBadRequest},
			"unknown state":     {"state", "Success", http.StatusUnprocessableEntity},
			"proto state":       {"state", "CHECK_STATE_SUCCESS", http.StatusUnprocessableEntity},
			"repository ID":     {"repository_id", "1", http.StatusUnprocessableEntity},
			"ID":                {"id", "run-42", http.StatusUnprocessableEntity},
			"short commit":      {"commit", r.second.SourceOid[:12], http.StatusUnprocessableEntity},
			"ref":               {"commit", "main", http.StatusUnprocessableEntity},
			"absent commit":     {"commit", strings.Repeat("1", 40), http.StatusUnprocessableEntity},
			"control character": {"context", "ci\nbuild", http.StatusUnprocessableEntity},
			"long context":      {"context", strings.Repeat("c", 256), http.StatusUnprocessableEntity},
			"long description":  {"description", strings.Repeat("d", 256), http.StatusUnprocessableEntity},
			"other scheme":      {"target_url", "javascript:alert(1)", http.StatusUnprocessableEntity},
			"token in the link": {"target_url", secretLink + "?token=x", http.StatusUnprocessableEntity},
		} {
			checkCode(t, name, sendJSON(e, checksPath, "ci", valid.with(tc.field, tc.value)), tc.want, "")
		}
	})
	r.recorded("valid", sendJSON(e, checksPath, "ci", valid), valid)
	checkCode(t, "conflict", sendJSON(e, checksPath, "ci", valid.with("state", "failure")), http.StatusConflict, "check_conflict")
	if strings.Contains(log.String(), "hidden-7f3a") {
		t.Errorf("the log holds the link:\n%s", log.String())
	}
}

// A client can put a signed link where a field belongs, and no answer or log line repeats
// it.
func TestCheckBodyNotRepeated(t *testing.T) {
	const signed = secretLink + "?signature=synthetic-5c1e"
	r := newRegistrationEnv(t)
	log := &lockedBuffer{}
	e := r.checking(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	refused := func(name string, res response) {
		t.Helper()
		checkCode(t, name, res, http.StatusBadRequest, "")
		for _, part := range []string{"hidden-7f3a", "synthetic-5c1e"} {
			if strings.Contains(string(res.body), part) {
				t.Errorf("%s: the answer holds the link: %s", name, res.body)
			}
		}
	}
	valid := r.report(1, 0, "success")
	r.unchanged("refused bodies", func() {
		for name, body := range map[string]fields{
			"unknown member": valid.with(signed, "x"),
			"state":          valid.with("state", map[string]any{signed: 1}),
			"after":          valid.with("after", signed),
		} {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			refused("report "+name, e.do("POST", checksPath, "ci", string(b)))
		}

		// The list refuses the first member of any name, so the link has to be the only one.
		b, err := json.Marshal(fields{signed: "x"})
		if err != nil {
			t.Fatal(err)
		}
		refused("list", e.do("GET", r.checksPath(), "ci", string(b)))
	})
	if s := log.String(); strings.Contains(s, "hidden-7f3a") || strings.Contains(s, "synthetic-5c1e") {
		t.Errorf("the log holds the link:\n%s", s)
	}
}

func TestReportCheckRefused(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.checking(nil)
	restored := r.pod(restoredMarker, func(c *storageapi.Config) { c.Authn = reporters })
	body := r.report(1, 0, "success")
	r.unchanged("refusals", func() {
		checkCode(t, "another repository's ID", sendJSON(e, checksPath, "ci", body.with("repository_id", r.other)), http.StatusConflict, "check_refused")
		checkCode(t, "another marker", sendJSON(e, checksPath, "ci", body.with("marker", restoredMarker)), http.StatusConflict, "check_refused")
		checkCode(t, "restored pod", sendJSON(restored, checksPath, "ci", body), http.StatusConflict, "check_refused")
		checkCode(t, "no result to replace", sendJSON(e, checksPath, "ci", r.report(1, 7, "success")), http.StatusConflict, "check_conflict")
		noReview := strings.Replace(checksPath, "/app/", "/other/", 1)
		checkCode(t, "review never enabled", sendJSON(e, noReview, "lint", body.with("repository_id", r.other)), http.StatusConflict, "check_refused")
	})
	r.recorded("report", sendJSON(e, checksPath, "ci", body), body)
	r.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	r.unchanged("gap", func() {
		checkCode(t, "gap", sendJSON(e, checksPath, "ci", body), http.StatusConflict, "check_refused")
	})
}

// record adds the result of an optional check for the reported commit without the API.
func (r *registrationEnv) record(checkContext string, edit func(*reviewindex.Record)) {
	r.t.Helper()
	rec, err := reviewindex.CheckResultRecord(r.second.SourceOid, read(r.t, r.env, r.repoID).Manifest.GetSeq()+1, &margitv1.ReviewCheckResult{
		Context: checkContext, State: margitv1.CheckState_CHECK_STATE_SUCCESS, Id: ulid.New(time.Now()),
		ReporterSubject: ciSubject, TokenId: reporters.tokens["ci"].TokenID,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	if edit != nil {
		edit(&rec)
	}
	waltest.AddReviewRecord(r.t, r.s, signingtest.Signer(), r.repoID, rec)
}

// The 101st optional result is refused until a rule requires the check.
func TestReportCheckTooMany(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.checking(nil)
	for i := range 100 {
		r.record(fmt.Sprintf("opt/%03d", i), nil)
	}
	body := r.report(1, 0, "success")
	r.unchanged("optional", func() {
		checkCode(t, "optional", sendJSON(e, checksPath, "ci", body), http.StatusConflict, "check_refused")
	})
	waltest.SetRefPolicy(t, r.s, signingtest.Signer(), r.repoID, &margitv1.RefPolicy{Revision: ulid.New(time.Now()), Rules: []*margitv1.RefPolicyRule{
		{Ref: []byte("refs/heads/main"), RequiredChecks: []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: ciSubject}}},
	}})
	r.recorded("required", sendJSON(e, checksPath, "ci", body), body)
}

// Every attempt asks for the scope twice, also for a recorded result, and a failed check
// is never answered as an outcome of the commit.
func TestReportCheckReauthorized(t *testing.T) {
	now := reporters.tokens["ci"]
	for name, tc := range map[string]struct {
		p    authn.Principal
		err  error
		want int
	}{
		"revoked":               {authn.Principal{}, authn.ErrUnauthenticated, http.StatusUnauthorized},
		"no scope":              {reporters.tokens["admin"], nil, http.StatusForbidden},
		"another token":         {reporters.tokens["renewed"], nil, http.StatusForbidden},
		"another account":       {reporters.tokens["lint"], nil, http.StatusForbidden},
		"error like a conflict": {authn.Principal{}, fmt.Errorf("revocations: %w", wal.ErrReportConflict), http.StatusInternalServerError},
		"error like unknown":    {authn.Principal{}, fmt.Errorf("revocations: %w", wal.ErrUnknownOutcome), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRegistrationEnv(t)
			calls, changed, cas := 0, 0, 0
			e := r.checking(func(c *storageapi.Config) {
				c.Authn = authnFunc(func(*http.Request) (authn.Principal, error) {
					if calls++; calls == changed {
						return tc.p, tc.err
					}
					return now, nil
				})
				r.racing(c, func() {
					if cas++; cas == 1 {
						r.commit()
					}
				})
			})

			// The route checks once, and each attempt twice.
			body := r.report(1, 0, "success")
			for changed = 2; changed <= 5; changed++ {
				calls, cas = 0, 0
				checkCode(t, fmt.Sprintf("check %d", changed), sendJSON(e, checksPath, "ci", body), tc.want, "")
				if wantCAS := (changed - 2) / 2; calls != changed || cas != wantCAS {
					t.Errorf("check %d: %d checks and %d CASes, want %d", changed, calls, cas, wantCAS)
				}
			}
			changed = 0
			r.recorded("report", sendJSON(e, checksPath, "ci", body), body)
			r.unchanged("again", func() {
				for changed = 2; changed <= 3; changed++ {
					calls = 0
					checkCode(t, fmt.Sprintf("again, check %d", changed), sendJSON(e, checksPath, "ci", body), tc.want, "")
				}
			})
		})
	}
}

// A lost race is tried again on the manifest that won, which can hold a newer run's
// result. Six lost races end the request.
func TestReportCheckConflict(t *testing.T) {
	r := newRegistrationEnv(t)
	other := r.checking(nil)
	cas := 0
	var rival func()
	e := r.checking(func(c *storageapi.Config) {
		r.racing(c, func() {
			cas++
			rival()
		})
	})
	rival = r.commit
	body := r.report(1, 0, "pending")
	checkCode(t, "every race lost", sendJSON(e, checksPath, "ci", body), http.StatusConflict, "check_busy")
	if cas != 6 {
		t.Errorf("%d CASes, want 6", cas)
	}

	cas = 0
	rival = func() {
		if cas == 1 {
			r.commit()
		}
	}
	seq := r.recorded("one race lost on resend", sendJSON(e, checksPath, "ci", body), body)

	// Even after a busy reply the same success can lose to a newer run.
	success := r.report(3, seq, "success")
	rival = r.commit
	checkCode(t, "busy success", sendJSON(e, checksPath, "ci", success), http.StatusConflict, "check_busy")

	cas = 0
	rival = func() {
		newer := r.report(2, seq, "pending")
		r.recorded("newer run", sendJSON(other, checksPath, "ci", newer), newer)
	}
	checkCode(t, "newer run wins", sendJSON(e, checksPath, "ci", success), http.StatusConflict, "check_conflict")
	checkCode(t, "already superseded", sendJSON(e, checksPath, "ci", success), http.StatusConflict, "check_conflict")
	if got := r.results(e, "ci"); cas != 1 || len(got) != 1 || got[0].Id != operation(2) {
		t.Errorf("results %v after %d CASes, want the newer run's after 1", got, cas)
	}
}

// The CAS lands and its reply is lost. The same request on another pod finds the result.
func TestReportCheckUnknownOutcome(t *testing.T) {
	r := newRegistrationEnv(t)
	key := manifest.Key(r.repoID)
	e := r.checking(func(c *storageapi.Config) {
		r.racing(c, func() {
			r.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
			r.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
		})
	})
	body := r.report(1, 0, "pending")
	checkCode(t, "lost reply", sendJSON(e, checksPath, "ci", body), http.StatusServiceUnavailable, "outcome_unknown")
	r.unchanged("again", func() {
		r.recorded("again on another pod", sendJSON(r.checking(nil), checksPath, "ci", body), body)
	})
}

// Looking for the commit needs a read slot. A recorded result and a conflict need none.
func TestReportCheckTakesReadSlot(t *testing.T) {
	r := newRegistrationEnv(t)
	slots := make(chan struct{}, 1)
	e := r.checking(func(c *storageapi.Config) { c.ReadSlots = slots })
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	body := r.report(1, 0, "pending")
	slots <- struct{}{}
	r.unchanged("no slot", func() {
		res := sendJSON(e, checksPath, "ci", body)
		checkCode(t, "no slot", res, http.StatusTooManyRequests, "")
		if res.header.Get("Retry-After") != "10" || !res.close {
			t.Errorf("Retry-After %q, close %v, want 10 and a closed connection", res.header.Get("Retry-After"), res.close)
		}
	})
	<-slots
	seq := r.recorded("slot freed", sendJSON(e, checksPath, "ci", body), body)
	if len(slots) != 0 {
		t.Fatal("the slot is still held")
	}
	slots <- struct{}{}
	r.recorded("again", sendJSON(e, checksPath, "ci", body), body, seq)
	checkCode(t, "conflict", sendJSON(e, checksPath, "ci", r.report(2, 0, "success")), http.StatusConflict, "check_conflict")
}

// At the manifest cap a refused pending leaves the earlier success current. The same
// request commits once there is room, and clears it.
func TestReportCheckManifestTooLarge(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.checking(nil)
	success := r.report(1, 0, "success")
	seq := r.recorded("with room", sendJSON(e, checksPath, "ci", success), success)
	r.fill()
	pending := r.report(2, seq, "pending")
	r.unchanged("at the cap", func() {
		checkCode(t, "pending", sendJSON(e, checksPath, "ci", pending), http.StatusConflict, "manifest_too_large")
		checkCode(t, "late report", sendJSON(e, checksPath, "ci", r.report(3, 0, "pending")), http.StatusConflict, "check_conflict")
		r.recorded("again", sendJSON(e, checksPath, "ci", success), success, seq)
	})
	if got := r.results(e, "ci"); len(got) != 1 || got[0].State != storageapiv1.CheckStateSuccess {
		t.Errorf("results %v, want the earlier success", got)
	}
	r.room()
	r.recorded("room made", sendJSON(e, checksPath, "ci", pending), pending)
}

// Pages cover every result once, all from one state of the repository. A cursor ends with
// the next commit, and belongs to its commit.
func TestListChecksPages(t *testing.T) {
	r := newRegistrationEnv(t)
	e, other := r.checking(nil), r.checking(nil)
	want := make([]string, 0, 5)
	for i := range 5 {
		want = append(want, fmt.Sprintf("opt/%03d", i))
		r.record(want[i], nil)
	}
	var got, links []string
	var sizes []int
	for path := r.checksPath("limit=2"); path != ""; {
		// Any pod can answer the next page.
		e, other = other, e
		res := e.do("GET", path, "ci", "")
		var page storageapiv1.CheckResultList
		res.decode(t, http.StatusOK, &page)
		if page.Marker != reviewMarker {
			t.Errorf("marker %q, want it on every page", page.Marker)
		}
		for _, c := range page.Results {
			got = append(got, c.Context)
		}
		sizes = append(sizes, len(page.Results))
		if path = nextLink(t, res); path != "" {
			links = append(links, path)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || !slices.Equal(sizes, []int{2, 2, 1}) {
		t.Errorf("results %q in pages of %v, want %q in pages of 2, 2 and 1", got, sizes, want)
	}

	next, err := neturl.Parse(links[0])
	if err != nil {
		t.Fatal(err)
	}
	cursor := "cursor=" + next.Query().Get("cursor")
	checkCode(t, "cursor of another commit", e.do("GET", checksOf(r.first.SourceOid, "repository_id="+r.repoID, cursor), "ci", ""), http.StatusUnprocessableEntity, "")
	r.commit()
	checkCode(t, "cursor after a commit", e.do("GET", links[0], "ci", ""), http.StatusConflict, "list_changed")
	if got := r.results(e, "ci"); len(got) != 5 {
		t.Errorf("%d results from the start, want 5", len(got))
	}
}

func TestListChecksRequest(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.checking(nil)
	id := "repository_id=" + r.repoID
	for query, want := range map[string]int{
		"": http.StatusUnprocessableEntity, "repository_id=": http.StatusUnprocessableEntity, "repository_id=x": http.StatusUnprocessableEntity,
		id + "&" + id: http.StatusUnprocessableEntity, id + "&a;b": http.StatusBadRequest,
		id + "&limit=0": http.StatusUnprocessableEntity, id + "&limit=101": http.StatusUnprocessableEntity, id + "&limit=x": http.StatusUnprocessableEntity,
		id + "&cursor=x": http.StatusUnprocessableEntity, id + "&cursor=1.": http.StatusUnprocessableEntity, id + "&cursor=1.AAAA": http.StatusUnprocessableEntity,
		"repository_id=" + r.other: http.StatusConflict,
	} {
		checkCode(t, query, e.do("GET", checksOf(r.second.SourceOid, query), "ci", ""), want, "")
	}
	for _, commit := range []string{"main", r.second.SourceOid[:12], strings.ToUpper(r.second.SourceOid), strings.Repeat("0", 40)} {
		checkCode(t, commit, e.do("GET", checksOf(commit, id), "ci", ""), http.StatusUnprocessableEntity, "")
	}
	checkCode(t, "body", e.do("GET", r.checksPath(), "ci", `{"marker":"m"}`), http.StatusBadRequest, "")

	// The answer doesn't say that the repository lacks the commit.
	res := e.do("GET", checksOf(strings.Repeat("1", 40), id), "ci", "")
	if want := `{"marker":"` + reviewMarker + `","results":[]}`; res.status != http.StatusOK || string(res.body) != want {
		t.Errorf("absent commit: status %d, %s, want %s", res.status, res.body, want)
	}
}

// Without a complete index under the pod's marker there is no answer, and a node or a
// record that can't be read fails its whole page.
func TestListChecksUnavailable(t *testing.T) {
	r := newRegistrationEnv(t)
	e := r.checking(nil)
	body := r.report(1, 0, "success")
	r.recorded("report", sendJSON(e, checksPath, "ci", body), body)
	path := r.checksPath()
	noReview := strings.NewReplacer("/app/", "/other/", r.repoID, r.other).Replace(path)
	checkCode(t, "review never enabled", e.do("GET", noReview, "ci", ""), http.StatusConflict, "")
	restored := r.pod(restoredMarker, func(c *storageapi.Config) { c.Authn = reporters })
	checkCode(t, "restored pod", restored.do("GET", path, "ci", ""), http.StatusConflict, "")

	root := read(t, r.env, r.repoID).Manifest.GetReview().GetRoot().GetKey()
	r.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 1, Fault: fake.Fail(errors.New("bucket down"))})
	checkCode(t, "node unreadable", e.do("GET", path, "ci", ""), http.StatusInternalServerError, "")
	r.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 1, Fault: fake.Corrupt()})
	checkCode(t, "node corrupt", e.do("GET", path, "ci", ""), http.StatusInternalServerError, "")

	// The limit on one node read ends it while the request has time left.
	r.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 1, Fault: fake.Fail(context.DeadlineExceeded)})
	checkCode(t, "node over its own limit", e.do("GET", path, "ci", ""), http.StatusServiceUnavailable, "")
	r.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(r.repoID), Times: 1, Fault: fake.Fail(context.DeadlineExceeded)})
	checkCode(t, "manifest over its limit", e.do("GET", path, "ci", ""), http.StatusInternalServerError, "")
	restore := storageapi.SetReceiptTimeout(200 * time.Millisecond)
	r.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 1, Fault: fake.Delay(time.Minute)})
	checkCode(t, "node slow", e.do("GET", path, "ci", ""), http.StatusServiceUnavailable, "")
	restore()
	if got := r.results(e, "ci"); len(got) != 1 {
		t.Errorf("results %v, want one", got)
	}

	r.record("damaged", func(rec *reviewindex.Record) { rec.UncheckedValue = rec.UncheckedValue[:len(rec.UncheckedValue)-1] })
	res := e.do("GET", path, "ci", "")
	checkCode(t, "damaged record", res, http.StatusInternalServerError, "")
	if strings.Contains(string(res.body), "ci/build") || res.header.Get("Link") != "" {
		t.Errorf("damaged record: %s with Link %q, want no part of the page", res.body, res.header.Get("Link"))
	}
	r.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	checkCode(t, "gap", e.do("GET", path, "ci", ""), http.StatusConflict, "")
}

// goldenChecks returns the bodies of a report, a list and a conflict.
func (r *registrationEnv) goldenChecks() (reported, listed, conflict response) {
	r.t.Helper()
	e := r.checking(nil)
	body := r.report(1, 0, "success").with("description", "42 tests").with("target_url", "https://ci.example/run/42")
	b, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	reported = e.do("POST", checksPath, "ci", string(b))
	listed = e.do("GET", r.checksPath(), "ci", "")
	return reported, listed, sendJSON(e, checksPath, "ci", r.report(2, 0, "pending"))
}
