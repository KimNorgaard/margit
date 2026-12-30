package storageapi_test

import (
	"encoding/json/v2"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const automaticPath = registerPath + "/" + pullRequestID + "/automatic-versions"

// automaticRequest asks for a version for the push that followed the first version.
func (m *mergeEnv) automaticRequest() fields {
	return fields{
		"repository_id": m.repoID, "marker": reviewMarker, "version_id": thirdVersionID,
		"previous_version_id": firstVersionID, "source_seq": m.enabledSeq + 3,
	}
}

func askAutomatic(e *env, body fields) response {
	e.t.Helper()
	return sendJSON(e, automaticPath, "", body, mergeCredential)
}

// automatic fails the test unless res is the answer to automaticRequest, with the tips
// of the second version and no other field.
func (m *mergeEnv) automatic(name string, res response) {
	m.t.Helper()
	b, err := json.Marshal(m.automaticRequest().with("pull_request_id", pullRequestID).
		with("source_oid", m.second.SourceOid).with("target_oid", m.second.TargetOid).with("merge_base", m.second.MergeBase))
	if err != nil {
		m.t.Fatal(err)
	}
	if res.status != http.StatusOK || !sameJSON(m.t, string(res.body), string(b)) {
		m.t.Errorf("%s: status %d, body %s, want %s", name, res.status, res.body, b)
	}
}

// The forge client is the only actor. The same request gets the first answer on another
// pod, without a write or a read slot, after the source has moved and the target is gone.
func TestAutomaticVersionRoute(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	logged := func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	before := read(t, m.env, m.repoID).Manifest.GetSeq()
	res := askAutomatic(m.moving(logged), m.automaticRequest())
	m.automatic("register", res)
	entry := lastEntry(t, m.s, m.repoID)
	if entry.GetSeq() != before+1 || entry.GetRegisterAutomaticVersion().GetVersionId() != thirdVersionID || entry.GetActor() != "forge:"+mergeClient ||
		entry.GetActorAccountId() != "" || entry.GetActorTokenId() != "" || entry.GetRequestId() != res.header.Get("X-Request-Id") {
		t.Errorf("entry %v, want an automatic version by the forge", entry)
	}

	var got storageapiv1.Registration
	getWithForge(m.env, registrationPath("app", pullRequestID, thirdVersionID, m.query()), "reader", forgeCredential).decode(t, http.StatusOK, &got)
	if !got.Automatic || got.AuthorAccountId != "" || got.SourceOid != m.second.SourceOid {
		t.Errorf("registration %+v, want an automatic one without an author", got)
	}

	for _, u := range []*margitv1.RefUpdate{
		{Ref: []byte(featureRef), OldOid: m.second.SourceOid, NewOid: m.second.MergeBase},
		{Ref: []byte("refs/heads/main"), OldOid: m.second.TargetOid},
	} {
		if err := m.push(u); err != nil {
			t.Fatal(err)
		}
	}
	full := make(chan struct{}, 1)
	full <- struct{}{}
	other := m.moving(func(c *storageapi.Config) {
		logged(c)
		c.ReadSlots = full
	})
	bucket := m.bucket()
	m.automatic("again", askAutomatic(other, m.automaticRequest()))
	if m.bucket() != bucket {
		t.Error("the repeated request changed the bucket")
	}
	if strings.Contains(log.String(), mergeClient) {
		t.Errorf("the log names the client: %s", log)
	}
}

// The credential and the permission come before the manifest and the body, with the
// answers of moved-versions.
func TestAutomaticVersionPermissions(t *testing.T) {
	m := newMergeEnv(t)
	b, err := json.Marshal(m.automaticRequest())
	if err != nil {
		t.Fatal(err)
	}
	valid := content{"application/json", string(b)}
	ghost := strings.Replace(automaticPath, "/app/", "/ghost/", 1)
	var logs strings.Builder
	granted := m.moving(func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	checkCode(t, "granted", m.raw(granted, automaticPath, content{"text/plain", "{"}, nil, mergeCredential), http.StatusUnsupportedMediaType, "")

	// The manifest can't be read, so an answer other than 401 or 403 shows that it was tried.
	m.s.Add(fake.Rule{Op: fake.OpGet, Key: manifest.Key(m.repoID), Fault: fake.Fail(errors.New("refs/heads/private"))})
	for _, body := range []content{valid, {"text/plain", "{"}} {
		for name, tc := range map[string]struct {
			authorization, credentials []string
		}{
			"valid token":    {[]string{"Bearer carol"}, []string{mergeCredential}},
			"empty header":   {[]string{""}, []string{mergeCredential}},
			"only a token":   {[]string{"Bearer carol"}, nil},
			"no credential":  {nil, nil},
			"another secret": {nil, []string{mergeClient + ":" + secret(3)}},
			"repeated":       {nil, []string{mergeCredential, mergeCredential}},
		} {
			for _, path := range []string{automaticPath, ghost} {
				res := m.raw(granted, path, body, tc.authorization, tc.credentials...)
				checkCode(t, name+" at "+path, res, http.StatusUnauthorized, "")
				if got := res.header.Values("WWW-Authenticate"); len(got) != 1 || got[0] != `Margit-Forge-Client realm="margit"` {
					t.Errorf("%s: challenges %q, want the one of the forge credential", name, got)
				}
			}
		}

		for name, tc := range map[string]struct {
			allow      func(client, repoID string) bool
			credential string
		}{
			"no permissions":               {nil, mergeCredential},
			"permission elsewhere":         {func(_, id string) bool { return id == m.other }, mergeCredential},
			"permission of another client": {func(client, _ string) bool { return client != mergeClient }, mergeCredential},
			"permission without access":    {func(string, string) bool { return true }, elsewhereCredential},
		} {
			e := m.moving(func(c *storageapi.Config) { c.AutomaticVersions = tc.allow })
			res, missing := m.raw(e, automaticPath, body, nil, tc.credential), m.raw(e, ghost, body, nil, tc.credential)
			checkCode(t, name, res, http.StatusForbidden, "")
			strip := func(r response) string {
				return strings.ReplaceAll(string(r.body), r.header.Get("X-Request-Id"), "")
			}
			if missing.status != res.status || strip(missing) != strip(res) {
				t.Errorf("%s: %s differs from %s for a missing repository", name, res.body, missing.body)
			}
		}
		checkCode(t, "manifest unreadable", m.raw(granted, automaticPath, body, nil, mergeCredential), http.StatusInternalServerError, "")
		if strings.Contains(logs.String(), "refs/heads/private") {
			t.Error("manifest read logged a private ref")
		}
	}
}

// Every refusal has its status and code and writes nothing. No refusal, and no log line
// about one, holds the client ID or a value of the request, except the repository ID.
func TestAutomaticVersionRefused(t *testing.T) {
	m := newMergeEnv(t)
	log := &strings.Builder{}
	logged := func(c *storageapi.Config) {
		c.Log = slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	e := m.moving(logged)
	check := func(name string, res response, status int, code string) {
		t.Helper()
		checkCode(t, name, res, status, code)
		out := string(res.body) + log.String()
		for _, s := range []string{mergeClient, reviewMarker, restoredMarker, pullRequestID, firstVersionID, secondVersionID, thirdVersionID, unknownID, "unexpected", "987654321"} {
			if strings.Contains(out, s) {
				t.Errorf("%s: %s is in %s", name, s, out)
			}
		}
	}
	valid := m.automaticRequest()
	pushed := m.enabledSeq + 3
	m.unchanged("refusals", func() {
		malformed := func(name, sent string) {
			t.Helper()
			res := sendRaw(e, automaticPath, "", content{"application/json", sent}, mergeCredential)
			check(name, res, http.StatusBadRequest, "")
			if want := "the body must be a JSON object with the fields of this request, in their types, and no others"; !strings.Contains(string(res.body), want) {
				t.Errorf("%s: body %s, want the fixed message", name, res.body)
			}
		}
		for name, sent := range map[string]string{
			"no body": "", "null": "null", "array": "[]", "truncated": `{"marker":`, "trailing": "{}{}",
			"repeated field": `{"marker":"x","marker":"x"}`, "field in another case": `{"Marker":"x"}`,
			"value as a field name": `{"` + unknownID + `":1}`, "marker of another type": `{"marker":1}`,
			"sequence as a string": `{"source_seq":"987654321"}`, "negative sequence": `{"source_seq":-987654321}`,
			"fraction": `{"source_seq":987654321.5}`, "sequence over 64 bits": `{"source_seq":98765432198765432198}`,
		} {
			malformed(name, sent)
		}

		// The forge can't name itself, a person, a ref or a commit.
		for _, field := range []string{"pull_request_id", "forge_client_id", "author_account_id", "author_subject", "source_ref_raw", "source_oid", "target_oid", "merge_base"} {
			b, err := json.Marshal(valid.with(field, "unexpected"))
			if err != nil {
				t.Fatal(err)
			}
			malformed(field, string(b))
		}
		check("too large", sendRaw(e, automaticPath, "", content{"application/json", "{" + strings.Repeat(" ", 64<<10) + "}"}, mergeCredential), http.StatusRequestEntityTooLarge, "")
		check("text", sendRaw(e, automaticPath, "", content{"text/plain", "{}"}, mergeCredential), http.StatusUnsupportedMediaType, "")

		for field := range valid {
			missing := maps.Clone(valid)
			delete(missing, field)
			check("no "+field, askAutomatic(e, missing), http.StatusUnprocessableEntity, "")
			check("null "+field, askAutomatic(e, valid.with(field, nil)), http.StatusUnprocessableEntity, "")
		}
		for name, body := range map[string]fields{
			"malformed repository ID":       valid.with("repository_id", "unexpected"),
			"malformed version ID":          valid.with("version_id", strings.ToLower(thirdVersionID)),
			"malformed previous version ID": valid.with("previous_version_id", "unexpected"),
			"version after itself":          valid.with("version_id", firstVersionID),
			"sequence 1":                    valid.with("source_seq", 1),
		} {
			check(name, askAutomatic(e, body), http.StatusUnprocessableEntity, "")
		}
		check("malformed pull request ID", sendJSON(e, registerPath+"/unexpected/automatic-versions", "", valid, mergeCredential), http.StatusUnprocessableEntity, "")

		for name, tc := range map[string]struct {
			body fields
			code string
		}{
			"another repository's ID":       {valid.with("repository_id", m.other), "registration_refused"},
			"another marker":                {valid.with("marker", "initial-"+unknownID), "registration_refused"},
			"unregistered previous version": {valid.with("previous_version_id", unknownID), "registration_refused"},
			"version ID of a person":        {valid.with("version_id", secondVersionID), "registration_mismatch"},
			"sequence ahead":                {valid.with("source_seq", 987654321), "source_seq_ahead"},
			"earlier sequence":              {valid.with("source_seq", pushed-1), "superseded"},
			"move before the version":       {valid.with("previous_version_id", secondVersionID), "superseded"},
		} {
			check(name, askAutomatic(e, tc.body), http.StatusConflict, tc.code)
		}
		unregistered := strings.Replace(automaticPath, pullRequestID, unknownID, 1)
		check("unregistered pull request", sendJSON(e, unregistered, "", valid, mergeCredential), http.StatusConflict, "registration_refused")

		root := read(t, m.env, m.repoID).Manifest.GetReview().GetRoot().GetKey()
		for name, fault := range map[string]fake.Fault{"unreadable index": fake.Fail(errors.New("bucket down")), "corrupt index": fake.Corrupt()} {
			m.s.Add(fake.Rule{Op: fake.OpGet, Key: root, Times: 1, Fault: fault})
			check(name, askAutomatic(e, valid), http.StatusInternalServerError, "")
		}
		for _, marker := range []string{restoredMarker, ""} {
			pod := m.moving(func(c *storageapi.Config) {
				logged(c)
				c.WAL = c.WAL.WithReviewMarkers(map[string]string{m.repoID: marker})
			})
			check("pod with marker "+marker, askAutomatic(pod, valid), http.StatusConflict, "registration_refused")
		}
	})

	m.automatic("register", askAutomatic(e, valid))
	m.unchanged("registered", func() {
		check("another version for the move", askAutomatic(e, valid.with("version_id", unknownID)), http.StatusConflict, "superseded")
		check("same version, another request", askAutomatic(e, valid.with("previous_version_id", secondVersionID)), http.StatusConflict, "registration_mismatch")
	})

	// A branch that is gone is no final answer.
	if err := m.push(&margitv1.RefUpdate{Ref: []byte(featureRef), OldOid: m.second.SourceOid}); err != nil {
		t.Fatal(err)
	}
	gone := valid.with("version_id", unknownID).with("previous_version_id", thirdVersionID).with("source_seq", read(t, m.env, m.repoID).Manifest.GetSeq())
	check("source gone", askAutomatic(e, gone), http.StatusConflict, "registration_refused")
}

// The route makes one attempt, and the same request then goes through.
func TestAutomaticVersionConflict(t *testing.T) {
	m := newMergeEnv(t)
	cas := 0
	e := m.moving(func(c *storageapi.Config) {
		m.racing(c, func() {
			if cas++; cas == 1 {
				m.commit()
			}
		})
	})
	checkCode(t, "lost race", askAutomatic(e, m.automaticRequest()), http.StatusConflict, "registration_conflict")
	if cas != 1 {
		t.Errorf("%d CASes, want 1", cas)
	}
	m.automatic("again", askAutomatic(e, m.automaticRequest()))
}

// The CAS lands, and neither its reply nor the read-back gets through. The same request
// finds the version.
func TestAutomaticVersionLostReply(t *testing.T) {
	m := newMergeEnv(t)
	key := manifest.Key(m.repoID)
	cas := 0
	e := m.moving(func(c *storageapi.Config) {
		m.racing(c, func() {
			if cas++; cas == 1 {
				m.s.Add(fake.Rule{Op: fake.OpPut, Key: key, Times: 1, Fault: fake.DropResponse()})
				m.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Corrupt()})
			}
		})
	})
	res := askAutomatic(e, m.automaticRequest())
	checkCode(t, "lost reply", res, http.StatusServiceUnavailable, "outcome_unknown")
	if strings.Contains(string(res.body), "get the registration") {
		t.Errorf("%s asks for a read that needs a person's token", res.body)
	}
	m.unchanged("again", func() { m.automatic("again", askAutomatic(e, m.automaticRequest())) })
}

// A full manifest refuses the version before any upload, and still answers for one that
// exists.
func TestAutomaticVersionManifestTooLarge(t *testing.T) {
	m := newMergeEnv(t)
	e := m.moving(nil)
	m.registrationEnv.fill()
	bucket := m.bucket()
	checkCode(t, "no room", askAutomatic(e, m.automaticRequest()), http.StatusConflict, "manifest_too_large")
	if m.bucket() != bucket {
		t.Error("the refused request changed the bucket")
	}
	m.room()
	m.automatic("room", askAutomatic(e, m.automaticRequest()))
	m.registrationEnv.fill()
	m.automatic("again, no room", askAutomatic(e, m.automaticRequest()))
}

func TestAutomaticVersionTakesReadSlot(t *testing.T) {
	defer storageapi.SetReadWait(100 * time.Millisecond)()
	m := newMergeEnv(t)
	slots := make(chan struct{}, 1)
	e := m.moving(func(c *storageapi.Config) { c.ReadSlots = slots })
	slots <- struct{}{}
	m.unchanged("no slot", func() {
		res := askAutomatic(e, m.automaticRequest())
		checkCode(t, "no slot", res, http.StatusTooManyRequests, "")
		if res.header.Get("Retry-After") != "10" || !res.close {
			t.Errorf("Retry-After %q, close %v, want 10 and a closed connection", res.header.Get("Retry-After"), res.close)
		}
	})
	<-slots
	m.automatic("slot freed", askAutomatic(e, m.automaticRequest()))
	if len(slots) != 0 {
		t.Error("the slot is still held")
	}
}

// The schemas name exactly the fields of the ADR, so none can name a client, person or ref.
func TestAutomaticVersionSchema(t *testing.T) {
	type schema struct {
		Closed     *bool          `json:"additionalProperties"`
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	var doc struct {
		Components struct {
			Schemas map[string]schema `json:"schemas"`
		} `json:"components"`
	}
	b, err := os.ReadFile("../../../pkg/api/storageapi/v1/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	m := &mergeEnv{&decisionEnv{registrationEnv: &registrationEnv{}}}
	request := m.automaticRequest()
	answer := request.with("pull_request_id", "").with("source_oid", "").with("target_oid", "").with("merge_base", "")
	for name, want := range map[string]fields{"RegisterAutomaticVersionRequest": request, "AutomaticVersion": answer} {
		got := doc.Components.Schemas[name]
		required := fields{}
		for _, field := range got.Required {
			required[field] = true
		}
		for _, have := range []map[string]any{got.Properties, required} {
			if a, b := slices.Sorted(maps.Keys(have)), slices.Sorted(maps.Keys(want)); !slices.Equal(a, b) {
				t.Errorf("%s: fields %q, want %q", name, a, b)
			}
		}
	}
	if closed := doc.Components.Schemas["RegisterAutomaticVersionRequest"].Closed; closed == nil || *closed {
		t.Error("the request schema allows other fields")
	}
}
