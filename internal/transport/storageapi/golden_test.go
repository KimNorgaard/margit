package storageapi_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/accounts"
	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata/golden")

// walTime has a fraction, so the golden files pin how a time's fraction digits
// are written.
var walTime = time.Date(2026, 1, 2, 3, 4, 5, 120_000_000, time.UTC)

// packSizes holds the fields whose values depend on how the local git
// compresses a pack.
var packSizes = map[string]bool{"pack_bytes": true, "bytes": true}

// ulidPattern, keyIDPattern and entryIDPattern match the IDs that differ between
// runs: repository, organization and request IDs, the IDs of the test signing
// keys, which are generated per process, and the IDs of the entries they sign.
var (
	ulidPattern    = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	keyIDPattern   = regexp.MustCompile(`^[0-9a-f]{96}$`)
	entryIDPattern = regexp.MustCompile(`^v1:[0-9a-f]{96}$`)
)

// TestGolden records the JSON body of every route in testdata/golden, so a
// change to the wire format shows as a diff of those files. Bodies are
// compared after RFC 8785 canonicalization, which ignores field order and
// whitespace. Run with -update to rewrite them.
func TestGolden(t *testing.T) {
	t.Setenv("GIT_AUTHOR_DATE", "1700000000 +0200")
	t.Setenv("GIT_COMMITTER_DATE", "1700000100 +0200")
	clock := func() time.Time { return walTime }
	var w *wal.Writer
	e := newEnvWith(t, builtin.New(), func(c *storageapi.Config) {
		w = wal.NewWriter(c.Store, wal.NewGuard(c.Store, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), clock)
		c.WAL, c.Audit, c.Tokens = w, audit.NewWriter(c.Store, signingtest.Signer(), clock), &fractionTokens{}
	})
	e.w = w

	check := func(name string, want int, r response) {
		t.Helper()
		if r.status != want {
			t.Fatalf("%s: status %d, want %d: %s", name, r.status, want, r.body)
		}
		golden(t, name, r.body)
	}

	check("create_org", http.StatusCreated, e.do("POST", "/-/api/v1/orgs", "admin", `{"name":"acme"}`))
	check("get_org", http.StatusOK, e.do("GET", "/-/api/v1/orgs/acme", "admin", ""))
	check("create_repo", http.StatusCreated, e.do("POST", "/-/api/v1/orgs/acme/repos", "acmeadmin", `{"name":"app"}`))
	check("get_repo", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app", "reader", ""))
	check("error", http.StatusNotFound, e.do("GET", "/-/api/v1/repos/acme/missing", "reader", ""))

	src := e.source(repoID(t, e, "acme", "app"))
	readme := src.blob("# app\n")
	docs := src.tree("100644 blob " + src.blob("guide\n") + "\tguide.md")
	base := src.commit(src.tree(
		"100644 blob "+readme+"\tREADME.md",
		"040000 tree "+docs+"\tdocs",
		"120000 blob "+src.blob("README.md")+"\tlink",
		"160000 commit "+sub+"\tsub",
		"100644 blob "+src.blob("odd")+"\ta\xffb c\n%",
	))
	src.push("refs/heads/main", base)
	head := src.commit(src.tree(
		"100644 blob "+src.blob("# app\n\nMore.\n")+"\tREADME.md",
		"040000 tree "+docs+"\tdocs",
		"100644 blob "+src.blob("\x00\x01binary")+"\tbin",
	), base)
	src.push("refs/heads/dev", head)

	check("update_repo", http.StatusOK, e.do("PATCH", "/-/api/v1/repos/acme/app", "acmeadmin", `{"default_branch":"refs/heads/dev","visibility":"public"}`))
	check("list_repos", http.StatusOK, e.do("GET", "/-/api/v1/orgs/acme/repos", "reader", ""))
	check("list_all_repos", http.StatusOK, e.do("GET", "/-/api/v1/repos", "reader", ""))
	check("list_refs", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/refs", "reader", ""))
	check("list_branches", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/branches", "reader", ""))
	check("get_ref", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/refs/heads/main", "reader", ""))
	check("get_root_tree", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/tree?ref=refs/heads/main", "reader", ""))
	check("get_tree", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/tree/docs?ref=refs/heads/main", "reader", ""))
	check("list_paths", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/paths?ref=refs/heads/main", "reader", ""))
	check("get_root_last_commits", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/last-commits?ref=refs/heads/main", "reader", ""))
	check("get_last_commits", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/last-commits/docs?ref=refs/heads/dev", "reader", ""))
	check("list_commits", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/commits", "reader", ""))
	check("get_commit", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/commits/"+head, "reader", ""))
	check("compare", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/compare?base=refs/heads/main&head=refs/heads/dev", "reader", ""))
	check("list_wal", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/wal", "reader", ""))
	check("get_wal", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/wal/2", "reader", ""))
	check("verify", http.StatusOK, e.do("POST", "/-/api/v1/repos/acme/app/verify", "admin", ""))
	check("usage", http.StatusOK, e.do("GET", "/-/api/v1/repos/acme/app/usage", "admin", ""))
	check("get_ref_policy_none", http.StatusOK, e.do("GET", policyPath, "reader", ""))
	check("set_ref_policy", http.StatusOK, e.do("PUT", policyPath, "acmeadmin", policyBody("", rule("refs/heads/main", 1), rule("refs/heads/a\xff", 0))))
	check("issue_token", http.StatusCreated, e.do("POST", "/-/api/v1/tokens", "admin", `{"name":"ci","scopes":["acme/*:read"],"ttl_seconds":3600}`))
	check("revoke_token", http.StatusOK, e.do("POST", "/-/api/v1/revocations", "admin", `{"token_id":"01JF0000000000000000000005"}`))
	check("revoke_subject", http.StatusOK, e.do("POST", "/-/api/v1/revocations", "admin", `{"subject":"serviceaccount:ci"}`))

	// The organization create above wrote the only event of e, at walTime.
	check("list_audit_fraction", http.StatusOK, e.do("GET", "/-/api/v1/audit", "admin", ""))

	// Two events of newAuditEnv share a millisecond, so their order depends on
	// their random ULID suffixes, and the list stops before them.
	a := newAuditEnv(t)
	check("list_audit", http.StatusOK, a.do("GET", "/-/api/v1/audit?limit=4", "admin", ""))
	for body, id := range a.ids {
		check("get_audit_"+body, http.StatusOK, a.do("GET", "/-/api/v1/audit/"+id, "admin", ""))
	}

	c := newCallerEnv(t, builtin.New(), &directory{})
	check("get_caller", http.StatusOK, c.do("GET", callerPath, "alice", ""))
	check("get_caller_service", http.StatusOK, c.do("GET", callerPath, "ci", ""))

	active := newActiveEnv(t, nil)
	check("active_accounts", http.StatusOK, active.post(activePath, "writer", idList(activeID, suspendedID), secret(1)))
	check("error_reviewer_client", http.StatusForbidden, active.post(activePath, "writer", idList(activeID)))

	registered := newRegistrationEnv(t)
	check("get_registration", http.StatusOK, getWithForge(registered.env, registered.path(), "reader", forgeCredential))
	check("error_forge_client", http.StatusForbidden, getWithForge(registered.env, registered.path(), "reader"))
	check("error_not_registered", http.StatusNotFound, getWithForge(registered.env, registrationPath("app", unknownID, firstVersionID, registered.query()), "reader", forgeCredential))

	registering := registered.registering(nil)
	for _, w := range registered.writes() {
		check("register_"+w.name, http.StatusOK, sendJSON(registering, w.path, "carol", w.body, forgeCredential))
	}

	reported, listed, conflict := newRegistrationEnv(t).goldenChecks()
	check("report_check", http.StatusOK, reported)
	check("list_checks", http.StatusOK, listed)
	check("error_check_conflict", http.StatusConflict, conflict)

	decided := newDecisionEnv(t)
	deciding := decided.registering(nil)
	for _, q := range decided.decisions() {
		check(q.name+"_version", http.StatusOK, sendJSON(deciding, q.path, "carol", q.body))
	}

	merged := newMergeEnv(t)
	settling := merged.merging(nil)
	for i, s := range []settle{doCancel, doMerge} {
		check(s.name+"_version", http.StatusOK, s.send(settling, merged.binding(i)))
	}
	check("error_merge_refused", http.StatusConflict, doMerge.send(settling, merged.binding(2)))
	check("get_merge", http.StatusOK, getWithForge(settling, merged.receiptsPath(operation(1)), "", mergeCredential))
	check("list_merges", http.StatusOK, getWithForge(settling, merged.receiptsPath(""), "", mergeCredential))
	issuing, _ := merged.ticketing(nil)
	check("merge_ticket", http.StatusOK, askTicket(issuing, ticketRequest(merged.binding(1))))
	check("moved_versions", http.StatusOK, askMoved(merged.moving(nil), merged.movedRequest(versionRef(pullRequestID, firstVersionID), versionRef(pullRequestID, secondVersionID))))
	check("automatic_version", http.StatusOK, askAutomatic(merged.moving(nil), merged.automaticRequest()))
	check("error_receipt_not_found", http.StatusNotFound, getWithForge(settling, merged.receiptsPath(operation(2)), "", mergeCredential))

	admin := &administrator{status: suspendedAlice}
	accountEnv := newAdminEnv(t, admin)
	check("suspend_account", http.StatusOK, accountEnv.do("POST", suspendPath, "human", suspendBody(alice)))
	admin.status = liftedAlice
	check("reactivate_account", http.StatusOK, accountEnv.do("POST", reactivatePath, "human", reactivateBody(alice, suspensionID)))
	admin.err = accounts.ErrState
	check("error_account_conflict", http.StatusConflict, accountEnv.do("POST", reactivatePath, "human", reactivateBody(alice, suspensionID)))
}

// fractionTokens answers a revocation with a time that has a fraction.
type fractionTokens struct{ fakeTokens }

func (f *fractionTokens) Revoke(ctx context.Context, a wal.Actor, id, subject string) (time.Time, error) {
	before, err := f.fakeTokens.Revoke(ctx, a, id, subject)
	return before.Add(250 * time.Millisecond), err
}

// repoID returns the ID of org/repo.
func repoID(t *testing.T, e *env, org, repo string) string {
	t.Helper()
	var got struct {
		ID string `json:"id"`
	}
	r := e.do("GET", "/-/api/v1/repos/"+org+"/"+repo, "reader", "")
	if err := json.Unmarshal(r.body, &got); err != nil || got.ID == "" {
		t.Fatalf("read %s/%s: %v: %s", org, repo, err, r.body)
	}
	return got.ID
}

// golden compares body with testdata/golden/<name>.json after replacing the
// IDs that differ between runs and canonicalizing both.
func golden(t *testing.T, name string, body []byte) {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%s: %v: %s", name, err, body)
	}
	got, err := json.Marshal(normalize(v))
	if err != nil {
		t.Fatal(err)
	}
	got = canonical(t, got)
	path := filepath.Join("testdata", "golden", name+".json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, canonical(t, want)) {
		t.Errorf("%s: body differs from %s, run with -update to see the diff\ngot:\n%s", name, path, got)
	}
}

func normalize(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			v[k] = normalize(x)
			if packSizes[k] {
				v[k] = sizePlaceholder(x)
			}

			// It holds the repository ID and a ULID.
			if _, ok := x.(string); ok && k == "entry_key" {
				v[k] = "<entry-key>"
			}

			// It holds the repository ID, under a MAC.
			if _, ok := x.(string); ok && k == "ticket" {
				v[k] = "<ticket>"
			}
		}
	case []any:
		for i, x := range v {
			v[i] = normalize(x)
		}
	case string:
		switch {
		case ulidPattern.MatchString(v):
			return "<ulid>"
		case keyIDPattern.MatchString(v):
			return "<key-id>"
		case entryIDPattern.MatchString(v):
			return "<entry-id>"
		}
	}
	return v
}

// sizePlaceholder replaces a size with a value of the same JSON type, so a
// size written as a number instead of a string still shows as a difference.
func sizePlaceholder(v any) any {
	if _, ok := v.(string); ok {
		return "<size>"
	}
	return -1
}

// canonical returns b canonicalized and indented, so a golden file diffs
// line by line.
func canonical(t *testing.T, b []byte) []byte {
	t.Helper()
	v := jsontext.Value(bytes.Clone(b))
	if err := v.Canonicalize(); err != nil {
		t.Fatal(err)
	}
	if err := v.Indent(jsontext.WithIndent("  ")); err != nil {
		t.Fatal(err)
	}
	return append(v, '\n')
}
