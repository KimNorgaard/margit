# Dependencies

This is the policy for adding and updating dependencies, and the record of what margit depends on and why.
It comes from the [storage audit](storage-audit.md#dependencies-and-supply-chain).
Versions live in `go.mod`, `Dockerfile`, `compose.yaml`, the `justfile` and `.github/`, and this document doesn't repeat them.

## Adding a dependency

A pull request that adds a direct Go dependency vets it against these criteria and adds its record to [Vetting records](#vetting-records).
The footprint and licence criteria also cover every module the dependency links into a binary.

| Criterion | Requirement | If it fails |
|---|---|---|
| Need | It replaces substantial code that the standard library doesn't cover | Reject |
| Footprint | No cgo and no network access at startup. `unsafe`, `init` functions, `os/exec` and the number of linked modules are recorded with a reason | Reject for cgo or network access, otherwise judge the reason |
| Maintenance | A release or a maintainer response in the last 12 months, and more than one active maintainer | Watch |
| Security | Every published advisory is fixed in the version margit uses, and past fixes were released within 7 days of the advisory. Check GitHub and the [Go vulnerability database](https://pkg.go.dev/vuln/) | Reject while an advisory is open and the code is reachable, otherwise watch |
| Licence | MIT, BSD, ISC or Apache-2.0 for code linked into a binary | Reject |

The OpenSSF Scorecard result is recorded, but it isn't a criterion.
It scores repository settings, and `golang.org/x` modules score low because they are developed on Gerrit and mirrored to GitHub.

Each record has one of three verdicts:

- **Keep:** it meets every criterion.
- **Watch:** it is fine today, but a criterion is missed.
  Name the replacement, and check it again once a year and at each minor or major update.
- **Replace:** it fails a criterion that rejects, upstream is archived, or an advisory stays unfixed past the deadline in [Updating a dependency](#updating-a-dependency).
  An issue tracks its removal.

Tools, GitHub Actions, container images and packages in the image need a purpose in the [inventory](#inventory).
All but the packages in the image need a pin by digest, checksum or module version.

## Updating a dependency

- **Review.**
  Read the upstream changes between the two versions, not only the CI result.
  The pull request names what was read, such as the changelog or the compare view.
  For a linked module that handles credentials, tokens or signatures, direct or indirect, read the diff.
- **Security fixes.**
  The deadline counts from the upstream fix.
  It applies when margit reaches the vulnerable code, the vulnerable package is one that the [image package check](adr/0055-image-package-check.md) covers, or the vulnerable tool, action or image runs in the release workflow.
  For an image package, the deadline counts from Alpine's fix and ends with a release, because the image gets the fix when it is built.

  | Severity | Merged within |
  |---|---|
  | Critical | 2 days |
  | High | 7 days |
  | Medium, low | The next regular update |

- **Regular updates.**
  Take a version when it is at least 7 days old, so that a compromised release has time to be found.
  Security fixes skip the wait, and so do Alpine packages, because Alpine's index no longer offers the old version.
- **Reachability.**
  `just vuln` reports whether margit calls the vulnerable Go code.
  An advisory for a module that is neither linked into margit nor used in the release workflow has no deadline.

Merging a fix doesn't release it.
[SECURITY.md](../SECURITY.md) says which releases get security fixes.

## Vetting records

Vetted on 2026-12-15 at the versions in `go.mod` on that day.
Footprint covers the packages margit's binaries and tests import, on `linux/amd64`.
No module linked into a binary, direct or indirect, uses cgo.
None of their `init` functions opens a connection.
They fill lookup tables, register types and set default values.

### Summary

| Module | Purpose | Linked into | Licence | Scorecard | Verdict |
|---|---|---|---|---|---|
| `aws-sdk-go-v2` (core, `config`, `credentials`, `service/s3`) | S3 store and its credentials | `margit-store` | Apache-2.0 | 6.4 | Keep |
| `aws/smithy-go` | Error types of the AWS SDK | `margit-store` | Apache-2.0 | 7.2 | Keep |
| `coreos/go-oidc/v3` | OIDC discovery and ID token checks | `margit-store` | Apache-2.0 | 4.2 | Watch |
| `go-jose/go-jose/v4` | JWKS parsing and JWT signatures | `margit-store` | Apache-2.0 | 6.6 | Keep |
| `golang.org/x/oauth2` | OAuth 2.0 flows and Google credentials | Both | BSD-3-Clause | 3.5 | Keep |
| `golang.org/x/sys` | Linux system calls for the `git` sandbox | `margit-store` | BSD-3-Clause | 5.5 | Keep |
| `google.golang.org/protobuf` | WAL, manifest and API formats | Both | BSD-3-Clause | None published | Keep |
| `spf13/cobra` | Commands and flags of the CLI | `margit` | Apache-2.0 | 5.4 | Watch |
| `anishathalye/porcupine` | Linearizability checker | Tests only | MIT | 2.9 | Watch |

### AWS SDK for Go v2

- **Need:** request signing, retries, checksums and the credential chain for S3.
- **Footprint:** 17 modules in `margit-store`.
  No `unsafe`.
  `credentials/processcreds` can run a program, but only when a shared config file sets `credential_process`.
- **Maintenance:** AWS staff, with several releases a week.
- **Security:** two advisories in 2026.
  One is a panic in the `eventstream` decoder, and the other adds validation of the region in `s3`, `sso`, `ssooidc` and `sts`.
  Both are fixed in the versions margit uses.
- **Modules:** margit keeps all of them.
  `sts` serves EKS IRSA.
  `config` pulls in `sso`, `ssooidc`, `signin` and `imds`, which margit doesn't need.
  Dropping them means replacing `config` with a credential chain written in margit, and it removes the shared config files that [deployment.md](deployment.md#credentials) supports.
  A trial build without them shrank `margit-store` from 22.4 MB to 20.5 MB.
  They come from the same repository as `s3`, so dropping them doesn't remove a party margit trusts.

### smithy-go

- **Need:** the S3 store reads its error types to tell a failed precondition from an unknown outcome.
  The SDK requires the module anyway.
- **Footprint:** `unsafe` in 4 files, to read and build strings without copying and to cache schema data.
- **Maintenance:** AWS staff, released with the SDK.
- **Security:** no published advisories.

### go-oidc

- **Need:** discovery, and the issuer, audience and expiry checks on ID tokens.
- **Footprint:** one package of about 1,700 lines.
- **Maintenance:** five v3 releases in 2026.
  One person wrote most of the commits in the last 12 months, which is why the verdict is watch.
- **Security:** no published advisories.
- **Replacement:** margit already has its own key set on `go-jose` ([ADR 0051](adr/0051-idp-key-refresh.md)), so discovery and the claim checks are what remain to write.

### go-jose

- **Need:** JWK parsing and signature verification across algorithms.
  Writing this by hand is a known source of vulnerabilities.
- **Footprint:** four packages, no `unsafe` and no `init`.
- **Maintenance:** several maintainers, and releases through 2026.
- **Security:** 10 advisories in 2026, all but one of them panics or denial of service.
  All are fixed in the version margit uses.
  margit parses keys from the configured identity provider and tokens from any client, so treat its advisories as reachable until shown otherwise.

### golang.org/x/oauth2

- **Need:** the authorization code flow for login, and Google Application Default Credentials for the GCS store.
- **Footprint:** `google/externalaccount` can run a program, but only when the credential configuration names one and `GOOGLE_EXTERNAL_ACCOUNT_ALLOW_EXECUTABLES` is `1`.
  It pulls in `cloud.google.com/go/compute/metadata`.
- **Maintenance:** the Go team and Google.
- **Security:** one advisory in the Go vulnerability database, GO-2025-3488, for memory use in token parsing, fixed.

### golang.org/x/sys

- **Need:** the sandbox's system calls that `syscall` doesn't have ([ADR 0049](adr/0049-git-sandbox.md)).
- **Footprint:** `unsafe` in 19 files and assembly, which a system call package needs.
- **Maintenance:** the Go team.
- **Security:** two advisories in the Go vulnerability database, GO-2022-0493 and GO-2026-5024, both fixed.
  The second affects only Windows.

### protobuf

- **Need:** the runtime for the generated code of the formats in [ADR 0008](adr/0008-protobuf-formats.md).
- **Footprint:** `unsafe` in 7 files, for fast field access.
- **Maintenance:** Google.
- **Security:** two advisories in the Go vulnerability database, GO-2023-1631 and GO-2024-2611, both denial of service in parsing and both fixed.

### cobra

- **Need:** subcommands, flags, help and shell completion for the CLI ([ADR 0040](adr/0040-cli-commands-and-client.md)).
- **Footprint:** one package and `pflag`.
  It isn't linked into `margit-store`.
- **Maintenance:** six commits in the last 12 months, and the last release is from December 2025.
- **Security:** no published advisories.
- **Replacement:** the standard `flag` package with a small dispatcher, at the cost of completion and help output.

### porcupine

- **Need:** checks recorded histories against a sequential model.
- **Footprint:** one package of about 1,200 lines, never in a binary.
- **Maintenance:** one main author.
- **Security:** one advisory in 2026, for script injection in its HTML visualization, fixed in the version margit uses.
- **Replacement:** none known.
  A fork is practical at this size.

## Inventory

### Indirect Go modules

| Pulled in by | Modules | In a binary |
|---|---|---|
| `aws-sdk-go-v2/service/s3` | `eventstream`, `configsources`, `endpoints/v2`, `v4a`, `accept-encoding`, `checksum`, `presigned-url`, `s3shared` | `margit-store` |
| `aws-sdk-go-v2/config` | `imds`, `signin`, `sso`, `ssooidc`, `sts` | `margit-store` |
| `golang.org/x/oauth2/google` | `cloud.google.com/go/compute/metadata` | `margit-store` |
| `cobra` | `pflag`, and `mousetrap` on Windows | `margit` (`pflag`) |
| `oapi-codegen` | `kin-openapi`, `jsonpointer`, `oasdiff/yaml`, `oasdiff/yaml3`, `jsonschema/v6`, `jsonpath`, `yaml/v4`, `x/mod`, `x/text`, `x/tools` | No |
| `govulncheck` | `x/vuln`, `x/telemetry`, `x/sync`, and also `x/mod` and `x/tools` | No |

Their licences are MIT, BSD or Apache-2.0.

### Tools

| Tool | Purpose | Pinned in |
|---|---|---|
| `oapi-codegen`, `protoc-gen-go` | Generate Go code from the API documents | `go.mod` |
| `govulncheck` | Finds known vulnerabilities in Go code | `go.mod` |
| `buf` | Lints, generates and checks protobuf | `justfile` |
| `gremlins` | Mutation testing | `justfile` |
| `golangci-lint` | Lints Go | `ci.yml` |
| `just` | Runs the recipes | `.github/actions/setup-just`, by checksum |
| `syft` | SBOMs of the archives | `.github/actions/setup-syft`, by checksum |
| GoReleaser | Builds the release | `.github/actions/setup-release` |

### GitHub Actions

Every action is pinned by commit SHA, and the repository settings refuse an action that isn't.
Only GitHub's own actions and the three others below may run.

| Action | Purpose |
|---|---|
| `actions/checkout`, `setup-go`, `cache`, `upload-artifact`, `download-artifact` | Check out, build and pass files between jobs |
| `actions/attest` | Signs release provenance |
| `github/codeql-action/upload-sarif` | Uploads Scorecard results |
| `golangci/golangci-lint-action` | Installs `golangci-lint` |
| `goreleaser/goreleaser-action` | Installs GoReleaser |
| `ossf/scorecard-action` | Runs OpenSSF Scorecard |

### Image packages

The `margit-store` image starts from `alpine`, pinned by digest.
The base has 16 packages, including `busybox`, `musl`, `libssl3` and `apk-tools`.
`Dockerfile` adds two packages, and they bring in 11 more:

| Package | Purpose | Brings in |
|---|---|---|
| `git` | Pack building, negotiation and object checks | `git-init-template`, `libcurl`, `libexpat`, `pcre2`, `brotli-libs`, `c-ares`, `libidn2`, `libpsl`, `libunistring`, `nghttp2-libs`, `zstd-libs` |
| `tini` | Runs as PID 1 and reaps `git` processes | None |

`Dockerfile` pins `git` to one upstream version.
The other packages get the version Alpine has on the day of the build.
A daily workflow compares the newest release with a fresh build and fails when `git`, `pcre2`, `zlib`, `musl` or `ca-certificates-bundle` differ ([ADR 0055](adr/0055-image-package-check.md)).

### Container images in tests and builds

None of these ships in a release, but `binfmt` and `buildkit` run in the release job.

| Image | Purpose |
|---|---|
| `versity/versitygw` | S3 store for `just e2e` |
| `fsouza/fake-gcs-server` | GCS store for `just e2e` |
| `chrislusf/seaweedfs`, `rustfs/rustfs` | S3 stores in the [backend matrix](adr/0006-backend-matrix.md) |
| `davidanson/markdownlint-cli2` | Lints Markdown in CI |
| `tonistiigi/binfmt` | Emulates `arm64` for the image build |
| `moby/buildkit` | Builds the image |

### Open findings

- Releases ship no third-party licence notices ([#457](https://github.com/KimNorgaard/margit/issues/457)).
- Dependabot doesn't track several pins ([#458](https://github.com/KimNorgaard/margit/issues/458)).
- `govulncheck` doesn't run on a schedule ([#459](https://github.com/KimNorgaard/margit/issues/459)).
