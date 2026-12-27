package storageapi_test

import (
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const ticketsPath = "/-/api/v1/repos/acme/app/review/merge-tickets"

// ticketNow is the time on the pods that issue tickets. It is long past, so a search of
// the log for a deadline can't match the time of a log line.
var ticketNow = time.Date(2001, 12, 27, 12, 0, 0, 0, time.UTC)

// ticketing is a pod that issues merge tickets under the returned key.
func (m *mergeEnv) ticketing(change func(*storageapi.Config)) (*env, token.Key) {
	m.t.Helper()
	k, err := token.NewKey([]byte(strings.Repeat("k", 48)))
	if err != nil {
		m.t.Fatal(err)
	}
	return m.merging(func(c *storageapi.Config) {
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
			m.t.Error("the ticket request authenticated a person")
			return authn.Principal{}, "", authn.ErrUnauthenticated
		})
		c.SealMergeTicket = func(mt *margitv1.MergeTicket) (string, error) {
			s, err := token.SealMergeTicket(k, mt, ticketNow)
			if errors.Is(err, token.ErrInvalid) {
				err = fmt.Errorf("%w: %w", storageapi.ErrInvalid, err)
			}
			return s, err
		}
		if change != nil {
			change(c)
		}
	}), k
}

func ticketRequest(binding fields) fields {
	return fields{"binding": binding, "deadline": ticketNow.Add(15 * time.Minute)}
}

func askTicket(e *env, body fields) response {
	e.t.Helper()
	return sendJSON(e, ticketsPath, "", body, mergeCredential)
}

// bucket lists every object with its version.
func (m *mergeEnv) bucket() string {
	m.t.Helper()
	var all strings.Builder
	for o, err := range m.s.List(m.t.Context(), "", "") {
		if err != nil {
			m.t.Fatal(err)
		}
		fmt.Fprintf(&all, "%+v\n", o)
	}
	return all.String()
}

// The ticket holds the values of the operation and the client of the credential.
// The same operation gets an equal one again, also from another pod, and none of the
// requests writes anything.
func TestMergeTicketRoute(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	logged := func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	e, k := m.ticketing(logged)
	other, _ := m.ticketing(logged)

	before := m.bucket()

	// Storage looks up no registration, and the version of the second one has none.
	for name, binding := range map[string]fields{
		"registered": m.binding(1), "unregistered": m.binding(2).with("version_id", unknownID).signed(),
	} {
		m.unchanged(name, func() {
			digest, err := hex.DecodeString(fmt.Sprint(binding["request_digest"]))
			if err != nil {
				t.Fatal(err)
			}
			want := &margitv1.MergeTicket{
				SchemaVersion: 1, Org: "acme", Repo: "app", RepoId: m.repoID, PullRequestId: decidedPull,
				VersionId: fmt.Sprint(binding["version_id"]), OperationId: fmt.Sprint(binding["operation_id"]), ForgeClientId: mergeClient,
				Deadline: timestamppb.New(ticketNow.Add(15 * time.Minute)), RequestDigest: digest,
			}
			for _, pod := range []*env{e, e, other} {
				var res storageapiv1.MergeTicket
				askTicket(pod, ticketRequest(binding)).decode(t, http.StatusOK, &res)
				got, err := token.OpenMergeTicket(token.Keys{k.ID: k}, res.Ticket, ticketNow)
				if err != nil || !proto.Equal(got, want) {
					t.Errorf("%s: ticket %v, %v, want %v", name, got, err, want)
				}
				if strings.Contains(log.String(), res.Ticket) || strings.Contains(log.String(), mergeClient) {
					t.Errorf("%s: log %q holds the ticket or the client ID", name, log)
				}
			}
		})
	}
	if after := m.bucket(); after != before {
		t.Errorf("the bucket changed from\n%sto\n%s", before, after)
	}
}

// A pod without browser merges says so only to a forge client of the repository, and
// only once it has read the manifest.
func TestMergeTicketDisabled(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	for _, body := range []content{{"application/json", "{}"}, {"text/plain", "{"}} {
		checkCode(t, "credential", sendRaw(e, ticketsPath, "", body, mergeCredential), http.StatusNotImplemented, "")
		checkCode(t, "no credential", sendRaw(e, ticketsPath, "", body), http.StatusUnauthorized, "")
		checkCode(t, "another repository", sendRaw(e, ticketsPath, "", body, elsewhereCredential), http.StatusForbidden, "")
	}
	checkCode(t, "valid request", askTicket(e, ticketRequest(m.binding(1))), http.StatusNotImplemented, "")
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Times: 1, Fault: fake.Fail(errors.New("bucket down"))})
	checkCode(t, "manifest unreadable", askTicket(e, ticketRequest(m.binding(1))), http.StatusInternalServerError, "")
}

// Only the forge credential gets a ticket, and it is checked before the body. Every 401
// asks for that credential and no other.
func TestMergeTicketPermissions(t *testing.T) {
	m := newMergeEnv(t)
	e, _ := m.ticketing(nil)
	b, err := json.Marshal(ticketRequest(m.binding(1)))
	if err != nil {
		t.Fatal(err)
	}
	refused := func(name string, res response) {
		t.Helper()
		checkCode(t, name, res, http.StatusUnauthorized, "")
		if got := res.header.Values("WWW-Authenticate"); len(got) != 1 || got[0] != `Margit-Forge-Client realm="margit"` {
			t.Errorf("%s: challenges %q, want the one of the forge credential", name, got)
		}
	}
	ghost := strings.Replace(ticketsPath, "/app/", "/ghost/", 1)
	for _, body := range []content{{"application/json", string(b)}, {"text/plain", "{"}} {
		for name, h := range map[string][]string{
			"valid token": {"Bearer alice"}, "invalid token": {"Bearer nope"}, "empty": {""}, "forge credential": {"Bearer " + secret(4)},
		} {
			refused(name, m.raw(e, ticketsPath, body, h, mergeCredential))
		}
		for name, credentials := range map[string][]string{
			"none": nil, "another secret": {mergeClient + ":" + secret(3)}, "repeated": {mergeCredential, mergeCredential}, "access token": {"alice"},
		} {
			for _, path := range []string{ticketsPath, ghost} {
				refused(name+" at "+path, m.raw(e, path, body, nil, credentials...))
			}
		}
		var refusals []string
		for name, res := range map[string]response{
			"client of another repository": m.raw(e, ticketsPath, body, nil, elsewhereCredential),
			"missing repository":           m.raw(e, ghost, body, nil, mergeCredential),
		} {
			checkCode(t, name, res, http.StatusForbidden, "")
			refusals = append(refusals, strings.ReplaceAll(string(res.body), res.header.Get("X-Request-Id"), ""))
		}
		if refusals[0] != refusals[1] {
			t.Errorf("refusals differ: %q", refusals)
		}
	}
	closed, _ := m.ticketing(func(c *storageapi.Config) { c.ForgeClients = nil })
	refused("no client file", askTicket(closed, ticketRequest(m.binding(1))))

	// The path and the query's syntax come before the credential, as on a cancellation.
	checkCode(t, "malformed query", sendRaw(e, ticketsPath+"?a;b", "", content{}), http.StatusBadRequest, "")
	checkCode(t, "invalid name", sendRaw(e, strings.Replace(ticketsPath, "/app/", "/-app/", 1), "", content{}), http.StatusNotFound, "")
}

func TestMergeTicketDeadline(t *testing.T) {
	m := newMergeEnv(t)
	e, _ := m.ticketing(nil)
	body := ticketRequest(m.binding(1))
	for name, tc := range map[string]struct {
		deadline any
		want     int
	}{
		"last moment":     {ticketNow.Add(1), http.StatusOK},
		"16 minutes":      {ticketNow.Add(16 * time.Minute), http.StatusOK},
		"another zone":    {"2001-12-27T14:15:00+02:00", http.StatusOK},
		"now":             {ticketNow, http.StatusUnprocessableEntity},
		"over 16 minutes": {ticketNow.Add(16*time.Minute + 1), http.StatusUnprocessableEntity},
		"null":            {nil, http.StatusUnprocessableEntity},
		"year 0":          {"0000-01-01T00:00:00Z", http.StatusUnprocessableEntity},
		"number":          {1, http.StatusUnprocessableEntity},
		"no zone":         {"2001-12-27T12:15:00", http.StatusUnprocessableEntity},
		"comma":           {"2001-12-27T12:15:00,1Z", http.StatusUnprocessableEntity},
	} {
		if res := askTicket(e, body.with("deadline", tc.deadline)); res.status != tc.want {
			t.Errorf("%s: status %d, want %d: %s", name, res.status, tc.want, res.body)
		}
	}
	checkCode(t, "missing", askTicket(e, fields{"binding": m.binding(1)}), http.StatusUnprocessableEntity, "")
}

// No refusal or failure, and no log line about one, holds the client ID or a value of
// the request, except the repository ID.
func TestMergeTicketRefused(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	logged := func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	e, _ := m.ticketing(logged)
	binding := m.binding(1)
	check := func(name string, res response, status int, code string) {
		t.Helper()
		checkCode(t, name, res, status, code)
		out := string(res.body) + log.String()
		for field, v := range binding {
			if s := fmt.Sprintf("%s", v); field != "repository_id" && strings.Contains(out, s) {
				t.Errorf("%s: %s is in %s", name, field, out)
			}
		}
		if strings.Contains(out, ticketNow.Format("2006-01-02T15:")) {
			t.Errorf("%s: the deadline is in %s", name, out)
		}
	}
	malformed := func(name, sent string) {
		t.Helper()
		res := sendRaw(e, ticketsPath, "", content{"application/json", sent}, mergeCredential)
		check(name, res, http.StatusBadRequest, "")
		if !strings.Contains(string(res.body), "the body must be a JSON object with a merge binding, a deadline and no other fields") {
			t.Errorf("%s: body %s, want the fixed message", name, res.body)
		}
	}
	m.unchanged("refusals", func() {
		for field, v := range binding {
			malformed("member named as the "+field, fmt.Sprintf(`{%q:1}`, v))
			malformed("binding member named as the "+field, fmt.Sprintf(`{"binding":{%q:1}}`, v))
		}
		for name, sent := range map[string]string{
			"no body": "", "null": "null", "array": "[]", "trailing": "{}{}", "repeated": `{"binding":{},"binding":{}}`,
			"bad value before a syntax error": `{"deadline":1,`, "bad value before a repeated field": `{"deadline":1,"deadline":1}`,
			"bad value before an unknown field":           `{"deadline":1,"unexpected":true}`,
			"bad binding before an unknown field":         `{"binding":1,"unexpected":true}`,
			"bad value before an unknown binding field":   `{"deadline":1,"binding":{"unexpected":true}}`,
			"bad binding value before an unknown field":   `{"binding":{"marker":1},"unexpected":true}`,
			"bad and unknown field in the binding":        `{"binding":{"marker":1,"unexpected":true}}`,
			"bad value before a field in another case":    `{"deadline":1,"Binding":{}}`,
			"bad value before a repeated field inside it": `{"deadline":{"x":1,"x":1}}`,
			"bad value before trailing data":              `{"deadline":1}{}`,
		} {
			malformed(name, sent)
		}
		check("too large", sendRaw(e, ticketsPath, "", content{"application/json", "{" + strings.Repeat(" ", 64<<10) + "}"}, mergeCredential), http.StatusRequestEntityTooLarge, "")
		check("text", sendRaw(e, ticketsPath, "", content{"text/plain", "{}"}, mergeCredential), http.StatusUnsupportedMediaType, "")

		ask := func(name string, binding fields, status int, code string) {
			t.Helper()
			check(name, askTicket(e, ticketRequest(binding)), status, code)
		}
		for name, sent := range map[string]string{
			"binding of the wrong type": `{"binding":1}`, "null binding": `{"binding":null}`, "object as the deadline": `{"deadline":{"unexpected":true}}`,
			"two bad values": `{"deadline":1,"binding":{"marker":1,"source_ref_raw":"!"}}`,
		} {
			check(name, sendRaw(e, ticketsPath, "", content{"application/json", sent}, mergeCredential), http.StatusUnprocessableEntity, "")
		}
		ask("no values", fields{}, http.StatusUnprocessableEntity, "")
		for field, v := range map[string]any{
			"operation_id": "1", "marker": restoredMarker, "forge_client_id": "elsewhere-7", "repository_id": "1", "pull_request_id": "1",
			"version_id": "1", "source_ref_raw": []byte("refs/tags/v1"), "source_oid": "main", "actor_account_id": "1", "actor_subject": "",
		} {
			ask("invalid "+field, binding.with(field, v).signed(), http.StatusUnprocessableEntity, "")
		}
		for field, v := range map[string]any{"source_ref_raw": "!", "operation_id": 1, "actor_subject": []string{carol}} {
			ask("undecodable "+field, binding.with(field, v), http.StatusUnprocessableEntity, "")
		}

		// Each of these has its form, so only the digest can refuse it.
		for field, v := range map[string]any{
			"operation_id": operation(2), "marker": "initial-" + unknownID, "pull_request_id": unknownID, "version_id": unknownID,
			"source_ref_raw": []byte("refs/heads/x"), "target_ref_raw": []byte("refs/heads/x"), "source_oid": sub, "target_oid": sub, "merge_base": sub,
			"actor_account_id": bobID, "actor_subject": bob, "request_digest": strings.Repeat("0", 96),
		} {
			ask("digest of another "+field, binding.with(field, v), http.StatusUnprocessableEntity, "")
		}
		ask("another repository's ID with the wrong digest", binding.with("repository_id", m.other), http.StatusConflict, "merge_refused")
		ask("another repository's ID", binding.with("repository_id", m.other).signed(), http.StatusConflict, "merge_refused")
		ask("another marker", binding.with("marker", "initial-"+unknownID).signed(), http.StatusConflict, "merge_refused")
		check("late", askTicket(e, ticketRequest(binding).with("deadline", ticketNow)), http.StatusUnprocessableEntity, "")

		broken, _ := m.ticketing(func(c *storageapi.Config) {
			logged(c)
			c.SealMergeTicket = func(*margitv1.MergeTicket) (string, error) { return "", errors.New("no key") }
		})
		check("sealing fails", askTicket(broken, ticketRequest(binding)), http.StatusInternalServerError, "")
	})

	// The manifest is read after the credential and before the body, and running out of
	// time is a failure like any other.
	defer storageapi.SetReceiptTimeout(200 * time.Millisecond)()
	for name, fault := range map[string]fake.Fault{
		"unreadable": fake.Fail(errors.New("bucket down")), "corrupt": fake.Corrupt(), "slow": fake.Delay(time.Minute),
	} {
		b, err := json.Marshal(ticketRequest(binding))
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range []content{{"application/json", string(b)}, {"text/plain", "{"}} {
			m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Times: 1, Fault: fault})
			check("manifest "+name+", no credential", sendRaw(e, ticketsPath, "", body), http.StatusUnauthorized, "")
			check("manifest "+name, sendRaw(e, ticketsPath, "", body, mergeCredential), http.StatusInternalServerError, "")
		}
	}
}

// After a restore no pod issues a ticket, whichever marker the request names. A pod
// without a marker file and a manifest with a gap in its index refuse too.
func TestMergeTicketReviewUnavailable(t *testing.T) {
	m := newMergeEnv(t)
	marked := func(marker string) *env {
		e, _ := m.ticketing(func(c *storageapi.Config) {
			c.WAL = c.WAL.WithReviewMarkers(map[string]string{m.repoID: marker})
		})
		return e
	}
	for name, marker := range map[string]string{"restored": restoredMarker, "no marker": ""} {
		checkCode(t, name, askTicket(marked(marker), ticketRequest(m.binding(1))), http.StatusConflict, "merge_refused")
	}
	m.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	checkCode(t, "gap", askTicket(marked(reviewMarker), ticketRequest(m.binding(1))), http.StatusConflict, "merge_refused")
}

// A credential is refused before the lookup, so an outage doesn't show without one.
func TestMergeTicketLookupFails(t *testing.T) {
	m := newMergeEnv(t)
	e, _ := m.ticketing(func(c *storageapi.Config) { c.Names = names.NewCache(c.Store) })
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Fault: fake.Fail(errors.New("bucket down"))})
	checkCode(t, "no credential", sendJSON(e, ticketsPath, "", ticketRequest(m.binding(1))), http.StatusUnauthorized, "")
	checkCode(t, "credential", askTicket(e, ticketRequest(m.binding(1))), http.StatusInternalServerError, "")
}
