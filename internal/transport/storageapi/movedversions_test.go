package storageapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const movedPath = "/-/api/v1/repos/acme/app/review/moved-versions"

// moving is a pod that lets mergeClient use the routes for automatic versions of
// acme/app. No configuration can do that yet.
func (m *mergeEnv) moving(change func(*storageapi.Config)) *env {
	m.t.Helper()
	return m.merging(func(c *storageapi.Config) {
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
			m.t.Error("the request authenticated a person")
			return authn.Principal{}, "", authn.ErrUnauthenticated
		})
		c.AutomaticVersions = func(client, repoID string) bool { return client == mergeClient && repoID == m.repoID }
		if change != nil {
			change(c)
		}
	})
}

func versionRef(pullRequest, version string) fields {
	return fields{"pull_request_id": pullRequest, "version_id": version}
}

func (m *mergeEnv) movedRequest(versions ...fields) fields {
	return fields{"repository_id": m.repoID, "marker": reviewMarker, "versions": versions}
}

func askMoved(e *env, body fields) response {
	e.t.Helper()
	return sendJSON(e, movedPath, "", body, mergeCredential)
}

// The answer has every version in the order of the request, holds nothing else, and
// comes from one manifest. The request writes nothing.
func TestMovedVersionsRoute(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	e := m.moving(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	ask := func(name string, body fields, want ...string) {
		t.Helper()
		before := m.bucket()

		// A second read of the manifest would fail.
		m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Skip: 1, Times: 1, Fault: fake.Fail(errors.New("read again"))})
		res := askMoved(e, body)
		if _, err := m.s.Get(t.Context(), manifest.Key(m.repoID), ""); err == nil {
			t.Errorf("%s: the route didn't read the manifest exactly once", name)
		}
		all := fmt.Sprintf(`{"repository_id":%q,"marker":%q,"versions":[%s]}`, m.repoID, reviewMarker, strings.Join(want, ","))
		if res.status != http.StatusOK || !sameJSON(t, string(res.body), all) {
			t.Errorf("%s: status %d, body %s, want %s", name, res.status, res.body, all)
		}
		if after := m.bucket(); after != before {
			t.Errorf("%s: the bucket changed from\n%sto\n%s", name, before, after)
		}
	}
	version := func(pullRequest, version string, sourceMoved bool, sourceSeq uint64, targetMoved bool, targetSeq uint64) string {
		return fmt.Sprintf(`{"pull_request_id":%q,"version_id":%q,"source_moved":%t,"source_seq":%d,"target_moved":%t,"target_seq":%d}`,
			pullRequest, version, sourceMoved, sourceSeq, targetMoved, targetSeq)
	}

	// Two registrations and a push to featureRef follow the commit that enabled review.
	enabled := m.enabledSeq
	pushed := enabled + 3
	first := version(pullRequestID, firstVersionID, true, pushed, false, enabled)
	second := version(pullRequestID, secondVersionID, false, pushed, false, enabled)
	other := version(otherPull, secondVersionID, true, pushed, false, enabled)
	a, b, c := versionRef(pullRequestID, firstVersionID), versionRef(pullRequestID, secondVersionID), versionRef(otherPull, secondVersionID)
	ask("three versions", m.movedRequest(a, b, c), first, second, other)
	ask("other order", m.movedRequest(c, a, b), other, first, second)
	ask("one version", m.movedRequest(b), second)
	ask("repeated version", m.movedRequest(b, b), second, second)
	ask("100 versions", m.movedRequest(slices.Repeat([]fields{b}, 100)...), slices.Repeat([]string{second}, 100)...)

	// A target that moves away and back has moved.
	for _, u := range []*margitv1.RefUpdate{
		{Ref: []byte("refs/heads/main"), OldOid: m.second.TargetOid, NewOid: m.second.MergeBase},
		{Ref: []byte("refs/heads/main"), OldOid: m.second.MergeBase, NewOid: m.second.TargetOid},
	} {
		if err := m.push(u); err != nil {
			t.Fatal(err)
		}
	}
	back := read(t, m.env, m.repoID).Manifest.GetSeq()
	ask("target back", m.movedRequest(b), version(pullRequestID, secondVersionID, false, pushed, true, back))
	if strings.Contains(log.String(), mergeClient) {
		t.Errorf("the log names the client: %s", log)
	}
}

func sameJSON(t *testing.T, a, b string) bool {
	t.Helper()
	return string(canonical(t, []byte(a))) == string(canonical(t, []byte(b)))
}

// Only a client with the permission gets past the credential checks. Without it the
// answer is that for a missing repository, before the manifest and the body are read.
func TestMovedVersionsPermissions(t *testing.T) {
	m := newMergeEnv(t)
	b, err := json.Marshal(m.movedRequest(versionRef(pullRequestID, firstVersionID)))
	if err != nil {
		t.Fatal(err)
	}
	valid := content{"application/json", string(b)}
	bodies := []content{valid, {"text/plain", "{"}}
	ghost := strings.Replace(movedPath, "/app/", "/ghost/", 1)
	other := strings.Replace(movedPath, "/app/", "/other/", 1)

	var asked []string
	granted := m.moving(func(c *storageapi.Config) {
		grant := c.AutomaticVersions
		c.AutomaticVersions = func(client, repoID string) bool {
			asked = append(asked, client+" "+repoID)
			return grant(client, repoID)
		}
	})
	checkCode(t, "granted", m.raw(granted, movedPath, content{"text/plain", "{"}, nil, mergeCredential), http.StatusUnsupportedMediaType, "")
	if want := []string{mergeClient + " " + m.repoID}; !slices.Equal(asked, want) {
		t.Errorf("permission asked for %q, want %q", asked, want)
	}

	asked = nil
	for _, body := range bodies {
		refused := func(name string, res response) {
			t.Helper()
			checkCode(t, name, res, http.StatusUnauthorized, "")
			if got := res.header.Values("WWW-Authenticate"); len(got) != 1 || got[0] != `Margit-Forge-Client realm="margit"` {
				t.Errorf("%s: challenges %q, want the one of the forge credential", name, got)
			}
		}
		for name, h := range map[string][]string{"valid token": {"Bearer alice"}, "invalid token": {"Bearer nope"}, "empty": {""}} {
			refused(name, m.raw(granted, movedPath, body, h, mergeCredential))
		}
		for name, credentials := range map[string][]string{
			"none": nil, "another secret": {mergeClient + ":" + secret(3)}, "repeated": {mergeCredential, mergeCredential},
		} {
			for _, path := range []string{movedPath, ghost} {
				refused(name+" at "+path, m.raw(granted, path, body, nil, credentials...))
			}
		}
		closed := m.moving(func(c *storageapi.Config) { c.ForgeClients = nil })
		refused("no client file", m.raw(closed, movedPath, body, nil, mergeCredential))
	}
	checkCode(t, "missing repository", m.raw(granted, ghost, valid, nil, mergeCredential), http.StatusForbidden, "")
	checkCode(t, "client of another repository", m.raw(granted, movedPath, valid, nil, elsewhereCredential), http.StatusForbidden, "")
	if len(asked) != 0 {
		t.Errorf("permission asked for %q without a client that may act on the repository", asked)
	}

	// The manifest can't be read, so an answer other than 403 shows that it was tried.
	for _, id := range []string{m.repoID, m.other} {
		m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(id), Fault: fake.Fail(errors.New("bucket down"))})
	}
	never := func(string, string) bool { return false }
	for name, tc := range map[string]struct {
		allow            func(string, string) bool
		path, credential string
	}{
		"no permissions":               {nil, movedPath, mergeCredential},
		"no permission":                {never, movedPath, mergeCredential},
		"permission elsewhere":         {func(_, id string) bool { return id == m.repoID }, other, mergeCredential},
		"permission of another client": {func(client, _ string) bool { return client != mergeClient }, movedPath, mergeCredential},
		"permission without access":    {func(string, string) bool { return true }, movedPath, elsewhereCredential},
	} {
		e := m.moving(func(c *storageapi.Config) { c.AutomaticVersions = tc.allow })
		for _, body := range bodies {
			res, missing := m.raw(e, tc.path, body, nil, tc.credential), m.raw(e, ghost, body, nil, tc.credential)
			checkCode(t, name, res, http.StatusForbidden, "")
			strip := func(r response) string {
				return strings.ReplaceAll(string(r.body), r.header.Get("X-Request-Id"), "")
			}
			if missing.status != res.status || strip(missing) != strip(res) {
				t.Errorf("%s: %s differs from %s for a missing repository", name, res.body, missing.body)
			}
		}
	}
	for _, body := range bodies {
		checkCode(t, "manifest unreadable", m.raw(granted, movedPath, body, nil, mergeCredential), http.StatusInternalServerError, "")
	}
}

// A credential is refused before the lookup, so an outage doesn't show without one.
func TestMovedVersionsLookupFails(t *testing.T) {
	m := newMergeEnv(t)
	e := m.moving(func(c *storageapi.Config) { c.Names = names.NewCache(c.Store) })
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Fault: fake.Fail(errors.New("bucket down"))})
	checkCode(t, "no credential", sendJSON(e, movedPath, "", fields{}), http.StatusUnauthorized, "")
	checkCode(t, "credential", askMoved(e, fields{}), http.StatusInternalServerError, "")
}

// A failed lookup of the name logs its kind, and neither the name nor the object's key, on
// every route that takes only the forge credential.
func TestForgeOnlyLookupRedacted(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	e, _ := m.ticketing(func(c *storageapi.Config) {
		c.Names = names.NewCache(c.Store)
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		c.AutomaticVersions = func(string, string) bool { return true }
	})
	for route, send := range map[string]func() response{
		"moved versions":    func() response { return askMoved(e, m.movedRequest(versionRef(pullRequestID, firstVersionID))) },
		"automatic version": func() response { return askAutomatic(e, m.automaticRequest()) },
		"ticket":            func() response { return askTicket(e, ticketRequest(m.binding(1))) },
		"cancellation":      func() response { return doCancel.send(e, m.binding(1)) },
		"receipt":           func() response { return getWithForge(e, m.receiptsPath(operation(1)), "", mergeCredential) },
		"receipts":          func() response { return getWithForge(e, m.receiptsPath(""), "", mergeCredential) },
	} {
		for _, tc := range []struct {
			fault fake.Fault
			want  string
		}{
			{fake.Fail(errors.New("bucket down")), "the name claim can't be read or decoded"},
			{fake.Fail(context.DeadlineExceeded), "context deadline exceeded"},
			{fake.Corrupt(), "look up the repository name"},
		} {
			log.Reset()
			m.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Times: 1, Fault: tc.fault})
			res := send()
			checkCode(t, route, res, http.StatusInternalServerError, "")
			if !strings.Contains(log.String(), tc.want) {
				t.Errorf("%s: log %q, want %q", route, log, tc.want)
			}
			for _, s := range []string{"acme", "names/", "bucket down", mergeClient, reviewMarker, pullRequestID} {
				if strings.Contains(string(res.body)+log.String(), s) {
					t.Errorf("%s: %s is in %s%s", route, s, res.body, log)
				}
			}
		}
	}
}

// No refusal or failure, and no log line about one, holds the client ID or a value of
// the request, except the repository ID.
func TestMovedVersionsRefused(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	logged := func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	e := m.moving(logged)
	known := versionRef(pullRequestID, firstVersionID)
	check := func(name string, res response, status int, code string) {
		t.Helper()
		checkCode(t, name, res, status, code)
		out := string(res.body) + log.String()
		for _, s := range []string{mergeClient, reviewMarker, restoredMarker, pullRequestID, firstVersionID, unknownID, "unexpected"} {
			if strings.Contains(out, s) {
				t.Errorf("%s: %s is in %s", name, s, out)
			}
		}
	}
	malformed := func(name, sent string) {
		t.Helper()
		res := sendRaw(e, movedPath, "", content{"application/json", sent}, mergeCredential)
		check(name, res, http.StatusBadRequest, "")
		if want := "the body must be a JSON object with the fields of this request, in their types, and no others"; !strings.Contains(string(res.body), want) {
			t.Errorf("%s: body %s, want the fixed message", name, res.body)
		}
	}
	for name, sent := range map[string]string{
		"no body": "", "null": "null", "array": "[]", "truncated": `{"marker":`, "trailing": "{}{}",
		"unknown field": `{"unexpected":1}`, "unknown version field": `{"versions":[{"unexpected":1}]}`,
		"repeated field": `{"marker":"x","marker":"x"}`, "repeated version field": `{"versions":[{"version_id":"x","version_id":"x"}]}`,
		"field in another case": `{"Marker":"x"}`, "marker of another type": `{"marker":1}`, "versions of another type": `{"versions":{}}`,
		"version of another type": `{"versions":["` + unknownID + `"]}`, "ref name": `{"versions":[{"source_ref":"unexpected"}]}`,
		"value as a field name": `{"` + unknownID + `":1}`,
	} {
		malformed(name, sent)
	}
	check("too large", sendRaw(e, movedPath, "", content{"application/json", "{" + strings.Repeat(" ", 64<<10) + "}"}, mergeCredential), http.StatusRequestEntityTooLarge, "")
	check("text", sendRaw(e, movedPath, "", content{"text/plain", "{}"}, mergeCredential), http.StatusUnsupportedMediaType, "")

	valid := m.movedRequest(known)
	for name, body := range map[string]fields{
		"no fields": {}, "null fields": {"repository_id": nil, "marker": nil, "versions": nil},
		"malformed repository ID":   valid.with("repository_id", "x"),
		"empty marker":              valid.with("marker", ""),
		"null versions":             valid.with("versions", nil),
		"no versions":               valid.with("versions", []fields{}),
		"101 versions":              valid.with("versions", slices.Repeat([]fields{known}, 101)),
		"null version":              valid.with("versions", []fields{nil}),
		"null after a version":      valid.with("versions", []fields{known, nil}),
		"null repository ID":        valid.with("repository_id", nil),
		"null marker":               valid.with("marker", nil),
		"null pull request ID":      m.movedRequest(fields{"pull_request_id": nil, "version_id": firstVersionID}),
		"null version ID":           m.movedRequest(fields{"pull_request_id": pullRequestID, "version_id": nil}),
		"malformed pull request ID": m.movedRequest(known, versionRef("x", firstVersionID)),
		"malformed version ID":      m.movedRequest(known, versionRef(pullRequestID, strings.ToLower(firstVersionID))),
		"missing version ID":        m.movedRequest(fields{"pull_request_id": pullRequestID}),
	} {
		check(name, askMoved(e, body), http.StatusUnprocessableEntity, "")
	}

	// One version without an answer leaves none for the others.
	check("unregistered pull request", askMoved(e, m.movedRequest(known, versionRef(unknownID, firstVersionID))), http.StatusNotFound, "not_registered")
	check("unregistered version", askMoved(e, m.movedRequest(known, versionRef(pullRequestID, unknownID))), http.StatusNotFound, "not_registered")
	check("another repository's ID", askMoved(e, valid.with("repository_id", m.other)), http.StatusConflict, "")
	check("another marker", askMoved(e, valid.with("marker", "initial-"+unknownID)), http.StatusConflict, "")

	defer storageapi.SetReceiptTimeout(200 * time.Millisecond)()
	root := read(t, m.env, m.repoID).Manifest.GetReview().GetRoot().GetKey()
	for _, tc := range []struct {
		name, key string
		fault     fake.Fault
		status    int
	}{
		{"unreadable index", root, fake.Fail(errors.New("unexpected private ref")), http.StatusInternalServerError},
		{"corrupt index", root, fake.Corrupt(), http.StatusInternalServerError},
		{"slow index", root, fake.Delay(time.Minute), http.StatusServiceUnavailable},
		{"slow manifest", manifest.Key(m.repoID), fake.Delay(time.Minute), http.StatusInternalServerError},
	} {
		m.s.Add(fake.Rule{Op: fake.OpGet, Key: tc.key, Times: 1, Fault: tc.fault})
		check(tc.name, askMoved(e, valid), tc.status, "")
	}
	var got storageapiv1.MovedVersions
	askMoved(e, valid).decode(t, http.StatusOK, &got)
}

// After a restore no pod answers, whichever marker the request names. A pod without a
// marker file and a manifest with a gap in its index refuse too.
func TestMovedVersionsReviewUnavailable(t *testing.T) {
	m := newMergeEnv(t)
	body := m.movedRequest(versionRef(pullRequestID, firstVersionID))
	marked := func(marker string) *env {
		return m.moving(func(c *storageapi.Config) {
			c.WAL = c.WAL.WithReviewMarkers(map[string]string{m.repoID: marker})
		})
	}
	for name, marker := range map[string]string{"restored": restoredMarker, "no marker": ""} {
		e := marked(marker)
		checkCode(t, name, askMoved(e, body), http.StatusConflict, "")
		checkCode(t, name+", restored marker", askMoved(e, body.with("marker", restoredMarker)), http.StatusConflict, "")
	}
	m.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	checkCode(t, "gap", askMoved(marked(reviewMarker), body), http.StatusConflict, "")
}
