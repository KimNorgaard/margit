package storageapi_test

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	neturl "net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// receiptsPath lists receipts, or gets the one under id if it isn't empty.
func (m *mergeEnv) receiptsPath(id string) string {
	p := mergesPath
	if id != "" {
		p += "/" + id
	}
	return p + "?repository_id=" + m.repoID
}

// restoredPod is a pod for mergeClient that started after a restore.
func (m *mergeEnv) restoredPod() *env {
	return m.merging(func(c *storageapi.Config) {
		c.WAL = wal.NewWriter(m.s, c.Guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{m.repoID: restoredMarker})
	})
}

// has fails the test unless credential gets and lists exactly want, in this order.
func (m *mergeEnv) has(name string, e *env, credential string, want ...storageapiv1.MergeReceipt) {
	m.t.Helper()
	same := func(got, want storageapiv1.MergeReceipt) {
		m.t.Helper()
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			m.t.Errorf("%s: receipt %+v, want %+v", name, got, want)
		}
	}
	for _, w := range want {
		var got storageapiv1.MergeReceipt
		getWithForge(e, m.receiptsPath(w.Binding.OperationId), "", credential).decode(m.t, http.StatusOK, &got)
		same(got, w)
	}
	for _, limit := range []int{1, 100} {
		var got []storageapiv1.MergeReceipt
		pages := 0
		for next := fmt.Sprintf("%s&limit=%d", m.receiptsPath(""), limit); next != ""; pages++ {
			if pages > len(want) {
				m.t.Fatalf("%s: more than %d pages", name, pages)
			}
			var page storageapiv1.MergeReceiptList
			res := getWithForge(e, next, "", credential)
			res.decode(m.t, http.StatusOK, &page)
			if len(page.Receipts) > limit {
				m.t.Errorf("%s: %d receipts, want at most %d", name, len(page.Receipts), limit)
			}
			got = append(got, page.Receipts...)
			next = nextLink(m.t, res)
		}
		if len(got) != len(want) || pages != max(1, (len(want)+limit-1)/limit) {
			m.t.Fatalf("%s, limit %d: %d receipts on %d pages, want %d", name, limit, len(got), pages, len(want))
		}
		for i := range want {
			same(got[i], want[i])
		}
	}
}

// A forge gets and lists its own receipts and nobody else's, by operation ID, also when
// another client used the same one. That goes
// on after a restore, before and after the first commit, with the original marker.
func TestMergeReceipts(t *testing.T) {
	m := newMergeEnv(t)
	e, shared := m.merging(nil), m.pod(reviewMarker, nil)
	m.has("no receipts", e, mergeCredential)
	if res := getWithForge(e, m.receiptsPath(""), "", mergeCredential); string(res.body) != `{"receipts":[]}` {
		t.Errorf("empty list %s", res.body)
	}

	late, merge, early := m.binding(3), m.binding(2), m.binding(1)
	third := m.settled("cancel", doCancel.send(e, late), late, outcomeCanceled)
	second := m.settled("merge", doMerge.send(e, merge), merge, "committed")
	first := m.settled("cancel", doCancel.send(e, early), early, outcomeCanceled)
	foreign := make([]storageapiv1.MergeReceipt, 0, 2)
	for _, op := range []int{2, 4} {
		body := m.binding(op).with("forge_client_id", "forge").signed()
		foreign = append(foreign, m.settled("cancel as another client", sendJSON(shared, cancelPath, "", body, forgeCredential), body, outcomeCanceled))
	}

	check := func(name string, e, shared *env) {
		t.Helper()
		m.unchanged(name, func() {
			m.has(name, e, mergeCredential, first, second, third)
			m.has(name+", another client", shared, forgeCredential, foreign...)
			missing := make([]string, 0, 2)
			for _, id := range []string{operation(4), unknownID} {
				res := getWithForge(e, m.receiptsPath(id), "", mergeCredential)
				checkCode(t, name+", no receipt under "+id, res, http.StatusNotFound, "receipt_not_found")
				missing = append(missing, strings.ReplaceAll(string(res.body), res.header.Get("X-Request-Id"), ""))
			}
			if missing[0] != missing[1] {
				t.Errorf("%s: another client's receipt answers %s, and an unknown one %s", name, missing[0], missing[1])
			}
		})
	}
	check("before", e, shared)
	check("pod without a marker", m.merging(func(c *storageapi.Config) {
		c.WAL = wal.NewWriter(m.s, c.Guard, signingtest.Signer(), time.Now)
	}), m.pod("", nil))
	restored, restoredShared := m.restoredPod(), m.pod(restoredMarker, nil)
	check("restored", restored, restoredShared)
	m.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	check("gap", restored, restoredShared)
	checkCode(t, "merge again", doMerge.send(restored, merge), http.StatusConflict, "merge_refused")
}

// getMalformed is a GET with a body that no route accepts.
func getMalformed(e *env, path string, credentials ...string) response {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), "GET", e.srv.URL+path, strings.NewReader("{"))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "text/plain")
	for _, c := range credentials {
		req.Header.Add(forgeclient.Header, c)
	}
	return e.send(req)
}

// Only the forge credential gives access, as for a cancellation, and it is checked
// before anything else in the request.
func TestMergeReceiptsPermissions(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	e := m.merging(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, nil))
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
			t.Error("the request authenticated a person")
			return registrants.tokens["alice"], aliceID, nil
		})
	})
	body := m.binding(1)
	m.settled("cancel", doCancel.send(e, body), body, outcomeCanceled)
	refused := func(name string, res response) {
		t.Helper()
		checkCode(t, name, res, http.StatusUnauthorized, "")
		if got := res.header.Values("WWW-Authenticate"); len(got) != 1 || got[0] != `Margit-Forge-Client realm="margit"` {
			t.Errorf("%s: challenges %q", name, got)
		}
		if got := res.header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q", name, got)
		}
	}
	for _, path := range []string{
		m.receiptsPath(""), m.receiptsPath(operation(1)), mergesPath + "?limit=x", mergesPath + "/x", mergesPath + "?a;b", mergesPath + "/x?a;b",
	} {
		for name, authorization := range map[string][]string{
			"valid token": {"Bearer alice"}, "invalid token": {"Bearer nope"}, "Basic": {"Basic YWxpY2U6YWxpY2U="},
			"empty": {""}, "repeated": {"Bearer alice", "Bearer alice"},
		} {
			req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+path, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			req.Header["Authorization"] = authorization
			req.Header.Set(forgeclient.Header, mergeCredential)
			refused(name+" at "+path, e.send(req))
		}
		ghost := strings.Replace(path, "/app/", "/ghost/", 1)
		for name, credentials := range map[string][]string{
			"none": nil, "empty": {""}, "another secret": {mergeClient + ":" + secret(3)}, "repeated": {mergeCredential, mergeCredential},
		} {
			for _, p := range []string{path, ghost} {
				refused(name+" at "+p, getWithForge(e, p, "", credentials...))
				refused(name+" with a malformed body at "+p, getMalformed(e, p, credentials...))
			}
		}
		var refusals []string
		for _, res := range []response{
			getWithForge(e, path, "", elsewhereCredential), getWithForge(e, ghost, "", elsewhereCredential), getWithForge(e, ghost, "", mergeCredential),
			getMalformed(e, path, elsewhereCredential), getMalformed(e, ghost, elsewhereCredential), getMalformed(e, ghost, mergeCredential),
		} {
			checkCode(t, "no access at "+path, res, http.StatusForbidden, "")
			refusals = append(refusals, strings.ReplaceAll(string(res.body), res.header.Get("X-Request-Id"), ""))
		}
		if len(slices.Compact(refusals)) != 1 {
			t.Errorf("refusals differ: %q", refusals)
		}
		closed := m.merging(func(c *storageapi.Config) { c.ForgeClients = nil })
		refused("no client file", getWithForge(closed, path, "", mergeCredential))
	}

	// Every other route keeps its challenge.
	for name, res := range map[string]response{
		"registration": getWithForge(m.merging(nil), m.path(), "", mergeCredential), "cancellation": sendJSON(m.merging(nil), cancelPath, "", body),
	} {
		checkCode(t, name, res, http.StatusUnauthorized, "")
		if got := res.header.Values("WWW-Authenticate"); len(got) != 1 || got[0] != `Bearer realm="margit"` {
			t.Errorf("%s: challenges %q", name, got)
		}
	}
	if got := log.String(); got == "" || strings.Contains(got, mergeClient) || strings.Contains(got, "elsewhere-7") || strings.Contains(got, secret(4)) {
		t.Errorf("log %q, want refusals without a client or secret", got)
	}
}

// No malformed request reaches the index, and no answer repeats what it held.
func TestMergeReceiptsRequest(t *testing.T) {
	const sent = "Sent-Value"
	m := newMergeEnv(t)
	e := m.merging(nil)
	list, get := m.receiptsPath(""), m.receiptsPath(operation(1))
	refused := func(name string, res response, want int) {
		t.Helper()
		checkCode(t, name, res, want, "")
		if strings.Contains(string(res.body), sent) {
			t.Errorf("%s: %s repeats the request", name, res.body)
		}
	}
	for name, query := range map[string]string{
		"none": "", "empty": "repository_id=", "not a ULID": "repository_id=" + sent, "lowercase": "repository_id=" + strings.ToLower(m.repoID),
		"repeated": "repository_id=" + m.repoID + "&repository_id=" + m.repoID,
	} {
		for _, path := range []string{mergesPath, mergesPath + "/" + operation(1)} {
			refused("repository ID, "+name, getWithForge(e, path+"?"+query, "", mergeCredential), http.StatusUnprocessableEntity)
		}
	}
	for _, query := range []string{"limit=", "limit", "limit=0", "limit=101", "limit=-1", "limit=" + sent, "cursor=" + sent, "cursor=" + strings.ToLower(operation(1))} {
		refused(query, getWithForge(e, list+"&"+query, "", mergeCredential), http.StatusUnprocessableEntity)
	}
	for _, id := range []string{sent, strings.ToLower(operation(1))} {
		refused("operation ID "+id, getWithForge(e, m.receiptsPath(id), "", mergeCredential), http.StatusUnprocessableEntity)
	}
	const noFields = "the route takes no body fields"
	for _, path := range []string{list, get} {
		// The decoder would repeat the name of an unknown member.
		for field, v := range m.binding(1) {
			req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+path, strings.NewReader(fmt.Sprintf(`{%q:1}`, v)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(forgeclient.Header, mergeCredential)
			var got storageapiv1.Error
			e.send(req).decode(t, http.StatusBadRequest, &got)
			if got.Message != noFields || got.Code != nil {
				t.Errorf("member named as the %s: message %q, want %q", field, got.Message, noFields)
			}
		}
		refused("malformed query", getWithForge(e, path+"&a;b", "", mergeCredential), http.StatusBadRequest)
		for body, want := range map[content]int{
			{"application/json", `{"` + sent + `":1}`}:                    http.StatusBadRequest,
			{"application/json", `{`}:                                     http.StatusBadRequest,
			{"text/plain", `{}`}:                                          http.StatusUnsupportedMediaType,
			{"application/json", `{` + strings.Repeat(" ", 64<<10) + `}`}: http.StatusRequestEntityTooLarge,
		} {
			req, err := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+path, strings.NewReader(body.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", body.mediaType)
			req.Header.Set(forgeclient.Header, mergeCredential)
			refused("body", e.send(req), want)
		}
	}
}

// An index that can't answer never looks like one without receipts, and neither the
// answer nor the log says whose receipts were asked for.
func TestMergeReceiptsUnavailable(t *testing.T) {
	m := newMergeEnv(t)
	body := m.binding(1)
	receipt := m.settled("cancel", doCancel.send(m.merging(nil), body), body, outcomeCanceled)
	root := read(t, m.env, m.repoID).Manifest.GetReview().GetRoot().GetKey()

	// Both routes must fail in the same way, so each request gets the fault once.
	check := func(name string, rule *fake.Rule, repo, repoID string, want int) {
		t.Helper()
		log := &strings.Builder{}
		e := m.merging(func(c *storageapi.Config) {
			c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		})
		for _, id := range []string{"", "/" + operation(1)} {
			if rule != nil {
				once := *rule
				once.Times = 1
				m.s.Add(once)
			}
			path := "/-/api/v1/repos/acme/" + repo + "/review/merges" + id + "?" + neturl.Values{"repository_id": {repoID}}.Encode()
			// Without a credential the request ends before the fault.
			checkCode(t, name+id+", no credential", getWithForge(e, path, ""), http.StatusUnauthorized, "")
			res := getWithForge(e, path, "", mergeCredential)
			checkCode(t, name+id, res, want, "")
			out := string(res.body) + log.String()
			for field, v := range body {
				if s := fmt.Sprintf("%s", v); field != "repository_id" && strings.Contains(out, s) {
					t.Errorf("%s: %s is in %s", name, field, out)
				}
			}
		}
	}
	check("review never enabled", nil, "other", m.other, http.StatusConflict)
	check("another repository's ID", nil, "app", m.other, http.StatusConflict)

	down := fake.Fail(errors.New("bucket down"))
	check("manifest unreadable", &fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Fault: down}, "app", m.repoID, http.StatusInternalServerError)
	check("manifest corrupt", &fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Fault: fake.Corrupt()}, "app", m.repoID, http.StatusInternalServerError)
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Times: 1, Fault: down})
	checkCode(t, "manifest unreadable, malformed request", getMalformed(m.merging(nil), mergesPath+"/x?a;b", mergeCredential), http.StatusInternalServerError, "")
	check("node unreadable", &fake.Rule{Op: fake.OpGet, Key: root, Fault: down}, "app", m.repoID, http.StatusInternalServerError)
	check("node missing", &fake.Rule{Op: fake.OpGet, Key: root, Fault: fake.Fail(objectstore.ErrNotFound)}, "app", m.repoID, http.StatusInternalServerError)
	check("node corrupt", &fake.Rule{Op: fake.OpGet, Key: root, Fault: fake.Corrupt()}, "app", m.repoID, http.StatusInternalServerError)

	restore := storageapi.SetReceiptTimeout(200 * time.Millisecond)
	check("slow manifest", &fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Fault: fake.Delay(time.Minute)}, "app", m.repoID, http.StatusInternalServerError)
	check("slow node", &fake.Rule{Op: fake.OpGet, Key: root, Fault: fake.Delay(time.Minute)}, "app", m.repoID, http.StatusServiceUnavailable)
	restore()
	m.has("recovered", m.merging(nil), mergeCredential, receipt)
}

// The name is looked up after the credential, and an outage is no answer about it.
func TestMergeReceiptsLookupFails(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(func(c *storageapi.Config) { c.Names = names.NewCache(c.Store) })
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Fault: fake.Fail(errors.New("bucket down"))})
	for _, path := range []string{m.receiptsPath(""), m.receiptsPath(operation(1))} {
		checkCode(t, "no credential", getWithForge(e, path, ""), http.StatusUnauthorized, "")
		checkCode(t, "credential", getWithForge(e, path, "", mergeCredential), http.StatusInternalServerError, "")
	}
}
