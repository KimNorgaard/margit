package storageapi_test

import (
	"crypto/sha512"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authn/forgeclient"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/usecases/register"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	mergesPath = "/-/api/v1/repos/acme/app/review/merges"
	cancelPath = "/-/api/v1/repos/acme/app/review/merge-cancellations"

	// mergeClient is a client ID that no fixed message holds.
	mergeClient = "quux-7"
	releaseRef  = "refs/heads/release"

	outcomeCanceled = "cancelled" //nolint:misspell // The API's spelling.
)

var (
	mergeCredential = mergeClient + ":" + secret(4)

	// elsewhereCredential is of a client that may act only on acme/other.
	elsewhereCredential = "elsewhere-7:" + secret(5)
)

// mergeEnv is a decisionEnv whose version is a fast-forward.
type mergeEnv struct{ *decisionEnv }

func newMergeEnv(t *testing.T) *mergeEnv {
	t.Helper()
	r := newRegistrationEnv(t)
	src := r.source(r.repoID)
	base := src.commit(src.tree("100644 blob " + src.blob("released") + "\tf"))
	source := src.commit(src.tree("100644 blob "+src.blob("proposed")+"\tf"), base)
	m := &mergeEnv{&decisionEnv{registrationEnv: r, source: source, target: base, mergeBase: base}}
	m.branch(src, releaseRef, base, base)
	m.branch(src, "refs/heads/proposal", source, source)
	if _, err := r.registrar().PullRequest(t.Context(), registrant(alice, aliceID), r.repoID, r.id(decidedPull, decidedVersion),
		[]byte("refs/heads/proposal"), []byte(releaseRef), register.Comparison{SourceOID: source, TargetOID: base, MergeBase: base}); err != nil {
		t.Fatal(err)
	}
	return m
}

// merging is a pod that takes merges from mergeClient.
func (m *mergeEnv) merging(change func(*storageapi.Config)) *env {
	m.t.Helper()
	digest := func(c byte) string {
		return fmt.Sprintf("%x", sha512.Sum384([]byte(strings.Repeat(string(rune(c)), 32))))
	}
	clients, err := forgeclient.Parse(fmt.Appendf(nil,
		`{"clients": [{"id": %q, "secret_sha384": [%q], "repositories": [%q, %q]}, {"id": "elsewhere-7", "secret_sha384": [%q], "repositories": [%q]}]}`,
		mergeClient, digest(4), m.repoID, m.other, digest(5), m.other))
	if err != nil {
		m.t.Fatal(err)
	}
	return m.registering(func(c *storageapi.Config) {
		c.ForgeClients, c.AccountStates = clients, &states{}
		c.Admit, c.Refs = policy.New(builtin.New()), policy.RefChecker{}
		if change != nil {
			change(c)
		}
	})
}

// signed returns a copy of f with the digest of its values.
func (f fields) signed() fields {
	str := func(k string) string {
		if s, ok := f[k].(string); ok {
			return s
		}
		return ""
	}
	ref := func(k string) []byte {
		if b, ok := f[k].([]byte); ok {
			return b
		}
		return nil
	}
	return f.with("request_digest", hex.EncodeToString(reviewdigest.Merge(&margitv1.MergeBinding{
		OperationId: str("operation_id"), Marker: str("marker"), ForgeClientId: str("forge_client_id"), RepoId: str("repository_id"),
		PullRequestId: str("pull_request_id"), VersionId: str("version_id"), SourceRef: ref("source_ref_raw"), TargetRef: ref("target_ref_raw"),
		SourceOid: str("source_oid"), TargetOid: str("target_oid"), MergeBase: str("merge_base"),
		ActorAccountId: str("actor_account_id"), ActorSubject: str("actor_subject"),
	})))
}

// binding is a merge by carol.
func (m *mergeEnv) binding(op int) fields {
	return fields{
		"operation_id": operation(op), "marker": reviewMarker, "forge_client_id": mergeClient, "repository_id": m.repoID,
		"pull_request_id": decidedPull, "version_id": decidedVersion,
		"source_ref_raw": []byte("refs/heads/proposal"), "target_ref_raw": []byte(releaseRef),
		"source_oid": m.source, "target_oid": m.target, "merge_base": m.mergeBase,
		"actor_account_id": carolID, "actor_subject": carol,
	}.signed()
}

// settle is one of the two routes, with the credentials it needs.
type settle struct{ name, path, token string }

func (s settle) send(e *env, body fields) response {
	e.t.Helper()
	return sendJSON(e, s.path, s.token, body, mergeCredential)
}

var (
	doMerge  = settle{"merge", mergesPath, "carol"}
	doCancel = settle{"cancel", cancelPath, ""}
	settles  = []settle{doMerge, doCancel}
)

// settled fails the test unless res is the receipt of body with this outcome from the
// last entry, or from the given receipt.
func (m *mergeEnv) settled(name string, res response, body fields, outcome string, earlier ...storageapiv1.MergeReceipt) storageapiv1.MergeReceipt {
	m.t.Helper()
	if res.status != http.StatusOK {
		m.t.Fatalf("%s: status %d, want 200: %s", name, res.status, res.body)
	}
	b, err := json.Marshal(body)
	if err != nil {
		m.t.Fatal(err)
	}
	last := read(m.t, m.env, m.repoID).Manifest
	want := storageapiv1.MergeReceipt{Outcome: storageapiv1.MergeReceiptOutcome(outcome), Seq: last.GetSeq(), EntryKey: last.GetEntries()[len(last.GetEntries())-1].GetKey()}
	if err := json.Unmarshal(b, &want.Binding); err != nil {
		m.t.Fatal(err)
	}
	if len(earlier) > 0 {
		want = earlier[0]
	}
	var got storageapiv1.MergeReceipt
	res.decode(m.t, http.StatusOK, &got)
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		m.t.Errorf("%s: receipt %+v, want %+v", name, got, want)
	}
	return got
}

// release returns the commit of the target branch.
func (m *mergeEnv) release() string {
	m.t.Helper()
	for _, ref := range read(m.t, m.env, m.repoID).Manifest.GetRefs() {
		if string(ref.GetName()) == releaseRef {
			return ref.GetOid()
		}
	}
	return ""
}

// setPolicy protects the target branch.
func (m *mergeEnv) setPolicy(rule *margitv1.RefPolicyRule) {
	m.t.Helper()
	rule.Ref = []byte(releaseRef)
	waltest.SetRefPolicy(m.t, m.s, signingtest.Signer(), m.repoID, &margitv1.RefPolicy{Revision: ulid.New(time.Now()), Rules: []*margitv1.RefPolicyRule{rule}})
}

// fill leaves no room in the manifest for a receipt.
func (m *mergeEnv) fill() {
	m.t.Helper()
	for i := 0; ; i++ {
		free := wal.MaxManifestSize - manifest.Size(read(m.t, m.env, m.repoID).Manifest)
		if free < 100 {
			return
		}
		name := fmt.Sprintf("refs/heads/%03d", i)
		if pad := min(free-300, 500_000); pad > 0 {
			name += strings.Repeat("f", pad)
		}
		if err := m.push(&margitv1.RefUpdate{Ref: []byte(name), NewOid: m.second.MergeBase}); errors.Is(err, wal.ErrManifestTooLarge) {
			return
		} else if err != nil {
			m.t.Fatal(err)
		}
	}
}

// The person is the actor of a merge. The same request finds its receipt on another
// pod after a branch has moved, and so does a late cancellation.
func TestMergeRoute(t *testing.T) {
	m := newMergeEnv(t)
	rec, next := tracingtest.Collector(t)
	body := m.binding(1)
	res := doMerge.send(m.merging(func(c *storageapi.Config) { c.Tracing = rec }), body)
	merged := m.settled("merge", res, body, "committed")
	data := next()
	var msg collector.ExportTraceServiceRequest
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	root := msg.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()[0]
	attrs := root.GetAttributes()
	if root.GetName() != "merge" || len(attrs) != 1 || attrs[0].GetKey() != "margit.result" ||
		attrs[0].GetValue().GetStringValue() != "committed" || !strings.Contains(string(data), "manifest.cas") {
		t.Error("missing the committed merge or its manifest CAS in the trace")
	}
	for _, secret := range []string{m.repoID, carolID, mergeCredential, operation(1)} {
		if strings.Contains(string(data), secret) {
			t.Error("merge trace contains request data")
		}
	}
	entry := lastEntry(t, m.s, m.repoID)
	if entry.GetPush().GetMerge().GetOperationId() != operation(1) || entry.GetActor() != carol || entry.GetActorAccountId() != carolID ||
		entry.GetActorTokenId() != registrants.tokens["carol"].TokenID || entry.GetRequestId() != res.header.Get("X-Request-Id") {
		t.Errorf("entry %v, want a merge by carol", entry)
	}
	if got := m.release(); got != m.source {
		t.Errorf("the target is at %s, want %s", got, m.source)
	}

	if err := m.push(&margitv1.RefUpdate{Ref: []byte(releaseRef), OldOid: m.source, NewOid: m.target}); err != nil {
		t.Fatal(err)
	}
	other := m.merging(nil)
	m.unchanged("again", func() {
		m.settled("merge again", doMerge.send(other, body), body, "committed", merged)
		m.settled("cancel too late", doCancel.send(other, body), body, "committed", merged)
	})
}

// The forge is the only actor of a cancellation, and the merge that arrives after it
// changes no ref.
func TestCancelMergeRoute(t *testing.T) {
	m := newMergeEnv(t)
	body := m.binding(1)
	res := doCancel.send(m.merging(func(c *storageapi.Config) {
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
			t.Error("the cancellation authenticated a person")
			return authn.Principal{}, "", authn.ErrUnauthenticated
		})
	}), body)
	canceled := m.settled("cancel", res, body, outcomeCanceled)
	entry := lastEntry(t, m.s, m.repoID)
	if entry.GetCancelMerge() == nil || entry.GetActor() != "forge:"+mergeClient || entry.GetActorAccountId() != "" ||
		entry.GetActorTokenId() != "" || entry.GetRequestId() != res.header.Get("X-Request-Id") {
		t.Errorf("entry %v, want a cancellation by the forge", entry)
	}

	other := m.merging(nil)
	m.unchanged("again", func() {
		m.settled("cancel again", doCancel.send(other, body), body, outcomeCanceled, canceled)
		m.settled("merge too late", doMerge.send(other, body), body, outcomeCanceled, canceled)
	})
	if got := m.release(); got != m.target {
		t.Errorf("the target is at %s, want %s", got, m.target)
	}

	// Storage may never have received the merge, so nothing about it is checked.
	unknown := m.binding(2).with("version_id", unknownID).with("merge_base", m.source).with("actor_subject", bob).signed()
	m.settled("cancel an unknown merge", doCancel.send(other, unknown), unknown, outcomeCanceled)
	next := m.binding(3)
	m.settled("merge under another operation ID", doMerge.send(other, next), next, "committed")
}

// A merge needs the person and the forge, and neither credential stands in for the
// other. All of it is decided before the body is read.
func TestMergePermissions(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	malformed := content{"text/plain", "{"}
	m.unchanged("refused callers", func() {
		for token, want := range map[string]int{
			"": http.StatusUnauthorized, "nope": http.StatusUnauthorized, mergeCredential: http.StatusUnauthorized,
			"reads": http.StatusForbidden, "unscoped": http.StatusForbidden, "hostonly": http.StatusForbidden,
			"robot": http.StatusForbidden, "unbound": http.StatusForbidden,
		} {
			checkCode(t, token, sendJSON(e, mergesPath, token, m.binding(1), mergeCredential), want, "")
			checkCode(t, "malformed, "+token, sendRaw(e, mergesPath, token, malformed, mergeCredential), want, "")
		}
		for name, credentials := range map[string][]string{
			"none":                         nil,
			"another secret":               {mergeClient + ":" + secret(3)},
			"client of another repository": {elsewhereCredential},
			"repeated":                     {mergeCredential, mergeCredential},
			"access token":                 {"carol"},
		} {
			checkCode(t, name, sendJSON(e, mergesPath, "carol", m.binding(1), credentials...), http.StatusForbidden, "invalid_forge_client")
			checkCode(t, "malformed, "+name, sendRaw(e, mergesPath, "carol", malformed, credentials...), http.StatusForbidden, "invalid_forge_client")
		}
		closed := m.merging(func(c *storageapi.Config) { c.ForgeClients = nil })
		checkCode(t, "no client file", doMerge.send(closed, m.binding(1)), http.StatusForbidden, "invalid_forge_client")

		// The person in the binding is the one who sends it.
		for name, body := range map[string]fields{
			"another person":  m.binding(1).with("actor_account_id", aliceID).with("actor_subject", alice).signed(),
			"another account": m.binding(1).with("actor_account_id", aliceID).signed(),
			"another login":   m.binding(1).with("actor_subject", alice).signed(),
		} {
			checkCode(t, name, doMerge.send(e, body), http.StatusUnprocessableEntity, "")
		}
		checkCode(t, "missing repository", sendJSON(e, strings.Replace(mergesPath, "/app/", "/ghost/", 1), "carol", m.binding(1), mergeCredential), http.StatusNotFound, "")
	})
}

// raw sends a cancellation with these Authorization headers.
func (m *mergeEnv) raw(e *env, path string, c content, authorization []string, credentials ...string) response {
	m.t.Helper()
	req, err := http.NewRequestWithContext(m.t.Context(), "POST", e.srv.URL+path, strings.NewReader(c.body))
	if err != nil {
		m.t.Fatal(err)
	}
	req.Header.Set("Content-Type", c.mediaType)
	if authorization != nil {
		req.Header["Authorization"] = authorization
	}
	for _, credential := range credentials {
		req.Header.Add(forgeclient.Header, credential)
	}
	return e.send(req)
}

// Only the forge credential lets a cancellation in. Any Authorization header is
// refused without a look at the token, and a client can't tell a repository that it
// may not act on from one that doesn't exist.
func TestCancelMergePermissions(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	e := m.merging(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, nil))
		c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
			t.Error("the cancellation authenticated a person")
			return registrants.tokens["alice"], aliceID, nil
		})
	})
	b, err := json.Marshal(m.binding(1))
	if err != nil {
		t.Fatal(err)
	}
	ghost := strings.Replace(cancelPath, "/app/", "/ghost/", 1)
	m.unchanged("refused callers", func() {
		for _, body := range []content{{"application/json", string(b)}, {"text/plain", "{"}} {
			for name, h := range map[string][]string{
				"valid token": {"Bearer alice"}, "invalid token": {"Bearer nope"}, "Basic": {"Basic YWxpY2U6YWxpY2U="},
				"unknown scheme": {"Digest x"}, "empty": {""}, "repeated": {"Bearer alice", "Bearer alice"},
				"forge credential": {"Bearer " + secret(4)},
			} {
				res := m.raw(e, cancelPath, body, h, mergeCredential)
				checkCode(t, name, res, http.StatusUnauthorized, "")
				if res.header.Get("WWW-Authenticate") == "" {
					t.Errorf("%s: no WWW-Authenticate header", name)
				}
			}
			for name, credentials := range map[string][]string{
				"none":           nil,
				"empty":          {""},
				"another secret": {mergeClient + ":" + secret(3)},
				"another client": {"other:" + secret(4)},
				"repeated":       {mergeCredential, mergeCredential},
				"access token":   {"alice"},
			} {
				for _, path := range []string{cancelPath, ghost} {
					checkCode(t, name+" at "+path, m.raw(e, path, body, nil, credentials...), http.StatusUnauthorized, "")
				}
			}
			var refusals []string
			for name, res := range map[string]response{
				"client of another repository": m.raw(e, cancelPath, body, nil, elsewhereCredential),
				"missing repository":           m.raw(e, ghost, body, nil, elsewhereCredential),
				"missing for every client":     m.raw(e, ghost, body, nil, mergeCredential),
			} {
				checkCode(t, name, res, http.StatusForbidden, "")
				refusals = append(refusals, strings.ReplaceAll(string(res.body), res.header.Get("X-Request-Id"), ""))
			}
			if refusals[0] != refusals[1] || refusals[1] != refusals[2] {
				t.Errorf("refusals differ: %q", refusals)
			}
		}
		closed := m.merging(func(c *storageapi.Config) { c.ForgeClients = nil })
		checkCode(t, "no client file", doCancel.send(closed, m.binding(1)), http.StatusUnauthorized, "")
	})
	if got := log.String(); got == "" || strings.Contains(got, mergeClient) || strings.Contains(got, "elsewhere-7") || strings.Contains(got, secret(4)) {
		t.Errorf("log %q, want refusals without a client or secret", got)
	}
}

// A credential is refused before the lookup, so an outage doesn't show without one.
func TestCancelMergeLookupFails(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(func(c *storageapi.Config) { c.Names = names.NewCache(c.Store) })
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: "names/acme/app", Fault: fake.Fail(errors.New("bucket down"))})
	checkCode(t, "no credential", sendJSON(e, cancelPath, "", m.binding(1)), http.StatusUnauthorized, "")
	checkCode(t, "credential", doCancel.send(e, m.binding(1)), http.StatusInternalServerError, "")
}

func TestMergeBody(t *testing.T) {
	const jsonType = "application/json"
	m := newMergeEnv(t)
	e := m.merging(nil)
	m.unchanged("refused bodies", func() {
		for _, s := range settles {
			for name, tc := range map[string]struct {
				body content
				want int
			}{
				"text":      {content{"text/plain", `{}`}, http.StatusUnsupportedMediaType},
				"too large": {content{jsonType, `{` + strings.Repeat(" ", 64<<10) + `}`}, http.StatusRequestEntityTooLarge},
				"malformed": {content{jsonType, `{`}, http.StatusBadRequest},
				"null":      {content{jsonType, `null`}, http.StatusBadRequest},
				"array":     {content{jsonType, `[]`}, http.StatusBadRequest},
				"repeated":  {content{jsonType, `{"marker":"a","marker":"a"}`}, http.StatusBadRequest},
				"trailing":  {content{jsonType, `{}{}`}, http.StatusBadRequest},
				"empty":     {content{jsonType, `{}`}, http.StatusUnprocessableEntity},
			} {
				checkCode(t, s.name+", "+name, sendRaw(e, s.path, s.token, tc.body, mergeCredential), tc.want, "")
			}
			body := m.binding(1)
			for _, field := range []string{"token_id", "deadline", "outcome", "Marker"} {
				checkCode(t, s.name+", "+field, s.send(e, body.with(field, "x")), http.StatusBadRequest, "")
			}
			checkCode(t, s.name+", not base64", s.send(e, body.with("target_ref_raw", "refs/heads/main!")), http.StatusBadRequest, "")

			// Without a new digest every other value would be refused for the digest.
			for field, v := range map[string]any{
				"operation_id": "1", "marker": restoredMarker, "forge_client_id": "Q", "repository_id": strings.ToLower(m.repoID),
				"pull_request_id": "1", "version_id": "1", "source_ref_raw": []byte("refs/tags/v1"), "target_ref_raw": []byte("refs/heads/proposal"),
				"source_oid": strings.ToUpper(m.source), "target_oid": m.target[1:], "merge_base": "main",
				"actor_account_id": "1", "actor_subject": "",
			} {
				checkCode(t, s.name+", invalid "+field, s.send(e, body.with(field, v).signed()), http.StatusUnprocessableEntity, "")
				missing := maps.Clone(body)
				delete(missing, field)
				checkCode(t, s.name+", no "+field, s.send(e, missing.signed()), http.StatusUnprocessableEntity, "")
				checkCode(t, s.name+", null "+field, s.send(e, body.with(field, nil).signed()), http.StatusUnprocessableEntity, "")
			}
			digest := fmt.Sprint(body["request_digest"])
			for name, v := range map[string]any{
				"of another merge": m.binding(2)["request_digest"], "uppercase": strings.ToUpper(digest), "short": digest[2:],
				"odd": digest[1:], "not hex": "x" + digest[1:], "empty": "", "null": nil,
			} {
				checkCode(t, s.name+", digest "+name, s.send(e, body.with("request_digest", v)), http.StatusUnprocessableEntity, "")
			}
			checkCode(t, s.name+", another client", s.send(e, body.with("forge_client_id", "elsewhere-7").signed()), http.StatusUnprocessableEntity, "")
		}
	})
}

// Nothing that a refused or failed cancellation returns or logs holds the client ID or
// a value of the binding, except the repository ID. Every malformed body gets the same
// message.
func TestCancelMergeLeaks(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	down := false
	e := m.merging(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		m.racing(c, func() {
			if down {
				m.s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(m.repoID), Times: 1, Fault: fake.DropResponse()})
				m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Times: 1, Fault: fake.Corrupt()})
			}
		})
	})
	body := m.binding(1)
	check := func(name string, res response, status int) {
		t.Helper()
		if res.status != status {
			t.Errorf("%s: status %d, want %d: %s", name, res.status, status, res.body)
		}
		out := string(res.body) + log.String()
		for field, v := range body {
			s := fmt.Sprintf("%s", v)
			if field != "repository_id" && strings.Contains(out, s) {
				t.Errorf("%s: %s is in %s", name, field, out)
			}
		}
	}

	malformed := func(name, sent string) {
		t.Helper()
		res := sendRaw(e, cancelPath, "", content{"application/json", sent}, mergeCredential)
		check(name, res, http.StatusBadRequest)
		var got storageapiv1.Error
		res.decode(t, http.StatusBadRequest, &got)
		if want := "the body must be a JSON object with the fields of a merge binding and no others"; got.Message != want || got.Code != nil {
			t.Errorf("%s: body %s, want only the message %q", name, res.body, want)
		}
	}

	// The decoder would repeat the name of an unknown member.
	for field, v := range body {
		malformed("member named as the "+field, fmt.Sprintf(`{%q:1}`, v))
	}
	for name, sent := range map[string]string{
		"no body": "", "truncated": "{", "null": "null", "array": "[]", "trailing": "{}{}",
		"repeated member": `{"marker":"a","marker":"a"}`, "wrong type": `{"marker":1}`, "not base64": `{"source_ref_raw":"!"}`,
	} {
		malformed(name, sent)
	}
	check("wrong digest", doCancel.send(e, body.with("version_id", unknownID)), http.StatusUnprocessableEntity)
	check("another client", doCancel.send(e, body.with("forge_client_id", "other").signed()), http.StatusUnprocessableEntity)
	check("another repository", doCancel.send(e, body.with("repository_id", m.other).signed()), http.StatusConflict)
	check("another marker", doCancel.send(e, body.with("marker", "initial-"+unknownID).signed()), http.StatusConflict)
	down = true
	check("unknown outcome", doCancel.send(e, body), http.StatusServiceUnavailable)
	down = false
	check("operation ID used again", doCancel.send(e, body.with("version_id", unknownID).signed()), http.StatusConflict)
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Fault: fake.Fail(errors.New("bucket down"))})
	check("bucket down", doCancel.send(e, body), http.StatusInternalServerError)
}

func TestMergeRefused(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	m.unchanged("refusals", func() {
		refused := func(name string, res response) {
			t.Helper()
			checkCode(t, name, res, http.StatusConflict, "merge_refused")
		}
		restored := m.pod(restoredMarker, func(c *storageapi.Config) {
			c.Authn, c.AccountStates, c.Admit, c.Refs = registrants, &states{}, policy.New(builtin.New()), policy.RefChecker{}
		})
		own := m.binding(1).with("forge_client_id", "forge").signed()
		for _, s := range settles {
			refused(s.name+", another repository's ID", s.send(e, m.binding(1).with("repository_id", m.other).signed()))
			refused(s.name+", another marker", s.send(e, m.binding(1).with("marker", "initial-"+unknownID).signed()))
			refused(s.name+", restored pod", sendJSON(restored, s.path, s.token, own, forgeCredential))
		}
		for field, v := range map[string]any{
			"version_id": unknownID, "pull_request_id": otherPull, "source_ref_raw": []byte("refs/heads/main"),
			"source_oid": m.second.SourceOid, "merge_base": m.source,
		} {
			refused("another "+field, doMerge.send(e, m.binding(1).with(field, v).signed()))
		}
	})

	// A pod without the checks of a merge never commits one.
	for name, change := range map[string]func(*storageapi.Config){
		"no admission":     func(c *storageapi.Config) { c.Admit = nil },
		"no ref policy":    func(c *storageapi.Config) { c.Refs = nil },
		"no account state": func(c *storageapi.Config) { c.AccountStates = nil },
	} {
		m.unchanged(name, func() {
			checkCode(t, name, doMerge.send(m.merging(change), m.binding(1)), http.StatusInternalServerError, "")
		})
	}

	first := m.binding(1)
	m.settled("cancel", doCancel.send(e, first), first, outcomeCanceled)
	reused := first.with("version_id", unknownID).signed()
	m.unchanged("operation ID used again", func() {
		for _, s := range settles {
			checkCode(t, s.name, s.send(e, reused), http.StatusConflict, "operation_reused")
		}
	})

	m.leaveGap(margitv1.Visibility_VISIBILITY_PUBLIC)
	m.unchanged("gap", func() {
		for _, s := range settles {
			checkCode(t, s.name+", gap", s.send(e, first), http.StatusConflict, "merge_refused")
		}
	})
}

// The ref policy decides on a merge, and never on its cancellation or a receipt.
func TestMergePolicy(t *testing.T) {
	m := newMergeEnv(t)
	accounts := &states{}
	e := m.merging(func(c *storageapi.Config) { c.AccountStates = accounts })
	body := m.binding(1)
	refused := func(name, reason string) {
		t.Helper()
		m.unchanged(name, func() {
			var got storageapiv1.Error
			doMerge.send(e, body).decode(t, http.StatusConflict, &got)
			if got.Code == nil || *got.Code != "merge_refused" || !strings.Contains(got.Message, reason) || strings.Contains(got.Message, "decide") {
				t.Errorf("%s: %+v, want merge_refused with %q", name, got, reason)
			}
		})
	}
	m.setPolicy(&margitv1.RefPolicyRule{
		RequiredApprovals: 1, RequiredChecks: []*margitv1.RequiredCheck{{Context: "ci/build", Reporter: "serviceaccount:ci"}},
	})
	refused("no check result", `"refs/heads/release" requires the check "ci/build", and "serviceaccount:ci" has reported no success for the source commit`)
	report := checkReport()
	report.GetReportCheck().Commit = m.source
	waltest.ReportCheck(t, m.s, signingtest.Signer(), m.repoID, report)
	refused("no approval", `"refs/heads/release" requires 1 approvals, and 0 count`)
	other := m.binding(2)
	m.settled("cancel", doCancel.send(e, other), other, outcomeCanceled)

	approve := m.approval(3, 0)
	m.receipt("approve", sendJSON(e, approvalsPath, "carol", approve), approve)
	accounts.err = errors.New("directory down")
	m.unchanged("accounts unknown", func() {
		checkCode(t, "accounts unknown", doMerge.send(e, body), http.StatusInternalServerError, "")
	})
	accounts.err = nil
	merged := m.settled("approved", doMerge.send(e, body), body, "committed")

	accounts.err = errors.New("directory down")
	own := m.withdrawal(4, carolID)
	m.receipt("withdraw", sendJSON(e, withdrawPath, "carol", own), own)
	m.settled("again", doMerge.send(e, body), body, "committed", merged)
}

// setChecks lets an admin set a policy through the API on e whose rule for the target
// branch requires the check ci/build from each reporter. It returns the new revision.
func (m *mergeEnv) setChecks(e *env, revision string, reporters ...string) string {
	m.t.Helper()
	pairs := make([]string, 0, 2*len(reporters))
	for _, r := range reporters {
		pairs = append(pairs, "ci/build", r)
	}
	_, revision = policyOf(m.t, e.do("PUT", policyPath, "alice", policyBody(revision, ruleWithChecks(releaseRef, 0, pairs...))))
	return revision
}

// refusedCheck fails the test unless e refuses the merge body because reporter, a service
// account, has reported no success for its source commit.
func (m *mergeEnv) refusedCheck(e *env, name string, body fields, reporter string) {
	m.t.Helper()
	m.unchanged(name, func() {
		var got storageapiv1.Error
		doMerge.send(e, body).decode(m.t, http.StatusConflict, &got)
		if want := fmt.Sprintf("%q has reported no success", "serviceaccount:"+reporter); got.Code == nil || *got.Code != "merge_refused" || !strings.Contains(got.Message, want) {
			m.t.Errorf("%s: %+v, want merge_refused with %q", name, got, want)
		}
	})
}

// Checks set through the API hold up a merge until every reporter has reported a
// success for the source commit, also without required approvals.
func TestMergeChecksFromAPI(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	body := m.binding(1)
	report := func(commit string) {
		t.Helper()
		r := checkReport()
		r.GetReportCheck().Commit = commit
		waltest.ReportCheck(t, m.s, signingtest.Signer(), m.repoID, r)
	}

	revision := m.setChecks(e, "", "ci")
	m.refusedCheck(e, "no result", body, "ci")
	report(m.target)
	m.refusedCheck(e, "success for another commit", body, "ci")
	report(m.source)
	revision = m.setChecks(e, revision, "ci", "other")
	m.refusedCheck(e, "second reporter", body, "other")
	m.setChecks(e, revision, "ci")
	m.settled("success", doMerge.send(e, body), body, "committed")
}

// An admin, two CI runs and a merge each use a pod of their own. Only the success of the
// newer run lets the merge through, and the late one of the older run changes nothing.
func TestMergeChecksReported(t *testing.T) {
	m := newMergeEnv(t)
	admin, older, newer, merger := m.registering(nil), m.checking(nil), m.checking(nil), m.merging(nil)
	body := m.binding(1)
	report := func(op int, after uint64, state string) fields {
		return m.report(op, after, state).with("commit", m.source)
	}

	m.setChecks(admin, "", "ci")
	m.refusedCheck(merger, "no result", body, "ci")

	pending := report(2, 0, "pending")
	first := m.recorded("older run", sendJSON(older, checksPath, "ci", pending), pending)
	m.refusedCheck(merger, "older run pending", body, "ci")

	pending = report(3, first, "pending")
	second := m.recorded("newer run", sendJSON(newer, checksPath, "ci", pending), pending)
	m.unchanged("late success", func() {
		checkCode(t, "late success", sendJSON(older, checksPath, "ci", report(4, first, "success")), http.StatusConflict, "check_conflict")
	})
	m.refusedCheck(merger, "newer run pending", body, "ci")

	success := report(5, second, "success")
	m.recorded("success", sendJSON(newer, checksPath, "ci", success), success)
	m.settled("merge", doMerge.send(merger, body), body, "committed")
	if got := m.release(); got != m.source {
		t.Errorf("the target branch is at %s, want %s", got, m.source)
	}
}

// A pod on which review is unavailable takes a policy with checks, and no pod merges
// into the branch afterwards, not even with a success from before.
func TestMergeChecksReviewUnavailable(t *testing.T) {
	m := newMergeEnv(t)
	report := checkReport()
	report.GetReportCheck().Commit = m.source
	waltest.ReportCheck(t, m.s, signingtest.Signer(), m.repoID, report)
	restored := m.pod(restoredMarker, func(c *storageapi.Config) {
		c.Authn, c.AccountStates, c.Admit, c.Refs = registrants, &states{}, policy.New(builtin.New()), policy.RefChecker{}
	})
	m.setChecks(restored, "", "ci")

	own := m.binding(1).with("forge_client_id", "forge").signed()
	m.unchanged("merges", func() {
		checkCode(t, "restored pod", sendJSON(restored, mergesPath, "carol", own, forgeCredential), http.StatusConflict, "merge_refused")
		checkCode(t, "pod with the old marker", doMerge.send(m.merging(nil), m.binding(1)), http.StatusConflict, "merge_refused")
	})
}

// changing fails or changes the credential at check number at, counted from 1. A
// cancellation starts each check without a repository, which counts only if it fails.
type changing struct {
	*forgeclient.Clients
	calls, at int
	id        string
	err       error
}

func (c *changing) Authenticate(h http.Header, repoID string) (string, error) {
	if repoID != "" || errors.Is(c.err, forgeclient.ErrCredential) && c.calls+1 == c.at {
		if c.calls++; c.calls == c.at {
			return c.id, c.err
		}
	}
	return c.Clients.Authenticate(h, repoID)
}

// Every attempt checks both credentials twice, also for a receipt, and a failed check
// is never answered as an outcome of the commit.
func TestMergeReauthorized(t *testing.T) {
	carolNow := registrants.tokens["carol"]
	renewed := carolNow
	renewed.TokenID = "01JF0000000000000000000005"
	type person struct {
		p       authn.Principal
		account string
		err     error
	}
	for name, tc := range map[string]struct {
		person *person
		// client and err are what the check of the forge credential returns.
		client string
		err    error

		merge, cancel int
		code          string
	}{
		"revoked or suspended": {person: &person{err: authn.ErrUnauthenticated}, merge: http.StatusUnauthorized},
		"no scope":             {person: &person{registrants.tokens["unscoped"], carolID, nil}, merge: http.StatusForbidden},
		"account gone":         {person: &person{carolNow, "", nil}, merge: http.StatusForbidden},
		"another account":      {person: &person{carolNow, bobID, nil}, merge: http.StatusForbidden},
		"another token":        {person: &person{renewed, carolID, nil}, merge: http.StatusForbidden},
		"error like unknown":   {person: &person{err: fmt.Errorf("directory: %w", wal.ErrUnknownOutcome)}, merge: http.StatusInternalServerError},
		"forge client removed": {err: forgeclient.ErrCredential, merge: http.StatusForbidden, cancel: http.StatusUnauthorized, code: "invalid_forge_client"},
		"repository removed":   {err: forgeclient.ErrRepository, merge: http.StatusForbidden, cancel: http.StatusForbidden, code: "invalid_forge_client"},
		"another client":       {client: "other", merge: http.StatusForbidden, cancel: http.StatusForbidden},
		"forge error like a conflict": {
			err: fmt.Errorf("clients: %w", wal.ErrConflict), merge: http.StatusForbidden, cancel: http.StatusForbidden, code: "invalid_forge_client",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMergeEnv(t)
			people, cas := 0, 0
			changed := 0
			decisions := metrics.NewRegistry().Histogram("decisions", "Decisions.", metrics.DefBuckets, "operation", "result")
			var forge *changing
			e := m.merging(func(c *storageapi.Config) {
				clients, ok := c.ForgeClients.(*forgeclient.Clients)
				if !ok {
					t.Fatalf("ForgeClients is a %T", c.ForgeClients)
				}
				forge = &changing{Clients: clients, id: tc.client, err: tc.err}
				c.ForgeClients, c.DecisionSeconds = forge, decisions
				c.Authn = authnAccount(func(*http.Request) (authn.Principal, string, error) {
					if people++; tc.person != nil && people == changed {
						return tc.person.p, tc.person.account, tc.person.err
					}
					return carolNow, carolID, nil
				})
				m.racing(c, func() {
					if cas++; cas == 1 {
						m.commit()
					}
				})
			})
			at := func(n int) {
				people, forge.calls, cas, changed, forge.at = 0, 0, 0, n, 0
				if tc.person == nil {
					forge.at = n
				}
			}

			for i, s := range settles {
				want, code := tc.merge, tc.code
				if s == doCancel {
					want, code = tc.cancel, ""
				}
				if want == 0 {
					continue
				}
				body := m.binding(i + 1)

				// The route checks once, and each attempt twice.
				for n := 2; n <= 5; n++ {
					at(n)
					checkCode(t, fmt.Sprintf("%s, check %d", s.name, n), s.send(e, body), want, code)
					if got := max(people*min(1, len(s.token)), forge.calls); got != n || cas != (n-2)/2 {
						t.Errorf("%s, check %d: %d checks and %d CASes, want %d", s.name, n, got, cas, (n-2)/2)
					}
				}
				at(0)
				outcome := map[bool]string{true: outcomeCanceled, false: "committed"}[s == doCancel]
				receipt := m.settled(s.name, s.send(e, body), body, outcome)
				m.unchanged("again", func() {
					for n := 2; n <= 3; n++ {
						at(n)
						checkCode(t, fmt.Sprintf("%s again, check %d", s.name, n), s.send(e, body), want, code)
					}
					at(0)
					m.settled(s.name+" again", s.send(e, body), body, outcome, receipt)
				})

				// Only a check that couldn't decide is an error.
				failed := map[bool]string{true: "error", false: "denied"}[want == http.StatusInternalServerError]
				operation := map[bool]string{true: "merge_cancellation", false: "merge"}[s == doCancel]
				for _, result := range []string{"denied", "error"} {
					if got := decisions.Count(operation, result); got != map[bool]uint64{true: 6}[result == failed] {
						t.Errorf("%d of %s ended as %s, want all 6 failed checks as %s", got, operation, result, failed)
					}
				}

				// The next route needs the branches where they were.
				if s == doMerge {
					if err := m.push(&margitv1.RefUpdate{Ref: []byte(releaseRef), OldOid: m.source, NewOid: m.target}); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestMergeConflict(t *testing.T) {
	m := newMergeEnv(t)
	losses, cas := 0, 0
	e := m.merging(func(c *storageapi.Config) {
		m.racing(c, func() {
			if cas++; cas <= losses {
				m.commit()
			}
		})
	})
	for i, s := range []settle{doCancel, doMerge} {
		body, outcome := m.binding(i), []string{outcomeCanceled, "committed"}[i]
		losses, cas = 100, 0
		checkCode(t, s.name, s.send(e, body), http.StatusConflict, "merge_conflict")
		if cas != 6 {
			t.Errorf("%s: %d CASes, want 6", s.name, cas)
		}
		losses, cas = 1, 0
		m.settled(s.name+", one lost race", s.send(e, body), body, outcome)
	}
}

// After an unknown outcome either route finds the receipt.
func TestMergeUnknownOutcome(t *testing.T) {
	m := newMergeEnv(t)
	key := manifest.Key(m.repoID)
	armed := false
	e := m.merging(func(c *storageapi.Config) {
		m.racing(c, func() {
			if armed {
				armed = false
				m.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
				m.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
			}
		})
	})
	for i, s := range []settle{doCancel, doMerge} {
		body, outcome := m.binding(i), []string{outcomeCanceled, "committed"}[i]
		armed = true
		checkCode(t, s.name, s.send(e, body), http.StatusServiceUnavailable, "outcome_unknown")
		m.unchanged("recovery", func() {
			receipt := m.settled("cancel after "+s.name, doCancel.send(e, body), body, outcome)
			m.settled("merge after "+s.name, doMerge.send(e, body), body, outcome, receipt)
		})
	}
}

// A merge that needs git waits for a read slot. A cancellation and a receipt need none.
func TestMergeTakesReadSlot(t *testing.T) {
	m := newMergeEnv(t)
	m.setPolicy(&margitv1.RefPolicyRule{RequiredApprovals: 1})
	slots := make(chan struct{}, 1)
	e := m.merging(func(c *storageapi.Config) { c.ReadSlots = slots })
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	approve := m.approval(3, 0)
	m.receipt("approve", sendJSON(e, approvalsPath, "carol", approve), approve)

	body, other := m.binding(1), m.binding(2)
	slots <- struct{}{}
	m.unchanged("no slot", func() { checkCode(t, "no slot", doMerge.send(e, body), http.StatusTooManyRequests, "") })
	m.settled("cancel", doCancel.send(e, other), other, outcomeCanceled)
	<-slots
	merged := m.settled("slot freed", doMerge.send(e, body), body, "committed")
	if len(slots) != 0 {
		t.Fatal("the slot is still held")
	}
	slots <- struct{}{}
	m.settled("again", doMerge.send(e, body), body, "committed", merged)
}

// At the manifest cap a new merge or cancellation has its own code, and a receipt is
// still found. The cap never hides a missing credential, with or without a receipt.
func TestMergeManifestTooLarge(t *testing.T) {
	m := newMergeEnv(t)
	e := m.merging(nil)
	canceled, fresh := m.binding(1), m.binding(2)
	receipt := m.settled("with room", doCancel.send(e, canceled), canceled, outcomeCanceled)
	m.fill()
	m.unchanged("at the cap", func() {
		for _, s := range settles {
			checkCode(t, s.name, s.send(e, fresh), http.StatusConflict, "manifest_too_large")
			m.settled(s.name+" again", s.send(e, canceled), canceled, outcomeCanceled, receipt)
		}
		for name, body := range map[string]fields{"receipt": canceled, "no receipt": fresh} {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, path string
				header     []string
				credential string
				want       int
				code       string
			}{
				{"merge, reader", mergesPath, []string{"Bearer reads"}, mergeCredential, http.StatusForbidden, ""},
				{"merge, no person", mergesPath, nil, mergeCredential, http.StatusUnauthorized, ""},
				{"merge, invalid token", mergesPath, []string{"Bearer nope"}, mergeCredential, http.StatusUnauthorized, ""},
				{"merge, service account", mergesPath, []string{"Bearer robot"}, mergeCredential, http.StatusForbidden, ""},
				{"merge, another person", mergesPath, []string{"Bearer alice"}, mergeCredential, http.StatusUnprocessableEntity, ""},
				{"merge, no forge", mergesPath, []string{"Bearer carol"}, "", http.StatusForbidden, "invalid_forge_client"},
				{"merge, wrong secret", mergesPath, []string{"Bearer carol"}, mergeClient + ":" + secret(3), http.StatusForbidden, "invalid_forge_client"},
				{"merge, another client", mergesPath, []string{"Bearer carol"}, elsewhereCredential, http.StatusForbidden, "invalid_forge_client"},
				{"cancel, both", cancelPath, []string{"Bearer carol"}, mergeCredential, http.StatusUnauthorized, ""},
				{"cancel, admin", cancelPath, []string{"Bearer alice"}, "", http.StatusUnauthorized, ""},
				{"cancel, no forge", cancelPath, nil, "", http.StatusUnauthorized, ""},
				{"cancel, wrong secret", cancelPath, nil, mergeClient + ":" + secret(3), http.StatusUnauthorized, ""},
				{"cancel, another client", cancelPath, nil, elsewhereCredential, http.StatusForbidden, ""},
			} {
				var credentials []string
				if tc.credential != "" {
					credentials = []string{tc.credential}
				}
				checkCode(t, name+", "+tc.name, m.raw(e, tc.path, content{"application/json", string(b)}, tc.header, credentials...), tc.want, tc.code)
			}
			wrong := body.with("version_id", unknownID)
			for _, s := range settles {
				checkCode(t, name+", "+s.name+" with a wrong digest", s.send(e, wrong), http.StatusUnprocessableEntity, "")
			}
		}
	})
}
