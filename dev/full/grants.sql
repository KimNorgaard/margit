-- The grants of the forge's role in docs/deployment.md, for profiles, the pull
-- request API, registration and merges. The role is new, so no REVOKE is needed.
BEGIN;

GRANT USAGE ON SCHEMA margit_collaboration TO forge_serve;
GRANT SELECT ON margit_collaboration.schema_migrations TO forge_serve;
GRANT SELECT, INSERT ON margit_collaboration.profiles TO forge_serve;

GRANT
  SELECT (repository_id, id, opener_account_id, opener_subject, title, state, current_version_id, created_at,
    description, description_revision, description_edited_at),
  INSERT (repository_id, id, opener_account_id, opener_subject, title, description, current_version_id),
  UPDATE (state, current_version_id, closer_account_id, closer_subject,
    description, description_revision, description_edited_at)
  ON margit_collaboration.pull_requests TO forge_serve;
GRANT
  SELECT,
  INSERT (repository_id, pull_request_id, id, author_account_id, author_subject,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
  ON margit_collaboration.pull_request_versions TO forge_serve;
GRANT SELECT, INSERT ON margit_collaboration.pull_request_comments TO forge_serve;
GRANT SELECT (repository_id, pull_request_id, version_id, expected_version_id, state)
  ON margit_collaboration.pull_request_registrations TO forge_serve;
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

GRANT INSERT (created_at) ON margit_collaboration.pull_requests TO forge_serve;
GRANT INSERT (org, repo), UPDATE (org, repo) ON margit_collaboration.pull_requests TO forge_serve;
GRANT
  SELECT,
  INSERT (repository_id, pull_request_id, version_id, author_account_id, author_subject,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker),
  UPDATE (state, unresolved_sends)
  ON margit_collaboration.pull_request_registrations TO forge_serve;

GRANT
  SELECT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline, state),
  INSERT (repository_id, operation_id, org, repo, request_digest, marker, forge_client_id, pull_request_id, version_id,
    source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline),
  UPDATE (state)
  ON margit_collaboration.merge_operations TO forge_serve;
GRANT SELECT (merge_operation_id) ON margit_collaboration.idempotency_keys TO forge_serve;

COMMIT;
