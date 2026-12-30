package collabdb

import (
	"database/sql"
	"strings"
	"testing"
)

const testMarker = "initial-01JM0000000000000000000000"

// registrationRow is a registration. A nil expected version means that it opens
// the pull request.
type registrationRow struct {
	version                 versionRow
	expected, marker, state any
	sends                   any
}

// newRegistration returns a valid pending registration.
func newRegistration(pull, version string, expected any) registrationRow {
	_, v := newPull(pull, version)
	return registrationRow{version: v, expected: expected, marker: testMarker, state: "pending", sends: 0}
}

func addRegistration(t *testing.T, db *sql.DB, r registrationRow) error {
	t.Helper()
	v := r.version
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid,
	 expected_version_id, marker, state, unresolved_sends)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		v.repo, v.pull, v.id, v.account, v.subject, v.sourceRef, v.targetRef, v.sourceOID, v.targetOID, v.mergeBase,
		r.expected, r.marker, r.state, r.sends)
	return err
}

type registrationKey struct {
	account, key, registeredPull, registeredVersion any
	pull, version, comment, listing, reviewer       any
}

func addRegistrationKey(t *testing.T, db *sql.DB, k registrationKey) error {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest,
	 registration_pull_request_id, registration_version_id,
	 pull_request_id, version_id, comment_id, listing_operation, assignment_account_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		testRepo, k.account, k.key, make([]byte, 48), k.registeredPull, k.registeredVersion,
		k.pull, k.version, k.comment, k.listing, k.reviewer)
	return err
}

// Nothing registered the versions from before the upgrade, so none may count as
// registered. Their keys must still give the same result, and an edited
// description must stay as it was.
func TestUpgradeLeavesVersionsUnregistered(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	old := schema[:10]
	wantErr(t, "create version 10", old.create(ctx, db), nil)
	exec(t, db, addReviewer)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "populate", old.run(ctx, db, false, func(tx *sql.Tx) error {
		return insertPull(t, tx, p, v)
	}), nil)
	exec(t, db, `
UPDATE margit_collaboration.pull_requests
SET description = 'Why', description_revision = 2, description_edited_at = now()`)
	subject := []byte(testIssuer + "alice")
	for _, args := range [][]any{
		{"open", testPull, testVersion, nil, nil, nil, nil, nil, nil, nil},
		{"describe", testPull, testVersion, nil, nil, nil, nil, nil, nil, nil},
		{"list", nil, nil, nil, "list", testExpiry, subject, nil, nil, nil},
		{"assign", testPull, nil, nil, nil, nil, nil, "assign", testReviewer, subject},
	} {
		_, err := db.ExecContext(ctx, insertAssignmentKey, append([]any{testRepo, testAccount, args[0], make([]byte, 48)}, args[1:]...)...)
		wantErr(t, "insert key", err, nil)
	}

	const rows = `
SELECT concat((SELECT (to_jsonb(p) - '{org,repo}'::text[])::text FROM margit_collaboration.pull_requests p),
	(SELECT (to_jsonb(v) - 'automatic_source_seq')::text FROM margit_collaboration.pull_request_versions v),
	(SELECT string_agg((` + keyBeforeApproval + ` - '{registration_pull_request_id,registration_version_id,merge_operation_id}'::text[])::text,
		', ' ORDER BY idempotency_key)
	 FROM margit_collaboration.idempotency_keys k))`
	before := query[string](t, db, rows)
	wantErr(t, "Check before", Check(ctx, db), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	wantErr(t, "version 10 write after", old.run(ctx, db, false, noQuery), ErrIncompatible)
	if after := query[string](t, db, rows); after != before {
		t.Errorf("rows changed from %s to %s", before, after)
	}
	if n := query[int](t, db, `
SELECT (SELECT count(*) FROM margit_collaboration.pull_request_registrations)
	+ (SELECT count(*) FROM margit_collaboration.idempotency_keys
		WHERE num_nonnulls(registration_pull_request_id, registration_version_id) > 0)`); n != 0 {
		t.Errorf("the upgrade made %d registrations and keys of one", n)
	}
}

func TestRegistrationConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		table       = "pull_request_registrations_"
		otherPull   = "01JP0000000000000000000001"
		nextVersion = "01JV0000000000000000000001"
	)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)

	opening := newRegistration(otherPull, nextVersion, nil)
	refresh := newRegistration(testPull, nextVersion, testVersion)
	zero := strings.Repeat("0", 40)
	for name, tc := range map[string]struct {
		row    registrationRow
		change func(*registrationRow)
		want   string // the constraint, or the column for NOT NULL
	}{
		"bad repository":     {opening, func(r *registrationRow) { r.version.repo = "acme/app" }, table + "repository_id_check"},
		"bad pull request":   {opening, func(r *registrationRow) { r.version.pull = "1" }, table + "pull_request_id_check"},
		"bad version":        {opening, func(r *registrationRow) { r.version.id = "1" }, table + "version_id_check"},
		"bad author":         {opening, func(r *registrationRow) { r.version.account = "alice" }, table + "author_account_id_check"},
		"no author":          {opening, func(r *registrationRow) { r.version.account = nil }, "author_account_id"},
		"no subject":         {opening, func(r *registrationRow) { r.version.subject = nil }, "author_subject"},
		"source is a tag":    {opening, func(r *registrationRow) { r.version.sourceRef = []byte("refs/tags/v1") }, table + "source_ref_check"},
		"empty target":       {opening, func(r *registrationRow) { r.version.targetRef = []byte("refs/heads/") }, table + "target_ref_check"},
		"same branch":        {opening, func(r *registrationRow) { r.version.sourceRef = r.version.targetRef }, table + "distinct_refs_check"},
		"short source OID":   {opening, func(r *registrationRow) { r.version.sourceOID = "1111111" }, table + "source_oid_check"},
		"zero target OID":    {opening, func(r *registrationRow) { r.version.targetOID = zero }, table + "target_oid_check"},
		"zero merge base":    {opening, func(r *registrationRow) { r.version.mergeBase = zero }, table + "merge_base_oid_check"},
		"no merge base":      {opening, func(r *registrationRow) { r.version.mergeBase = nil }, "merge_base_oid"},
		"no marker":          {opening, func(r *registrationRow) { r.marker = nil }, "marker"},
		"restored marker":    {opening, func(r *registrationRow) { r.marker = strings.Replace(testMarker, "initial", "restored", 1) }, table + "marker_check"},
		"unknown state":      {opening, func(r *registrationRow) { r.state = "open" }, table + "state_check"},
		"negative sends":     {opening, func(r *registrationRow) { r.sends = -1 }, table + "unresolved_sends_check"},
		"refused too early":  {opening, func(r *registrationRow) { r.state, r.sends = "refused", 1 }, table + "refused_check"},
		"superseded opening": {opening, func(r *registrationRow) { r.state = "superseded" }, table + "superseded_check"},
		"expects itself":     {refresh, func(r *registrationRow) { r.expected = nextVersion }, table + "distinct_versions_check"},
		"expects a version of another pull request": {refresh, func(r *registrationRow) { r.version.pull = otherPull }, table + "expected_version_fkey"},
		"expects a version of another repository":   {refresh, func(r *registrationRow) { r.version.repo = "01JR0000000000000000000001" }, table + "expected_version_fkey"},
	} {
		r := tc.row
		tc.change(&r)
		wantViolation(t, name, addRegistration(t, db, r), tc.want)
	}
	for name, subject := range badSubjects {
		r := opening
		r.version.subject = subject
		wantViolation(t, "subject: "+name, addRegistration(t, db, r), table+"author_subject_check")
	}

	opening.version.subject = []byte(testIssuer + "alice\x00")
	wantErr(t, "opening", addRegistration(t, db, opening), nil)
	wantViolation(t, "same IDs again", addRegistration(t, db, opening), table+"pkey")
	wantErr(t, "refresh", addRegistration(t, db, refresh), nil)

	// A pending refresh doesn't block another one.
	refresh.version.id = "01JV0000000000000000000002"
	wantErr(t, "second refresh of the same version", addRegistration(t, db, refresh), nil)

	got := query[string](t, db, `
SELECT concat_ws(' ', encode(source_ref, 'escape'), encode(author_subject, 'escape'))
FROM margit_collaboration.pull_request_registrations WHERE pull_request_id = '`+otherPull+`'`)
	if want := `refs/heads/caf\351 ` + testIssuer + `alice\000`; got != want {
		t.Errorf("stored source ref and subject %q, want %q", got, want)
	}
	if n := query[int](t, db, `
SELECT (SELECT count(*) FROM margit_collaboration.pull_requests)
	+ (SELECT count(*) FROM margit_collaboration.pull_request_versions)`); n != 2 {
		t.Errorf("%d pull requests and versions with registrations pending, want the first 2", n)
	}
}

// An attempt can end as refused only when no send can still register it, and no
// send can start after that.
func TestRegistrationSends(t *testing.T) {
	db := bootstrapped(t)
	const refused = "pull_request_registrations_refused_check"
	wantErr(t, "pending", addRegistration(t, db, newRegistration(testPull, testVersion, nil)), nil)
	set := func(assignment string) error {
		_, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.pull_request_registrations SET `+assignment)
		return err
	}
	const start, resolve = "unresolved_sends = unresolved_sends + 1", "unresolved_sends = unresolved_sends - 1"

	wantErr(t, "first send", set(start), nil)
	wantErr(t, "overlapping send", set(start), nil)
	wantViolation(t, "end with one send left", set(resolve+", state = 'refused'"), refused)
	wantErr(t, "resolve one", set(resolve), nil)
	wantErr(t, "resolve the last one", set(resolve), nil)
	wantViolation(t, "resolve one too many", set(resolve), "pull_request_registrations_unresolved_sends_check")
	wantErr(t, "end", set("state = 'refused'"), nil)
	wantViolation(t, "send after the end", set(start), refused)
}

func TestRegistrationKeyConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		keys         = "idempotency_keys_"
		otherPull    = "01JP0000000000000000000001"
		otherVersion = "01JV0000000000000000000001"
		nextVersion  = "01JV0000000000000000000002"
		otherAccount = "01JF0000000000000000000001"
		testComment  = "01JC0000000000000000000000"
	)
	p, v := newPull(otherPull, otherVersion)
	wantErr(t, "open another", openPull(t, db, p, v), nil)
	wantErr(t, "pending", addRegistration(t, db, newRegistration(testPull, testVersion, nil)), nil)
	wantErr(t, "pending refresh", addRegistration(t, db, newRegistration(otherPull, nextVersion, otherVersion)), nil)

	pending := registrationKey{account: testAccount, key: "open", registeredPull: testPull, registeredVersion: testVersion}
	for name, tc := range map[string]struct {
		change func(*registrationKey)
		want   string
	}{
		"no registered version":      {func(k *registrationKey) { k.registeredVersion = nil }, keys + "result_check"},
		"no registered pull request": {func(k *registrationKey) { k.registeredPull = nil }, keys + "result_check"},
		"only a pull request":        {func(k *registrationKey) { k.pull = testPull }, keys + "result_check"},
		"only a version":             {func(k *registrationKey) { k.version = testVersion }, keys + "result_check"},
		"other result":               {func(k *registrationKey) { k.pull, k.version = otherPull, otherVersion }, keys + "result_check"},
		"with a comment":             {func(k *registrationKey) { k.comment = testComment }, keys + "result_check"},
		"with a listing":             {func(k *registrationKey) { k.listing = "withdraw" }, keys + "result_check"},
		"with a reviewer":            {func(k *registrationKey) { k.reviewer = otherAccount }, keys + "result_check"},
		"unknown registration":       {func(k *registrationKey) { k.registeredVersion = otherVersion }, keys + "registration_fkey"},
		"another account":            {func(k *registrationKey) { k.account = otherAccount }, keys + "registration_fkey"},
		"the registered IDs as result": {func(k *registrationKey) {
			k.pull, k.version = testPull, testVersion
		}, keys + "result_check"},
		"neither registration nor result": {func(k *registrationKey) {
			k.registeredPull, k.registeredVersion = nil, nil
		}, keys + "result_check"},
	} {
		k := pending
		tc.change(&k)
		wantViolation(t, name, addRegistrationKey(t, db, k), tc.want)
	}

	wantErr(t, "pending key", addRegistrationKey(t, db, pending), nil)
	second := pending
	second.key = "second"
	wantViolation(t, "second key of the registration", addRegistrationKey(t, db, second), keys+"registration_key")

	// The account can't use the key for anything else while it is pending.
	other := registrationKey{account: testAccount, key: "open", pull: otherPull, version: otherVersion}
	wantViolation(t, "pending key for another operation", addRegistrationKey(t, db, other), keys+"pkey")
	other.account = otherAccount
	wantErr(t, "same key of another account", addRegistrationKey(t, db, other), nil)

	// A pending refresh doesn't block an edit of the description, whose key names
	// the current version.
	edit := registrationKey{account: testAccount, key: "describe", pull: otherPull, version: otherVersion}
	wantErr(t, "description key during a refresh", addRegistrationKey(t, db, edit), nil)

	// Publication stores the pull request, its version and the state in one
	// transaction, which copies the version from the registration. The key doesn't
	// change.
	wantErr(t, "publish", Write(t.Context(), db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
WITH published AS (
	UPDATE margit_collaboration.pull_request_registrations SET state = 'published'
	WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND state = 'pending'
	RETURNING *
), version AS (
	INSERT INTO margit_collaboration.pull_request_versions
		(repository_id, pull_request_id, id, author_account_id, author_subject,
		 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
	SELECT repository_id, pull_request_id, version_id, author_account_id, author_subject,
		source_ref, target_ref, source_oid, target_oid, merge_base_oid
	FROM published
)
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, description, current_version_id)
SELECT repository_id, pull_request_id, author_account_id, author_subject, 'Add search', 'Why', version_id
FROM published`, testRepo, testPull, testVersion)
		return err
	}), nil)
	if got := query[string](t, db, `
SELECT string_agg(concat_ws(' ', v.id, r.version_id IS NOT NULL), ', ' ORDER BY v.id)
FROM margit_collaboration.pull_request_versions v
LEFT JOIN margit_collaboration.pull_request_registrations r
	ON r.repository_id = v.repository_id AND r.pull_request_id = v.pull_request_id AND r.version_id = v.id
	AND r.state = 'published'`); got != testVersion+" t, "+otherVersion+" f" {
		t.Errorf("registered versions: %s", got)
	}

	// Only the key that registered the version is unique to it.
	edit.key, edit.pull, edit.version = "describe-registered", testPull, testVersion
	wantErr(t, "description key of a registered version", addRegistrationKey(t, db, edit), nil)
	if got := query[string](t, db, `
SELECT concat_ws(' ', num_nonnulls(k.pull_request_id, k.version_id), r.pull_request_id, r.version_id)
FROM margit_collaboration.idempotency_keys k
JOIN margit_collaboration.pull_request_registrations r
	ON r.repository_id = k.repository_id AND r.pull_request_id = k.registration_pull_request_id
	AND r.version_id = k.registration_version_id
WHERE r.state = 'published'`); got != "0 "+testPull+" "+testVersion {
		t.Errorf("columns set in the key, and its result: %s", got)
	}

	// The published version exists now, so only the check refuses a copy of its IDs.
	for name, assignment := range map[string]string{
		"copy of the result":       "pull_request_id = registration_pull_request_id, version_id = registration_version_id",
		"copy of the pull request": "pull_request_id = registration_pull_request_id",
		"copy of the version":      "version_id = registration_version_id",
	} {
		_, err := db.ExecContext(t.Context(), `UPDATE margit_collaboration.idempotency_keys SET `+assignment+`
WHERE registration_version_id = $1`, testVersion)
		wantViolation(t, name, err, keys+"result_check")
	}
}
