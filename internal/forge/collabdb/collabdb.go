// Package collabdb creates, upgrades and checks the PostgreSQL schema that
// holds forge collaboration data.
// See docs/adr/0078-forge-persistence.md.
package collabdb

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrMissing means the database has no collaboration schema. The data may be
	// lost, so only an operator decides between Bootstrap and a restore.
	ErrMissing = errors.New("collabdb: no collaboration schema")

	// ErrExists means Bootstrap found a collaboration schema.
	ErrExists = errors.New("collabdb: collaboration schema already exists")

	// ErrOutdated means the schema is valid and Migrate can upgrade it.
	ErrOutdated = errors.New("collabdb: collaboration schema needs a migration")

	// ErrIncompatible means the schema is newer than this build, was made by
	// other migrations or has a damaged ledger.
	ErrIncompatible = errors.New("collabdb: incompatible collaboration schema")

	// ErrInconsistent means records contradict each other or what storage has. The
	// functions given to Read and Write wrap it, so that an Observer gets "error" and
	// not "rolled_back".
	ErrInconsistent = errors.New("collabdb: inconsistent records")
)

// lockKey is the advisory lock that every migrator of a database takes
// exclusively, and that Read and Write share. Changing it lets a migrator run
// at once with the migrators, reads and writes of another release.
const lockKey int64 = 0x6d61726769740001

type migration struct {
	name string
	sql  string
}

// migrations are the steps to the current schema. The step at index i produces
// version i+1.
type migrations []migration

// schema is append-only, because the ledger holds a checksum of each applied
// step. Steps run with only pg_catalog in search_path, so they qualify every
// name, and they never end the transaction they run in.
var schema = migrations{
	{name: "create migration ledger", sql: `
CREATE SCHEMA margit_collaboration;
CREATE TABLE margit_collaboration.schema_migrations (
	version    integer     PRIMARY KEY CHECK (version > 0),
	name       text        NOT NULL,
	checksum   text        NOT NULL,
	applied_at timestamptz NOT NULL DEFAULT now()
);
`},

	// See docs/adr/0082-forge-profiles.md. account_id is a canonical ULID. A
	// handle from a claim has no hyphen, so it can't take a default handle, which
	// is user- and 16 base32 characters. Collation C compares bytes and keeps the
	// unique indexes valid when the server's locale library changes.
	{name: "create profiles", sql: `
CREATE TABLE margit_collaboration.profiles (
	account_id text        COLLATE "C" PRIMARY KEY
		CHECK (account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	handle     text        COLLATE "C" NOT NULL UNIQUE
		CHECK (length(handle) <= 64 AND handle ~ '^([a-z0-9]+(_[a-z0-9]+)*|user-[a-z2-7]{16})$'),
	created_at timestamptz NOT NULL DEFAULT now()
);
`},

	// See docs/adr/0076-pull-request-versions.md and
	// docs/adr/0078-forge-persistence.md. Only versions hold the refs, so a
	// request and its versions can't disagree. Refs are bytea, because git's
	// names need not be UTF-8. A subject is oidc-<issuer key>:<sub>, with a sub of
	// 1 to 255 bytes. Subjects are bytea, because a sub may hold NUL and text
	// can't. The foreign key to the current version is deferred, because a request
	// and its first version refer to each other. One POST creates each version, so
	// the version holds that POST's Idempotency-Key and the SHA-384 of its request.
	{name: "create pull requests", sql: `
CREATE TABLE margit_collaboration.pull_requests (
	repository_id      text        COLLATE "C" NOT NULL
		CHECK (repository_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	id                 text        COLLATE "C" NOT NULL
		CHECK (id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	opener_account_id  text        COLLATE "C" NOT NULL
		CHECK (opener_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	opener_subject     bytea       NOT NULL
		CHECK (octet_length(opener_subject) BETWEEN 39 AND 293
			AND encode(substring(opener_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	title              text        NOT NULL CHECK (title <> ''),
	state              text        COLLATE "C" NOT NULL DEFAULT 'open'
		CHECK (state IN ('open', 'closed')),
	current_version_id text        COLLATE "C" NOT NULL,
	created_at         timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, id)
);
CREATE TABLE margit_collaboration.pull_request_versions (
	repository_id     text        COLLATE "C" NOT NULL,
	pull_request_id   text        COLLATE "C" NOT NULL,
	id                text        COLLATE "C" NOT NULL
		CHECK (id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	author_account_id text        COLLATE "C" NOT NULL
		CHECK (author_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	author_subject    bytea       NOT NULL
		CHECK (octet_length(author_subject) BETWEEN 39 AND 293
			AND encode(substring(author_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	source_ref        bytea       NOT NULL
		CHECK (octet_length(source_ref) > 11 AND substring(source_ref FROM 1 FOR 11) = 'refs/heads/'::bytea),
	target_ref        bytea       NOT NULL
		CHECK (octet_length(target_ref) > 11 AND substring(target_ref FROM 1 FOR 11) = 'refs/heads/'::bytea),
	source_oid        text        COLLATE "C" NOT NULL
		CHECK (source_oid ~ '^[0-9a-f]{40}$' AND source_oid <> repeat('0', 40)),
	target_oid        text        COLLATE "C" NOT NULL
		CHECK (target_oid ~ '^[0-9a-f]{40}$' AND target_oid <> repeat('0', 40)),
	merge_base_oid    text        COLLATE "C" NOT NULL
		CHECK (merge_base_oid ~ '^[0-9a-f]{40}$' AND merge_base_oid <> repeat('0', 40)),
	idempotency_key   text        COLLATE "C" NOT NULL
		CHECK (idempotency_key ~ '^[!-~]{1,255}$'),
	request_digest    bytea       NOT NULL CHECK (octet_length(request_digest) = 48),
	created_at        timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, pull_request_id, id),
	CONSTRAINT pull_request_versions_idempotency_key
		UNIQUE (repository_id, author_account_id, idempotency_key),
	CONSTRAINT pull_request_versions_pull_request_fkey
		FOREIGN KEY (repository_id, pull_request_id)
		REFERENCES margit_collaboration.pull_requests (repository_id, id),
	CONSTRAINT pull_request_versions_distinct_refs_check CHECK (source_ref <> target_ref)
);
ALTER TABLE margit_collaboration.pull_requests
	ADD CONSTRAINT pull_requests_current_version_fkey
	FOREIGN KEY (repository_id, id, current_version_id)
	REFERENCES margit_collaboration.pull_request_versions (repository_id, pull_request_id, id)
	DEFERRABLE INITIALLY DEFERRED;
`},

	// See docs/adr/0076-pull-request-versions.md and
	// docs/adr/0078-forge-persistence.md. A caller's key is unique in a
	// repository across all operations, and a constraint covers only one table.
	// So one table holds every key, with its request's digest and result. The keys
	// of existing versions move there, or their retries would open duplicates.
	{name: "create comments and shared idempotency keys", sql: `
CREATE TABLE margit_collaboration.pull_request_comments (
	repository_id     text        COLLATE "C" NOT NULL,
	pull_request_id   text        COLLATE "C" NOT NULL,
	version_id        text        COLLATE "C" NOT NULL,
	id                text        COLLATE "C" NOT NULL
		CHECK (id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	author_account_id text        COLLATE "C" NOT NULL
		CHECK (author_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	author_subject    bytea       NOT NULL
		CHECK (octet_length(author_subject) BETWEEN 39 AND 293
			AND encode(substring(author_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	body              text        NOT NULL CHECK (body <> ''),
	created_at        timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, pull_request_id, version_id, id),
	CONSTRAINT pull_request_comments_version_fkey
		FOREIGN KEY (repository_id, pull_request_id, version_id)
		REFERENCES margit_collaboration.pull_request_versions (repository_id, pull_request_id, id)
);
CREATE TABLE margit_collaboration.idempotency_keys (
	repository_id   text  COLLATE "C" NOT NULL,
	account_id      text  COLLATE "C" NOT NULL
		CHECK (account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	idempotency_key text  COLLATE "C" NOT NULL
		CHECK (idempotency_key ~ '^[!-~]{1,255}$'),
	request_digest  bytea NOT NULL CHECK (octet_length(request_digest) = 48),
	pull_request_id text  COLLATE "C" NOT NULL,
	version_id      text  COLLATE "C" NOT NULL,
	comment_id      text  COLLATE "C",
	PRIMARY KEY (repository_id, account_id, idempotency_key),
	CONSTRAINT idempotency_keys_version_fkey
		FOREIGN KEY (repository_id, pull_request_id, version_id)
		REFERENCES margit_collaboration.pull_request_versions (repository_id, pull_request_id, id),
	CONSTRAINT idempotency_keys_comment_fkey
		FOREIGN KEY (repository_id, pull_request_id, version_id, comment_id)
		REFERENCES margit_collaboration.pull_request_comments (repository_id, pull_request_id, version_id, id)
);
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id)
SELECT repository_id, author_account_id, idempotency_key, request_digest, pull_request_id, id
FROM margit_collaboration.pull_request_versions;
ALTER TABLE margit_collaboration.pull_request_versions
	DROP COLUMN idempotency_key,
	DROP COLUMN request_digest;
`},

	// See docs/adr/0077-storage-accounts.md. The closer is null on a closed
	// request only if an operator closed it by hand. Nothing records who that was,
	// so the closer stays unknown.
	{name: "add pull request closer", sql: `
ALTER TABLE margit_collaboration.pull_requests
	ADD COLUMN closer_account_id text COLLATE "C"
		CHECK (closer_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	ADD COLUMN closer_subject bytea
		CHECK (octet_length(closer_subject) BETWEEN 39 AND 293
			AND encode(substring(closer_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	ADD CONSTRAINT pull_requests_closer_check
		CHECK ((closer_account_id IS NULL) = (closer_subject IS NULL)
			AND (closer_account_id IS NULL OR state = 'closed'));
`},

	// See docs/adr/0076-pull-request-versions.md. The foreign key takes the
	// repository, pull request and version from the reply's own row, so a reply
	// can't name a comment outside its version. It ignores a null parent, which is
	// a comment that isn't a reply. A row satisfies a foreign key to itself, so a
	// check refuses that.
	{name: "add comment parent", sql: `
ALTER TABLE margit_collaboration.pull_request_comments
	ADD COLUMN parent_id text COLLATE "C",
	ADD CONSTRAINT pull_request_comments_parent_check CHECK (parent_id <> id),
	ADD CONSTRAINT pull_request_comments_parent_fkey
		FOREIGN KEY (repository_id, pull_request_id, version_id, parent_id)
		REFERENCES margit_collaboration.pull_request_comments (repository_id, pull_request_id, version_id, id);
`},

	// See docs/adr/0084-reviewer-search-and-assignment.md. An assignment outlives
	// the listing it was made from, so it doesn't refer to one. Both refer to the
	// profile, which holds the handle. An assigner need not have a profile.
	{name: "create reviewer listings and assignments", sql: `
CREATE TABLE margit_collaboration.reviewer_listings (
	repository_id  text        COLLATE "C" NOT NULL
		CHECK (repository_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	account_id     text        COLLATE "C" NOT NULL,
	acting_subject bytea       NOT NULL
		CHECK (octet_length(acting_subject) BETWEEN 39 AND 293
			AND encode(substring(acting_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	expires_at     timestamptz NOT NULL CHECK (isfinite(expires_at)),
	PRIMARY KEY (repository_id, account_id),
	CONSTRAINT reviewer_listings_profile_fkey
		FOREIGN KEY (account_id)
		REFERENCES margit_collaboration.profiles (account_id)
);
CREATE TABLE margit_collaboration.reviewer_assignments (
	repository_id       text        COLLATE "C" NOT NULL,
	pull_request_id     text        COLLATE "C" NOT NULL,
	account_id          text        COLLATE "C" NOT NULL,
	assigner_account_id text        COLLATE "C" NOT NULL
		CHECK (assigner_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	assigner_subject    bytea       NOT NULL
		CHECK (octet_length(assigner_subject) BETWEEN 39 AND 293
			AND encode(substring(assigner_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	created_at          timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, pull_request_id, account_id),
	CONSTRAINT reviewer_assignments_pull_request_fkey
		FOREIGN KEY (repository_id, pull_request_id)
		REFERENCES margit_collaboration.pull_requests (repository_id, id),
	CONSTRAINT reviewer_assignments_profile_fkey
		FOREIGN KEY (account_id)
		REFERENCES margit_collaboration.profiles (account_id)
);
`},

	// See docs/adr/0077-storage-accounts.md, docs/adr/0078-forge-persistence.md
	// and docs/adr/0084-reviewer-search-and-assignment.md. Listings share the key
	// table, because a caller's key is unique across all operations. A listing has
	// no pull request, so the columns that name one become nullable, and the
	// result check still requires them for every other operation. The foreign keys
	// ignore a row with a null, so repository_id gets its own check. The key also
	// holds the acting subject, because a withdrawal deletes the listing.
	{name: "add listing results to idempotency keys", sql: `
ALTER TABLE margit_collaboration.idempotency_keys
	ALTER COLUMN pull_request_id DROP NOT NULL,
	ALTER COLUMN version_id DROP NOT NULL,
	ADD COLUMN listing_operation text COLLATE "C"
		CHECK (listing_operation IN ('list', 'withdraw')),
	ADD COLUMN listing_expires_at timestamptz
		CHECK (isfinite(listing_expires_at)),
	ADD COLUMN listing_subject bytea
		CHECK (octet_length(listing_subject) BETWEEN 39 AND 293
			AND encode(substring(listing_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	ADD CONSTRAINT idempotency_keys_repository_id_check
		CHECK (repository_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	ADD CONSTRAINT idempotency_keys_result_check CHECK (
		CASE WHEN listing_operation IS NULL
			THEN num_nulls(pull_request_id, version_id) = 0
				AND num_nonnulls(listing_expires_at, listing_subject) = 0
			ELSE num_nonnulls(pull_request_id, version_id, comment_id) = 0
				AND listing_subject IS NOT NULL
				AND (listing_operation = 'list') = (listing_expires_at IS NOT NULL)
		END);
`},

	// See docs/adr/0077-storage-accounts.md, docs/adr/0078-forge-persistence.md
	// and docs/adr/0084-reviewer-search-and-assignment.md. An assignment belongs
	// to a pull request and to none of its versions, so its key has no version. The
	// foreign key to the version ignores such a row, so the pull request gets its
	// own. The key holds the reviewer and the acting subject, because a removal
	// deletes the assignment. A request for someone who is already assigned is
	// 'keep', so the record never credits it with another person's assignment.
	{name: "add assignment results to idempotency keys", sql: `
ALTER TABLE margit_collaboration.idempotency_keys
	ADD COLUMN assignment_operation text COLLATE "C"
		CHECK (assignment_operation IN ('assign', 'keep', 'remove')),
	ADD COLUMN assignment_account_id text COLLATE "C",
	ADD COLUMN assignment_subject bytea
		CHECK (octet_length(assignment_subject) BETWEEN 39 AND 293
			AND encode(substring(assignment_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	ADD CONSTRAINT idempotency_keys_pull_request_fkey
		FOREIGN KEY (repository_id, pull_request_id)
		REFERENCES margit_collaboration.pull_requests (repository_id, id),
	ADD CONSTRAINT idempotency_keys_assignment_profile_fkey
		FOREIGN KEY (assignment_account_id)
		REFERENCES margit_collaboration.profiles (account_id),
	DROP CONSTRAINT idempotency_keys_result_check,
	ADD CONSTRAINT idempotency_keys_result_check CHECK (
		CASE
			WHEN assignment_operation IS NOT NULL
				THEN num_nulls(pull_request_id, assignment_account_id, assignment_subject) = 0
					AND num_nonnulls(version_id, comment_id, listing_operation, listing_expires_at, listing_subject) = 0
			WHEN num_nonnulls(assignment_account_id, assignment_subject) > 0
				THEN false
			WHEN listing_operation IS NOT NULL
				THEN num_nonnulls(pull_request_id, version_id, comment_id) = 0
					AND listing_subject IS NOT NULL
					AND (listing_operation = 'list') = (listing_expires_at IS NOT NULL)
			ELSE num_nulls(pull_request_id, version_id) = 0
				AND num_nonnulls(listing_expires_at, listing_subject) = 0
		END);
`},

	// See docs/adr/0105-pull-request-description.md. An existing pull request gets
	// an empty description at revision 1, as if it had been opened without one.
	{name: "add pull request description", sql: `
ALTER TABLE margit_collaboration.pull_requests
	ADD COLUMN description text NOT NULL DEFAULT '',
	ADD COLUMN description_revision bigint NOT NULL DEFAULT 1,
	ADD COLUMN description_edited_at timestamptz,
	ADD CONSTRAINT pull_requests_description_check
		CHECK (description_revision >= 1 AND (description_revision = 1) = (description_edited_at IS NULL));
`},

	// See docs/adr/0090-browser-review-actions.md and
	// docs/adr/0102-registration-manifest-cap.md. A registration has a table of its
	// own, so no query of pull requests or versions can show a pending one. It holds
	// what every send to storage repeats. The title and description aren't sent, and
	// the key's digest covers them. expected_version_id is null when opening.
	//
	// unresolved_sends counts the sends not proven to have registered nothing. The
	// refused check therefore stops a refusal while one is left, and a send after a
	// refusal. A superseded registration is in storage, but a close or another
	// refresh came before its publication.
	//
	// The key names the registration from the start and never changes. Its result is
	// the registered version once the registration is published, so the check
	// refuses a second copy in pull_request_id and version_id. Its foreign key
	// includes the account, so only the author's key can name a registration.
	// Versions without a published registration, such as all from before this step,
	// are unregistered.
	{name: "create pull request registrations", sql: `
CREATE TABLE margit_collaboration.pull_request_registrations (
	repository_id       text        COLLATE "C" NOT NULL
		CHECK (repository_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	pull_request_id     text        COLLATE "C" NOT NULL
		CHECK (pull_request_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	version_id          text        COLLATE "C" NOT NULL
		CHECK (version_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	expected_version_id text        COLLATE "C",
	marker              text        COLLATE "C" NOT NULL
		CHECK (marker ~ '^initial-[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	author_account_id   text        COLLATE "C" NOT NULL
		CHECK (author_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	author_subject      bytea       NOT NULL
		CHECK (octet_length(author_subject) BETWEEN 39 AND 293
			AND encode(substring(author_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	source_ref          bytea       NOT NULL
		CHECK (octet_length(source_ref) > 11 AND substring(source_ref FROM 1 FOR 11) = 'refs/heads/'::bytea),
	target_ref          bytea       NOT NULL
		CHECK (octet_length(target_ref) > 11 AND substring(target_ref FROM 1 FOR 11) = 'refs/heads/'::bytea),
	source_oid          text        COLLATE "C" NOT NULL
		CHECK (source_oid ~ '^[0-9a-f]{40}$' AND source_oid <> repeat('0', 40)),
	target_oid          text        COLLATE "C" NOT NULL
		CHECK (target_oid ~ '^[0-9a-f]{40}$' AND target_oid <> repeat('0', 40)),
	merge_base_oid      text        COLLATE "C" NOT NULL
		CHECK (merge_base_oid ~ '^[0-9a-f]{40}$' AND merge_base_oid <> repeat('0', 40)),
	state               text        COLLATE "C" NOT NULL DEFAULT 'pending'
		CHECK (state IN ('pending', 'published', 'superseded', 'refused')),
	unresolved_sends    integer     NOT NULL DEFAULT 0 CHECK (unresolved_sends >= 0),
	created_at          timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, pull_request_id, version_id),
	CONSTRAINT pull_request_registrations_author_key
		UNIQUE (repository_id, pull_request_id, version_id, author_account_id),
	CONSTRAINT pull_request_registrations_expected_version_fkey
		FOREIGN KEY (repository_id, pull_request_id, expected_version_id)
		REFERENCES margit_collaboration.pull_request_versions (repository_id, pull_request_id, id),
	CONSTRAINT pull_request_registrations_distinct_versions_check CHECK (expected_version_id <> version_id),
	CONSTRAINT pull_request_registrations_distinct_refs_check CHECK (source_ref <> target_ref),
	CONSTRAINT pull_request_registrations_refused_check
		CHECK (state <> 'refused' OR unresolved_sends = 0),
	CONSTRAINT pull_request_registrations_superseded_check
		CHECK (state <> 'superseded' OR expected_version_id IS NOT NULL)
);
ALTER TABLE margit_collaboration.idempotency_keys
	ADD COLUMN registration_pull_request_id text COLLATE "C",
	ADD COLUMN registration_version_id text COLLATE "C",
	ADD CONSTRAINT idempotency_keys_registration_key
		UNIQUE (repository_id, registration_pull_request_id, registration_version_id),
	ADD CONSTRAINT idempotency_keys_registration_fkey
		FOREIGN KEY (repository_id, registration_pull_request_id, registration_version_id, account_id)
		REFERENCES margit_collaboration.pull_request_registrations
			(repository_id, pull_request_id, version_id, author_account_id),
	DROP CONSTRAINT idempotency_keys_result_check,
	ADD CONSTRAINT idempotency_keys_result_check CHECK (
		CASE
			WHEN num_nonnulls(registration_pull_request_id, registration_version_id) > 0
				THEN num_nulls(registration_pull_request_id, registration_version_id) = 0
					AND num_nonnulls(pull_request_id, version_id, comment_id,
						listing_operation, listing_expires_at, listing_subject,
						assignment_operation, assignment_account_id, assignment_subject) = 0
			WHEN assignment_operation IS NOT NULL
				THEN num_nulls(pull_request_id, assignment_account_id, assignment_subject) = 0
					AND num_nonnulls(version_id, comment_id, listing_operation, listing_expires_at, listing_subject) = 0
			WHEN num_nonnulls(assignment_account_id, assignment_subject) > 0
				THEN false
			WHEN listing_operation IS NOT NULL
				THEN num_nonnulls(pull_request_id, version_id, comment_id) = 0
					AND listing_subject IS NOT NULL
					AND (listing_operation = 'list') = (listing_expires_at IS NOT NULL)
			ELSE num_nulls(pull_request_id, version_id) = 0
				AND num_nonnulls(listing_expires_at, listing_subject) = 0
		END);
`},

	// See docs/adr/0092-browser-merge.md and docs/adr/0087-review-storage.md. A
	// merge operation holds the whole binding, the names in storage's paths and the
	// deadline, because recovery works from the row alone. Its foreign key can't
	// compare the refs and commits with those of the version. The states after
	// pending are the outcomes of storage's receipt. The partial index allows one
	// pending operation for each pull request, and any number of settled ones.
	//
	// The key names the operation from the start and never changes, as for a
	// registration, and the operation holds the result.
	{name: "create merge operations", sql: `
ALTER TABLE margit_collaboration.pull_requests
	DROP CONSTRAINT pull_requests_state_check,
	ADD CONSTRAINT pull_requests_state_check
		CHECK (state IN ('open', 'closed', 'merging', 'merged'));
CREATE TABLE margit_collaboration.merge_operations (
	repository_id    text        COLLATE "C" NOT NULL,
	operation_id     text        COLLATE "C" NOT NULL
		CHECK (operation_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	org              text        COLLATE "C" NOT NULL
		CHECK (org ~ '^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$' AND org <> 'api'),
	repo             text        COLLATE "C" NOT NULL
		CHECK (repo ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND right(repo, 4) <> '.git'),
	request_digest   bytea       NOT NULL CHECK (octet_length(request_digest) = 48),
	marker           text        COLLATE "C" NOT NULL
		CHECK (marker ~ '^initial-[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	forge_client_id  text        COLLATE "C" NOT NULL
		CHECK (forge_client_id ~ '^[a-z0-9-]{1,64}$'),
	pull_request_id  text        COLLATE "C" NOT NULL,
	version_id       text        COLLATE "C" NOT NULL,
	source_ref       bytea       NOT NULL
		CHECK (octet_length(source_ref) > 11 AND substring(source_ref FROM 1 FOR 11) = 'refs/heads/'::bytea),
	target_ref       bytea       NOT NULL
		CHECK (octet_length(target_ref) > 11 AND substring(target_ref FROM 1 FOR 11) = 'refs/heads/'::bytea),
	source_oid       text        COLLATE "C" NOT NULL
		CHECK (source_oid ~ '^[0-9a-f]{40}$' AND source_oid <> repeat('0', 40)),
	target_oid       text        COLLATE "C" NOT NULL
		CHECK (target_oid ~ '^[0-9a-f]{40}$' AND target_oid <> repeat('0', 40)),
	merge_base_oid   text        COLLATE "C" NOT NULL
		CHECK (merge_base_oid ~ '^[0-9a-f]{40}$' AND merge_base_oid <> repeat('0', 40)),
	actor_account_id text        COLLATE "C" NOT NULL
		CHECK (actor_account_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	actor_subject    bytea       NOT NULL
		CHECK (octet_length(actor_subject) BETWEEN 39 AND 293
			AND encode(substring(actor_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	deadline         timestamptz NOT NULL CHECK (isfinite(deadline)),
	state            text        COLLATE "C" NOT NULL DEFAULT 'pending'
		CHECK (state IN ('pending', 'committed', 'cancelled')),
	created_at       timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, operation_id),
	CONSTRAINT merge_operations_actor_key
		UNIQUE (repository_id, operation_id, actor_account_id),
	CONSTRAINT merge_operations_version_fkey
		FOREIGN KEY (repository_id, pull_request_id, version_id)
		REFERENCES margit_collaboration.pull_request_versions (repository_id, pull_request_id, id),
	CONSTRAINT merge_operations_distinct_refs_check CHECK (source_ref <> target_ref)
);
CREATE UNIQUE INDEX merge_operations_pending_key
	ON margit_collaboration.merge_operations (repository_id, pull_request_id)
	WHERE state = 'pending';
ALTER TABLE margit_collaboration.idempotency_keys
	ADD COLUMN merge_operation_id text COLLATE "C",
	ADD CONSTRAINT idempotency_keys_merge_operation_key
		UNIQUE (repository_id, merge_operation_id),
	ADD CONSTRAINT idempotency_keys_merge_operation_fkey
		FOREIGN KEY (repository_id, merge_operation_id, account_id)
		REFERENCES margit_collaboration.merge_operations (repository_id, operation_id, actor_account_id),
	DROP CONSTRAINT idempotency_keys_result_check,
	ADD CONSTRAINT idempotency_keys_result_check CHECK (
		CASE
			WHEN merge_operation_id IS NOT NULL
				THEN num_nonnulls(pull_request_id, version_id, comment_id,
					listing_operation, listing_expires_at, listing_subject,
					assignment_operation, assignment_account_id, assignment_subject,
					registration_pull_request_id, registration_version_id) = 0
			WHEN num_nonnulls(registration_pull_request_id, registration_version_id) > 0
				THEN num_nulls(registration_pull_request_id, registration_version_id) = 0
					AND num_nonnulls(pull_request_id, version_id, comment_id,
						listing_operation, listing_expires_at, listing_subject,
						assignment_operation, assignment_account_id, assignment_subject) = 0
			WHEN assignment_operation IS NOT NULL
				THEN num_nulls(pull_request_id, assignment_account_id, assignment_subject) = 0
					AND num_nonnulls(version_id, comment_id, listing_operation, listing_expires_at, listing_subject) = 0
			WHEN num_nonnulls(assignment_account_id, assignment_subject) > 0
				THEN false
			WHEN listing_operation IS NOT NULL
				THEN num_nonnulls(pull_request_id, version_id, comment_id) = 0
					AND listing_subject IS NOT NULL
					AND (listing_operation = 'list') = (listing_expires_at IS NOT NULL)
			ELSE num_nulls(pull_request_id, version_id) = 0
				AND num_nonnulls(listing_expires_at, listing_subject) = 0
		END);
`},

	// See docs/adr/0112-automatic-pull-request-versions.md. A request holds what
	// every send repeats, with the names in storage's path and the forge client,
	// because storage gives the first answer again only to the same client. It
	// names no person. The names on a pull request are null until a person opens or
	// refreshes one, because nothing recorded them before this step.
	//
	// source_seq is a uint64, which bigint can't hold. A numeric with a declared
	// scale would round a fraction, so the check refuses one. Storage's seq 1
	// creates the repository and moves no branch.
	//
	// An automatic version has a source_seq in place of an author. Its foreign key
	// requires the request for that version and move, but PostgreSQL checks it
	// without the privileges of the role that inserts. Only a role without INSERT on
	// automatic_source_seq can't add a version for a request that is there. The key
	// also takes 2.0 for 2, so the column refuses a scale itself.
	{name: "create automatic version requests", sql: `
ALTER TABLE margit_collaboration.pull_requests
	ADD COLUMN org text COLLATE "C"
		CHECK (org ~ '^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$' AND org <> 'api'),
	ADD COLUMN repo text COLLATE "C"
		CHECK (repo ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND right(repo, 4) <> '.git'),
	ADD CONSTRAINT pull_requests_repository_name_check
		CHECK ((org IS NULL) = (repo IS NULL));
CREATE TABLE margit_collaboration.automatic_version_requests (
	repository_id       text        COLLATE "C" NOT NULL,
	pull_request_id     text        COLLATE "C" NOT NULL,
	version_id          text        COLLATE "C" NOT NULL
		CHECK (version_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	previous_version_id text        COLLATE "C" NOT NULL,
	source_seq          numeric     NOT NULL
		CHECK (source_seq BETWEEN 2 AND 18446744073709551615 AND scale(source_seq) = 0),
	org                 text        COLLATE "C" NOT NULL
		CHECK (org ~ '^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$' AND org <> 'api'),
	repo                text        COLLATE "C" NOT NULL
		CHECK (repo ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND right(repo, 4) <> '.git'),
	marker              text        COLLATE "C" NOT NULL
		CHECK (marker ~ '^initial-[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	forge_client_id     text        COLLATE "C" NOT NULL
		CHECK (forge_client_id ~ '^[a-z0-9-]{1,64}$'),
	state               text        COLLATE "C" NOT NULL DEFAULT 'pending'
		CHECK (state IN ('pending', 'published', 'ended')),
	retry_wait_seconds  integer     NOT NULL DEFAULT 10
		CHECK (retry_wait_seconds BETWEEN 10 AND 900),
	next_send_at        timestamptz NOT NULL DEFAULT now() CHECK (isfinite(next_send_at)),
	created_at          timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (repository_id, pull_request_id, version_id),
	CONSTRAINT automatic_version_requests_move_key
		UNIQUE (repository_id, pull_request_id, source_seq),
	CONSTRAINT automatic_version_requests_version_key
		UNIQUE (repository_id, pull_request_id, version_id, source_seq),
	CONSTRAINT automatic_version_requests_previous_version_fkey
		FOREIGN KEY (repository_id, pull_request_id, previous_version_id)
		REFERENCES margit_collaboration.pull_request_versions (repository_id, pull_request_id, id),
	CONSTRAINT automatic_version_requests_distinct_versions_check CHECK (previous_version_id <> version_id)
);
ALTER TABLE margit_collaboration.pull_request_versions
	ALTER COLUMN author_account_id DROP NOT NULL,
	ALTER COLUMN author_subject DROP NOT NULL,
	ADD COLUMN automatic_source_seq numeric
		CHECK (scale(automatic_source_seq) = 0),
	ADD CONSTRAINT pull_request_versions_author_check CHECK (
		num_nulls(author_account_id, author_subject)
			= CASE WHEN automatic_source_seq IS NULL THEN 0 ELSE 2 END),
	ADD CONSTRAINT pull_request_versions_automatic_request_fkey
		FOREIGN KEY (repository_id, pull_request_id, id, automatic_source_seq)
		REFERENCES margit_collaboration.automatic_version_requests
			(repository_id, pull_request_id, version_id, source_seq);
`},

	// The published and ended requests stay. Without the first index, a poll for pending
	// ones can read the whole history of all repositories, above all when it finds none
	// and so never fills its page. A poll is for one forge client, and the other columns
	// are its order and cursor.
	//
	// Closed and merged pull requests stay too, so the second index does the same for a
	// page of the open ones. It leaves out those without a repository name, because
	// storage's paths need one.
	//
	// The third index finds the published opening of a pull request, whose marker automatic
	// versions need, without reading the registrations of all its refreshes. It isn't
	// unique, because a constraint here could fail the migration on existing rows.
	//
	// The fourth index counts the canceled merges of one version without reading the
	// other merges of the repository. Settled operations stay, and no lock can be held
	// while a request to storage runs. So a publication has to compare the count with the
	// one at the claim to find a merge that was canceled in between.
	{name: "index pending automatic version requests, open pull requests, published openings and canceled merges", sql: `
CREATE INDEX automatic_version_requests_pending_idx
	ON margit_collaboration.automatic_version_requests
		(forge_client_id, repository_id, pull_request_id, version_id)
	WHERE state = 'pending';
CREATE INDEX pull_requests_open_idx
	ON margit_collaboration.pull_requests (repository_id, id)
	WHERE state = 'open' AND org IS NOT NULL;
CREATE INDEX pull_request_registrations_opening_idx
	ON margit_collaboration.pull_request_registrations (repository_id, pull_request_id)
	WHERE expected_version_id IS NULL AND state = 'published';
CREATE INDEX merge_operations_canceled_idx
	ON margit_collaboration.merge_operations (repository_id, pull_request_id, version_id)
	WHERE state = 'cancelled';
`},

	// A line comment stays on the recorded version and raw path (ADR 0076).
	// A reply names its parent instead of storing a second position.
	{name: "add comment positions", sql: `
ALTER TABLE margit_collaboration.pull_request_comments
	ADD COLUMN position_path bytea,
	ADD COLUMN position_side text COLLATE "C",
	ADD COLUMN position_line integer,
	ADD CONSTRAINT pull_request_comments_position_check CHECK (
		num_nonnulls(position_path, position_side, position_line) = 0 OR (
			num_nulls(position_path, position_side, position_line) = 0
			AND parent_id IS NULL
			AND octet_length(position_path) BETWEEN 1 AND 4096
			AND position(decode('00', 'hex') IN position_path) = 0
			AND position_side IN ('old', 'new')
			AND position_line > 0
		)
	);
`},

	// Storage owns the approval. Until a caller can recover a lost reply,
	// its key must name the same operation, login and inputs (ADRs 0076 and
	// 0086). The version already holds the refs, tips and merge base.
	{name: "add approval operations to idempotency keys", sql: `
ALTER TABLE margit_collaboration.idempotency_keys
	ADD COLUMN approval_operation_id text COLLATE "C"
		CHECK (approval_operation_id ~ '^[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	ADD COLUMN approval_subject bytea
		CHECK (octet_length(approval_subject) BETWEEN 39 AND 293
			AND encode(substring(approval_subject FROM 1 FOR 38), 'escape') ~ '^oidc-[0-9a-f]{32}:$'),
	ADD COLUMN approval_marker text COLLATE "C"
		CHECK (approval_marker ~ '^initial-[0-7][0-9A-HJKMNP-TV-Z]{25}$'),
	ADD COLUMN approval_withdrawal_seq numeric
		CHECK ((approval_withdrawal_seq = 0 OR approval_withdrawal_seq BETWEEN 2 AND 18446744073709551615)
			AND scale(approval_withdrawal_seq) = 0),
	ADD CONSTRAINT idempotency_keys_approval_operation_key
		UNIQUE (repository_id, account_id, approval_operation_id),
	ADD CONSTRAINT idempotency_keys_approval_check CHECK (
		num_nonnulls(approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq) = 0 OR (
			num_nulls(approval_operation_id, approval_subject, approval_marker, approval_withdrawal_seq,
				pull_request_id, version_id) = 0 AND comment_id IS NULL
		)
	);
`},
}

// Bootstrap creates the current schema in a database that has none, in one
// transaction. It returns ErrExists if the schema is there, and ErrIncompatible
// if the schema is there without its ledger. Call it only when an operator asks
// for a new database, never because Check returned ErrMissing.
//
// After an error from the commit, the schema may exist. Check tells.
func Bootstrap(ctx context.Context, db *sql.DB) error {
	return schema.create(ctx, db)
}

// Migrate upgrades an existing schema to the current version, one transaction
// per step. Each step checks the ledger under the lock before changing it.
// Earlier commits stand on any error. Another build can advance the schema
// between steps, so check the version again before retrying.
func Migrate(ctx context.Context, db *sql.DB) error {
	return schema.upgrade(ctx, db)
}

// Check returns nil only if the ledger records exactly the migrations of this
// build. It returns ErrMissing, ErrOutdated or ErrIncompatible otherwise, and
// other errors when the database can't answer. It writes nothing.
func Check(ctx context.Context, db *sql.DB) error {
	return schema.verify(ctx, db)
}

// Read runs f in a read-only transaction. It returns the errors of Check
// without calling f if the schema doesn't match this build. No migration runs
// until the transaction ends, and other Read and Write calls run alongside it.
//
// The isolation level is READ COMMITTED, so each statement of f sees what was
// committed before it. The search_path holds only pg_catalog, so f qualifies
// every name.
func Read(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	return schema.run(ctx, db, true, f)
}

// Write is Read for a transaction that changes data. It commits if f returns
// nil and rolls back otherwise. A nil error means the commit is durable,
// whatever synchronous_commit the server, database or role defaults to. After
// an error from the commit, the changes may exist.
func Write(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	return schema.run(ctx, db, false, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SET LOCAL synchronous_commit = on`); err != nil {
			return fmt.Errorf("collabdb: set synchronous_commit: %w", err)
		}
		return f(tx)
	})
}

func (m migrations) create(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, false, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		_, err := readLedger(ctx, tx)
		if err == nil {
			return ErrExists
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		for i := range m {
			if err := m.apply(ctx, tx, i); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m migrations) upgrade(ctx context.Context, db *sql.DB) error {
	for {
		done, err := m.step(ctx, db)
		if err != nil || done {
			return err
		}
	}
}

// step applies the next migration, or reports that none is left. It reads the
// ledger under the lock, because another migrator can run between two steps.
func (m migrations) step(ctx context.Context, db *sql.DB) (done bool, err error) {
	err = inTx(ctx, db, false, func(tx *sql.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		applied, err := readLedger(ctx, tx)
		if err != nil {
			return err
		}
		if err := m.match(applied); err != nil {
			return err
		}
		if len(applied) == len(m) {
			done = true
			return nil
		}
		return m.apply(ctx, tx, len(applied))
	})
	return done, err
}

func (m migrations) verify(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, true, func(tx *sql.Tx) error {
		return m.current(ctx, tx)
	})
}

// run calls f if the ledger records exactly m. It reads the ledger under the
// shared lock, so the answer holds until the transaction ends.
func (m migrations) run(ctx context.Context, db *sql.DB, readOnly bool, f func(*sql.Tx) error) error {
	start := time.Now()
	rolledBack := false
	err := inTx(ctx, db, readOnly, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock_shared($1)`, lockKey); err != nil {
			return fmt.Errorf("collabdb: share migrator lock: %w", err)
		}
		if err := m.current(ctx, tx); err != nil {
			return err
		}
		err := f(tx)
		if err != nil {
			// Only a working connection can roll back, so this tells a refusal by f from
			// a lost database. The rollback of inTx then does nothing.
			rolledBack = tx.Rollback() == nil
		}
		return err
	})
	observe(ctx, readOnly, time.Since(start), err, rolledBack)
	return err
}

// current returns nil only if the ledger records exactly m.
func (m migrations) current(ctx context.Context, tx *sql.Tx) error {
	applied, err := readLedger(ctx, tx)
	if err != nil {
		return err
	}
	if err := m.match(applied); err != nil {
		return err
	}
	if len(applied) < len(m) {
		return fmt.Errorf("%w from version %d to %d", ErrOutdated, len(applied), len(m))
	}
	return nil
}

// apply runs the step at index i and records it in the same transaction.
func (m migrations) apply(ctx context.Context, tx *sql.Tx, i int) error {
	r := m.record(i)
	if _, err := tx.ExecContext(ctx, m[i].sql); err != nil {
		return fmt.Errorf("collabdb: migration %d (%s): %w", r.version, r.name, err)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO margit_collaboration.schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
		r.version, r.name, r.checksum)
	if err != nil {
		return fmt.Errorf("collabdb: record migration %d: %w", r.version, err)
	}
	return nil
}

// record is one ledger row.
type record struct {
	version  int
	name     string
	checksum string
}

func (m migrations) record(i int) record {
	sum := sha512.Sum384([]byte(m[i].sql))
	return record{version: i + 1, name: m[i].name, checksum: hex.EncodeToString(sum[:])}
}

// match returns ErrIncompatible unless applied, in version order, is a
// non-empty prefix of m.
func (m migrations) match(applied []record) error {
	if len(applied) == 0 {
		return fmt.Errorf("%w: empty ledger", ErrIncompatible)
	}
	for i, r := range applied {
		if r.version != i+1 {
			return fmt.Errorf("%w: ledger has version %d in place of %d", ErrIncompatible, r.version, i+1)
		}
		if i >= len(m) {
			return fmt.Errorf("%w: version %d is newer than %d, the newest this build knows", ErrIncompatible, applied[len(applied)-1].version, len(m))
		}
		if r != m.record(i) {
			return fmt.Errorf("%w: version %d (%s) came from a different migration", ErrIncompatible, r.version, r.name)
		}
	}
	return nil
}

func readLedger(ctx context.Context, tx *sql.Tx) ([]record, error) {
	var hasSchema, hasLedger bool
	err := tx.QueryRowContext(ctx, `
SELECT
	EXISTS (SELECT FROM pg_catalog.pg_namespace WHERE nspname = 'margit_collaboration'),
	EXISTS (
		SELECT FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'margit_collaboration' AND c.relname = 'schema_migrations' AND c.relkind = 'r'
	)`).Scan(&hasSchema, &hasLedger)
	if err != nil {
		return nil, fmt.Errorf("collabdb: look up schema: %w", err)
	}
	if !hasSchema {
		return nil, ErrMissing
	}
	if !hasLedger {
		return nil, fmt.Errorf("%w: no ledger", ErrIncompatible)
	}

	rows, err := tx.QueryContext(ctx, `SELECT version, name, checksum FROM margit_collaboration.schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("collabdb: read ledger: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var applied []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.version, &r.name, &r.checksum); err != nil {
			return nil, fmt.Errorf("collabdb: read ledger: %w", err)
		}
		applied = append(applied, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("collabdb: read ledger: %w", err)
	}
	return applied, nil
}

// lock waits for the migrator lock, which PostgreSQL releases when tx or its
// connection ends.
func lock(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock($1)`, lockKey); err != nil {
		return fmt.Errorf("collabdb: take migrator lock: %w", err)
	}
	return nil
}

// inTx commits if f returns nil and rolls back otherwise.
func inTx(ctx context.Context, db *sql.DB, readOnly bool, f func(*sql.Tx) error) error {
	// At a stricter isolation level, the snapshot would predate the wait for the
	// lock and hide what the previous migrator committed.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: readOnly})
	if err != nil {
		return fmt.Errorf("collabdb: begin: %w", err)
	}

	// It does nothing after a commit.
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = pg_catalog`); err != nil {
		return fmt.Errorf("collabdb: set search_path: %w", err)
	}
	if err := f(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("collabdb: commit: %w", err)
	}
	return nil
}
