# Configure authentication and accounts

`margit-store` authenticates automation with scoped service-account tokens and human users with OpenID Connect (OIDC).
For deployments that need stable user identities across OIDC clients, account-wide suspension, or pull request reviews, `margit-store` also maintains a signed canonical account directory backed by an Object Lock archive bucket.

## Service-account tokens

Automation such as Flux and Tekton uses service-account tokens (`serviceaccount:<name>`), valid for up to 366 days (`8784h`).
Host administrators issue them over the Storage API with `margit admin token issue` (or in a pod with `margit-store token issue` for `host:admin` tokens):

```sh
margit admin token issue \
  --name flux-prod \
  --scope acme/cluster-config:read \
  --ttl 720h
```

Available repository scopes are `<org>/<repo>:read|write|admin|check|status` and `<org>/*:read|write|admin|check` (`status` applies only to a single named repository).
Revoke a token by its public ULID (`margit admin token revoke --id <token-id>`) or revoke all tokens issued up to now for a service account (`margit admin token revoke --subject serviceaccount:<name>`).
Every storage pod picks up revocations within 10 seconds plus one bucket `GET`.

## Human OIDC login and scope mapping

Configure `-oidc-issuer` on `margit-store serve` to let users sign in via the browser (`/-/auth/login`) and the CLI (`margit auth login`):

```sh
margit-store serve \
  -public-url=https://git.example.com \
  -oidc-issuer=https://id.example.com \
  -oidc-client-id=margit-browser \
  -oidc-client-secret-file=/run/secrets/oidc-client-secret \
  -oidc-cli-client-id=margit-cli \
  -oidc-scopes=openid,groups,offline_access \
  -oidc-groups-claim=groups \
  -oidc-scope-map=/etc/margit/scope-map.json \
  -token-issue-key-id=<token-key-id> \
  # ... store and key flags
```

At your identity provider:

1. Register a **confidential client** (`-oidc-client-id`) with redirect URI `https://git.example.com/-/auth/callback`.
1. Register a separate **public client** (`-oidc-cli-client-id`) with the OAuth 2.0 Device Authorization Grant enabled.
1. Include your IdP's refresh scope (commonly `offline_access` on Entra ID, Okta, Dex, and Keycloak; omitted on Google) in `-oidc-scopes` if you want `margit` CLI sessions to refresh automatically instead of prompting every 8 hours.

`-oidc-scope-map` maps IdP group names from the ID token's `-oidc-groups-claim` to margit scopes:

```json
{
  "platform-admins": ["host:admin", "acme/*:admin"],
  "app-developers": ["acme/*:write"],
  "auditors": ["acme/*:read"]
}
```

### Developer Git credentials

Once OIDC is running, developers authenticate from their workstation and register `margit` as their Git credential helper for that host:

```sh
margit auth login --host https://git.example.com
margit auth setup-git --host https://git.example.com
```

`margit auth login` stores tokens in `hosts.json` (mode `0600`) under the user's configuration directory, or in a native keychain helper when passed `--credential-store osxkeychain` (`docker-credential-<name>`).
Remove any secondary global or per-repository Git credential helpers for that host so older `git` versions (< 2.46) do not copy short-lived margit tokens to plaintext files.

## Canonical account directory

Enabling accounts (`-account-pin-file`) binds OIDC subjects to permanent ULID account IDs, applies [suspensions](#suspend-and-reactivate-an-account) to tokens, sessions and SSH grants within ten seconds, and is required for SSH login keys, SSH commit signing keys and pull requests.

Accounts require a **separate S3 archive bucket** (`-archive-bucket`) configured with bucket versioning and a **default S3 Object Lock retention in `COMPLIANCE` mode**, accessed using dedicated static AWS credentials (`-archive-credentials-file`) whose access key differs from the live bucket's.
Extend Object Lock retention dates on existing archive versions before they expire; pods refuse to confirm an epoch if even one historical archive record has an expired lock.

### Initialize a fresh account directory

Before enabling accounts on `serve`, verify that your OIDC issuer assigns the same `sub` claim to a person across browser, CLI, and forge clients, and decide your `-oidc-forge-client-id` up front (client IDs cannot be added later without a new epoch).

Run `margit-store account init` once and save `account.pin` outside both buckets even if the command reports an error:

```sh
margit-store account init \
  -store=s3 -bucket=live \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_IDS" \
  -oidc-issuer=https://id.example.org \
  -oidc-client-id=storage \
  -oidc-cli-client-id=cli \
  -oidc-forge-client-id=forge \
  -archive-bucket=account-backup \
  -archive-region=eu-north-1 \
  -archive-endpoint=https://backup.example.org \
  -archive-credentials-file=/run/secrets/archive \
  -confirm-fresh-install \
  -confirm-common-namespace \
  -confirm-complete-client-set \
  > account.pin
```

Immediately record the SHA-384 digest of generation `1` alongside `account.pin` outside both buckets; [account recovery](recovery.md#recover-the-account-directory) requires this independent evidence:

```sh
umask 077
dir=$(mktemp -d) &&
  aws s3 cp s3://live/auth/accounts "$dir/accounts" >&2 &&
  test -s "$dir/accounts" &&
  sum=$(openssl dgst -sha384 -r "$dir/accounts") &&
  digest=${sum%% *} &&
  test "${#digest}" -eq 96 &&
  rm -r "$dir" &&
  printf 'sha384=%s\n' "$digest"
```

If `account init` printed `account.pin` but failed before confirming the archive export, **never** rerun `account init` with a new pin.
Fence all writers, verify `aws s3api list-object-versions --bucket account-backup --prefix 'accounts/<directory_id>/<epoch>/'` against external evidence that no archive record was lost, and finish with `margit-store account confirm-init -pin-file=account.pin ...`.

### Pre-provision accounts (`account add`)

In the default `restricted` provisioning mode, users cannot sign in until an operator binds their exact IdP `sub`.

1. Stop or [close accounts](#close-accounts) on running pods so nothing else writes `auth/accounts`, and verify that the live `auth/accounts` SHA-384 and archive versions match your latest saved external evidence.
1. Write the user's raw IdP `sub` (taken from your IdP's directory, **never** `margit`'s `oidc-<hash>:<sub>` format) as a quoted JSON string in a mode-`0600` file:

   ```sh
   umask 077
   SUBJECT_FILE=$(mktemp) && vi "$SUBJECT_FILE"
   # File contents, for example: "248289761001"
   ```

1. Run `margit-store account add`:

   ```sh
   margit-store account add \
     -store=s3 -bucket=live \
     -pin-file=account.pin \
     -subject-file="${SUBJECT_FILE:?}" \
     -account-provisioning=restricted \
     -signing-key-dir=/run/secrets/signing \
     -trusted-key-ids="$TRUSTED_IDS" \
     -oidc-issuer=https://id.example.org \
     -oidc-client-id=storage \
     -oidc-cli-client-id=cli \
     -oidc-forge-client-id=forge \
     -archive-bucket=account-backup \
     -archive-region=eu-north-1 \
     -archive-endpoint=https://backup.example.org \
     -archive-credentials-file=/run/secrets/archive \
     -confirm-common-namespace \
     -confirm-verified-subject
   ```

1. Only if the exit code is `0`, save the printed `account_id`, `epoch`, `generation`, and `sha384` lines as your new external evidence and delete `$SUBJECT_FILE`.
   If `account add` fails after reading the directory, do not rerun it blindly; inspect both buckets against your prior evidence (and if `N+1` landed cleanly, verify it with `-account-provisioning=disabled`) before retrying.

### Enable, close, or change provisioning mode on pods

If the pin includes a forge client ID, configure [the shared session secret](deploy-forge.md#browser-oidc-sign-in) and pass both `-oidc-forge-client-id` and `-session-secret-file` on every storage pod from the first start with `-account-pin-file`.
Omitting the pinned client ID closes accounts even if the pod reports ready.

Do not enable accounts or switch `-account-provisioning` (`restricted`, `automatic`, `disabled`) with a rolling update while traffic flows, because old and new pods would enforce different rules:

1. Drain sign-ins and stop old pods (or close accounts on them as below).
1. Start new pods with `-account-pin-file=/etc/margit/account.pin`, `-account-provisioning=restricted` (or `automatic`), and the `-archive-*` flags, keeping client traffic off them until every pod logs `account directory confirmed` at your expected generation.
1. Route traffic to the new pods and terminate old pods.

### Close accounts

A pod whose `-oidc-client-id` (or issuer / other client IDs) intentionally disagrees with `-account-pin-file` starts in **closed-accounts mode**: it logs `account directory closed, nobody can sign in`, rejects all human tokens, sign-ins, and account changes with HTTP `500` (or `503` on session routes) without touching `auth/accounts` or the archive, while service-account tokens and anonymous public reads continue uninterrupted.

Use closed-accounts mode (passing `-oidc-client-id=closed` and `-account-provisioning=disabled` while keeping `-account-pin-file` and `-archive-*`) whenever you need to fence human access and directory writes before running `account add`, changing provisioning modes, investigating an unknown suspension outcome, or running [account recovery](recovery.md#recover-the-account-directory).

If you ever roll back to a deployment without `-account-pin-file`, first turn off forge sign-in, close accounts, disable suspended users at the IdP, carry forward subject revocations (`margit-store token revoke -subject ...`), restrict IdP clients if using `restricted` mode, deploy the unpinned pods, and keep human traffic fenced until 8 hours and 2 minutes after the last open pod exited so all prior tokens, sessions, and 10-minute ID tokens expire.

## Identify a human subject

Administrative commands that revoke tokens or suspend accounts take margit's issuer-qualified subject string: `oidc-<issuer key>:<sub>`, where `<issuer key>` is the first 16 bytes (32 lowercase hex characters) of `SHA-256(issuer)`.

Obtain the user's exact `sub` from your IdP administrator (never from unverified `margit auth status` output), save it as a single JSON string in `sub.json` (for example, `"alice"`), set `ISSUER` to storage's exact `-oidc-issuer` string (including any trailing slash), and compute `SUBJECT`:

```sh
SUBJECT=$(python3 -I -X utf8 -c '
import hashlib, json, sys

issuer = sys.argv[1]
sub = json.loads(sys.stdin.buffer.read().decode())
if not issuer or not isinstance(sub, str) or not sub:
    sys.exit("missing issuer or invalid sub")
if any(ord(c) < 32 or 127 <= ord(c) <= 159 for c in sub):
    sys.exit("use the Storage API for a sub with control characters")
key = hashlib.sha256(issuer.encode()).hexdigest()[:32]
sys.stdout.buffer.write(("oidc-" + key + ":" + sub).encode())
' "$ISSUER" < sub.json)
```

If the `sub` contains control characters, the script exits rather than risking shell truncation; construct the JSON request directly against the Storage API instead.

## Suspend and reactivate an account

With accounts enabled on all pods, suspending an account blocks all of that person's CLI tokens, browser sessions, SSH grants and future sign-ins across every pod within 10 seconds:

```sh
margit admin account suspend --subject "$SUBJECT"
```

Save the `event ID` printed on stdout and record new external evidence of `auth/accounts`.
Because account suspension covers human credentials only, also audit `GET /-/api/v1/audit` for `token_issued` events and revoke any service-account tokens the person created or knew.

To lift a suspension (another `host:admin` must run this, as administrators cannot reactivate themselves):

```sh
margit admin account reactivate --subject "$SUBJECT" --event-id "$EVENT_ID"
```

Both commands send a single request without automatic retries.
If either command exits `1`, inspect stderr before retrying:

| Message on stderr | Meaning and action |
|---|---|
| `the outcome is unknown` (including when `the server could not establish the outcome, so check the account's current state and event ID` is wrapped or converted to `500` by a proxy) | The change may have landed or still be in flight. **Do not retry.** Close accounts on all pods, verify `auth/accounts` and the archive against external evidence, and inspect `GET /-/api/v1/audit` with a service-account `host:admin` token to settle whether your intent committed before reopening accounts. |
| `request succeeded` | Storage confirmed the change, and only local stdout writing failed. Record the account state and event ID from stderr; do not retry. |
| `the change doesn't apply or was superseded, and account holds the confirmed current state` | HTTP `409`: inspect the returned `suspended` boolean and `event_id` to see whether your change already landed or was overtaken by another administrator. |
| `too many account changes on this server, try again later` | HTTP `429`: all 2 per-pod account-admin slots stayed busy for 30 seconds; nothing changed. Wait 10 seconds (`Retry-After`) and retry. |
| `accounts are not enabled on this server` | Pods are running without `-account-pin-file`; use [End access without accounts](#end-access-without-accounts) below. |

### End access without accounts

If accounts are not enabled (or while the account directory is unreachable during an emergency), disable the user at the IdP first, gather the user's `sub` across every OIDC client (`-oidc-client-id`, `-oidc-cli-client-id`, `-oidc-forge-client-id`) used in the last 9 hours, compute `SUBJECT` for each, and run `margit admin token revoke --subject "$SUBJECT"` using a **service-account** `host:admin` token (or `margit-store token revoke` in a pod).
To cut off any in-flight sign-in or clock-skewed token immediately, temporarily fence OIDC sign-ins and `POST /-/api/v1/tokens`, verify from `GET /-/api/v1/audit` that the ID in every `token_issued`, `session_grant`, `review_grant` and `ssh_login_issued` event for the user predates your revocation cutoff (revoking stragglers by `--id`), and revoke any service-account tokens the user knew.

## Active-accounts secret for `margit-forge`

`margit-forge`'s Pull Request API calls `POST /-/api/v1/repos/<org>/<repo>/active-accounts` and `POST /-/sessions/active-accounts` on `margit-store` to verify write access and filter out suspended reviewers.
Generate a dedicated 32-byte base64url secret (distinct from OIDC, session, login, CSRF, and forge-client secrets) and pass `-reviewer-secret-file` to both `margit-store serve` and `margit-forge serve`:

```sh
umask 077
openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > reviewer-secret
```

Rotate it without downtime using `-previous-reviewer-secret-file` on `margit-store` during the transition rollout.

## SSH commit signing keys

With accounts enabled on all pods, initialize the SSH signer-key registry once in a pod:

```sh
margit-store signer-keys init \
  -store=s3 -bucket=margit-prod \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_IDS" \
  -pin-file=/etc/margit/account.pin \
  -confirm-fresh-install
```

Include `auth/signer-keys` in your backups and record its `sha256sum` externally after each backup ([Restore SSH signer keys](recovery.md#restore-ssh-signer-keys)).
Developers with write access to at least one repository can then register and manage up to 50 active SSH signing keys (OpenSSH 8.1+):

```sh
margit signer-key add ~/.ssh/id_ed25519
margit signer-key list
margit signer-key remove SHA256:<fingerprint>
```

When revoking a leaked user token, check `GET /-/api/v1/audit` for `signer_key_added` events under that account ID and remove any attacker-added keys as a human `host:admin`.
For [protected branches](webhooks-and-checks.md#required-ssh-signatures), check the pins too.
Removing a registration leaves the pins in place.

## Sign a push

After the operator [enables signed pushes](deploy-storage.md#enable-signed-pushes), use a key [registered for signing](#ssh-commit-signing-keys) to the same account you use for HTTPS or SSH.
Registering an SSH login key alone does not qualify it for signing.
Use `--signed` to require a signature for this push.

```sh
git -c gpg.format=ssh -c user.signingkey="$HOME/.ssh/id_ed25519" push --signed origin main
```

`push.gpgSign=if-asked` signs only when storage advertises support.
Git can push unsigned if that advertisement is missing.
Use `git push --no-signed` to choose an unsigned push explicitly.
Storage records the authenticated account, key fingerprint and signature format in the WAL.
It discards the certificate, which can include a private URL, so the signature cannot be checked again from the WAL.

- **No support advertised.** Check that you authenticated as a human with an active account and that storage can verify `auth/signer-keys`.
- **`margit: push certificate refused`.** Check `margit signer-key list`, the [allowed signature formats](../reference/server-configuration.md#push-certificates) and registry availability.
- **HTTP 400.** Retry with a fresh challenge and check pod clocks and seed consistency.
  The [five-minute window](../spec/08-git-http.md#611-push-certificates) includes pre-push hooks, signing, buffered pack preparation and waiting for a push slot.
  SSH uses a fresh challenge per command and retains its five-minute input idle limit.

## SSH login registry

The optional SSH login registry is separate from SSH commit signing keys.
Preparing it does not enable key enrollment or an SSH listener.

Run this once in a storage pod that logged `account directory confirmed` at the [expected generation](#enable-close-or-change-provisioning-mode-on-pods).
Use the pod's live store, endpoint and bucket, and pass the unchanged file it loaded with `-account-pin-file` as `-pin-file`.
Stop if you cannot verify the match.
Initialization does not check `auth/accounts`.
A valid pin from another deployment can leave the registry unusable.
Use `-confirm-fresh-install` only if you know this deployment has never had a login registry.

```sh
margit-store ssh-login-keys init \
  -store=s3 -bucket=margit-prod \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_IDS" \
  -pin-file=/etc/margit/account.pin \
  -confirm-fresh-install
```

The command creates an empty `auth/ssh-login-keys` bound to the directory ID in the pin and refuses to replace an existing object.
If the outcome is unknown, check the bucket and independent records before proceeding.
An audit event records an attempt only.
Never use `init` to replace a lost registry.
Follow [offline restore](recovery.md#restore-the-ssh-login-registry) instead.
[Back it up](recovery.md#back-up-the-bucket) and [re-sign it when rotating storage keys](keys-and-secrets.md#rotate-signing-keys-without-downtime).

### Enable Git over SSH

Configure [OIDC](#human-oidc-login-and-scope-mapping) and [accounts](#canonical-account-directory) first.
The identity provider must honor `max_age=0` and return `auth_time` in the ID token.
Initialize the registry above, mount the [shared host key](keys-and-secrets.md#ssh-host-key) and [size the cache volume](deploy-storage.md#local-cache-volume-and-sizing).
Add all four [SSH flags](../reference/server-configuration.md#git-over-ssh) to `margit-store serve` on every pod.

```text
-ssh-login-forge-url=https://forge.example.com
-ssh-listen=:2222
-ssh-host-key=/run/secrets/ssh/host_ed25519
-ssh-user-signatures=ssh-ed25519,rsa-sha2-256,rsa-sha2-512,ssh-mldsa44-ed25519
```

Without a forge use `-ssh-login-forge-url=none`.
With a forge use its public HTTPS origin on a different hostname from storage, even if the ports differ.
Once storage serves the page, you can [add a forge link](deploy-forge.md#browser-oidc-sign-in).
Neither server needs browser approvals enabled.

Look for `serving SSH` on each pod.
Storage retries a transient startup registry failure after one minute without delaying HTTP readiness.
Until the first verified epoch, SSH closes connections and the pages return 503.
If a pod detects an invalid or missing registry, a changed epoch or a rollback, SSH stays disabled on that pod until restart after repair.
A fresh pod can miss a rollback, so follow [offline restore](recovery.md#restore-the-ssh-login-registry) before restarting SSH.

### Register and use a login key

Open `https://git.example.com/-/ssh/login` on storage or open **Account settings → SSH keys** on the forge and follow the link to storage.
Check the storage origin, subject and account ID after signing in.
You have ten minutes to confirm a change.
Under **Add a key**, run the command shown on the page with your private key path.
For example, set `ACCOUNT_ID` to the displayed storage account ID and run this locally.

```sh
printf '%s\n' 'margit-ssh-login-v1' 'https://git.example.com' "$ACCOUNT_ID" |
  ssh-keygen -Y sign -f ~/.ssh/id_ed25519 -n margit-ssh-login
ssh-keygen -lf ~/.ssh/id_ed25519.pub
```

Paste the public key from `~/.ssh/id_ed25519.pub` and the signature including its BEGIN and END lines.
Never paste the private key.
Choose **Review key**, check the fingerprint, scopes and expiry, then **Confirm new key**.
If the page cannot confirm the write, check the list before trying again.

Get the SSH host public key and fingerprint from the operator over a trusted channel.
Compare `ssh-keygen -lf host_ed25519.pub` with that fingerprint and stop on a mismatch.
For an SSH service at `git.example.com:2222`, pin the verified key and clone as `git`.

```sh
printf '[git.example.com]:2222 %s\n' "$(cat host_ed25519.pub)" >> ~/.ssh/known_hosts
GIT_SSH_COMMAND='ssh -o StrictHostKeyChecking=yes -o IdentitiesOnly=yes -i ~/.ssh/id_ed25519' \
  git clone ssh://git@git.example.com:2222/acme/widgets.git
```

Each grant lasts eight hours from the earlier of IdP authentication and callback.
It keeps repository read and write scopes, including wildcards, reduces repository admin to write and drops other permissions.
Group changes can take eight hours to take effect.
Even public reads require a grant over SSH.
The page allows only listing and revocation if no Git scopes remain, the encoded scopes exceed 2 KiB or the cookie would exceed 4 KiB.

Choose **Sign in again**, then **Renew** and confirm the new grant without uploading the key again.
To retire a key, check its fingerprint, choose **Revoke** and confirm.
Revocation permanently bars that fingerprint, including on the next command on an open connection.
A command already admitted can finish.

Each account can have five active keys and 50 total.
The registry allows 512 active keys and 8,192 total, including revoked keys.
Expiry ends the grant but keeps the key active.
At capacity, additions stop and renewals and revocations remain available.
The [audit log](../spec/11-audit-log.md#6-recorded-host-actions) records `ssh_login_issued` at sign-in and `ssh_login_keys_changed` before each attempted registry write.
Operators can revoke the grant by token ID or [revoke the key](#revoke-an-ssh-login-key) by fingerprint.

### Tested SSH clients

Git 2.98.0 and OpenSSH 10.6p1 passed clone, fetch and pull with protocol v2, plus push and `git fsck --strict`.
The trial covered Ed25519, 3,072-bit RSA (`rsa-sha2-256`), 4,096-bit RSA (`rsa-sha2-512`) and `ssh-mldsa44-ed25519`.
Two local storage instances used separate caches and one VersityGW bucket on darwin/arm64 with Go 1.27.5 and `x/crypto` v0.62.0.
The trial enrolled all four keys through the storage page with a local OIDC provider and OpenSSH proofs.
The pods alternated between starting sign-in, handling the callback, preparing the addition and confirming it.
The page refused a changed fingerprint at confirmation.
The client refused an unpinned host, and SSH and HTTP refused the same protected branch update.
Owner revocation through the page blocked new connections to both pods.
Operator revocation blocked the next command on an open connection and a fresh connection to the other pod.
The SSH library lacks `ssh-mldsa87-p384` ([#45](https://github.com/KimNorgaard/margit/issues/45)).

### Revoke an SSH login key

These commands are for storage operators with the live bucket, signing keys and account directory pin used above.
Both `revoke` and `exempt` re-sign the entire registry when they change a key.
If the holder of a compromised signing key could write to the bucket, do not run either command against that registry.
Keep SSH off and follow the [signing key compromise procedure](keys-and-secrets.md#revoke-a-compromised-signing-key).

Verify the owner's login key fingerprint first.
Use the complete `SHA256:` fingerprint printed by `ssh-keygen -lf` on the public key.

```sh
margit-store ssh-login-keys revoke \
  -store=s3 -bucket=margit-prod \
  -signing-key-dir=/run/secrets/signing \
  -trusted-key-ids="$TRUSTED_IDS" \
  -pin-file=/etc/margit/account.pin \
  "$FINGERPRINT"
```

Revocation works even for a suspended owner.
It clears the grant, frees an active slot and permanently bars the fingerprint from SSH login.
It leaves any commit signing registration unchanged.
The tombstone counts toward the owner's 50 keys and the registry's 8,192 keys.
To exclude it from the owner's limit only, replace `revoke` with `exempt` in the same command.
An exemption never reactivates a key.

If the command reports an unknown outcome, do not assume the change took effect.
A concurrent renewal can win and leave the key active.
Check the fingerprint and confirm that the change still applies before running the same command again.
A new revocation can revoke the renewed grant.
Both commands succeed without writing if the requested state is already in effect.
