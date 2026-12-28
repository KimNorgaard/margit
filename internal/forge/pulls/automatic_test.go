package pulls_test

import (
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const automaticVersion = "01JV0000000000000000000000"

// publishAutomatic publishes automaticVersion after the version of pr, with another source
// commit. No code of the package writes one yet.
func publishAutomatic(t *testing.T, db *sql.DB, pr pulls.PullRequest) {
	t.Helper()
	exec(t, db, `
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id, state)
VALUES ($1, $2, $3, $4, 2, 'acme', 'app', $5, 'forge', 'published')`, pr.RepositoryID, pr.ID, automaticVersion, pr.Version.ID, marker)
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, source_ref, target_ref, source_oid, target_oid, merge_base_oid, automatic_source_seq)
SELECT repository_id, pull_request_id, $3, source_ref, target_ref, repeat('4', 40), target_oid, merge_base_oid, 2
FROM margit_collaboration.pull_request_versions WHERE repository_id = $1 AND pull_request_id = $2 AND id = $4`,
		pr.RepositoryID, pr.ID, automaticVersion, pr.Version.ID)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET current_version_id = $3 WHERE repository_id = $1 AND id = $2`,
		pr.RepositoryID, pr.ID, automaticVersion)
}

// newAutomaticPreflight is newPreflight with automaticVersion as the current version,
// registered in storage as automatic.
func newAutomaticPreflight(t *testing.T, db *sql.DB) preflight {
	t.Helper()
	x := newPreflight(t, db)
	reg := automatic(x.s.versions[x.version])
	publishAutomatic(t, db, mustGet(t, db, x.id))
	x.version = automaticVersion
	reg.VersionId, reg.SourceOid = automaticVersion, strings.Repeat("4", 40)
	x.s.versions[automaticVersion] = reg
	return x
}

// The role of the pull request API, which can't read the requests for automatic
// versions, reads such a version while it is current and after a refresh.
func TestAutomaticVersionReads(t *testing.T) {
	db, cfg := newDatabase(t)
	owner, _ := newRegistering(t, db)
	id, first := owner.openAlice("open")
	opened := mustGet(t, db, id)
	publishAutomatic(t, db, opened)

	serve := documentedRole(t, db, cfg)
	a := newAPI(t, serve)
	four := strings.Repeat("4", 40)
	a.branches[topic], a.branches[four], a.branches[opened.Version.TargetOID] = four, four, opened.Version.TargetOID
	a.wantShown("current", id, true)

	wantAutomatic := func(name string) {
		t.Helper()
		got, err := pulls.GetVersion(t.Context(), serve, repo, id, automaticVersion)
		if err != nil || !got.Registered || got.Version.Author != (pulls.Actor{}) || got.Opener != opened.Opener || got.Version.SourceOID != four {
			t.Errorf("%s: got %+v, %v, want a registered version without an author", name, got, err)
		}
		if got, err := pulls.GetVersion(t.Context(), serve, repo, id, first); err != nil || !got.Registered || got.Version != opened.Version {
			t.Errorf("%s: got the first version %+v, %v, want %+v", name, got, err, opened.Version)
		}
		versions, _, _, err := pulls.ListVersions(t.Context(), serve, repo, id, "", 10)
		if err != nil || !slices.ContainsFunc(versions, func(v pulls.Version) bool { return v.ID == automaticVersion }) {
			t.Errorf("%s: got the versions %+v, %v, want %s among them", name, versions, err, automaticVersion)
		}
		_, c := newStorage(t)
		for page, read := range reads(t, serve, id, automaticVersion) {
			if shown, err := read(c.WithToken("mgt_bob"), ""); err != nil || !shown {
				t.Errorf("%s: page %s: shown %t, %v", name, page, shown, err)
			}
		}
		a.want(a.request("mgt_alice", pullsPath+"/"+id+"/versions/"+automaticVersion+"/diff", ""), http.StatusOK)
	}
	wantAutomatic("current")
	if got := mustGet(t, serve, id); got.Version.ID != automaticVersion {
		t.Errorf("the current version is %s, want %s", got.Version.ID, automaticVersion)
	}
	a.want(a.comment("mgt_alice", "comment", id, automaticVersion, "Why?"), http.StatusCreated)
	a.wantEligible("edit", a.want(a.edit("mgt_alice", "edit", id, "Why", 1), http.StatusOK), true)

	// This pod has no credential, so the version of the person isn't registered.
	refreshed := a.want(a.refresh("mgt_alice", "refresh", id, automaticVersion), http.StatusCreated)
	a.wantEligible("refresh", refreshed, false)
	if got := mustGet(t, serve, id); got.Version.Author != opened.Opener {
		t.Errorf("the refresh has the author %+v, want %+v", got.Version.Author, opened.Opener)
	}
	wantAutomatic("earlier")
}

// An automatic version isn't eligible if the registration that opened its pull request
// is unpublished or missing, even if a later version has a published one and the time
// of the opening. The role of the pull request API can tell.
func TestAutomaticVersionUnregisteredOpening(t *testing.T) {
	db, cfg := newDatabase(t)
	owner, _ := newRegistering(t, db)
	id, first := owner.openAlice("open")
	owner.want(owner.refresh(aliceToken, "refresh", id, first), http.StatusCreated)
	opened := mustGet(t, db, id)
	if !opened.Registered || opened.Version.ID == first {
		t.Fatalf("got %+v, want a registered later version", opened)
	}
	exec(t, db, `UPDATE margit_collaboration.pull_request_versions SET created_at = $1 WHERE id = $2`, opened.CreatedAt, opened.Version.ID)
	var sameTime int
	if err := db.QueryRowContext(t.Context(), `
SELECT count(*) FROM margit_collaboration.pull_request_versions v
JOIN margit_collaboration.pull_requests p ON p.repository_id = v.repository_id AND p.id = v.pull_request_id
WHERE p.id = $1 AND v.created_at = p.created_at`, id).Scan(&sameTime); err != nil || sameTime != 2 {
		t.Fatalf("%d versions have the time of the opening, %v, want 2", sameTime, err)
	}
	publishAutomatic(t, db, opened)

	a := newAPI(t, documentedRole(t, db, cfg))
	four := strings.Repeat("4", 40)
	a.branches[topic], a.branches[four], a.branches[opened.Version.TargetOID] = four, four, opened.Version.TargetOID
	a.wantShown("published", id, true)

	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'pending' WHERE version_id = $1`, first)
	a.wantShown("pending", id, false)

	exec(t, db, `DELETE FROM margit_collaboration.idempotency_keys WHERE registration_version_id = $1`, first)
	exec(t, db, `DELETE FROM margit_collaboration.pull_request_registrations WHERE version_id = $1`, first)
	a.wantShown("missing", id, false)
}

// A retry of a close returns the automatic version that was current.
func TestCloseAutomaticVersion(t *testing.T) {
	db, _ := newDatabase(t)
	a, _ := newRegistering(t, db)
	id, _ := a.openAlice("open")
	publishAutomatic(t, db, mustGet(t, db, id))
	for range 2 {
		got := a.want(a.close(aliceToken, "close", id, automaticVersion), http.StatusOK)
		if _, version := idsOf(t, got); version != automaticVersion {
			t.Errorf("closed at %s, want %s", version, automaticVersion)
		}
		a.wantEligible("close", got, true)
	}
}

// The documented grants to merge are enough for an automatic version, and only
// storage's own registration of that kind lets the merge be reserved.
func TestMergePreflightAutomatic(t *testing.T) {
	db, cfg := newDatabase(t)
	serve := registeringRole(t, db, cfg)
	grantDocumented(t, db, serve, "GRANT\n  SELECT (repository_id, operation_id, ")
	x := newPreflight(t, serve)
	x.db = db // The role can't read every column that the checks compare.
	opened := mustGet(t, db, x.id)
	person := x.s.versions[x.version]
	publishAutomatic(t, db, opened)
	x.version = automaticVersion
	person.VersionId, person.SourceOid = automaticVersion, strings.Repeat("4", 40)
	registered := automatic(person)

	x.refuses("not registered", x.request("merge-1"), http.StatusServiceUnavailable, unconfirmed, 1)
	otherOpener, otherFirst, otherCommit := registered, registered, registered
	otherOpener.OpenerSubject += "-2"
	otherFirst.FirstVersionId = alice
	otherCommit.SourceOid = opened.Version.SourceOID
	for name, reg := range map[string]storageapiv1.Registration{
		"registered by a person": person, "other opener": otherOpener, "other first version": otherFirst, "other commit": otherCommit,
	} {
		x.s.versions[automaticVersion] = reg
		x.refuses(name, x.request("merge-1"), http.StatusServiceUnavailable, unconfirmed, 1)
	}
	x.s.versions[automaticVersion] = registered
	x.a.review = reviewOff
	x.refuses("after a restore", x.request("merge-1"), http.StatusServiceUnavailable, unconfirmed, 1)
	x.a.review = reviewOn

	op := x.must(x.request("merge-1"), "pending", 1)
	if b := mustPendingOnly(t, db).Binding; b.OperationId != op || b.VersionId != automaticVersion || b.Marker != marker ||
		b.ForgeClientId != "forge" || b.SourceOid != registered.SourceOid || b.ActorAccountId != alice {
		t.Errorf("reserved %+v", b)
	}
	if got := x.must(x.request("merge-1"), "pending", 0); got != op {
		t.Errorf("retry: got the operation %s, want %s", got, op)
	}
}

// A version that the database holds as both kinds is never shown, and one without a
// registered opening, or with two, is shown as not eligible and never merged. All stop
// before storage is asked.
func TestInconsistentAutomaticVersion(t *testing.T) {
	db, _ := newDatabase(t)
	x := newPreflight(t, db)
	first := x.version
	publishAutomatic(t, db, mustGet(t, db, x.id))
	x.version = automaticVersion
	const contradict = "contradict each other"

	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker)
SELECT repository_id, pull_request_id, $1, author_account_id, author_subject,
	source_ref, target_ref, source_oid, target_oid, merge_base_oid, version_id, marker
FROM margit_collaboration.pull_request_registrations WHERE version_id = $2`, automaticVersion, first)
	x.refuses("both kinds, GET", x.a.request(aliceToken, pullsPath+"/"+x.id, ""), http.StatusServiceUnavailable, contradict, 0)
	x.refuses("both kinds, list", x.a.request(aliceToken, pullsPath, ""), http.StatusServiceUnavailable, contradict, 0)
	x.refuses("both kinds, merge", x.request("merge-1"), http.StatusServiceUnavailable, contradict, 0)
	if got, err := pulls.GetVersion(t.Context(), db, repo, x.id, first); err != nil || !got.Registered {
		t.Errorf("first version: got %+v, %v, want a registered one", got, err)
	}
	exec(t, db, `DELETE FROM margit_collaboration.pull_request_registrations WHERE version_id = $1`, automaticVersion)

	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'pending' WHERE version_id = $1`, first)
	x.a.wantShown("unregistered opening", x.id, false)
	x.refuses("unregistered opening", x.request("merge-1"), http.StatusServiceUnavailable, contradict, 0)
	exec(t, db, `UPDATE margit_collaboration.pull_request_registrations SET state = 'published' WHERE version_id = $1`, first)
	x.a.wantShown("one opening", x.id, true)

	addOpening(t, db, first)
	x.a.wantShown("two openings", x.id, false)
	x.refuses("two openings", x.request("merge-1"), http.StatusServiceUnavailable, contradict, 0)
}

// addOpening adds a second published registration, with another marker, that claims to
// have opened the pull request of the version first.
func addOpening(t *testing.T, db *sql.DB, first string) {
	t.Helper()
	exec(t, db, `
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, marker, state)
SELECT repository_id, pull_request_id, '01JV0000000000000000000099', author_account_id, author_subject,
	source_ref, target_ref, source_oid, target_oid, merge_base_oid, 'initial-01JM0000000000000000000099', 'published'
FROM margit_collaboration.pull_request_registrations WHERE version_id = $1`, first)
}
