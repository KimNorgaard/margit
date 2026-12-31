package collabdb_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// documentedSQL returns the first SQL block in docs/how-to/deploy-forge.md that contains
// text, for role.
func documentedSQL(t *testing.T, role, text string) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/how-to/deploy-forge.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(string(doc), "```sql\n")[1:] {
		if block, _, ok := strings.Cut(part, "```"); ok && strings.Contains(block, text) {
			return strings.ReplaceAll(block, "forge_serve", role)
		}
	}
	t.Fatalf("docs/how-to/deploy-forge.md has no SQL block with %q", text)
	return ""
}

// A role that registers on version 11, with the grant on the whole versions table
// of that time, keeps every privilege through the migration. The block that
// narrows that grant takes back only automatic versions, and running the grants to
// register again doesn't return them. With the grants to merge added, the role
// merges a version that it registered before, and still registers.
func TestUpgradeKeepsRegisteringRole(t *testing.T) {
	db := collabdb.NewDatabase(t)
	ctx := t.Context()
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	text := func(query string) (s string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, query).Scan(&s); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return s
	}
	if text(`SELECT rolsuper::text FROM pg_roles WHERE rolname = current_user`) != "true" {
		t.Skip("creating a role and switching to it needs a superuser")
	}
	if err := collabdb.BootstrapVersion(ctx, db, 11); err != nil {
		t.Fatal(err)
	}

	role := "margit_test_" + strings.ToLower(rand.Text())
	exec(db, "CREATE ROLE "+role)
	t.Cleanup(func() {
		for _, query := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := db.ExecContext(context.WithoutCancel(ctx), query); err != nil {
				t.Errorf("%s: %v", query, err)
			}
		}
	})
	exec(db, documentedSQL(t, role, "profiles TO forge_serve"))
	// Version 11 has no column for an approval operation.
	api := documentedSQL(t, role, "reviewer_listings TO forge_serve")
	exec(db, strings.Replace(api, ", approval_operation_id", "", 1))

	// Version 11 has no columns for the repository's name.
	register := documentedSQL(t, role, "GRANT INSERT (created_at)")
	names := "GRANT INSERT (org, repo), UPDATE (org, repo) ON margit_collaboration.pull_requests TO " + role + ";\n"
	if !strings.Contains(register, names) {
		t.Fatalf("the grants to register lack %s", names)
	}
	exec(db, strings.Replace(register, names, "", 1))
	exec(db, "GRANT SELECT, INSERT ON margit_collaboration.pull_request_versions TO "+role)
	cfg, err := pgx.ParseConfig(os.Getenv("MARGIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("invalid MARGIT_TEST_POSTGRES_DSN")
	}
	cfg.Database = text(`SELECT current_database()`)
	cfg.RuntimeParams["role"] = role
	serve := stdlib.OpenDB(*cfg)
	defer func() { _ = serve.Close() }()

	// The role itself publishes a registered pull request on version 11.
	const (
		repo    = "01JR0000000000000000000000"
		pull    = "01JP0000000000000000000000"
		version = "01JV0000000000000000000000"
		account = "01JF0000000000000000000000"
		subject = "oidc-0123456789abcdef0123456789abcdef:alice"
		marker  = "initial-01JM0000000000000000000000"
	)
	source, target := strings.Repeat("1", 40), strings.Repeat("2", 40)
	exec(serve, `
BEGIN;
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, marker)
VALUES ('`+repo+`', '`+pull+`', '`+version+`', '`+account+`', '`+subject+`',
	'refs/heads/topic', 'refs/heads/main', '`+source+`', '`+target+`', '`+target+`', '`+marker+`');
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, registration_pull_request_id, registration_version_id)
VALUES ('`+repo+`', '`+account+`', 'before', decode(repeat('00', 48), 'hex'), '`+pull+`', '`+version+`');
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, current_version_id, created_at)
VALUES ('`+repo+`', '`+pull+`', '`+account+`', '`+subject+`', 'Before', '`+version+`', now());
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
VALUES ('`+repo+`', '`+pull+`', '`+version+`', '`+account+`', '`+subject+`',
	'refs/heads/topic', 'refs/heads/main', '`+source+`', '`+target+`', '`+target+`');
UPDATE margit_collaboration.pull_request_registrations SET state = 'published'
WHERE repository_id = '`+repo+`' AND pull_request_id = '`+pull+`' AND version_id = '`+version+`';
COMMIT;`)

	privileges := `
SELECT coalesce(string_agg(concat_ws(' ', t.relname, c.attname, p.name), ', ' ORDER BY t.relname, c.attname, p.name), '')
FROM pg_class t
JOIN pg_attribute c ON c.attrelid = t.oid AND c.attnum > 0 AND NOT c.attisdropped,
	unnest('{SELECT, INSERT, UPDATE, DELETE}'::text[]) AS p (name)
WHERE t.relnamespace = 'margit_collaboration'::regnamespace AND t.relkind = 'r'
	AND (t.relname, c.attname) NOT IN (('idempotency_keys', 'merge_operation_id'), ('pull_request_versions', 'automatic_source_seq'))
	AND NOT (t.relname = 'idempotency_keys' AND p.name = 'INSERT'
		AND c.attname IN ('approval_operation_id', 'approval_subject', 'approval_marker', 'approval_withdrawal_seq'))
	AND NOT (t.relname = 'pull_request_comments' AND c.attname IN ('position_path', 'position_side', 'position_line')
		AND p.name IN ('SELECT', 'INSERT'))
	AND CASE p.name WHEN 'DELETE' THEN has_table_privilege('` + role + `', t.oid, p.name)
		ELSE has_column_privilege('` + role + `', t.oid, c.attnum, p.name) END`
	before := text(privileges)
	if !strings.Contains(before, "pull_request_registrations marker INSERT") {
		t.Fatalf("the role can't register on version 11: %s", before)
	}
	if err := collabdb.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if after := text(privileges); after != before {
		t.Errorf("the migration changed the privileges from %s to %s", before, after)
	}

	// The version 11 table grants already cover the new position columns.
	position := pulls.Position{Path: "a", Side: "old", Line: 1}
	comment, err := pulls.AddComment(ctx, serve, pulls.CommentRequest{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: pull, VersionID: version},
		Author:  pulls.Actor{AccountID: account, Subject: subject}, IdempotencyKey: "comment", Body: "Why?", Position: position,
	})
	if err != nil || comment.Position != position {
		t.Errorf("comment with the old grants: got position %+v, %v", comment.Position, err)
	}

	// The old grant covers the new column, and the foreign key doesn't stop the role
	// from using a pending request that it can't read.
	const automatic = "01JV0000000000000000000001"
	exec(db, `
INSERT INTO margit_collaboration.automatic_version_requests
	(repository_id, pull_request_id, version_id, previous_version_id, source_seq, org, repo, marker, forge_client_id)
VALUES ('`+repo+`', '`+pull+`', '`+automatic+`', '`+version+`', 2, 'acme', 'app', '`+marker+`', 'forge')`)
	addAutomatic := func() error {
		tx, err := serve.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, source_ref, target_ref, source_oid, target_oid, merge_base_oid, automatic_source_seq)
VALUES ('`+repo+`', '`+pull+`', '`+automatic+`', 'refs/heads/topic', 'refs/heads/main',
	'`+source+`', '`+target+`', '`+target+`', 2)`)
		return err
	}
	if err := addAutomatic(); err != nil {
		t.Errorf("automatic version with the old grant: %v", err)
	}
	exec(db, documentedSQL(t, role, "REVOKE INSERT ON margit_collaboration.pull_request_versions"))
	if pgErr, ok := errors.AsType[*pgconn.PgError](addAutomatic()); !ok || pgErr.Code != "42501" {
		t.Errorf("automatic version with the narrowed grant: got %v, want insufficient_privilege", pgErr)
	}
	if after := text(privileges); after != before {
		t.Errorf("narrowing the grant changed the other privileges from %s to %s", before, after)
	}
	exec(db, register)
	if pgErr, ok := errors.AsType[*pgconn.PgError](addAutomatic()); !ok || pgErr.Code != "42501" {
		t.Errorf("automatic version with the grants to register: got %v, want insufficient_privilege", pgErr)
	}
	// The existing INSERT covers approval keys. Only the operation ID becomes readable.
	exec(db, documentedSQL(t, role, "GRANT SELECT (approval_operation_id)"))
	exec(serve, `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id,
	 approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq)
VALUES ('`+repo+`', '`+account+`', 'approve', decode(repeat('00', 48), 'hex'), '`+pull+`', '`+version+`',
	'01JQ0000000000000000000000', '`+subject+`', '`+marker+`', 0)
RETURNING approval_operation_id`)
	exec(db, documentedSQL(t, role, "GRANT SELECT (merge_operation_id)"))

	// The documented query, with both sets of lines, lists nothing else.
	const first = "('schema_migrations', 'SELECT', '{*}'::text[]),\n"
	query := documentedSQL(t, role, "has_column_privilege('forge_serve'")
	if !strings.Contains(query, first) {
		t.Fatalf("the documented query lacks %s", first)
	}
	query = strings.Replace(query, first, first+
		documentedSQL(t, role, "('pull_requests', 'INSERT', '{created_at}')")+
		documentedSQL(t, role, "('merge_operations', 'UPDATE', '{state}')"), 1)
	query = strings.TrimSuffix(strings.TrimSpace(query), ";")
	if got := text(`SELECT coalesce(string_agg(object || ' ' || privilege, ', '), '') FROM (` + query + `) AS c`); got != "" {
		t.Errorf("the documented query lists %s", got)
	}

	actor := pulls.Actor{AccountID: account, Subject: subject}
	op, err := pulls.ReserveMerge(ctx, serve, pulls.MergeRequest{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: pull, VersionID: version},
		Actor:   actor, IdempotencyKey: "merge", Org: "acme", Repo: "app", ForgeClientID: "forge",
	})
	if err != nil {
		t.Fatalf("ReserveMerge: %v", err)
	}
	if op.Binding.Marker != marker {
		t.Errorf("the marker is %q, want %q", op.Binding.Marker, marker)
	}
	if err := pulls.SettleMerge(ctx, serve, storageapiv1.MergeReceipt{Binding: op.Binding, Outcome: storageapiv1.Committed}); err != nil {
		t.Fatalf("SettleMerge: %v", err)
	}
	if pr, err := pulls.Get(ctx, serve, repo, pull); err != nil || pr.State != "merged" {
		t.Errorf("Get: state %q, %v, want merged", pr.State, err)
	}

	open := pulls.OpenRequest{
		RepositoryID: repo, Opener: actor, IdempotencyKey: "after", Title: "After",
		SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: source, TargetOID: target, MergeBaseOID: target,
	}
	reg, err := pulls.StartOpenRegistration(ctx, serve, open, marker)
	if err != nil {
		t.Fatalf("StartOpenRegistration: %v", err)
	}
	if _, err := pulls.PublishOpen(ctx, serve, open, pulls.Publication{Org: "acme", Repo: "app", Registration: storageapiv1.Registration{
		RepositoryId: repo, Marker: marker, PullRequestId: reg.PullRequestID, VersionId: reg.Version.ID, FirstVersionId: reg.Version.ID,
		OpenerAccountId: account, OpenerSubject: subject, AuthorAccountId: account, AuthorSubject: subject,
		SourceRef: open.SourceRef, SourceRefRaw: []byte(open.SourceRef), TargetRef: open.TargetRef, TargetRefRaw: []byte(open.TargetRef),
		SourceOid: source, TargetOid: target, MergeBase: target,
	}}); err != nil {
		t.Errorf("PublishOpen: %v", err)
	}

	// The upgrade fills in no name for the pull request from before it.
	if got := text(`SELECT string_agg(coalesce(org || '/' || repo, 'unknown'), ', ' ORDER BY title)
FROM margit_collaboration.pull_requests`); got != "acme/app, unknown" {
		t.Errorf("the repository names are %s, want acme/app, unknown", got)
	}
}
