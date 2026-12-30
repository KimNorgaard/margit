package collabdb

import (
	"database/sql"
	"strings"
	"testing"
)

const (
	testNextVersion = "01JV0000000000000000000001"

	// testMaxSeq is the largest uint64, which bigint can't hold.
	testMaxSeq = "18446744073709551615"
)

// automaticRow is a request for an automatic version. The seq is decimal text,
// because database/sql refuses a uint64 with its high bit set.
type automaticRow struct {
	repository, pull, version, previous, seq, org, repo, marker, forge any
}

// newAutomatic returns a valid request that follows testVersion of testPull.
func newAutomatic(version, seq string) automaticRow {
	return automaticRow{testRepo, testPull, version, testVersion, seq, "acme", "app", testMarker, "forge-1"}
}

func addAutomatic(t *testing.T, db *sql.DB, r automaticRow) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id)
VALUES ($1, $2, $3, $4, $5::text::numeric, $6, $7, $8, $9)`,
		r.repository, r.pull, r.version, r.previous, r.seq, r.org, r.repo, r.marker, r.forge)
	return err
}

// addAutomaticVersion inserts v with the move seq, which is nil for the version
// of a person.
func addAutomaticVersion(t *testing.T, db *sql.DB, v versionRow, seq any) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, automatic_source_seq)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::text::numeric)`,
		v.repo, v.pull, v.id, v.account, v.subject, v.sourceRef, v.targetRef, v.sourceOID, v.targetOID, v.mergeBase, seq)
	return err
}

// The upgrade can't know the name of a repository, and every version from before
// it has a person as its author.
func TestUpgradeKeepsMerges(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:12]
	wantErr(t, "create version 12", old.create(ctx, db), nil)
	p, v := newPull(testPull, testVersion)
	p.state = "merging"
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error { return insertPull(t, tx, p, v) }), nil)
	published := newRegistration(testPull, testVersion, nil)
	published.state = "published"
	wantErr(t, "registration", addRegistration(t, db, published), nil)
	wantErr(t, "registration key", addRegistrationKey(t, db, registrationKey{
		account: testAccount, key: "open", registeredPull: testPull, registeredVersion: testVersion,
	}), nil)
	wantErr(t, "merge", addMerge(t, db, newMerge(testOperation, testPull, testVersion)), nil)
	exec(t, db, `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, merge_operation_id)
VALUES ('`+testRepo+`', '`+testAccount+`', 'merge', decode(repeat('00', 48), 'hex'), '`+testOperation+`')`)

	const rows = `
SELECT concat(
	(SELECT (to_jsonb(p) - '{org,repo}'::text[])::text FROM margit_collaboration.pull_requests p),
	(SELECT (to_jsonb(v) - 'automatic_source_seq')::text FROM margit_collaboration.pull_request_versions v),
	(SELECT r::text FROM margit_collaboration.pull_request_registrations r),
	(SELECT m::text FROM margit_collaboration.merge_operations m),
	(SELECT string_agg(` + keyBeforeApproval + `::text, ', ' ORDER BY idempotency_key) FROM margit_collaboration.idempotency_keys k),
	(SELECT string_agg(m::text, ', ' ORDER BY version) FROM margit_collaboration.schema_migrations m WHERE version <= 12))`
	before := query[string](t, db, rows)
	wantErr(t, "Read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 12 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 12 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT (SELECT count(*) FROM margit_collaboration.automatic_version_requests)
	+ (SELECT count(automatic_source_seq) FROM margit_collaboration.pull_request_versions)
	+ (SELECT count(*) FROM margit_collaboration.pull_requests WHERE num_nonnulls(org, repo) > 0)`); n != 0 {
		t.Errorf("the upgrade made %d requests, automatic versions and repository names", n)
	}
}

// The upgrade changes no request or merge operation in any state, no registration and no
// pull request, and adds the partial indexes on pending requests, on open pull requests
// with a repository name, on published openings and on canceled merges.
func TestUpgradeKeepsAutomaticRequests(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:13]
	wantErr(t, "create version 13", old.create(ctx, db), nil)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error { return insertPull(t, tx, p, v) }), nil)
	opening := newRegistration(testPull, testVersion, nil)
	opening.state = "published"
	wantErr(t, "opening", addRegistration(t, db, opening), nil)
	wantErr(t, "refresh", addRegistration(t, db, newRegistration(testPull, "01JV0000000000000000000004", testVersion)), nil)
	wantErr(t, "published request", addAutomatic(t, db, newAutomatic(testNextVersion, "2")), nil)
	_, next := newPull(testPull, testNextVersion)
	next.account, next.subject = nil, nil
	wantErr(t, "automatic version", addAutomaticVersion(t, db, next, "2"), nil)
	wantErr(t, "ended request", addAutomatic(t, db, newAutomatic("01JV0000000000000000000002", "3")), nil)
	wantErr(t, "pending request", addAutomatic(t, db, newAutomatic("01JV0000000000000000000003", testMaxSeq)), nil)
	exec(t, db, `
UPDATE margit_collaboration.automatic_version_requests
SET state = CASE source_seq WHEN 2 THEN 'published' ELSE 'ended' END
WHERE source_seq <= 3`)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET org = 'acme', repo = 'app'`)
	for _, m := range []struct{ id, version, state string }{
		{testOperation, testVersion, "cancelled"},                    //nolint:misspell // The receipt's spelling.
		{"01JQ0000000000000000000001", testVersion, "cancelled"},     //nolint:misspell // The receipt's spelling.
		{"01JQ0000000000000000000002", testNextVersion, "cancelled"}, //nolint:misspell // The receipt's spelling.
		{"01JQ0000000000000000000003", testNextVersion, "committed"},
		{"01JQ0000000000000000000004", testNextVersion, "pending"},
	} {
		merge := newMerge(m.id, testPull, m.version)
		merge.state = m.state
		wantErr(t, m.state+" merge", addMerge(t, db, merge), nil)
	}

	const rows = `
SELECT concat(
	(SELECT p::text FROM margit_collaboration.pull_requests p),
	(SELECT string_agg(v::text, ', ' ORDER BY id) FROM margit_collaboration.pull_request_versions v),
	(SELECT string_agg(r::text, ', ' ORDER BY version_id) FROM margit_collaboration.pull_request_registrations r),
	(SELECT string_agg(r::text, ', ' ORDER BY version_id) FROM margit_collaboration.automatic_version_requests r),
	(SELECT string_agg(o::text, ', ' ORDER BY operation_id) FROM margit_collaboration.merge_operations o),
	(SELECT string_agg(m::text, ', ' ORDER BY version) FROM margit_collaboration.schema_migrations m WHERE version <= 13))`
	before := query[string](t, db, rows)
	wantErr(t, "Read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 13 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 13 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}

	for name, want := range map[string]string{
		"automatic_version_requests_pending_idx": "CREATE INDEX automatic_version_requests_pending_idx ON margit_collaboration.automatic_version_requests" +
			" USING btree (forge_client_id, repository_id, pull_request_id, version_id) WHERE (state = 'pending'::text)",
		"pull_requests_open_idx": "CREATE INDEX pull_requests_open_idx ON margit_collaboration.pull_requests" +
			" USING btree (repository_id, id) WHERE ((state = 'open'::text) AND (org IS NOT NULL))",
		"pull_request_registrations_opening_idx": "CREATE INDEX pull_request_registrations_opening_idx ON margit_collaboration.pull_request_registrations" +
			" USING btree (repository_id, pull_request_id) WHERE ((expected_version_id IS NULL) AND (state = 'published'::text))",
		"merge_operations_canceled_idx": "CREATE INDEX merge_operations_canceled_idx ON margit_collaboration.merge_operations" +
			" USING btree (repository_id, pull_request_id, version_id) WHERE (state = 'cancelled'::text)",
	} {
		if got := query[string](t, db, `SELECT pg_get_indexdef('margit_collaboration.`+name+`'::regclass)`); got != want {
			t.Errorf("the index is %s, want %s", got, want)
		}
	}
}

func TestRepositoryNameConstraints(t *testing.T) {
	db := bootstrapped(t)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open without a name", openPull(t, db, p, v), nil)
	set := func(org, repo any) error {
		_, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_requests SET org = $1, repo = $2`, org, repo)
		return err
	}
	const pulls = "pull_requests_"
	for name, tc := range map[string]struct {
		org, repo any
		want      string
	}{
		"organization only":         {"acme", nil, pulls + "repository_name_check"},
		"repository only":           {nil, "app", pulls + "repository_name_check"},
		"bad organization":          {"Acme", "app", pulls + "org_check"},
		"reserved organization":     {"api", "app", pulls + "org_check"},
		"bad repository name":       {"acme", "../app", pulls + "repo_check"},
		"repository name with .git": {"acme", "app.git", pulls + "repo_check"},
	} {
		wantViolation(t, name, set(tc.org, tc.repo), tc.want)
	}
	wantErr(t, "name", set("acme", "app"), nil)
}

func TestAutomaticRequestConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		table        = "automatic_version_requests_"
		otherPull    = "01JP0000000000000000000001"
		otherVersion = "01JV0000000000000000000002"
		thirdVersion = "01JV0000000000000000000003"
		tooLarge     = "18446744073709551616"
	)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	other, otherV := newPull(otherPull, otherVersion)
	wantErr(t, "open another", openPull(t, db, other, otherV), nil)

	for name, tc := range map[string]struct {
		change func(*automaticRow)
		want   string // the constraint, or the column for NOT NULL
	}{
		"bad version":                              {func(r *automaticRow) { r.version = "1" }, table + "version_id_check"},
		"no previous version":                      {func(r *automaticRow) { r.previous = nil }, "previous_version_id"},
		"itself as previous":                       {func(r *automaticRow) { r.version = testVersion }, table + "distinct_versions_check"},
		"unknown previous version":                 {func(r *automaticRow) { r.previous = thirdVersion }, table + "previous_version_fkey"},
		"previous version of another pull request": {func(r *automaticRow) { r.previous = otherVersion }, table + "previous_version_fkey"},
		"previous version of another repository":   {func(r *automaticRow) { r.repository = "01JR0000000000000000000001" }, table + "previous_version_fkey"},
		"no seq":                                   {func(r *automaticRow) { r.seq = nil }, "source_seq"},
		"seq of the creation":                      {func(r *automaticRow) { r.seq = "1" }, table + "source_seq_check"},
		"negative seq":                             {func(r *automaticRow) { r.seq = "-2" }, table + "source_seq_check"},
		"seq over uint64":                          {func(r *automaticRow) { r.seq = tooLarge }, table + "source_seq_check"},
		"fraction":                                 {func(r *automaticRow) { r.seq = "2.5" }, table + "source_seq_check"},
		"decimal point":                            {func(r *automaticRow) { r.seq = "2.0" }, table + "source_seq_check"},
		"not a number":                             {func(r *automaticRow) { r.seq = "NaN" }, table + "source_seq_check"},
		"infinite seq":                             {func(r *automaticRow) { r.seq = "Infinity" }, table + "source_seq_check"},
		"no organization":                          {func(r *automaticRow) { r.org = nil }, "org"},
		"reserved organization":                    {func(r *automaticRow) { r.org = "api" }, table + "org_check"},
		"no repository name":                       {func(r *automaticRow) { r.repo = nil }, "repo"},
		"repository name with .git":                {func(r *automaticRow) { r.repo = "app.git" }, table + "repo_check"},
		"no marker":                                {func(r *automaticRow) { r.marker = nil }, "marker"},
		"restored marker":                          {func(r *automaticRow) { r.marker = strings.Replace(testMarker, "initial", "restored", 1) }, table + "marker_check"},
		"no forge client":                          {func(r *automaticRow) { r.forge = nil }, "forge_client_id"},
		"bad forge client":                         {func(r *automaticRow) { r.forge = "Forge" }, table + "forge_client_id_check"},
	} {
		r := newAutomatic(testNextVersion, "2")
		tc.change(&r)
		wantViolation(t, name, addAutomatic(t, db, r), tc.want)
	}

	wantErr(t, "first move", addAutomatic(t, db, newAutomatic(testNextVersion, "2")), nil)
	if got := query[string](t, db, `
SELECT concat_ws(' ', state, retry_wait_seconds, next_send_at = created_at)
FROM margit_collaboration.automatic_version_requests`); got != "pending 10 t" {
		t.Errorf("a new request has state, wait and due time %q", got)
	}
	wantViolation(t, "same move", addAutomatic(t, db, newAutomatic(thirdVersion, "2")), table+"move_key")
	wantViolation(t, "same version for another move", addAutomatic(t, db, newAutomatic(testNextVersion, "3")), table+"pkey")
	elsewhere := newAutomatic(testNextVersion, "2")
	elsewhere.pull, elsewhere.previous = otherPull, otherVersion
	wantErr(t, "same move and version of another pull request", addAutomatic(t, db, elsewhere), nil)

	// Neighbors at the end of the range stay distinct and exact.
	wantErr(t, "second largest seq", addAutomatic(t, db, newAutomatic(thirdVersion, "18446744073709551614")), nil)
	wantErr(t, "largest seq", addAutomatic(t, db, newAutomatic("01JV0000000000000000000004", testMaxSeq)), nil)
	if got := query[string](t, db, `SELECT max(source_seq)::text FROM margit_collaboration.automatic_version_requests`); got != testMaxSeq {
		t.Errorf("largest seq %s, want %s", got, testMaxSeq)
	}

	set := func(assignment string) error {
		_, err := db.ExecContext(t.Context(), `
UPDATE margit_collaboration.automatic_version_requests SET `+assignment+` WHERE pull_request_id = $1 AND source_seq = 2`, testPull)
		return err
	}
	for assignment, want := range map[string]string{
		"state = 'superseded'":      "state_check",
		"retry_wait_seconds = 9":    "retry_wait_seconds_check",
		"retry_wait_seconds = 901":  "retry_wait_seconds_check",
		"next_send_at = 'infinity'": "next_send_at_check",
	} {
		wantViolation(t, assignment, set(assignment), table+want)
	}
	wantErr(t, "longest wait", set("retry_wait_seconds = 900, next_send_at = now() + interval '15 minutes'"), nil)
	wantErr(t, "end", set("state = 'ended'"), nil)
	wantViolation(t, "same move after the end", addAutomatic(t, db, newAutomatic("01JV0000000000000000000005", "2")), table+"move_key")
}

func TestAutomaticVersions(t *testing.T) {
	db := bootstrapped(t)
	const (
		versions   = "pull_request_versions_"
		request    = versions + "automatic_request_fkey"
		author     = versions + "author_check"
		scale      = versions + "automatic_source_seq_check"
		unasked    = "01JV0000000000000000000002"
		afterwards = "01JV0000000000000000000003"
	)
	p, first := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, first), nil)
	wantErr(t, "request", addAutomatic(t, db, newAutomatic(testNextVersion, testMaxSeq)), nil)

	_, valid := newPull(testPull, testNextVersion)
	valid.account, valid.subject = nil, nil
	for name, tc := range map[string]struct {
		change func(*versionRow)
		seq    any
		want   string
	}{
		"no author and no move": {func(*versionRow) {}, nil, author},
		"account beside a move": {func(v *versionRow) { v.account = testAccount }, testMaxSeq, author},
		"subject beside a move": {func(v *versionRow) { v.subject = first.subject }, testMaxSeq, author},
		"author beside a move": {func(v *versionRow) {
			v.account, v.subject = testAccount, first.subject
		}, testMaxSeq, author},
		"account without a subject": {func(v *versionRow) { v.account = testAccount }, nil, author},
		"another move":              {func(*versionRow) {}, "18446744073709551614", request},
		"another version":           {func(v *versionRow) { v.id = unasked }, testMaxSeq, request},
		"decimal point":             {func(*versionRow) {}, testMaxSeq + ".0", scale},
		"not a number":              {func(*versionRow) {}, "NaN", request},
	} {
		v := valid
		tc.change(&v)
		wantViolation(t, name, addAutomaticVersion(t, db, v, tc.seq), tc.want)
	}

	wantErr(t, "automatic version", addAutomaticVersion(t, db, valid, testMaxSeq), nil)
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET current_version_id = '`+testNextVersion+`'`)
	if got := query[string](t, db, `
SELECT concat_ws(' ', v.automatic_source_seq, v.author_account_id IS NULL, v.author_subject IS NULL, p.opener_account_id)
FROM margit_collaboration.pull_requests p
JOIN margit_collaboration.pull_request_versions v
	ON v.repository_id = p.repository_id AND v.pull_request_id = p.id AND v.id = p.current_version_id`); got != testMaxSeq+" t t "+testAccount {
		t.Errorf("current version and opener: %s", got)
	}
	_, err := db.ExecContext(t.Context(), `DELETE FROM margit_collaboration.automatic_version_requests`)
	wantViolation(t, "delete the request of a version", err, request)

	// A person can act on an automatic version with a key and refresh it.
	key := registrationKey{account: testAccount, key: "close", pull: testPull, version: testNextVersion}
	wantErr(t, "key", addRegistrationKey(t, db, key), nil)
	wantViolation(t, "same key again", addRegistrationKey(t, db, key), "idempotency_keys_pkey")
	wantErr(t, "refresh", addRegistration(t, db, newRegistration(testPull, afterwards, testNextVersion)), nil)
	_, next := newPull(testPull, afterwards)
	wantErr(t, "version of a person", addAutomaticVersion(t, db, next, nil), nil)
}
