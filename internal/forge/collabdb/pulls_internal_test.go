package collabdb

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	testRepo    = "01JR0000000000000000000000"
	testPull    = "01JP0000000000000000000000"
	testVersion = "01JV0000000000000000000000"
	testAccount = "01JF0000000000000000000000"

	// testIssuer is the part of a human's subject before the sub.
	testIssuer = "oidc-0123456789abcdef0123456789abcdef:"
)

type pullRow struct {
	repo, id, account, subject, title, state, version any
}

type versionRow struct {
	repo, pull, id, account, subject, sourceRef, targetRef, sourceOID, targetOID, mergeBase, key, digest any
}

// newPull returns a valid pull request and its first version, whose idempotency
// key is the version ID.
func newPull(id, version string) (pullRow, versionRow) {
	subject := []byte(testIssuer + "alice")
	return pullRow{testRepo, id, testAccount, subject, "Add caf\u00e9", "open", version},
		versionRow{
			testRepo, id, version, testAccount, subject,
			[]byte("refs/heads/caf\xe9"), []byte("refs/heads/main"),
			strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40),
			version, make([]byte, 48),
		}
}

func insertVersion(t *testing.T, tx *sql.Tx, v versionRow) error {
	t.Helper()
	_, err := tx.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, idempotency_key, request_digest)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		v.repo, v.pull, v.id, v.account, v.subject, v.sourceRef, v.targetRef, v.sourceOID, v.targetOID, v.mergeBase, v.key, v.digest)
	return err
}

// openPull commits a pull request together with a version.
func openPull(t *testing.T, db *sql.DB, p pullRow, v versionRow) error {
	t.Helper()
	return Write(t.Context(), db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, state, current_version_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			p.repo, p.id, p.account, p.subject, p.title, p.state, p.version)
		if err != nil {
			return err
		}
		return insertVersion(t, tx, v)
	})
}

// wantViolation checks for a violation of the constraint want, or of NOT NULL
// on the column want.
func wantViolation(t *testing.T, what string, err error, want string) {
	t.Helper()
	e, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || cmp.Or(e.ConstraintName, e.ColumnName) != want {
		t.Errorf("%s: got %v, want a violation of %s", what, err, want)
	}
}

func TestUpgradeKeepsProfiles(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	wantErr(t, "create version 2", schema[:2].create(ctx, db), nil)
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ('`+testAccount+`', 'kn_netic_dk')`)

	const (
		profile = `SELECT p::text FROM margit_collaboration.profiles p`
		ledger  = `SELECT string_agg(m::text, ' ' ORDER BY version) FROM margit_collaboration.schema_migrations m WHERE version <= 2`
	)
	profileBefore, ledgerBefore := query[string](t, db, profile), query[string](t, db, ledger)
	wantErr(t, "Check before", Check(ctx, db), ErrOutdated)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check after", Check(ctx, db), nil)
	wantErr(t, "version 2 build after", schema[:2].verify(ctx, db), ErrIncompatible)
	if got := query[string](t, db, profile); got != profileBefore {
		t.Errorf("profile changed from %s to %s", profileBefore, got)
	}
	if got := query[string](t, db, ledger); got != ledgerBefore {
		t.Errorf("ledger changed from %s to %s", ledgerBefore, got)
	}

	p, v := newPull(testPull, testVersion)
	wantErr(t, "open after the upgrade", openPull(t, db, p, v), nil)
}

func TestPullRequestVersions(t *testing.T) {
	db := bootstrapped(t)
	const (
		otherPull    = "01JP0000000000000000000001"
		otherVersion = "01JV0000000000000000000001"
		nextVersion  = "01JV0000000000000000000002"
		currentFK    = "pull_requests_current_version_fkey"
	)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	other, otherV := newPull(otherPull, otherVersion)
	wantErr(t, "open another", openPull(t, db, other, otherV), nil)

	setCurrent := func(tx *sql.Tx, version string) error {
		_, err := tx.ExecContext(t.Context(), `
UPDATE margit_collaboration.pull_requests SET current_version_id = $1
WHERE repository_id = $2 AND id = $3`, version, testRepo, testPull)
		return err
	}
	err := Write(t.Context(), db, func(tx *sql.Tx) error { return setCurrent(tx, otherVersion) })
	wantViolation(t, "current version of another pull request", err, currentFK)

	_, next := newPull(testPull, nextVersion)
	wantErr(t, "refresh", Write(t.Context(), db, func(tx *sql.Tx) error {
		return errors.Join(insertVersion(t, tx, next), setCurrent(tx, nextVersion))
	}), nil)
	if got := query[int](t, db, `SELECT count(*) FROM margit_collaboration.pull_request_versions WHERE pull_request_id = '`+testPull+`'`); got != 2 {
		t.Errorf("%d versions after a refresh, want 2", got)
	}
	if got := query[[]byte](t, db, `SELECT source_ref FROM margit_collaboration.pull_request_versions WHERE id = '`+testVersion+`'`); string(got) != "refs/heads/caf\xe9" {
		t.Errorf("source ref %q", got)
	}

	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed' WHERE id = '`+testPull+`'`)
	_, err = db.ExecContext(t.Context(), `DELETE FROM margit_collaboration.pull_request_versions WHERE id = '`+nextVersion+`'`)
	wantViolation(t, "delete the current version", err, currentFK)
}

// Storage accepts any sub of 1 to 255 bytes of UTF-8, so both tables must keep
// each one exactly.
func TestPullRequestSubjects(t *testing.T) {
	db := bootstrapped(t)
	for i, sub := range []string{
		"alice\x00team", "\x00", "alice\n", `alice\000team`, `\x616c696365`, "alic\u00e9", strings.Repeat("\x00", 255),
	} {
		t.Run(fmt.Sprintf("%.20q", sub), func(t *testing.T) {
			pull, first, next := fmt.Sprintf("01JP%022d", i), fmt.Sprintf("01JV%022d", i), fmt.Sprintf("01JW%022d", i)
			want := testIssuer + sub
			p, v := newPull(pull, first)
			p.subject, v.subject = []byte(want), []byte(want)
			wantErr(t, "open", openPull(t, db, p, v), nil)
			v.id, v.key = next, next
			wantErr(t, "refresh", Write(t.Context(), db, func(tx *sql.Tx) error { return insertVersion(t, tx, v) }), nil)

			for what, q := range map[string]string{
				"opener":            `SELECT opener_subject FROM margit_collaboration.pull_requests WHERE id = '` + pull + `'`,
				"author":            `SELECT author_subject FROM margit_collaboration.pull_request_versions WHERE id = '` + first + `'`,
				"author of refresh": `SELECT author_subject FROM margit_collaboration.pull_request_versions WHERE id = '` + next + `'`,
			} {
				if got := query[[]byte](t, db, q); string(got) != want {
					t.Errorf("%s: subject %q, want %q", what, got, want)
				}
			}
		})
	}
}

func TestPullRequestConstraints(t *testing.T) {
	db := bootstrapped(t)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)

	const (
		otherRepo  = "01JR0000000000000000000001"
		newID      = "01JP0000000000000000000009"
		newVersion = "01JV0000000000000000000009"
		pulls      = "pull_requests_"
		versions   = "pull_request_versions_"
	)
	zero := strings.Repeat("0", 40)
	longSub := []byte(testIssuer + strings.Repeat("a", 256))
	upperKey := []byte(strings.Replace(testIssuer, "abcdef", "ABCDEF", 1) + "alice")
	nulInKey := []byte(strings.Replace(testIssuer, "0", "\x00", 1) + "alice")

	for name, tc := range map[string]struct {
		change func(*pullRow, *versionRow)
		want   string // the constraint, or the column for NOT NULL
	}{
		"taken ID":              {func(p *pullRow, v *versionRow) { p.id, v.pull = testPull, testPull }, pulls + "pkey"},
		"version of other pull": {func(_ *pullRow, v *versionRow) { v.pull = testPull }, pulls + "current_version_fkey"},
		"version of other repository": {func(p *pullRow, v *versionRow) {
			p.repo, p.id, p.version = otherRepo, testPull, testVersion
			v.repo, v.pull = otherRepo, testPull
		}, pulls + "current_version_fkey"},
		"version in unknown repository": {func(_ *pullRow, v *versionRow) { v.repo = otherRepo }, versions + "pull_request_fkey"},
		"no such version":               {func(p *pullRow, _ *versionRow) { p.version = testVersion }, pulls + "current_version_fkey"},
		"null version":                  {func(p *pullRow, _ *versionRow) { p.version = nil }, "current_version_id"},

		"bad repository":    {func(p *pullRow, _ *versionRow) { p.repo = "acme/widgets" }, pulls + "repository_id_check"},
		"bad ID":            {func(p *pullRow, _ *versionRow) { p.id = strings.ToLower(newID) }, pulls + "id_check"},
		"bad opener":        {func(p *pullRow, _ *versionRow) { p.account = "alice" }, pulls + "opener_account_id_check"},
		"null opener":       {func(p *pullRow, _ *versionRow) { p.account = nil }, "opener_account_id"},
		"service opener":    {func(p *pullRow, _ *versionRow) { p.subject = []byte("serviceaccount:ci") }, pulls + "opener_subject_check"},
		"long service name": {func(p *pullRow, _ *versionRow) { p.subject = []byte("serviceaccount:" + strings.Repeat("a", 40)) }, pulls + "opener_subject_check"},
		"empty opener sub":  {func(p *pullRow, _ *versionRow) { p.subject = []byte(testIssuer) }, pulls + "opener_subject_check"},
		"long opener sub":   {func(p *pullRow, _ *versionRow) { p.subject = longSub }, pulls + "opener_subject_check"},
		"opener key case":   {func(p *pullRow, _ *versionRow) { p.subject = upperKey }, pulls + "opener_subject_check"},
		"NUL in opener key": {func(p *pullRow, _ *versionRow) { p.subject = nulInKey }, pulls + "opener_subject_check"},
		"null opener sub":   {func(p *pullRow, _ *versionRow) { p.subject = nil }, "opener_subject"},
		"empty title":       {func(p *pullRow, _ *versionRow) { p.title = "" }, pulls + "title_check"},
		"unknown state":     {func(p *pullRow, _ *versionRow) { p.state = "merged" }, pulls + "state_check"},
		"bad version ID":    {func(_ *pullRow, v *versionRow) { v.id = "1" }, versions + "id_check"},
		"bad author":        {func(_ *pullRow, v *versionRow) { v.account = "alice" }, versions + "author_account_id_check"},
		"empty sub":         {func(_ *pullRow, v *versionRow) { v.subject = []byte(testIssuer) }, versions + "author_subject_check"},
		"long sub":          {func(_ *pullRow, v *versionRow) { v.subject = longSub }, versions + "author_subject_check"},
		"author key case":   {func(_ *pullRow, v *versionRow) { v.subject = upperKey }, versions + "author_subject_check"},
		"NUL in author key": {func(_ *pullRow, v *versionRow) { v.subject = nulInKey }, versions + "author_subject_check"},
		"null subject":      {func(_ *pullRow, v *versionRow) { v.subject = nil }, "author_subject"},
		"short source name": {func(_ *pullRow, v *versionRow) { v.sourceRef = []byte("main") }, versions + "source_ref_check"},
		"target is a tag":   {func(_ *pullRow, v *versionRow) { v.targetRef = []byte("refs/tags/v1") }, versions + "target_ref_check"},
		"empty branch":      {func(_ *pullRow, v *versionRow) { v.targetRef = []byte("refs/heads/") }, versions + "target_ref_check"},
		"same branch":       {func(_ *pullRow, v *versionRow) { v.sourceRef = v.targetRef }, versions + "distinct_refs_check"},
		"short source OID":  {func(_ *pullRow, v *versionRow) { v.sourceOID = "1111111" }, versions + "source_oid_check"},
		"zero target OID":   {func(_ *pullRow, v *versionRow) { v.targetOID = zero }, versions + "target_oid_check"},
		"zero merge base":   {func(_ *pullRow, v *versionRow) { v.mergeBase = zero }, versions + "merge_base_oid_check"},
		"null merge base":   {func(_ *pullRow, v *versionRow) { v.mergeBase = nil }, "merge_base_oid"},
		"taken key":         {func(_ *pullRow, v *versionRow) { v.key = testVersion }, versions + "idempotency_key"},
		"empty key":         {func(_ *pullRow, v *versionRow) { v.key = "" }, versions + "idempotency_key_check"},
		"long key":          {func(_ *pullRow, v *versionRow) { v.key = strings.Repeat("k", 256) }, versions + "idempotency_key_check"},
		"key with space":    {func(_ *pullRow, v *versionRow) { v.key = "a b" }, versions + "idempotency_key_check"},
		"key newline":       {func(_ *pullRow, v *versionRow) { v.key = "a\n" }, versions + "idempotency_key_check"},
		"null key":          {func(_ *pullRow, v *versionRow) { v.key = nil }, "idempotency_key"},
		"short digest":      {func(_ *pullRow, v *versionRow) { v.digest = make([]byte, 47) }, versions + "request_digest_check"},
		"null digest":       {func(_ *pullRow, v *versionRow) { v.digest = nil }, "request_digest"},
	} {
		p, v := newPull(newID, newVersion)
		tc.change(&p, &v)
		wantViolation(t, name, openPull(t, db, p, v), tc.want)
	}

	p, v = newPull(newID, newVersion)
	wantErr(t, "valid pull request after the refused ones", openPull(t, db, p, v), nil)
}
