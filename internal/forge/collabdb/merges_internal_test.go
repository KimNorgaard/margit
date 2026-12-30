package collabdb

import (
	"database/sql"
	"strings"
	"testing"
)

const testOperation = "01JQ0000000000000000000000"

// mergeRow is a merge operation. The author of the version is its actor.
type mergeRow struct {
	version                              versionRow
	id, org, repo, digest, marker, forge any
	deadline, state                      any
}

// newMerge returns a valid pending merge of a version from newPull.
func newMerge(id, pull, version string) mergeRow {
	_, v := newPull(pull, version)
	return mergeRow{
		version: v, id: id, org: "acme", repo: "app", digest: make([]byte, 48),
		marker: testMarker, forge: "forge-1", deadline: testExpiry, state: "pending",
	}
}

func addMerge(t *testing.T, db *sql.DB, r mergeRow) error {
	t.Helper()
	v := r.version
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.merge_operations
	(repository_id, pull_request_id, version_id, actor_account_id, actor_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid,
	 operation_id, org, repo, request_digest, marker, forge_client_id, deadline, state)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17::text::timestamptz, $18)`,
		v.repo, v.pull, v.id, v.account, v.subject, v.sourceRef, v.targetRef, v.sourceOID, v.targetOID, v.mergeBase,
		r.id, r.org, r.repo, r.digest, r.marker, r.forge, r.deadline, r.state)
	return err
}

// The upgrade changes no row, so every pull request keeps its state and every
// key its result.
func TestUpgradeKeepsRegistrations(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	const (
		closedPull    = "01JP0000000000000000000001"
		closedVersion = "01JV0000000000000000000001"
		nextVersion   = "01JV0000000000000000000002"
	)
	old := schema[:11]
	wantErr(t, "create version 11", old.create(ctx, db), nil)
	exec(t, db, addReviewer)
	open, openV := newPull(testPull, testVersion)
	closed, closedV := newPull(closedPull, closedVersion)
	closed.state = "closed"
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error {
		if err := insertPull(t, tx, open, openV); err != nil {
			return err
		}
		return insertPull(t, tx, closed, closedV)
	}), nil)
	published := newRegistration(testPull, testVersion, nil)
	published.state, published.sends = "published", 1
	wantErr(t, "published registration", addRegistration(t, db, published), nil)
	wantErr(t, "pending registration", addRegistration(t, db, newRegistration(testPull, nextVersion, testVersion)), nil)
	for key, version := range map[string]string{"open": testVersion, "refresh": nextVersion} {
		wantErr(t, "registration key", addRegistrationKey(t, db, registrationKey{
			account: testAccount, key: key, registeredPull: testPull, registeredVersion: version,
		}), nil)
	}
	subject := []byte(testIssuer + "alice")
	for _, args := range [][]any{
		{"close", closedPull, closedVersion, nil, nil, nil, nil, nil, nil, nil},
		{"list", nil, nil, nil, "list", testExpiry, subject, nil, nil, nil},
		{"assign", testPull, nil, nil, nil, nil, nil, "assign", testReviewer, subject},
	} {
		_, err := db.ExecContext(ctx, insertAssignmentKey, append([]any{testRepo, testAccount, args[0], make([]byte, 48)}, args[1:]...)...)
		wantErr(t, "insert key", err, nil)
	}

	const rows = `
SELECT concat(
	(SELECT string_agg((to_jsonb(p) - '{org,repo}'::text[])::text, ', ' ORDER BY id) FROM margit_collaboration.pull_requests p),
	(SELECT string_agg((to_jsonb(v) - 'automatic_source_seq')::text, ', ' ORDER BY id) FROM margit_collaboration.pull_request_versions v),
	(SELECT string_agg(r::text, ', ' ORDER BY version_id) FROM margit_collaboration.pull_request_registrations r),
	(SELECT string_agg((` + keyBeforeApproval + ` - 'merge_operation_id')::text, ', ' ORDER BY idempotency_key)
	 FROM margit_collaboration.idempotency_keys k))`
	before := query[string](t, db, rows)
	wantErr(t, "Read before", Read(ctx, db, noQuery), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 11 read after", old.run(ctx, db, true, noQuery), ErrIncompatible)
	wantErr(t, "version 11 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT (SELECT count(*) FROM margit_collaboration.merge_operations)
	+ (SELECT count(merge_operation_id) FROM margit_collaboration.idempotency_keys)`); n != 0 {
		t.Errorf("the upgrade made %d merge operations and keys of one", n)
	}
}

func TestMergeOperationConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		table          = "merge_operations_"
		pending        = table + "pending_key"
		otherPull      = "01JP0000000000000000000001"
		otherVersion   = "01JV0000000000000000000001"
		otherOperation = "01JQ0000000000000000000001"
		thirdOperation = "01JQ0000000000000000000002"
	)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	other, otherV := newPull(otherPull, otherVersion)
	wantErr(t, "open another", openPull(t, db, other, otherV), nil)

	valid := newMerge(testOperation, testPull, testVersion)
	zero := strings.Repeat("0", 40)
	for name, tc := range map[string]struct {
		change func(*mergeRow)
		want   string // the constraint, or the column for NOT NULL
	}{
		"bad operation":                   {func(r *mergeRow) { r.id = "1" }, table + "operation_id_check"},
		"no organization":                 {func(r *mergeRow) { r.org = nil }, "org"},
		"bad organization":                {func(r *mergeRow) { r.org = "acme/app" }, table + "org_check"},
		"long organization":               {func(r *mergeRow) { r.org = strings.Repeat("a", 40) }, table + "org_check"},
		"reserved organization":           {func(r *mergeRow) { r.org = "api" }, table + "org_check"},
		"no repository name":              {func(r *mergeRow) { r.repo = nil }, "repo"},
		"bad repository name":             {func(r *mergeRow) { r.repo = "../app" }, table + "repo_check"},
		"long repository name":            {func(r *mergeRow) { r.repo = strings.Repeat("a", 101) }, table + "repo_check"},
		"repository name with .git":       {func(r *mergeRow) { r.repo = "app.git" }, table + "repo_check"},
		"no digest":                       {func(r *mergeRow) { r.digest = nil }, "request_digest"},
		"short digest":                    {func(r *mergeRow) { r.digest = make([]byte, 32) }, table + "request_digest_check"},
		"no marker":                       {func(r *mergeRow) { r.marker = nil }, "marker"},
		"restored marker":                 {func(r *mergeRow) { r.marker = strings.Replace(testMarker, "initial", "restored", 1) }, table + "marker_check"},
		"no forge client":                 {func(r *mergeRow) { r.forge = nil }, "forge_client_id"},
		"bad forge client":                {func(r *mergeRow) { r.forge = "Forge" }, table + "forge_client_id_check"},
		"long forge client":               {func(r *mergeRow) { r.forge = strings.Repeat("a", 65) }, table + "forge_client_id_check"},
		"unknown version":                 {func(r *mergeRow) { r.version.id = "01JV0000000000000000000009" }, table + "version_fkey"},
		"version of another pull request": {func(r *mergeRow) { r.version.id = otherVersion }, table + "version_fkey"},
		"version of another repository":   {func(r *mergeRow) { r.version.repo = "01JR0000000000000000000001" }, table + "version_fkey"},
		"source is a tag":                 {func(r *mergeRow) { r.version.sourceRef = []byte("refs/tags/v1") }, table + "source_ref_check"},
		"empty target":                    {func(r *mergeRow) { r.version.targetRef = []byte("refs/heads/") }, table + "target_ref_check"},
		"same branch":                     {func(r *mergeRow) { r.version.sourceRef = r.version.targetRef }, table + "distinct_refs_check"},
		"short source OID":                {func(r *mergeRow) { r.version.sourceOID = "1111111" }, table + "source_oid_check"},
		"zero target OID":                 {func(r *mergeRow) { r.version.targetOID = zero }, table + "target_oid_check"},
		"zero merge base":                 {func(r *mergeRow) { r.version.mergeBase = zero }, table + "merge_base_oid_check"},
		"bad actor":                       {func(r *mergeRow) { r.version.account = "alice" }, table + "actor_account_id_check"},
		"no actor":                        {func(r *mergeRow) { r.version.account = nil }, "actor_account_id"},
		"no subject":                      {func(r *mergeRow) { r.version.subject = nil }, "actor_subject"},
		"no deadline":                     {func(r *mergeRow) { r.deadline = nil }, "deadline"},
		"endless deadline":                {func(r *mergeRow) { r.deadline = "infinity" }, table + "deadline_check"},
		"unknown state":                   {func(r *mergeRow) { r.state = "merged" }, table + "state_check"},
	} {
		r := valid
		tc.change(&r)
		wantViolation(t, name, addMerge(t, db, r), tc.want)
	}
	for name, subject := range badSubjects {
		r := valid
		r.version.subject = subject
		wantViolation(t, "subject: "+name, addMerge(t, db, r), table+"actor_subject_check")
	}

	valid.version.subject = []byte(testIssuer + "alice\x00")
	wantErr(t, "reserve", addMerge(t, db, valid), nil)
	wantViolation(t, "same operation for another pull request", addMerge(t, db, newMerge(testOperation, otherPull, otherVersion)), table+"pkey")
	// Only the exact name api and the suffix .git are reserved.
	third := newMerge(thirdOperation, otherPull, otherVersion)
	third.org, third.repo = "api-v1", "app.git-1"
	wantErr(t, "reserve another pull request", addMerge(t, db, third), nil)
	if got := query[string](t, db, `
SELECT concat_ws(' ', encode(source_ref, 'escape'), encode(actor_subject, 'escape'))
FROM margit_collaboration.merge_operations WHERE operation_id = '`+testOperation+`'`); got != `refs/heads/caf\351 `+testIssuer+`alice\000` {
		t.Errorf("stored source ref and subject %q", got)
	}

	// Only a pending operation blocks another one.
	next := newMerge(otherOperation, testPull, testVersion)
	wantViolation(t, "second pending operation", addMerge(t, db, next), pending)
	settle := func(id, state string) error {
		_, err := db.ExecContext(t.Context(), `
UPDATE margit_collaboration.merge_operations SET state = $1 WHERE repository_id = $2 AND operation_id = $3`, state, testRepo, id)
		return err
	}
	wantErr(t, "cancel", settle(testOperation, "cancelled"), nil) //nolint:misspell // The receipt's spelling.
	wantErr(t, "reserve again", addMerge(t, db, next), nil)
	wantViolation(t, "reopen the settled operation", settle(testOperation, "pending"), pending)
	wantErr(t, "commit", settle(otherOperation, "committed"), nil)
}

func TestMergeStates(t *testing.T) {
	db := bootstrapped(t)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	for _, state := range []string{"merging", "open", "merging", "merged"} {
		wantErr(t, state, closePull(t, db, state, nil, nil), nil)
		wantViolation(t, state+" with a closer", closePull(t, db, state, testAccount, []byte(testIssuer+"bob")), "pull_requests_closer_check")
	}
	wantViolation(t, "unknown state", closePull(t, db, "committed", nil, nil), "pull_requests_state_check")
}

func TestMergeKeyConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		keys         = "idempotency_keys_"
		otherAccount = "01JF0000000000000000000001"
	)
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	wantErr(t, "registration", addRegistration(t, db, newRegistration(testPull, testVersion, nil)), nil)
	wantErr(t, "reserve", addMerge(t, db, newMerge(testOperation, testPull, testVersion)), nil)

	add := func(account, key, operation string) error {
		_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, merge_operation_id)
VALUES ($1, $2, $3, $4, $5)`, testRepo, account, key, make([]byte, 48), operation)
		return err
	}
	wantViolation(t, "unknown operation", add(testAccount, "merge", "01JQ0000000000000000000009"), keys+"merge_operation_fkey")
	wantViolation(t, "another account", add(otherAccount, "merge", testOperation), keys+"merge_operation_fkey")
	wantErr(t, "merge key", add(testAccount, "merge", testOperation), nil)
	wantViolation(t, "second key of the operation", add(testAccount, "second", testOperation), keys+"merge_operation_key")

	// Every value exists, so only the check refuses it beside the operation.
	for name, assignment := range map[string]string{
		"pull request":       `pull_request_id = '` + testPull + `'`,
		"version":            `version_id = '` + testVersion + `'`,
		"result":             `pull_request_id = '` + testPull + `', version_id = '` + testVersion + `'`,
		"comment":            `comment_id = '01JC0000000000000000000000'`,
		"listing":            `listing_operation = 'withdraw'`,
		"listing's expiry":   `listing_expires_at = now()`,
		"listing's subject":  `listing_subject = '` + testIssuer + `alice'`,
		"assignment":         `assignment_operation = 'assign'`,
		"reviewer":           `assignment_account_id = '` + testReviewer + `'`,
		"assigner's subject": `assignment_subject = '` + testIssuer + `alice'`,
		"registration":       `registration_pull_request_id = '` + testPull + `', registration_version_id = '` + testVersion + `'`,
		"no operation":       `merge_operation_id = NULL`,
	} {
		_, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.idempotency_keys SET `+assignment)
		wantViolation(t, name, err, keys+"result_check")
	}
}
