# Server flags and config files

`margit-store` and `margit-forge` use Go's standard `flag` package and reject unknown flags.
Use `-flag value` or `-flag=value` for values and `-flag` or `-flag=false` for booleans.
Empty values depend on the flag.
For example, the forge treats `-clone-url=` as omitted.
See [server defaults and rollout requirements](server-defaults.md) for minimum configurations, deployment choices and upgrade constraints.

## Check forge settings before rollout

Mount the same files at the same paths and run the checks as the service user, from the same directory as `serve`.
Use the [forge example](#margit-forge-serve) below as `forge.json`.

```sh
margit-forge config check --config forge.json
margit-forge config show --config forge.json --listen=127.0.0.1:8091
```

Both commands exit 0 on static success, 1 for a local I/O error and 2 for invalid settings or arguments.
Read the warnings and the list of skipped checks.
For example, the forge can validate a mounted DSN without establishing that PostgreSQL is reachable, migrations are current or the database role has merge grants.

`config show` performs the same checks and writes one JSON object with `settings` and `skipped`.
Each setting has a `source` (`default`, `file` or `command line`), a `default` and an `effective` value.
Only selected booleans and integers are visible.
Both values are `"[redacted]"` for everything else, including URLs and paths.
The source is still visible.

Do not copy the output back into a configuration file.
For example, `trace-percent` resolves to 1 even when tracing is off.
Explicitly setting it to 1 requires a collector.

## `margit-store` commands

### `margit-store serve`

#### Core listener, object store, cache, and Git limits

| Flag | Default | Required / constraints |
|---|---|---|
| `-listen` | `:8080` | HTTP address for Smart HTTP, Storage API, OIDC, sessions, review and SSH login pages |
| `-admin-listen` | `:8081` | Unauthenticated HTTP address for `/livez`, `/readyz`, and `/metrics` |
| `-store` | `""` | **Required.** `s3` or `gcs` |
| `-bucket` | `""` | **Required.** Bucket name |
| `-s3-endpoint` | `""` ([SDK configuration](#storage-credentials)) | S3-compatible endpoint URL; refused when `-store=gcs` |
| `-s3-path-style` | `false` | Use path-style S3 URLs; refused when `-store=gcs` |
| `-signing-key-dir` | `""` | **Required.** Directory holding `ml-dsa-87.pem` and `ecdsa-p384.pem` |
| `-trusted-key-ids` | `""` | **Required.** Comma-separated 96-char hex SHA-384 key IDs (must include pod's own keys) |
| `-revoked-key-ids` | `""` | Comma-separated 96-char hex SHA-384 key IDs (disjoint from `-trusted-key-ids`) |
| `-token-key-dir` | `""` | **Required.** Directory holding 32–128 byte HMAC key files |
| `-token-issue-key-id` | `""` | Key ID in `-token-key-dir` used to sign human and API-issued tokens (required with `-oidc-issuer`) |
| `-cache-dir` | `/var/lib/margit/repos` | Dedicated local directory allowing `exec`. Startup removes `<ULID>.git` entries and recreates `.run`. |
| `-cache-max-bytes` | `0` | LRU eviction threshold in bytes (`0` disables eviction) |
| `-git-max-cpu` | `1h` | `RLIMIT_CPU` per `git` process (`>= 1s`) |
| `-git-max-memory` | `4294967296` | `RLIMIT_DATA` bytes per `git` process (`>= 1`) |
| `-max-pushes` | `4` | Concurrent pushes per pod (`>= 1`) |
| `-max-reads` | `16` | Concurrent `git` read processes per pod (`>= 1`) |
| `-sweep-workers` | `16` | Concurrent repositories per maintenance/webhook sweep and concurrent deliveries per webhook (`>= 1`) |
| `-max-compactions` | `2` | Concurrent compactions on the `maintenance/lease` holder (`>= 1`) |
| `-push-cert-seed-file` | None | File holding the [shared push certificate seed](../how-to/keys-and-secrets.md#push-certificate-seed), exactly 48 raw bytes |
| `-push-cert-signatures` | None | Comma-separated [signature formats for signed pushes](#push-certificates) |
| `-required-ssh-algorithms` | None | Comma-separated [signature formats for branch rules](#required-ssh-signatures) |
| `-gitea-status` | `false` | Enable `/api/v1/version` and Gitea commit status endpoints under `/api/v1/repos/` |

#### Public URL, OIDC, sessions, accounts, webhooks, reviews, and tracing

| Flag | Default | Required / constraints |
|---|---|---|
| `-public-url` | `""` | `https://host[:port]` (no path/query/fragment). **Required** with `-oidc-issuer` or `-webhooks`; refused otherwise |
| `-oidc-issuer` | `""` | `https://` issuer URL. Enables human login; requires `-public-url`, `-oidc-client-id`, `-oidc-client-secret-file`, `-oidc-cli-client-id`, `-oidc-scope-map`, and `-token-issue-key-id` |
| `-oidc-client-id` | `""` | Confidential OIDC client ID for browser login (distinct from CLI and forge IDs) |
| `-oidc-client-secret-file` | `""` | File containing the browser OIDC client secret |
| `-oidc-cli-client-id` | `""` | Public OIDC client ID for CLI device flow |
| `-oidc-scopes` | `openid` | Comma-separated scopes (must include `openid`, no duplicates) |
| `-oidc-groups-claim` | `groups` | ID token claim carrying group names (cannot be a standard OIDC registered claim) |
| `-oidc-algorithms` | `RS256,RS384,RS512,PS256,PS384,PS512,ES384,ES512` | Allowed ID token JWS algorithms (`ES256` and `EdDSA` may be added) |
| `-oidc-scope-map` | `""` | Path to [OIDC scope map JSON](#oidc-scope-map) |
| `-oidc-forge-client-id` | `""` | Enables `/-/sessions` for `margit-forge`; requires `-oidc-issuer` and `-session-secret-file` |
| `-session-secret-file` | `""` | 32-byte unpadded base64url secret shared with `margit-forge` |
| `-previous-session-secret-file` | `""` | Second accepted session secret during rotation |
| `-account-pin-file` | `""` | Pin file from `account init` or `account recover`; requires `-oidc-issuer`, `-archive-bucket`, `-archive-region`, and `-archive-credentials-file`. Mismatched OIDC flags start the pod with **closed accounts** |
| `-account-provisioning` | `restricted` | `restricted`, `automatic`, or `disabled` (requires `-account-pin-file`) |
| `-archive-bucket` | `""` | Separate S3 bucket with default Object Lock (`COMPLIANCE` mode) for account history |
| `-archive-region` | `""` | AWS/S3 region for `-archive-bucket` |
| `-archive-endpoint` | `""` (AWS) | Optional `https://host[:port]` origin for a private S3 archive store |
| `-archive-credentials-file` | `""` | AWS shared credentials file (`[default]` static keys, distinct from live bucket access key) |
| `-reviewer-secret-file` | `""` | 32-byte unpadded base64url secret for active-accounts routes (requires `-account-pin-file`; distinct from session and OIDC secrets) |
| `-previous-reviewer-secret-file` | `""` | Second accepted reviewer secret during rotation |
| `-webhooks` | `""` | Path to [webhooks JSON](#webhooks) (requires `-public-url`) |
| `-review-markers-file` | `""` | Path to [review markers JSON](#review-markers) (`<= 1 MiB`) |
| `-forge-clients-file` | `""` | Path to [forge clients JSON](#forge-clients) (`<= 1 MiB`) |
| `-review-forge-url` | `""` | Forge public `https://host[:port]` (enables `/-/review/`; requires `-oidc-issuer`, `-account-pin-file`, and a different hostname than `-public-url`) |
| `-browser-merge` | `false` | Enables browser merge ticket issuance, sign-in, and confirmation on `/-/review/merge` (requires `-review-forge-url` and `-forge-clients-file`) |
| `-trace-collector` | `""` | `https://host[:port]` OTLP collector origin (setting **any** `-trace-*` flag requires `-trace-collector`, `-trace-ca-file`, `-trace-cert-file`, and `-trace-key-file`) |
| `-trace-ca-file`, `-trace-cert-file`, `-trace-key-file` | `""` | PEM files for mutual-TLS OTLP trace export |
| `-trace-percent` | `1` | Trace sampling percentage (`1` to `100`) |

#### Git over SSH

[SSH login and Git sessions](../how-to/authentication.md#enable-git-over-ssh) are off by default.
Set all four flags together with OIDC and accounts.
Storage refuses `none` with `-oidc-forge-client-id`, `-review-forge-url`, `-forge-clients-file` or `-reviewer-secret-file`.

| Flag | Value |
|---|---|
| `-ssh-login-forge-url` | Forge public `https://host[:port]` on a different hostname from storage, or `none` without a forge |
| `-ssh-listen` | TCP listen address, for example `:2222` |
| `-ssh-host-key` | One unencrypted [Ed25519 OpenSSH private key](../how-to/keys-and-secrets.md#ssh-host-key) in a file of at most 16 KiB, shared across pods |
| `-ssh-user-signatures` | Specify once with a nonempty comma-separated list of distinct user signature formats |

Choose `ssh-ed25519`, `rsa-sha2-256`, `rsa-sha2-512` or `ssh-mldsa44-ed25519`.
RSA requires a 3,072- or 4,096-bit key.
Either RSA format permits both SHA-2 proofs at registration, but the session must use a listed format.
To require a composite signature, list only `ssh-mldsa44-ed25519`.
Storage rejects unsupported formats including `ssh-rsa` (SHA-1) and `ssh-mldsa87-p384`.
This list is independent of `-required-ssh-algorithms`.

#### Push certificates

Omit both flags to leave signed pushes off, or set both once for Smart HTTP and Git over SSH.
`-push-cert-signatures` takes the same [format names](#required-ssh-signatures) as `-required-ssh-algorithms`, without spaces, duplicates or empty entries.
The lists for push certificates, commits and SSH login are independent.
A signed push still has to satisfy all branch rules.
Follow the [upgrade order](../how-to/deploy-storage.md#enable-signed-pushes) before setting either flag.

#### Required SSH signatures

`-required-ssh-algorithms` configures the [branch signature checker](../concepts/identity-and-policy.md#required-ssh-signatures).
It applies only to branches with [SSH signer pins](../how-to/webhooks-and-checks.md#required-ssh-signatures) and does not change SSH login or signature labels.
Without an allowed format, no push or merge can advance a pinned branch.

Omit the flag to allow no formats, or supply it once with a comma-separated list such as `-required-ssh-algorithms=ssh-ed25519,rsa-sha2-512`.
Use exact names without spaces, duplicates or empty entries.

- `ssh-ed25519` and `ssh-mldsa44-ed25519` are separate formats.
- `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384` and `ecdsa-sha2-nistp521` select individual curves.
- `rsa-sha2-256` and `rsa-sha2-512` select individual signature formats for `ssh-rsa` keys.
- `sk-ssh-ed25519@openssh.com` and `sk-ecdsa-sha2-nistp256@openssh.com` require a hardware key with touch.

Keep a record of each change in your deployment configuration history.
Use `Recreate` to replace all storage pods with identical settings so two pods cannot apply different lists during a rollout.

### Operator subcommands on `margit-store`

- **`margit-store token issue`**: `-store`, `-bucket`, `[-s3-endpoint]`, `[-s3-path-style]`, `-signing-key-dir`, `-token-key-dir`, `-key-id`, `-name`, `[-scope ...]` (may include `host:admin`), `-ttl` (`<= 8784h`).
- **`margit-store token revoke`**: store flags, `-signing-key-dir`, and exactly one of `-id <ulid>` or `-subject <subject>`.
- **`margit-store key revoke`**: store flags, `-signing-key-dir`, `-trusted-key-ids`, `[-revoked-key-ids]`, `-key-ids <ids>`, `-before <rfc3339>`, `[-write]` (dry-run without `-write`).
- **`margit-store account init`**: store flags, `-signing-key-dir`, `-trusted-key-ids`, `[-revoked-key-ids]`, `-oidc-issuer`, `-oidc-client-id`, `-oidc-cli-client-id`, `[-oidc-forge-client-id]`, archive flags, `-confirm-fresh-install`, `-confirm-common-namespace`, `-confirm-complete-client-set`.
- **`margit-store account confirm-init`**: shared account flags (no `-signing-key-dir`), `-pin-file`, `[-schema-version 1|2]`, `-confirm-fenced-writers`, `-confirm-fresh-install`, `-confirm-common-namespace`, `-confirm-complete-client-set`.
- **`margit-store account add`**: shared account flags, `-signing-key-dir`, `-pin-file`, `-account-provisioning <restricted|automatic|disabled>`, `-subject-file <json-string-file>`, `-confirm-common-namespace`, `-confirm-verified-subject`.
- **`margit-store account recover`**:
    - *Capacity check only:* `-check-capacity-file <file>`, store flags, `-trusted-key-ids`, `[-revoked-key-ids]`, `-parent-schema-version=1`, `-parent-epoch`, `-parent-generation`, `-parent-sha384`.
    - *Print new pin (offline):* shared account flags, `-signing-key-dir`, `-parent-pin-file`, `-parent-schema-version <1|2>`, `-parent-epoch`, `-parent-generation`, `-parent-sha384`, `[-client-changes-file]`.
    - *Publish recovered epoch:* all flags above plus `-new-pin-file`, `-confirm-fenced-writers`, `-confirm-independent-evidence`, `-confirm-new-pin-saved`.
- **`margit-store signer-keys init|sign|restore`**: store flags, `-signing-key-dir`, `-trusted-key-ids`, `-pin-file`; `init` requires `-confirm-fresh-install`; `restore` requires `-copy-file`, `-copy-sha256`, `-confirm-stopped-pods`, and either `-removed-fingerprints` or `-confirm-none-removed`.
- **`margit-store ssh-login-keys init|sign`** uses the store flags, `-signing-key-dir`, `-trusted-key-ids` and `-pin-file`.
  Only [initialization](../how-to/authentication.md#ssh-login-registry) requires `-confirm-fresh-install`.
- **`margit-store ssh-login-keys restore`** uses the same store, signing and pin flags plus `-copy-file`, `-copy-sha256`, `-audit-dir`, `-confirm-latest-epoch`, `-confirm-complete-audit` and `-confirm-stopped-pods`.
  Only for a proven rollback, supply `-confirm-stale-epoch=<earlier-epoch-ulid>`.
  Supply the pods' `-revoked-key-ids` if set for [audit verification](../how-to/recovery.md#restore-the-ssh-login-registry).
- **`margit-store ssh-login-keys revoke|exempt [flags] <fingerprint>`** uses the same store, signing and pin flags.
  An operator supplies one [SSH login key fingerprint](../how-to/authentication.md#revoke-an-ssh-login-key) after the flags.
- **`margit-store review enable`** (from `v0.1.0-rc.4`): shared account flags, `-signing-key-dir`, `-pin-file`, `-review-markers-file`, `-repo <org/name>`, `-confirm-never-restored`.
- **`margit-store version`**: prints version.

## `margit-forge` commands

### `margit-forge serve`

To run a read-only forge, save this JSON as `forge.json` and run `margit-forge serve --config forge.json`.
Replace the storage address with your internal HTTPS origin.

```json
{
  "version": 1,
  "server": "margit-forge",
  "settings": {
    "storage-url": "https://git.example.com",
    "listen": "127.0.0.1:8090"
  }
}
```

[ADR 0142](../adr/0142-server-configuration-files.md) defines the file format.
Pass one file explicitly.
The server reads it once at startup and resolves relative paths from its working directory.
Use the flag names below without leading dashes.
Use JSON booleans and integers, strings for durations and other scalar arguments, and an array of strings for `projected-repository`.
Keep credentials in their existing secret files.

Explicit flags override the file, including false, zero and empty values.
For example, `--listen=127.0.0.1:8091` overrides the loopback address above.
A list on the command line replaces the entire file list.
Omitted settings keep their defaults.
An explicit default still counts as supplied, so setting `trace-percent` to 1 requires a collector.

Upgrade the binary before adding settings.
The file must be UTF-8 and at most 1 MiB.
Unknown names, incorrect case, duplicate keys, nulls and wrong types fail even when a flag would override the setting.
An unreadable file exits 1 and invalid file contents exit 2.

| Flag | Default | Required / constraints |
|---|---|---|
| `-listen` | `:8090` | HTTP listen address |
| `-admin-listen` | `""` (disabled) | Unauthenticated HTTP address serving `/metrics` |
| `-storage-url` | `""` | **Required.** `https://host[:port]` of `margit-store` |
| `-clone-url` | `-storage-public-url` | External `https://host[:port]` shown in repository Clone controls |
| `-ssh-login-storage-url` | Unset (disabled) | Public storage `https://host[:port]` for the link under **Account settings → SSH keys**. Requires forge sign-in and a hostname distinct from `-public-url`. Leave unset until storage serves `/-/ssh/login`. |
| `-public-url` | `""` | External `https://host[:port]` of `margit-forge` (setting any sign-in flag requires all seven sign-in flags) |
| `-oidc-issuer` | `""` | Same OIDC issuer URL as `margit-store` |
| `-oidc-client-id` | `""` | Forge confidential OIDC client ID (matches storage's `-oidc-forge-client-id`) |
| `-oidc-client-secret-file` | `""` | File containing the forge's OIDC client secret |
| `-oidc-scopes` | `openid` | Comma-separated scopes (`openid` required) |
| `-oidc-algorithms` | same as storage | Allowed ID token JWS algorithms |
| `-session-secret-file` | `""` | Shared 32-byte base64url session secret matching `margit-store` |
| `-login-key-file` | `""` | 32-byte base64url key encrypting 10-minute OIDC login cookies |
| `-csrf-key-file` | `""` | 32-byte base64url key protecting HTML forms and API write-intent / reviewer-consent values |
| `-database-dsn-file` | `""` | PostgreSQL URL file for profiles. Requires sign-in. Run `database check` separately to verify migrations. |
| `-profile-assign-handles` | `false` | Create permanent handles on sign-in for accounts without a profile |
| `-profile-handle-claim` | `""` | Optional ID token claim to derive handles from. All profile flags need `-database-dsn-file`. |
| `-profile-handle-format` | `""` | `full` or `local-part` (required with `-profile-handle-claim`) |
| `-profile-reserved-handles` | `""` | Comma-separated reserved handles in addition to `admin` and `margit`. Requires `-profile-handle-claim`. |
| `-projected-repository` | None | Expected enrolled repository ID as a canonical ULID. Repeat once per ID on every pod. Keep during restores. See [projection setup](../how-to/deploy-forge.md#prepare-the-projection-schema) |
| `-reviewer-secret-file` | `""` | Enables `/-/forge/v1/` Pull Request API and PR web pages (requires `-database-dsn-file`; matches storage's `-reviewer-secret-file`) |
| `-forge-credential-file` | `""` | File containing `<client-id>:<secret>` for registering pull requests in storage (requires `-reviewer-secret-file`) |
| `-browser-pull-requests` | `false` | Requires `-reviewer-secret-file`. Enables web UI forms for PR comments, descriptions, closing, reviewers, and (with `-forge-credential-file`) opening/refreshing |
| `-automatic-versions` | `false` | Poll storage every 30 s for source-branch moves on open registered PRs. Requires `-forge-credential-file`, storage permission `automatic_versions` and [database grants](../how-to/deploy-forge.md#automatic-pull-request-versions). |
| `-recover-merges` | `false` | Background settlement and post-deadline cancellation of pending merges (requires `-forge-credential-file`) |
| `-api-merges` | `false` | Enable `POST .../merge` in the Forge API (requires `-recover-merges`) |
| `-browser-merge` | `false` | Enable browser merge reservation and confirmation links on storage (requires `-browser-pull-requests`, `-recover-merges`, `-forge-credential-file`, and `-storage-public-url`) |
| `-storage-public-url` | `""` | Storage public `https://host[:port]` on a distinct hostname from `-public-url`; turns on browser approval links (requires `-reviewer-secret-file`) |
| `-trace-collector`, `-trace-ca-file`, `-trace-cert-file`, `-trace-key-file`, `-trace-percent` | disabled / `1` | Same mutual-TLS OpenTelemetry flags as `margit-store serve` |

### Database and utility subcommands on `margit-forge`

- **`margit-forge project -storage-url <origin> -database-dsn-file <file> -token-file <file> -repository-id <id> org/repo`** [replays repository activity](../how-to/deploy-forge.md#replay-repository-activity) to one captured target.
- **`margit-forge database bootstrap -database-dsn-file <file>`**: create `margit_collaboration` and `schema_migrations` on a new installation.
- **`margit-forge database bootstrap-projection -database-dsn-file <file>`** creates the optional `margit_projection` schema after collaboration migrations.
- **`margit-forge database migrate -database-dsn-file <file>`**: apply pending schema migrations under an advisory lock.
- **`margit-forge database check -database-dsn-file <file>`**: verify the database matches the exact ordered migration history of this binary.
- **`margit-forge version`**: print version.

## Configuration file schemas

### OIDC scope map

Passed to `margit-store serve -oidc-scope-map`:

```json
{
  "admins": ["host:admin", "acme/*:admin"],
  "devs": ["acme/*:write", "shared/tools:read"]
}
```

### Webhooks

Passed to `margit-store serve -webhooks`:

```json
{
  "webhooks": [
    {
      "name": "tekton",
      "url": "http://el-margit.tekton-pipelines.svc:8080",
      "repos": ["apps/*", "infra/cluster-config"],
      "secret_file": "/etc/margit/webhooks/tekton"
    }
  ]
}
```

### Forge clients

Passed to `margit-store serve -forge-clients-file`:

```json
{
  "clients": [
    {
      "id": "forge",
      "secret_sha384": ["<96-char-lowercase-hex-sha384-of-raw-32-bytes>"],
      "repositories": ["01JF0000000000000000000001"],
      "automatic_versions": ["01JF0000000000000000000001"]
    }
  ]
}
```

### Review markers

Passed to `margit-store serve -review-markers-file`:

```json
{
  "01JF0000000000000000000001": "initial-01JF000000000000000000000A",
  "01JF0000000000000000000002": "restored-01JF000000000000000000000B"
}
```

### Account client changes

Passed to `margit-store account recover -client-changes-file`:

```json
[
  {
    "generation": 7,
    "browser": "storage-2",
    "cli": "cli",
    "forge": "forge"
  }
]
```

## Object store timeouts and retries

Every object store HTTP request aborts after **60 seconds without progress**; shorter per-operation caps apply on interactive paths:

| Operation | Single request cap | Total operation cap | Retry policy |
|---|---|---|---|
| Pack download (fetch, push reconcile, repack) | 60 s idle | None | Up to 2 retries on S3 (3 on GCS) before streaming starts |
| Pack upload | 60 s idle | Commit must occur within 24 h (`MaxCommitDelay`) | No automatic write retry |
| Push manifest commit | 10 s | 60 s | Up to 3 resends/read-backs on same manifest; up to 5 retries within 10 s on disjoint ref conflicts |
| Compaction commit | 10 s | 60 s | Up to 3 resends on same manifest, then next 1-minute sweep |
| Repository or organization creation | 10 s | 60 s per object | Up to 3 retries per write |
| Token revocation refresh | 10 s | 10 s | Fails closed if unreachable |
| Startup probe, signing keys, revocations | 30 s | 30 s each | Pod exits; Kubernetes restarts with backoff |

## Environment variables

Neither server accepts environment variables as aliases for flags.
For example, the development Compose scripts read `MARGIT_BUCKET`, but `margit-store` requires `-bucket`.

### Storage credentials

- **Live S3 bucket.** The AWS SDK resolves the region and credentials through its default chain.
  `AWS_REGION` sets the region.
  Credential sources include EKS Pod Identity, IRSA (`AWS_ROLE_ARN` and `AWS_WEB_IDENTITY_TOKEN_FILE`) and environment keys (`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, plus `AWS_SESSION_TOKEN` for temporary credentials).
  For shared files, the SDK recognizes `AWS_PROFILE`, `AWS_CONFIG_FILE` and `AWS_SHARED_CREDENTIALS_FILE`.
  Check `AWS_ENDPOINT_URL` and `AWS_ENDPOINT_URL_S3` before deployment.
  If you omit `-s3-endpoint`, these overrides can send live bucket requests to a different store.
  `AWS_ENDPOINT_URL_STS` can redirect credential requests that use STS.
  `AWS_CA_BUNDLE` supplies a custom CA bundle for the SDK.
- **Live GCS bucket.** Google Application Default Credentials can use workload identity or a credential file named by `GOOGLE_APPLICATION_CREDENTIALS`.
  See [bucket permissions](../how-to/deploy-storage.md#credentials-and-bucket-policy).
- **Account archive.** Supply `-archive-region` and separate static keys in the `[default]` profile of `-archive-credentials-file`.
  The archive bypasses live bucket credential and endpoint discovery.

### Forge PostgreSQL connections

Supply a private `-database-dsn-file` for [PostgreSQL](../how-to/deploy-forge.md#forge-postgresql-database).
The forge rejects a nonempty `PGSERVICE` when reading the file.
It takes connection settings from the URL and fixed defaults, ignoring overrides such as `PGHOST`, `PGPASSWORD` and `PGSSLMODE`.

### Inherited environment

Go's default HTTP transport honors `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` or their lowercase equivalents.
On Linux, `SSL_CERT_FILE` and `SSL_CERT_DIR` can change where Go looks for system trust roots.
The trace exporter uses its configured CA and ignores proxy and `OTEL_*` variables.
Storage passes `PATH` to sandboxed Git and builds the rest of its environment explicitly.

`MARGIT_HOST`, `MARGIT_TOKEN`, `MARGIT_FORGE_HOST` and `MARGIT_FORGE_TOKEN` belong to the [CLI](cli.md#global-flags-and-environment-variables).
`MARGIT_TEST_*` variables such as `MARGIT_TEST_POSTGRES_DSN` control tests and CI only.
