package collabdb_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// documentedSQL returns the first SQL block in docs/deployment.md that contains
// text, for role.
func documentedSQL(t *testing.T, role, text string) string {
	t.Helper()
	doc, err := os.ReadFile("../../../docs/deployment.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(string(doc), "```sql\n")[1:] {
		if block, _, ok := strings.Cut(part, "```"); ok && strings.Contains(block, text) {
			return strings.ReplaceAll(block, "forge_serve", role)
		}
	}
	t.Fatalf("docs/deployment.md has no SQL block with %q", text)
	return ""
}

// A role that registers on version 11 keeps every privilege through the migration.
// With only the grants to merge added, it merges a version that it registered
// before, and still registers.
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
	for _, block := range []string{"profiles TO forge_serve", "reviewer_listings TO forge_serve", "GRANT INSERT (created_at)"} {
		exec(db, documentedSQL(t, role, block))
	}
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
	AND (t.relname, c.attname) <> ('idempotency_keys', 'merge_operation_id')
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
	exec(db, documentedSQL(t, role, "merge_operations TO forge_serve"))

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
	if _, err := pulls.PublishOpen(ctx, serve, open, storageapiv1.Registration{
		RepositoryId: repo, Marker: marker, PullRequestId: reg.PullRequestID, VersionId: reg.Version.ID, FirstVersionId: reg.Version.ID,
		OpenerAccountId: account, OpenerSubject: subject, AuthorAccountId: account, AuthorSubject: subject,
		SourceRef: open.SourceRef, SourceRefRaw: []byte(open.SourceRef), TargetRef: open.TargetRef, TargetRefRaw: []byte(open.TargetRef),
		SourceOid: source, TargetOid: target, MergeBase: target,
	}); err != nil {
		t.Errorf("PublishOpen: %v", err)
	}
}
