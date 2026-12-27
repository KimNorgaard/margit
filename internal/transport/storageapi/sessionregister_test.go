package storageapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	sessionID  = "01JF000000000000000000000S"
	sessionReq = "01JF000000000000000000000R"
)

// sessionWrites returns the requests of writes, as the session routes pass them on.
func (r *registrationEnv) sessionWrites() []sessionWrite {
	first := storageapiv1.RegisterPullRequestRequest{
		RepositoryId: r.repoID, Marker: reviewMarker, PullRequestId: latePull, VersionId: thirdVersionID,
		SourceRefRaw: []byte(featureRef), TargetRefRaw: []byte("refs/heads/main"),
		SourceOid: r.second.SourceOid, TargetOid: r.second.TargetOid, MergeBase: r.second.MergeBase,
	}
	later := first
	later.PullRequestId, later.SourceRefRaw, later.TargetRefRaw = pullRequestID, nil, nil
	w := r.writes()
	return []sessionWrite{{"first", first, false, w[0].want}, {"later", later, true, w[1].want}}
}

type sessionWrite struct {
	name  string
	req   storageapiv1.RegisterPullRequestRequest
	later bool
	want  storageapiv1.Registration
}

// sessionPod is a registrar for sessions on a pod where registrants can register.
func (r *registrationEnv) sessionPod(change func(*storageapi.Config)) *storageapi.SessionRegistrar {
	r.t.Helper()
	var s *storageapi.SessionRegistrar
	r.registering(func(c *storageapi.Config) {
		if change != nil {
			change(c)
		}
		s = storageapi.NewSessionRegistrar(*c)
	})
	return s
}

// ask sends w to s with access and a forge credential.
func (w sessionWrite) ask(t *testing.T, s *storageapi.SessionRegistrar, access storageapi.SessionAccess, credential string) (response, error) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	req.Header.Set("Authorization", "Bearer "+secret(9))
	req.Header.Set(forgeclient.Header, credential)
	rec := httptest.NewRecorder()
	var err error
	requestid.Middleware(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		err = s.Register(rw, r, access, w.req, w.later)
	})).ServeHTTP(rec, req)
	if err != nil && rec.Body.Len() != 0 {
		t.Errorf("%s: answered %s and returned %v", w.name, rec.Body, err)
	}
	if err == nil && rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: Cache-Control %q", w.name, rec.Header().Get("Cache-Control"))
	}
	return response{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}, err
}

var sessionActor = wal.Actor{Subject: carol, TokenID: sessionID, RequestID: sessionReq, AccountID: carolID}

func (r *registrationEnv) sessionAccess(context.Context) (wal.Actor, string, error) {
	return sessionActor, r.repoID, nil
}

// The entry names the session's person, and a session registers what a token would.
func TestSessionRegister(t *testing.T) {
	r := newRegistrationEnv(t)
	s := r.sessionPod(nil)
	for _, w := range r.sessionWrites() {
		res, err := w.ask(t, s, r.sessionAccess, forgeCredential)
		if err != nil {
			t.Fatal(err)
		}
		checkRegistration(t, w.name, res, w.want)
		e := lastEntry(t, r.s, r.repoID)
		if got := (wal.Actor{Subject: e.GetActor(), TokenID: e.GetActorTokenId(), RequestID: e.GetRequestId(), AccountID: e.GetActorAccountId()}); got != sessionActor {
			t.Errorf("%s: entry by %+v, want %+v", w.name, got, sessionActor)
		}
		r.unchanged(w.name+" again", func() {
			// Another sign-in has another session ID.
			res, err := w.ask(t, r.sessionPod(nil), func(context.Context) (wal.Actor, string, error) {
				a := sessionActor
				a.TokenID = "01JF000000000000000000000T"
				return a, r.repoID, nil
			}, forgeCredential)
			if err != nil {
				t.Fatal(err)
			}
			checkRegistration(t, w.name+" again", res, w.want)
		})
	}
}

// A refusal has the status and code of the Storage API, except that a malformed
// value is 400 as on every session route.
func TestSessionRegisterRefused(t *testing.T) {
	r := newRegistrationEnv(t)
	s := r.sessionPod(nil)
	r.unchanged("refusals", func() {
		for _, w := range r.sessionWrites() {
			for name, tc := range map[string]struct {
				credential string
				change     func(*storageapiv1.RegisterPullRequestRequest)
				status     int
				code       string
			}{
				"no forge credential":          {"", nil, http.StatusForbidden, "invalid_forge_client"},
				"client of another repository": {"narrow:" + secret(2), nil, http.StatusForbidden, "invalid_forge_client"},
				"another repository's ID":      {forgeCredential, func(q *storageapiv1.RegisterPullRequestRequest) { q.RepositoryId = r.other }, http.StatusConflict, "registration_refused"},
				"another marker":               {forgeCredential, func(q *storageapiv1.RegisterPullRequestRequest) { q.Marker = restoredMarker }, http.StatusConflict, "registration_refused"},
				"old target":                   {forgeCredential, func(q *storageapiv1.RegisterPullRequestRequest) { q.TargetOid = r.first.MergeBase }, http.StatusConflict, "registration_refused"},
				"malformed commit":             {forgeCredential, func(q *storageapiv1.RegisterPullRequestRequest) { q.SourceOid = "main" }, http.StatusBadRequest, ""},
				"registration of someone else's": {forgeCredential, func(q *storageapiv1.RegisterPullRequestRequest) {
					q.PullRequestId, q.VersionId = pullRequestID, secondVersionID
				}, http.StatusConflict, "registration_mismatch"},
			} {
				w := w
				if tc.change != nil {
					tc.change(&w.req)
				}
				res, err := w.ask(t, s, r.sessionAccess, tc.credential)
				if err != nil {
					t.Fatal(err)
				}
				checkCode(t, w.name+", "+name, res, tc.status, tc.code)
			}
		}
		later := r.sessionWrites()[1]
		later.req.PullRequestId = unknownID
		res, err := later.ask(t, s, r.sessionAccess, forgeCredential)
		if err != nil {
			t.Fatal(err)
		}
		checkCode(t, "unregistered pull request", res, http.StatusNotFound, "not_registered")
	})
}

// Each attempt checks the access twice, and so does the answer for a registration
// that exists. The error comes back as it is, even if it looks like an outcome of the
// commit. TestSessionRegistrationLateCheck in cmd/margit-store covers where the second
// check comes.
func TestSessionRegisterReauthorized(t *testing.T) {
	r := newRegistrationEnv(t)
	calls, changed, cas := 0, 0, 0
	var fail error
	var moved bool
	s := r.sessionPod(func(c *storageapi.Config) {
		r.racing(c, func() {
			if cas++; cas == 1 {
				r.commit()
			}
		})
	})
	access := func(context.Context) (wal.Actor, string, error) {
		calls++
		if calls != changed {
			return sessionActor, r.repoID, nil
		}
		if moved {
			return sessionActor, r.other, nil
		}
		return sessionActor, r.repoID, fail
	}
	check := func(w sessionWrite) {
		t.Helper()
		for _, fail = range []error{errors.New("ended"), fmt.Errorf("names: %w", wal.ErrConflict), fmt.Errorf("names: %w", wal.ErrUnknownOutcome)} {
			calls, cas = 0, 0
			if _, err := w.ask(t, s, access, forgeCredential); !errors.Is(err, fail) || calls != changed {
				t.Errorf("%s, check %d: %v after %d checks, want %v", w.name, changed, err, calls, fail)
			}
		}
		if changed == 1 {
			return
		}
		moved, calls, cas = true, 0, 0
		res, err := w.ask(t, s, access, forgeCredential)
		moved = false
		if err != nil {
			t.Fatal(err)
		}
		checkCode(t, fmt.Sprintf("%s, check %d, another repository", w.name, changed), res, http.StatusConflict, "registration_refused")
	}
	for _, w := range r.sessionWrites() {
		for changed = 1; changed <= 5; changed++ {
			check(w)
			if want := max(0, (changed-2)/2); cas != want {
				t.Errorf("%s, check %d: %d CASes, want %d", w.name, changed, cas, want)
			}
		}
		changed = 0
		res, err := w.ask(t, s, access, forgeCredential)
		if err != nil {
			t.Fatal(err)
		}
		checkRegistration(t, w.name, res, w.want)
		r.unchanged(w.name+" again", func() {
			for changed = 1; changed <= 3; changed++ {
				check(w)
			}
		})
	}
}

// The response has the fields of a registration and nothing else, so no token.
func TestSessionRegisterFields(t *testing.T) {
	r := newRegistrationEnv(t)
	w := r.sessionWrites()[0]
	res, err := w.ask(t, r.sessionPod(nil), r.sessionAccess, forgeCredential)
	if err != nil {
		t.Fatal(err)
	}
	var got storageapiv1.Registration
	if err := json.Unmarshal(res.body, &got, json.RejectUnknownMembers(true)); err != nil || strings.Contains(string(res.body), sessionID) {
		t.Errorf("%s: %v, want only a registration", res.body, err)
	}
}
