# Identity, access, and change control

Every request to `margit-store` resolves to an authenticated principal before any authorization or repository lookup runs, and fails closed whenever a check cannot reach a decision.

## Principals, tokens, and visibility

Unauthenticated HTTP requests resolve to an anonymous principal, which may only read and list `public` repositories.
New repositories start as `private`, and unauthorized requests against private repositories receive the same response as missing ones so callers cannot probe which private repositories exist.

Authenticated HTTP callers present an HMAC-SHA-384 access token (`mgt_...`) issued by `margit-store`:

- **Service accounts** have subjects of the form `serviceaccount:<name>` and hold tokens valid for up to 366 days, scoped to explicit actions on an organization or single repository (for example, `acme/*:read`, `acme/deploy:write`, `acme/app:check`, or `acme/app:status`).
- **Human users** sign in through OpenID Connect (via the browser callback or the CLI's OIDC device flow) and receive 8-hour tokens.
  Their subjects include a 128-bit hash of the exact issuer URL (`oidc-<issuer-key>:<sub>`) so two identity providers can never collide on the same `sub` claim, and their scopes come from mapping OIDC group claims through `-oidc-scope-map`.
- **Token revocations** live in `auth/revocations` in the bucket, either by individual token ULID or by subject cutoff timestamp.
  Pods revalidate their revocation cache every 10 seconds and deny all token requests if `auth/revocations` cannot be read.

## Canonical storage accounts

An OIDC subject alone is not enough for code review or emergency offboarding: an identity provider might issue per-client `sub` values, or an administrator might need to suspend a person immediately across CLI tokens, browser sessions, and active pods.

When enabled with `-account-pin-file`, `margit-store` maintains a signed **account directory** at `auth/accounts` that permanently binds `(issuer, sub)` pairs to canonical ULID account IDs and tracks per-account suspension states:

- **Provisioning modes:** in `restricted` mode (the default), only accounts pre-bound by an operator (`margit-store account add`) may sign in; `automatic` mode binds new accounts on first sign-in; `disabled` mode blocks new bindings during recovery.
- **Anti-rollback archive:** rolling `auth/accounts` back to an older bucket version could silently lift a suspension or erase a binding, which would let a reviewer approve their own commits under a reassigned identity.
  Every generation of `auth/accounts` is therefore paired with an immutable record in a separate S3 recovery bucket protected by Object Lock in `COMPLIANCE` mode.
  Pods verify that the live directory's generation chain connects unbroken back to the operator's pinned epoch start before trusting any human credential.

## SSH login grants

With [SSH enabled](../how-to/authentication.md#enable-git-over-ssh), users sign in directly to storage to manage their keys.
The [callback](../spec/09-auth.md#743-sign-in-for-ssh-login-keys) checks fresh authentication, the account and registry epoch, and revocations.
It records the reduced Git scopes in a signed `SSHLoginIssued` event before final account confirmation.
The ten-minute cookie and any grant made with it share the same token ID for revocation.

The [storage page](../spec/09-auth.md#814-ssh-login-key-page) checks the active account and shows only its keys.
Adding a key requires proof of possession.
A second POST confirms the grant or revocation against the same cookie and key state.
Owners can revoke their keys even when the sign-in carries no Git scopes.

The [SSH grant check](../spec/09-auth.md#66-ssh-login-grants) takes a key after the SSH transport verifies the session signature.
It reads `auth/ssh-login-keys` at authentication and again before each command, so the next command sees a renewal or key revocation.
The same revocation and account checks as HTTP apply, but SSH always requires a grant for the key's active owner, even for public reads.
The grant expires eight hours after sign-in, even on an open connection.
An admitted command can finish.
Registering a commit signing key grants no SSH access.

## SSH commit and tag signatures

Users with active accounts can register their public SSH signing keys (`margit signer-key add`), proving key possession by signing the server's URL and their account ID with `ssh-keygen`.
`margit-store` stores registered keys in `auth/signer-keys` and verifies SSH signatures on commits and annotated tags independently of author name or email headers, which anyone can forge in Git.

In the Storage API and web UI, a signature by a registered key shows as **Verified** (alongside the owner's forge handle for signed-in viewers) or **Signed**, while unknown or malformed signatures show as **Unverified**.
A `verified` result can belong to a suspended account, so [branch protection](#required-ssh-signatures) checks trust separately.

## Push certificates

With both `-push-cert-seed-file` and `-push-cert-signatures`, storage can advertise `push-cert` to humans with a checked account when it can verify the signer registry.
[Smart HTTP](../spec/08-git-http.md#611-push-certificates) binds the nonce to the account and repository across pods, while SSH issues a random nonce for one command.
Storage checks the nonce and passes only ordinary update commands to Git, keeping the certificate and seed out of Git.

After admission, `push.Commit` matches the signed updates to the exact hook input, including deletes of absent refs.
It checks the signature and [live ownership](../spec/09-auth.md#93-push-certificates), sharing the four trust slots below.
A retry on a newer manifest checks ownership again.
Signing a push changes neither its permissions nor the signatures required on individual commits.

## Branch protection and change control

Each repository manifest can carry a **ref policy** (`PUT /-/api/v1/repos/<org>/<repo>/ref-policy`) with rules targeting exact branch names such as `refs/heads/main`.

A rule always forbids deletion and non-fast-forward force pushes on its branch.
A rule can combine three requirements.

- **`required_approvals`:** when set to `1` or higher, all direct `git push` updates to the branch are refused.
  The branch can advance only through a fast-forward merge in `margit-store` backed by at least that many valid, independent approvals.
- **`required_checks`:** lists `(reporter, context)` pairs.
  Direct pushes are refused, and a merge succeeds only when every required service account (authorized with the `check` scope) has recorded a `success` check result for the exact source commit OID.
- **`required_ssh_signers`** pins the signing keys trusted for new commits, independent of who pushes or merges.

Note that Gitea-compatible commit statuses (`-gitea-status`, reported with the `status` scope) are unsigned display records capped at 30 per commit.
They never satisfy `required_checks`.

### Required SSH signatures

A signer pin pairs a human account ID with an SSH key fingerprint for one branch ([ADR 0134](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0134-required-ssh-signatures.md)).
The [Storage API](../spec/13-storage-api.md#63-ref-policy) exposes these pins in `required_ssh_signers`.
A pinned policy needs an authenticated reader and carries `ssh_signers_version: 1`.
After rechecking access, PUT requires that version if either policy has pins, so an older client cannot drop an entire pinned rule.
[Release N](../how-to/webhooks-and-checks.md#required-ssh-signatures) permits renewal and removal.
On a write at the current revision, `wal` refuses any pair the branch did not already have.

[Spec 4, section 3.6](../spec/04-formats.md#36-ref-policy) defines the wire format and the policy hash encoding.
The hash includes each pin after the rule's checks, leaving the hash of a policy without pins unchanged.
`wal.RefPolicyHash` validates the stored rules before hashing, without consulting the current key registry.
Before decoding, manifest and WAL readers count at most 2,000 pins per policy, separately for the old and new policies in a WAL entry.
`manifest.CheckRefPolicy` checks up to 100 pins per rule and 100 distinct pins per policy, sorted by account ID then raw fingerprint.
One fingerprint can name only one account.
The 60 KiB JSON limit includes the pins with `SHA256:` and unpadded standard base64 fingerprints.

[`-required-ssh-algorithms`](../reference/server-configuration.md#required-ssh-signatures) sets the allowed signature formats for these checks at startup.
Without the flag, no format qualifies.
The flag leaves signature labels and SSH login unchanged.

- `policy.RefChecker` refuses creation of a pinned branch and checks all pinned fast-forwards together after the other branch rules.
- `push.CommitSignatures` verifies each commit newly reachable on each selected branch, including side histories and commits already on another branch.
  It limits the whole batch to 1,000 pairs of branch and commit and 8 MiB of `git cat-file` output.
- Pushes and merges share one `policy.SignerChecker` per pod.
  It checks the actual signature format and requires each signing key to be pinned and still registered to the listed active account.
  It reads `auth/signer-keys` afresh and requires its version to stay the same across a confirmed read of `auth/accounts`.
  Four slots bound concurrent trust reads.
  A key removal or suspension after the corresponding read can let that attempt finish.

Each attempt allows at most 10 seconds for signature verification and trust reads together, including waits and within the caller's deadline.
After a lost compare-and-swap, a push can keep its decision for a policy without pins if the policy revision is unchanged.
With pins, admission repeats the check within the remaining retry window because a key can be removed or an account suspended without changing the policy ([Spec 5, section 6.1](../spec/05-wal.md#61-retrying-on-the-newer-manifest)).

## How storage enforces independent review

When review storage is enabled on a repository, `margit-store` maintains a persistent content-addressed **review index** alongside the manifest and signs its root hash into every WAL entry:

1. **Introducer tracking:** every push by a human account records which account first introduced each new commit OID into the repository (capped at 1,000 new commits per push).
   Commits pushed by a service account have no human introducer, so branches containing them cannot satisfy independent human approval rules.
1. **Pull request registration:** when a user opens or refreshes a pull request in `margit-forge`, the forge registers the pull request ID, version ID, source and target refs, tip OIDs, and merge base in `margit-store`.
1. **Approval eligibility:** when a reviewer submits an approval for a registered version, `margit-store` verifies from its own review index and account directory that the reviewer is active, did not open the pull request, and did not introduce any commit between the merge base and source tip.
1. **Fast-forward merge:** when a merge runs, `margit-store` re-verifies on the exact manifest snapshot being replaced by CAS that neither branch has moved since the version was registered, that enough non-withdrawn approvals from active independent accounts exist, and that all `required_checks` are `success`.
1. **Restore safety (`review-markers-file`):** restoring a repository manifest from backup could rewind a withdrawn approval or an updated ref policy.
   Every repository with review uses an operator-managed marker (`initial-<ulid>`), and every restore requires replacing it with a fresh `restored-<ulid>` marker after stopping storage pods, which permanently fences off old review state so stale approvals can never be replayed.

## Cryptographic signing and audit logs

Every WAL entry, host audit event (`audit/<ulid>`), account directory generation, SSH signer-key list, SSH login registry, and key endorsement carries a hybrid post-quantum signature combining **ML-DSA-87** and **ECDSA P-384** ([Spec 7, Signatures](../spec/07-signatures.md)).
Readers verify both signatures against operator-configured `-trusted-key-ids` before decoding the protobuf payload.

Repository-level actions (pushes, visibility and default-branch edits, ref-policy updates, registrations, approvals, check reports, and merges) commit atomically as WAL entries, so a repository's audit trail can never diverge from the change itself.
Host-level actions (creating organizations, issuing or revoking tokens, publishing keys, and changing account state) write a signed event under `audit/` *before* performing the action, aborting if the audit write fails.

Signing proves authenticity against tampering, not completeness against a privileged bucket administrator who deletes objects directly in S3 or GCS.
Deployments that must prevent deletion of host audit records apply S3 Object Lock per object under `audit/`, as described in [Back up and restore](../how-to/recovery.md#versioning-and-object-lock).
