# Deploy the web UI and forge

`margit-forge serve` runs the server-rendered repository browser and optional Pull Request API (`/-/forge/v1/`).
It holds no bucket credentials or signing keys and speaks to `margit-store` over HTTPS.
Tagged releases do not ship a prebuilt `margit-forge` image yet, so build it from source (`just build`).

## Repository browser without sign-in or PostgreSQL

In its simplest configuration, `margit-forge` serves public repositories anonymously with no database or secrets:

```sh
margit-forge serve \
  -listen=:8090 \
  -storage-url=https://git.example.com \
  -clone-url=https://git.example.com
```

Deployment requirements:

- Host `margit-forge` on its own domain (for example, `forge.example.com`), **distinct from `margit-store`'s domain** (`git.example.com`), and terminate TLS at the ingress.
- Probe `GET /-/assets/style.css` for Kubernetes liveness and readiness checks.
  Never probe `GET /`, which lists repositories from `margit-store` on every probe.
- Leave at least `512Mi` of memory and headroom for 2 child processes per pod (`margit-forge` spawns `margit-forge render` child processes for Markdown and syntax highlighting).
- Forward `Margit-*` response headers and allow at least `4 KiB` of response headers on any reverse proxy in front of `margit-forge` or between `margit-forge` and `margit-store`.

## Browser OIDC sign-in

Enabling sign-in lets users browse private repositories they have access to.
Sessions last 8 hours, store no repository tokens in the browser cookie, and work across any `margit-forge` replica without sticky routing.

1. Ensure [human OIDC login](authentication.md#human-oidc-login-and-scope-mapping) is running on `margit-store`.
   If `margit-store` uses an [account pin](authentication.md#canonical-account-directory), verify that `forge_client_id` in the pin matches the client ID you register below (if `forge_client_id` is empty in the pin, browser sign-in cannot be turned on without an epoch change).
1. Exclude `sessions/*` from bucket backups and restores ([Back up and restore](recovery.md#back-up-the-bucket)).
1. Register a third confidential OIDC client at your IdP (distinct from storage's browser and CLI clients) using authorization code flow with PKCE (`S256`), redirect URI `https://forge.example.com/-/callback` (lowercase host, no `:443`), and scopes that include storage's `-oidc-groups-claim`.
1. Generate three distinct 32-byte base64url secrets (`margit-forge` refuses to start if any two secrets match):

   ```sh
   umask 077
   for f in session-secret login-key csrf-key; do
     openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > "$f"
   done
   ```

1. Roll out `-oidc-forge-client-id=<forge-client-id>` and `-session-secret-file=/run/secrets/session-secret` across **all** `margit-store` pods first.
1. Roll out `margit-forge serve` with all sign-in flags, ensuring your ingress forwards `Cookie`, `Origin`, and `Sec-Fetch-Site` unchanged and omits query strings on `/-/callback` (and `Location` response headers) from access logs:

   ```sh
   margit-forge serve \
     -listen=:8090 \
     -public-url=https://forge.example.com \
     -storage-url=https://git.example.com \
     -clone-url=https://git.example.com \
     -oidc-issuer=https://id.example.com \
     -oidc-client-id=margit-forge \
     -oidc-client-secret-file=/run/secrets/oidc-client-secret \
     -session-secret-file=/run/secrets/session-secret \
     -login-key-file=/run/secrets/login-key \
     -csrf-key-file=/run/secrets/csrf-key
   ```

To rotate the shared session secret without ending active sessions, set `-session-secret-file` to the new secret and `-previous-session-secret-file` to the old secret on `margit-store`, roll out `margit-store`, update `-session-secret-file` on `margit-forge` and roll it out, then remove `-previous-session-secret-file` from `margit-store`.
To end an active browser session immediately, run `margit admin token revoke --id <session-id>` or revoke the user's subject.

Once every storage pod serves [SSH login](authentication.md#enable-git-over-ssh) at `/-/ssh/login`, add `-ssh-login-storage-url=https://git.example.com` to the signed-in forge to show **Account settings → SSH keys** to all visitors.
Use storage's public HTTPS origin on a different hostname from the forge, even if the ports differ.
The link works independently of PostgreSQL, review links and the clone URL.

## Forge PostgreSQL database

User handles (`profiles`) and pull requests live in a dedicated PostgreSQL database (`margit_collaboration` schema, currently schema version 16).
Mount a private file containing one connection URL with `sslmode=verify-full` (`PGSERVICE` must be unset):

```text
postgres://migrator@db.example.org:5432/forge?sslmode=verify-full&sslrootcert=/certs/ca.pem&sslcert=/certs/client.pem&sslkey=/certs/client.key
```

On a brand-new installation, create the schema once as the table-owning `migrator` role:

```sh
margit-forge database bootstrap -database-dsn-file /run/secrets/forge-migrator-db
```

Before every upgrade, [back up the database](recovery.md#back-up-and-restore-the-forge-database), then apply pending migrations and verify that the schema matches the binary:

```sh
margit-forge database migrate -database-dsn-file /run/secrets/forge-migrator-db
margit-forge database check -database-dsn-file /run/secrets/forge-migrator-db
```

If an existing runtime role (`forge_serve`) already had column-level grants from schema version 15 and already holds registration grants, add the new version 16 column grant on `idempotency_keys`:

```sql
GRANT SELECT (approval_operation_id) ON margit_collaboration.idempotency_keys TO forge_serve;
```

### Narrowing legacy `INSERT` grants on `pull_request_versions`

If `forge_serve` was configured under an earlier schema version that granted table-wide `INSERT` on `pull_request_versions`, narrow that grant as the table owner before enabling automatic versions so the runtime role cannot insert `automatic_source_seq` without explicit polling privileges (skip this if you run the full Pull Request API grant block below, which includes the same statements):

```sql
BEGIN;
REVOKE INSERT ON margit_collaboration.pull_request_versions FROM forge_serve;
GRANT INSERT (repository_id, pull_request_id, id, author_account_id, author_subject,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
  ON margit_collaboration.pull_request_versions TO forge_serve;
COMMIT;
```

### Prepare the projection schema

[WAL projection](../adr/0138-projector-replay.md) is optional.
Before enrollment, time a full replay in an isolated restore drill, including pages limited by bytes.
Checkpoint walks can make replay time grow quadratically.
Leave a repository unenrolled if the replay exceeds its recovery budget.
Repeat the drill periodically and alert before replay time reaches the budget.

Before installing the schema, back up PostgreSQL and drain collaboration on every pod.
The schema and the serving grants take effect separately.
Between them, all repository collaboration checks fail.
Git and lightweight browsing stay available.

Run once as the owner of the collaboration schema, after the normal migrations.

```sh
margit-forge database bootstrap-projection -database-dsn-file /run/secrets/forge-migrator-db
```

After installation or a restore of this schema, apply the following permissions as the owner.
A restore with `--no-acl` can leave functions executable by `PUBLIC`.

```sql
BEGIN;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA margit_projection FROM PUBLIC, forge_serve;
GRANT USAGE ON SCHEMA margit_projection TO forge_serve;
GRANT SELECT ON margit_projection.schema_version, margit_projection.control TO forge_serve;
COMMIT;
```

Keep table writes, function execution and schema ownership away from the serving role.
Both queries must return no rows before serving starts.

```sql
SELECT oid::regprocedure FROM pg_proc
WHERE pronamespace = 'margit_projection'::regnamespace
  AND has_function_privilege('forge_serve', oid, 'EXECUTE');

SELECT oid::regclass FROM pg_class
WHERE relnamespace = 'margit_projection'::regnamespace AND relkind = 'r'
  AND (has_any_column_privilege('forge_serve', oid, 'INSERT, UPDATE, REFERENCES')
       OR has_table_privilege('forge_serve', oid, 'DELETE, TRUNCATE, TRIGGER'));
```

Include the schema in backups and repeat these grants and checks during restore drills.
Keep the expected ID list outside the database backup.
Set one `-projected-repository` per enrolled repository ID on every serving pod.
A missing row, an unexpected row or an enrolled repository still rebuilding makes collaboration unavailable for that repository.
Do not remove an ID to clear a block.

### Replay repository activity

Upgrade all storage pods to serve [WAL entry IDs](../spec/13-storage-api.md#91-entry-ids) and all forge pods to check enrollment.
Do not roll back to an older forge while any repository is enrolled.
Use separate PostgreSQL roles without inherited rights.
Run these grants as the schema owner after the [serving grants](#prepare-the-projection-schema), including after a restore.

```sql
GRANT USAGE ON SCHEMA margit_projection TO forge_projector, forge_operator;
GRANT SELECT ON margit_projection.schema_version, margit_projection.control TO forge_projector, forge_operator;
GRANT EXECUTE ON FUNCTION margit_projection.advance, margit_projection.block_if_current TO forge_projector;
GRANT EXECUTE ON FUNCTION margit_projection.operate TO forge_operator;
```

The projector needs no collaboration grants, bucket credentials or direct table writes.
Give it a [read token](authentication.md) scoped only to the repository, such as `acme/widgets:read`.
Mount the token string alone in a file and the projector's PostgreSQL URL in another.

1. Drain collaboration and stop projector runs.
   Set `-projected-repository` to the immutable repository ID on every serving pod.
   Keep the other enrollments.
1. As `forge_operator`, use psql variables `repo` for that ID and `fresh` for a new canonical ULID.
   Never reuse a generation, even after a restore.

   ```sql
   SELECT margit_projection.operate('enroll', :'repo', NULL, NULL, :'fresh', false);
   ```

1. Run the command once per repository with its actual ID and current name.

   ```sh
   margit-forge project -storage-url https://store.example.org \
     -database-dsn-file /run/secrets/forge-projector-db \
     -token-file /run/secrets/widgets-read -repository-id "$id" acme/widgets
   ```

1. Inspect the row as the operator.

   ```sql
   SELECT * FROM margit_projection.control WHERE repository_id = :'repo';
   ```

   Confirm reconciliation and check that the state is `rebuilding` with present, equal cursor and target sequences and entry IDs.
   Set `generation` to the generation you inspected.
   Only then open collaboration.

   ```sql
   SELECT margit_projection.operate('open', :'repo', 'rebuilding', :'generation', NULL, true);
   ```

Schedule subsequent runs externally.
Each invocation finishes one saved target or captures a new head when caught up.
Storage requests time out after 30 seconds each.
A failed run can have committed earlier windows.
Inspect the control row and retry from PostgreSQL after correcting access or availability problems.
After a concurrent change, inspect the new generation before retrying.
A history mismatch blocks collaboration until [recovery](recovery.md#rebuild-repository-activity).
Alert on repeated failures to persist the block.
The command keeps trying even after cancellation, so restore database access and verify the block before stopping it.

## User profiles and handles

Passing `-database-dsn-file` to `margit-forge serve` enables profiles (`GET /-/profile` and verified commit-signer handles in the web UI), provided [accounts](authentication.md#canonical-account-directory) are enabled on `margit-store`.

Create a dedicated, non-superuser PostgreSQL role (`forge_serve`) with no role memberships and grant it access to `schema_migrations` and `profiles` (each forge pod opens up to 10 connections):

```sql
GRANT USAGE ON SCHEMA margit_collaboration TO forge_serve;
GRANT SELECT ON margit_collaboration.schema_migrations TO forge_serve;
GRANT SELECT, INSERT ON margit_collaboration.profiles TO forge_serve;
```

Handles are **permanent** once assigned:

- Without `-profile-handle-claim`, new accounts get `user-<16 base32 chars>`.
- With `-profile-handle-claim` and `-profile-handle-format` (`full` or `local-part`), the forge derives lowercase `a-z0-9_` handles from an immutable ID token claim (for `email`, `email_verified` must be `true`).
  Verify that your IdP includes the claim by rolling out `-oidc-scopes=openid,email` with `-profile-assign-handles` **off** first, waiting 10 minutes for older login cookies to expire, and setting up [continuous `profiles` replication/WAL history](recovery.md#back-up-and-restore-the-forge-database) before turning `-profile-assign-handles` on:

```sh
margit-forge serve ... \
  -oidc-scopes=openid,email \
  -database-dsn-file=/run/secrets/forge-serve-db \
  -profile-assign-handles \
  -profile-handle-claim=email \
  -profile-handle-format=local-part \
  -profile-reserved-handles=root,support
```

## Pull request API

Setting `-reviewer-secret-file` (matching storage's [active-accounts secret](authentication.md#active-accounts-secret-for-margit-forge)) on `margit-forge serve` enables the Pull Request API under `/-/forge/v1/` and read-only pull request pages in the web UI.

Prerequisites:

- Canonical accounts enabled on every `margit-store` pod, with the matching `-reviewer-secret-file`.
- PostgreSQL migrated to schema version 16.
- Column-level grants for `forge_serve` applied as the table owner (`migrator`), alongside the `profiles` grant above:

  ```sql
  BEGIN;
  REVOKE SELECT, INSERT ON margit_collaboration.pull_requests FROM forge_serve;
  GRANT
    SELECT (repository_id, id, opener_account_id, opener_subject, title, state, current_version_id, created_at,
      description, description_revision, description_edited_at),
    INSERT (repository_id, id, opener_account_id, opener_subject, title, description, current_version_id),
    UPDATE (state, current_version_id, closer_account_id, closer_subject,
      description, description_revision, description_edited_at)
    ON margit_collaboration.pull_requests TO forge_serve;
  REVOKE INSERT ON margit_collaboration.pull_request_versions FROM forge_serve;
  GRANT
    SELECT,
    INSERT (repository_id, pull_request_id, id, author_account_id, author_subject,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
    ON margit_collaboration.pull_request_versions TO forge_serve;
  GRANT SELECT, INSERT ON margit_collaboration.pull_request_comments TO forge_serve;
  GRANT SELECT (repository_id, pull_request_id, version_id, expected_version_id, state)
    ON margit_collaboration.pull_request_registrations TO forge_serve;
  REVOKE SELECT ON margit_collaboration.idempotency_keys FROM forge_serve;
  GRANT
    SELECT (repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id,
      listing_expires_at, listing_subject, assignment_operation, assignment_account_id,
      registration_pull_request_id, registration_version_id, approval_operation_id),
    INSERT
    ON margit_collaboration.idempotency_keys TO forge_serve;
  GRANT
    SELECT (repository_id, account_id, acting_subject, expires_at),
    INSERT (repository_id, account_id, acting_subject, expires_at),
    UPDATE (acting_subject, expires_at),
    DELETE
    ON margit_collaboration.reviewer_listings TO forge_serve;
  GRANT
    SELECT (repository_id, pull_request_id, account_id),
    INSERT (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject),
    DELETE
    ON margit_collaboration.reviewer_assignments TO forge_serve;
  COMMIT;
  ```

- Verify that `forge_serve` holds no excess privileges (for example inherited via `PUBLIC` or another role) by running this audit query, which must return **zero rows**:

  ```sql
  WITH allowed (tab, privilege, cols) AS (VALUES
    ('schema_migrations', 'SELECT', '{*}'::text[]),
    ('profiles', 'SELECT', '{*}'),
    ('profiles', 'INSERT', '{*}'),
    ('pull_requests', 'SELECT',
      '{repository_id, id, opener_account_id, opener_subject, title, state, current_version_id, created_at,
        description, description_revision, description_edited_at}'),
    ('pull_requests', 'INSERT',
      '{repository_id, id, opener_account_id, opener_subject, title, description, current_version_id}'),
    ('pull_requests', 'UPDATE',
      '{state, current_version_id, closer_account_id, closer_subject,
        description, description_revision, description_edited_at}'),
    ('pull_request_versions', 'SELECT', '{*}'),
    ('pull_request_versions', 'INSERT',
      '{repository_id, pull_request_id, id, author_account_id, author_subject,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at}'),
    ('pull_request_comments', 'SELECT', '{*}'),
    ('pull_request_comments', 'INSERT', '{*}'),
    ('pull_request_registrations', 'SELECT', '{repository_id, pull_request_id, version_id, expected_version_id, state}'),
    ('idempotency_keys', 'SELECT',
      '{repository_id, account_id, idempotency_key, request_digest, pull_request_id, version_id, comment_id,
        listing_expires_at, listing_subject, assignment_operation, assignment_account_id,
        registration_pull_request_id, registration_version_id, approval_operation_id}'),
    ('idempotency_keys', 'INSERT', '{*}'),
    ('reviewer_listings', 'SELECT', '{repository_id, account_id, acting_subject, expires_at}'),
    ('reviewer_listings', 'INSERT', '{repository_id, account_id, acting_subject, expires_at}'),
    ('reviewer_listings', 'UPDATE', '{acting_subject, expires_at}'),
    ('reviewer_listings', 'DELETE', '{*}'),
    ('reviewer_assignments', 'SELECT', '{repository_id, pull_request_id, account_id}'),
    ('reviewer_assignments', 'INSERT',
      '{repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject}'),
    ('reviewer_assignments', 'DELETE', '{*}')
  ), tables AS (
    SELECT oid, relname, relowner FROM pg_class
    WHERE relnamespace = 'margit_collaboration'::regnamespace AND relkind = 'r'
  ), options (opt) AS (VALUES (''), (' WITH GRANT OPTION'))
  SELECT 'role ' || roleid::regrole AS object, 'MEMBER' AS privilege
  FROM pg_auth_members WHERE member = 'forge_serve'::regrole
  UNION ALL
  SELECT 'schema margit_collaboration', privilege
  FROM unnest('{CREATE, CREATE WITH GRANT OPTION, USAGE WITH GRANT OPTION}'::text[]) AS p (privilege)
  WHERE has_schema_privilege('forge_serve', 'margit_collaboration', privilege)
  UNION ALL
  SELECT 'table ' || t.relname, p.privilege_type || opt
  FROM tables t, aclexplode(acldefault('r', t.relowner)) AS p, options
  WHERE p.privilege_type NOT IN ('SELECT', 'INSERT', 'UPDATE', 'REFERENCES') -- checked for each column below
    AND has_table_privilege('forge_serve', t.oid, p.privilege_type || opt)
    AND NOT EXISTS (SELECT FROM allowed a WHERE opt = '' AND a.tab = t.relname AND a.privilege = p.privilege_type)
  UNION ALL
  SELECT 'column ' || t.relname || '.' || c.attname, p.privilege || opt
  FROM tables t
  JOIN pg_attribute c ON c.attrelid = t.oid AND c.attnum > 0 AND NOT c.attisdropped,
    unnest('{SELECT, INSERT, UPDATE, REFERENCES}'::text[]) AS p (privilege), options
  WHERE has_column_privilege('forge_serve', t.oid, c.attnum, p.privilege || opt)
    AND NOT EXISTS (SELECT FROM allowed a WHERE opt = '' AND a.tab = t.relname AND a.privilege = p.privilege
      AND (a.cols = '{*}' OR c.attname = ANY (a.cols)))
  ORDER BY object, privilege;
  ```

### Register pull requests in storage

For pull request versions to accept enforceable approvals in `margit-store`, `margit-forge` must register them using a forge client credential (`-forge-credential-file` on `margit-forge`, verified against `-forge-clients-file` on `margit-store`).

1. Generate a 32-byte base64url secret and compute the SHA-384 hex digest of its decoded bytes:

   ```sh
   umask 077
   secret_bytes() { { tr -d '\n' < forge-client-secret | tr -- '-_' '+/'; echo '='; } | openssl base64 -d -A; }
   openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > forge-client-secret &&
     test "$(secret_bytes | wc -c)" -eq 32 &&
     secret_bytes | openssl dgst -sha384 -r | cut -d ' ' -f 1
   printf 'forge:%s\n' "$(cat forge-client-secret)" > forge-credential
   ```

1. Configure `-forge-clients-file` on every `margit-store` pod listing the repository ULIDs that `forge` may act on, and roll out storage:

   ```json
   {
     "clients": [
       {
         "id": "forge",
         "secret_sha384": ["<96-char-sha384-hex>"],
         "repositories": ["01JF0000000000000000000001"]
       }
     ]
   }
   ```

1. Grant registration privileges to `forge_serve` as the table owner:

```sql
BEGIN;
GRANT INSERT (created_at) ON margit_collaboration.pull_requests TO forge_serve;
GRANT INSERT (org, repo), UPDATE (org, repo) ON margit_collaboration.pull_requests TO forge_serve;
GRANT
  SELECT,
  INSERT (repository_id, pull_request_id, version_id, author_account_id, author_subject,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker),
  UPDATE (state, unresolved_sends)
  ON margit_collaboration.pull_request_registrations TO forge_serve;
COMMIT;
```

Verify the role with the audit query above by splicing these rows into `allowed` right after `('schema_migrations', ...)`:

```sql
    ('pull_requests', 'INSERT', '{created_at}'),
    ('pull_requests', 'INSERT', '{org, repo}'),
    ('pull_requests', 'UPDATE', '{org, repo}'),
    ('pull_request_registrations', 'SELECT', '{*}'),
    ('pull_request_registrations', 'INSERT',
      '{repository_id, pull_request_id, version_id, author_account_id, author_subject,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker}'),
    ('pull_request_registrations', 'UPDATE', '{state, unresolved_sends}'),
```

Then mount `forge-credential` at `-forge-credential-file` on every `margit-forge` pod and roll it out.

To turn registration off later (after stopping automatic versions and taking back merge grants if present), remove `-forge-credential-file` from `margit-forge` and revoke the registration grants:

```sql
BEGIN;
REVOKE INSERT (created_at) ON margit_collaboration.pull_requests FROM forge_serve;
REVOKE INSERT (org, repo), UPDATE (org, repo) ON margit_collaboration.pull_requests FROM forge_serve;
REVOKE SELECT, INSERT, UPDATE ON margit_collaboration.pull_request_registrations FROM forge_serve;
GRANT SELECT (repository_id, pull_request_id, version_id, expected_version_id, state)
  ON margit_collaboration.pull_request_registrations TO forge_serve;
COMMIT;
```

### Automatic pull request versions

With `-automatic-versions`, `margit-forge` polls storage every 30 seconds for source-branch pushes on open registered pull requests and records new versions automatically:

1. Add `"automatic_versions": ["<repo-ulid>"]` to the client entry in `-forge-clients-file` on `margit-store` and restart storage.
1. Grant polling privileges to `forge_serve`:

```sql
BEGIN;
GRANT SELECT (org, repo) ON margit_collaboration.pull_requests TO forge_serve;
GRANT SELECT, INSERT, UPDATE (state, retry_wait_seconds, next_send_at)
  ON margit_collaboration.automatic_version_requests TO forge_serve;
GRANT INSERT (automatic_source_seq) ON margit_collaboration.pull_request_versions TO forge_serve;
GRANT SELECT (repository_id, pull_request_id, version_id, state)
  ON margit_collaboration.merge_operations TO forge_serve;
COMMIT;
```

Add these rows to `allowed` in the audit query (after `schema_migrations`) to verify:

```sql
    ('pull_requests', 'SELECT', '{org, repo}'),
    ('automatic_version_requests', 'SELECT', '{*}'),
    ('automatic_version_requests', 'INSERT', '{*}'),
    ('automatic_version_requests', 'UPDATE', '{state, retry_wait_seconds, next_send_at}'),
    ('pull_request_versions', 'INSERT', '{automatic_source_seq}'),
    ('merge_operations', 'SELECT', '{repository_id, pull_request_id, version_id, state}'),
```

Then enable `-automatic-versions` on `margit-forge`.
To disable polling later, remove `-automatic-versions` from `margit-forge`, remove `automatic_versions` from `margit-store`, and revoke the polling grants (omitting the final `REVOKE SELECT ... ON margit_collaboration.merge_operations` if merging or merge recovery remains enabled):

```sql
BEGIN;
REVOKE SELECT (org, repo) ON margit_collaboration.pull_requests FROM forge_serve;
REVOKE SELECT, INSERT, UPDATE ON margit_collaboration.automatic_version_requests FROM forge_serve;
REVOKE INSERT (automatic_source_seq) ON margit_collaboration.pull_request_versions FROM forge_serve;
REVOKE SELECT (repository_id, pull_request_id, version_id, state)
  ON margit_collaboration.merge_operations FROM forge_serve;
COMMIT;
```

### Merge recovery and API merges

Merging through the Forge API requires `-recover-merges` (which settles or cancels pending merge reservations in the background) and `-api-merges` on `margit-forge`, plus `margit-store` pods running `v0.1.0-rc.2` or newer.

To grant full merge privileges to a registering `forge_serve` role:

```sql
BEGIN;
GRANT
  SELECT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state),
  INSERT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline),
  UPDATE (state)
  ON margit_collaboration.merge_operations TO forge_serve;
GRANT SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys TO forge_serve;
COMMIT;
```

Add these rows after `schema_migrations` in the excess-privilege audit query:

```sql
    ('merge_operations', 'SELECT',
      '{repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state}'),
    ('merge_operations', 'INSERT',
      '{repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
        source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline}'),
    ('merge_operations', 'UPDATE', '{state}'),
    ('idempotency_keys', 'SELECT', '{merge_operation_id}'),
```

If a forge will run **only `-recover-merges`** without `-api-merges` or `-browser-merge`, grant only `SELECT` and `UPDATE (state)` on `merge_operations`:

```sql
BEGIN;
GRANT SELECT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state)
  ON margit_collaboration.merge_operations TO forge_serve;
GRANT UPDATE (state) ON margit_collaboration.merge_operations TO forge_serve;
COMMIT;
```

Verify that no required recovery column grant is missing (must return zero rows):

```sql
WITH required (tab, privilege, cols) AS (VALUES
  ('schema_migrations', 'SELECT', '{version, name, checksum}'::text[]),
  ('pull_requests', 'SELECT', '{repository_id, id, state, current_version_id}'),
  ('pull_requests', 'UPDATE', '{state}'),
  ('merge_operations', 'SELECT',
    '{repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
      source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state}'),
  ('merge_operations', 'UPDATE', '{state}')
)
SELECT 'schema margit_collaboration' AS missing, 'USAGE' AS privilege
WHERE NOT has_schema_privilege('forge_serve', 'margit_collaboration', 'USAGE')
UNION ALL
SELECT 'column ' || tab || '.' || col, privilege
FROM required, unnest(cols) AS col
WHERE NOT has_column_privilege('forge_serve', 'margit_collaboration.' || tab, col, privilege)
ORDER BY missing, privilege;
```

Enable `-recover-merges` across all forge pods first, and then add `-api-merges` for API merges.

For browser merges, follow the [browser rollout order](#browser-forms-approval-links-and-reviewers).
They work independently of `-api-merges`.

#### Taking back merge grants

Both `-api-merges` and `-browser-merge` reserve merges using the same grants.
Keep the grants while either flag is enabled.
Remove `-browser-merge` from the forge before removing it from storage.
Keep recovery, the forge client ID, its credential and repository access until all pending operations settle.

To take back all merge and recovery grants cleanly:

1. Remove both merge flags from every forge pod and wait for old pods to stop, then block new reservations while `-recover-merges` settles any in-flight merges:

   ```sql
   REVOKE INSERT ON margit_collaboration.merge_operations FROM forge_serve;
   ```

1. Wait until `SELECT count(*) FROM margit_collaboration.merge_operations WHERE state = 'pending'` reaches `0`, remove `-recover-merges` from every forge pod, and revoke the remaining merge privileges atomically once no pending row remains:

   ```sql
   BEGIN;
   LOCK TABLE margit_collaboration.merge_operations IN SHARE MODE;
   DO $$
   BEGIN
     IF EXISTS (SELECT FROM margit_collaboration.merge_operations WHERE state = 'pending') THEN
       RAISE EXCEPTION 'a merge is pending';
     END IF;
   END
   $$;
   REVOKE SELECT, INSERT, UPDATE ON margit_collaboration.merge_operations FROM forge_serve;
   -- Uncomment the next two lines if automatic versions remain enabled.
   -- GRANT SELECT (repository_id, pull_request_id, version_id, state)
   --   ON margit_collaboration.merge_operations TO forge_serve;
   REVOKE SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys FROM forge_serve;
   COMMIT;
   ```

To stop new merges while **keeping `-recover-merges` running**, remove both merge flags from every forge pod, wait for old pods to stop and run:

```sql
BEGIN;
REVOKE INSERT ON margit_collaboration.merge_operations FROM forge_serve;
REVOKE SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys FROM forge_serve;
COMMIT;
```

## Browser forms, approval links, and reviewers

Use this sequence for an isolated test.
Keep browser approvals and merges off in production until the [browser rollout requirements](https://github.com/KimNorgaard/margit/blob/main/docs/review-workflow.md#production-rollout) are met, including [verification of browser merge](https://github.com/KimNorgaard/margit/issues/1510) (B14).
For clone links alone, set `-clone-url` on the forge.

1. Upgrade every storage pod before the forge.
   Configure [browser sign-in](#browser-oidc-sign-in), accounts and the [pull request API](#pull-request-api), including the matching reviewer secret on every storage pod before enabling the API on the forge.
   The reviewer routes come with the API.
   Configure [registration](#register-pull-requests-in-storage) and [enable review](webhooks-and-checks.md#review-markers-and-enabling-review) for the test repository.
1. Route the forge's HTTPS hostname to `margit-forge`, including `/-/callback`, `/-/forge/v1/` and all paths under `/{org}/{repo}/pulls` and `/{org}/{repo}/reviewers`.
   On storage's separate HTTPS hostname, route `/-/review/` and `/-/auth/callback` to `margit-store` on `-listen`.
   Changing only the port cannot separate cookies.
   Preserve `Cookie`, `Origin` and `Sec-Fetch-Site`.
   Omit query strings on `/-/callback`, `/-/auth/callback`, `/-/review/approve` and `/-/review/merge` from access logs.
   Keep ticket URLs and `Location` response headers out of logs too.
1. Enable `-browser-pull-requests` on the forge for comments, replies, description edits, closing, reviewer listings and assignments.
   Opening and refreshing also require `-forge-credential-file`.
   Allow at least 120 seconds for ingress responses and pod termination when using those forms.
   Sign in again to get a session that can submit forms.
1. On every storage pod set `-review-forge-url` to the forge's `-public-url`.
   Once storage serves the approval page, set `-storage-public-url` on the forge to storage's `-public-url`.
   Keep `-storage-url` for the forge's own requests.
   Verify that a reviewer can follow **Approve** and confirm on storage before enabling merges.
1. Enable `-browser-merge` on every storage pod with `-review-forge-url` and `-forge-clients-file` in place.
   Apply the [merge grants](#merge-recovery-and-api-merges) and enable `-recover-merges` on every forge pod.
   Only then enable `-browser-merge` on the forge.
   Otherwise a reservation can block the pull request until recovery cancels it.

To stop browser merges, remove `-browser-merge` from all forge pods before disabling it on storage.
Keep `-recover-merges`, the forge client ID, its credential, repository access and recovery grants until pending operations settle.
If `-api-merges` stays on, keep all merge grants.
Only [take back merge grants](#taking-back-merge-grants) when both merge entry points are off.

### Reviewers

Writers opt in to be discoverable as reviewers per repository (`margit pr reviewer opt-in <org>/<repo>` or `/<org>/<repo>/reviewers`), valid for 30 days.
If a person loses write access to a repository and asks to have their reviewer listing or pull request assignments removed, an operator can remove them directly in PostgreSQL.

#### Remove a reviewer by hand

1. Look up the [repository ULID](recovery.md#find-the-repository-id) and the person's `account_id` in `margit_collaboration.profiles`, set `pull_request_ids` to `none` (listing only), space-separated pull request IDs, or `all`, and run this non-interactive `psql` block against your `forge` service as the table owner:

   ```sh
   repository_id=
   account_id=
   pull_request_ids=none
   psql -X -v ON_ERROR_STOP=1 -d service=forge \
     -v repository_id="${repository_id:?set it to the repository ID}" \
     -v account_id="${account_id:?set it to the account ID}" \
     -v pull_request_ids="${pull_request_ids:?set it to none, all or the IDs}" <<'SQL'
   \conninfo
   BEGIN ISOLATION LEVEL REPEATABLE READ;
   SET LOCAL synchronous_commit = on;
   SELECT repository_id, account_id, expires_at
   FROM margit_collaboration.reviewer_listings
   WHERE repository_id = :'repository_id' AND account_id = :'account_id';
   SELECT pull_request_id, account_id, created_at
   FROM margit_collaboration.reviewer_assignments
   WHERE repository_id = :'repository_id' AND account_id = :'account_id'
     AND (:'pull_request_ids' = 'all' OR pull_request_id = ANY (string_to_array(:'pull_request_ids', ' ')))
   ORDER BY pull_request_id;
   \prompt 'Type remove to delete these rows on this server: ' answer
   SELECT :'answer' = 'remove' AS confirmed \gset
   \if :confirmed
   DELETE FROM margit_collaboration.reviewer_listings
   WHERE repository_id = :'repository_id' AND account_id = :'account_id';
   DELETE FROM margit_collaboration.reviewer_assignments
   WHERE repository_id = :'repository_id' AND account_id = :'account_id'
     AND (:'pull_request_ids' = 'all' OR pull_request_id = ANY (string_to_array(:'pull_request_ids', ' ')));
   COMMIT;
   \else
   ROLLBACK;
   \echo 'Nothing was deleted.'
   \endif
   SQL
   ```

1. Verify `\conninfo` and the previewed rows before typing `remove`, then run the same block a second time (pressing Enter at the prompt) to confirm zero matching rows remain and no concurrent assignment landed while the prompt was open.
