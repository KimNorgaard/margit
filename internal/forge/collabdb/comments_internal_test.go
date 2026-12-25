package collabdb

import (
	"strings"
	"testing"
)

// A retry of a request from before the upgrade needs its key, digest and result.
func TestUpgradeMovesIdempotencyKeys(t *testing.T) {
	db := newDatabase(t)
	ctx := t.Context()
	wantErr(t, "create version 3", schema[:3].create(ctx, db), nil)

	// The refresh is by another account, which uses the same key.
	exec(t, db, `
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, current_version_id)
VALUES ('01JR0000000000000000000000', '01JP0000000000000000000000', '01JF0000000000000000000000',
	'oidc-0123456789abcdef0123456789abcdef:alice', 'Add search', '01JV0000000000000000000001');
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, idempotency_key, request_digest)
SELECT '01JR0000000000000000000000', '01JP0000000000000000000000', id, account,
	'oidc-0123456789abcdef0123456789abcdef:alice'::bytea,
	'refs/heads/topic'::bytea, 'refs/heads/main'::bytea, repeat('1', 40), repeat('2', 40), repeat('3', 40),
	'key-1', decode(repeat(digest, 48), 'hex')
FROM (VALUES
	('01JV0000000000000000000000', '01JF0000000000000000000000', '0a'),
	('01JV0000000000000000000001', '01JF0000000000000000000001', '0b')
) AS v (id, account, digest)`)

	const versions = `
SELECT string_agg(concat_ws(' ', repository_id, pull_request_id, id, author_account_id, encode(author_subject, 'hex'),
	encode(source_ref, 'hex'), encode(target_ref, 'hex'), source_oid, target_oid, merge_base_oid, created_at), ', ' ORDER BY id)
FROM margit_collaboration.pull_request_versions`
	before := query[string](t, db, versions)
	wantErr(t, "Migrate", Migrate(ctx, db), nil)
	wantErr(t, "Check", Check(ctx, db), nil)
	if after := query[string](t, db, versions); after != before {
		t.Errorf("versions changed from %s to %s", before, after)
	}

	got := query[string](t, db, `
SELECT string_agg(concat_ws(' ', repository_id, account_id, idempotency_key, encode(request_digest, 'hex'),
	pull_request_id, version_id, coalesce(comment_id, 'none')), ', ' ORDER BY version_id)
FROM margit_collaboration.idempotency_keys`)
	want := testRepo + " " + testAccount + " key-1 " + strings.Repeat("0a", 48) + " " + testPull + " " + testVersion + " none, " +
		testRepo + " 01JF0000000000000000000001 key-1 " + strings.Repeat("0b", 48) + " " + testPull + " 01JV0000000000000000000001 none"
	if got != want {
		t.Errorf("keys: got %s, want %s", got, want)
	}
}

func TestCommentAndKeyConstraints(t *testing.T) {
	db := bootstrapped(t)
	const (
		otherRepo    = "01JR0000000000000000000001"
		otherPull    = "01JP0000000000000000000001"
		otherVersion = "01JV0000000000000000000001"
		testComment  = "01JC0000000000000000000000"
		newComment   = "01JC0000000000000000000009"
		comments     = "pull_request_comments_"
		keys         = "idempotency_keys_"
	)
	p, v := newPull(testPull, testVersion)
	wantErr(t, "open", openPull(t, db, p, v), nil)
	p, v = newPull(otherPull, otherVersion)
	wantErr(t, "open another", openPull(t, db, p, v), nil)

	type commentRow struct{ repo, pull, version, id, account, subject, body any }
	addComment := func(c commentRow) error {
		_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.pull_request_comments
	(repository_id, pull_request_id, version_id, id, author_account_id, author_subject, body)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, c.repo, c.pull, c.version, c.id, c.account, c.subject, c.body)
		return err
	}
	valid := commentRow{testRepo, testPull, testVersion, testComment, testAccount, []byte(testIssuer + "bob\x00"), "Why?"}
	wantErr(t, "comment", addComment(valid), nil)
	valid.id = newComment
	for name, tc := range map[string]struct {
		change func(*commentRow)
		want   string // the constraint, or the column for NOT NULL
	}{
		"taken ID":              {func(c *commentRow) { c.id = testComment }, comments + "pkey"},
		"other repository":      {func(c *commentRow) { c.repo = otherRepo }, comments + "version_fkey"},
		"version of other pull": {func(c *commentRow) { c.version = otherVersion }, comments + "version_fkey"},
		"null version":          {func(c *commentRow) { c.version = nil }, "version_id"},
		"bad ID":                {func(c *commentRow) { c.id = "1" }, comments + "id_check"},
		"bad author":            {func(c *commentRow) { c.account = "bob" }, comments + "author_account_id_check"},
		"null author":           {func(c *commentRow) { c.account = nil }, "author_account_id"},
		"service author":        {func(c *commentRow) { c.subject = []byte("serviceaccount:" + strings.Repeat("a", 40)) }, comments + "author_subject_check"},
		"null subject":          {func(c *commentRow) { c.subject = nil }, "author_subject"},
		"empty body":            {func(c *commentRow) { c.body = "" }, comments + "body_check"},
		"null body":             {func(c *commentRow) { c.body = nil }, "body"},
	} {
		c := valid
		tc.change(&c)
		wantViolation(t, "comment with "+name, addComment(c), tc.want)
	}
	wantErr(t, "valid comment after the refused ones", addComment(valid), nil)

	type keyRow struct{ repo, account, key, digest, pull, version, comment any }
	addKey := func(k keyRow) error {
		_, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, k.repo, k.account, k.key, k.digest, k.pull, k.version, k.comment)
		return err
	}
	validKey := keyRow{testRepo, testAccount, "taken", make([]byte, 48), testPull, testVersion, nil}
	wantErr(t, "key of a pull request", addKey(validKey), nil)
	validKey.key, validKey.comment = "free", testComment
	for name, tc := range map[string]struct {
		change func(*keyRow)
		want   string
	}{
		"taken by another operation": {func(k *keyRow) { k.key = "taken" }, keys + "pkey"},
		"empty":                      {func(k *keyRow) { k.key = "" }, keys + "idempotency_key_check"},
		"too long":                   {func(k *keyRow) { k.key = strings.Repeat("k", 256) }, keys + "idempotency_key_check"},
		"with space":                 {func(k *keyRow) { k.key = "a b" }, keys + "idempotency_key_check"},
		"with newline":               {func(k *keyRow) { k.key = "a\n" }, keys + "idempotency_key_check"},
		"null":                       {func(k *keyRow) { k.key = nil }, "idempotency_key"},
		"bad account":                {func(k *keyRow) { k.account = "bob" }, keys + "account_id_check"},
		"short digest":               {func(k *keyRow) { k.digest = make([]byte, 47) }, keys + "request_digest_check"},
		"null digest":                {func(k *keyRow) { k.digest = nil }, "request_digest"},
		"null version":               {func(k *keyRow) { k.version, k.comment = nil, nil }, keys + "result_check"},
		"null pull request":          {func(k *keyRow) { k.pull, k.comment = nil, nil }, keys + "result_check"},
		"no result":                  {func(k *keyRow) { k.pull, k.version, k.comment = nil, nil, nil }, keys + "result_check"},
		"unknown version":            {func(k *keyRow) { k.version, k.comment = otherVersion, nil }, keys + "version_fkey"},
		"unknown comment":            {func(k *keyRow) { k.comment = "01JC0000000000000000000008" }, keys + "comment_fkey"},
		"comment of other pull":      {func(k *keyRow) { k.pull, k.version = otherPull, otherVersion }, keys + "comment_fkey"},
	} {
		k := validKey
		tc.change(&k)
		wantViolation(t, "key: "+name, addKey(k), tc.want)
	}
	wantErr(t, "valid key after the refused ones", addKey(validKey), nil)
}
