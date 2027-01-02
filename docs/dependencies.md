# Dependencies

This is the policy for adding and updating dependencies, and the record of what margit depends on and why.
It comes from the [storage audit](storage-audit.md#dependencies-and-supply-chain).
Versions live in `go.mod`, `Dockerfile`, `dev/Dockerfile`, `compose.yaml` and `.github/`, and this document doesn't repeat them.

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
  Dependabot waits the 7 days before it proposes a version.
  Security fixes skip the wait, and so do Alpine packages, because Alpine's index no longer offers the old version.
- **Reachability.**
  `just vuln` reports whether margit calls the vulnerable Go code.
  CI runs it on pull requests, on pushes to `main` and once a day.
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
| `go.opentelemetry.io/proto/slim/otlp` | Trace request and reply messages | Both | Apache-2.0 | 8.7 | Keep |
| `golang.org/x/crypto` | SSH public keys, signatures and sessions | `margit-store` | BSD-3-Clause | 5.0 | Keep |
| `golang.org/x/oauth2` | OAuth 2.0 flows and Google credentials | Both | BSD-3-Clause | 3.5 | Keep |
| `golang.org/x/sys` | Linux system calls for the `git` sandbox | `margit-store` | BSD-3-Clause | 5.5 | Keep |
| `google.golang.org/protobuf` | WAL, manifest and API formats | Both | BSD-3-Clause | None published | Keep |
| `spf13/cobra` | Commands and flags of the CLI | `margit` | Apache-2.0 | 5.4 | Watch |
| `jackc/pgx/v5` | PostgreSQL migration commands, forge profiles, pull requests and tests | `margit-forge` | MIT | 5.3 | Watch |
| `yuin/goldmark` | Markdown parser | `margit-forge` | MIT | 4.5 | Watch |
| `alecthomas/chroma/v3` | Lexers that color code | `margit-forge` | MIT | 4.1 | Keep |
| `golang.org/x/net/html` | HTML parser of the Markdown filter | `margit-forge` | BSD-3-Clause | 5.5 | Keep |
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
  Dropping them means replacing `config` with a credential chain written in margit, and it removes the shared config files that [deploy-storage.md](how-to/deploy-storage.md#credentials-and-bucket-policy) supports.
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

### golang.org/x/crypto

- **Need:** parsing SSH public keys and verifying SSH signatures of every accepted type, security keys and the ML-DSA-44 composite included ([ADR 0104](adr/0104-ssh-commit-signatures.md)).
  The Git SSH server also uses `ssh.NewServerConn` for [SSH sessions](adr/0136-ssh-git-sessions.md).
- **Footprint:** `internal/transport/gitssh` uses the SSH server and its tests use the client.
  Storage does not yet start the listener.
  `ssh` also links `blowfish`, `chacha20`, `cryptobyte` and `curve25519`.
  `unsafe` in one file, to compare the addresses of buffers, and six files with an `init` function that fills tables.
  Nothing runs a program or uses the network by itself.
- **Maintenance:** the Go team.
- **Security:** 32 advisories in the Go vulnerability database, all fixed in the pinned version.
  Check advisories for both key handling and the SSH server for reachability.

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

### OpenTelemetry protocol messages

Vetted 2026-12-30.

- The generated types replace a hand-written OTLP trace encoder and reply parser ([ADR 0130](adr/0130-optional-request-tracing.md)).
- Adding the collector messages to either server on Linux amd64 at `eee5e6ab` adds four packages in one module.
  All four use `unsafe` and `init` for generated descriptors.
  They have no cgo, process execution or startup network access.
  Both servers already use the protobuf runtime.
- The [release](https://github.com/open-telemetry/opentelemetry-proto-go/releases/tag/v1.12.0) shipped on 2026-12-09.
  Two maintainers merged the twelve most recent pull requests.
- [GitHub](https://github.com/open-telemetry/opentelemetry-proto-go/security/advisories) and the [Go vulnerability database](https://pkg.go.dev/vuln/list?q=go.opentelemetry.io%2Fproto%2Fslim%2Fotlp) listed no advisories for the module.
  OpenSSF Scorecard reported 8.7 on 2026-12-25.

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

### pgx

Vetted 2026-12-23.

- **Need:** `database/sql` needs a driver for the migration commands and for the profiles and pull requests that `margit-forge serve` stores.
- **Footprint:** six modules including pgx.
  The selected packages have no cgo, `unsafe`, `os/exec` or startup network access.
  Initializers register the SQL driver and prepare buffer pools and text tables.
  The four jackc modules use MIT and the two Go modules use BSD-3-Clause.
- **Maintenance:** active releases in 2026, but a second active maintainer is unconfirmed.
- **Security:** the pinned release includes the fixes listed by [GitHub](https://github.com/jackc/pgx/security/advisories) and the [Go vulnerability database](https://pkg.go.dev/vuln/list?q=github.com%2Fjackc%2Fpgx%2Fv5).
  The October and November 2026 fixes shipped on the advisory dates.
- **Replacement:** `github.com/lib/pq` through `database/sql`, subject to separate vetting.

### goldmark

Vetted 2026-12-26.

- **Need:** GitHub Flavored Markdown for files, comments and descriptions ([ADR 0103](adr/0103-rendered-repository-text.md)).
- **Footprint:** one module, no `os/exec` and no startup network access.
  `unsafe` in 2 files, to convert between strings and bytes, and one `init` function that fills a table.
- **Maintenance:** one active maintainer, with releases in December 2026.
  Version 2 exists, and version 1 still gets releases.
- **Security:** GO-2026-5320, a bypass of its own HTML escaping, is fixed since v1.7.17.
  margit doesn't rely on that escaping, because its filter runs afterwards.
  The parser has no time limit, so it runs in a child process.
- **Replacement:** `github.com/gomarkdown/markdown`, subject to separate vetting.

### chroma

Vetted 2026-12-26.

- **Need:** lexers for the languages of code and diffs ([ADR 0103](adr/0103-rendered-repository-text.md)).
- **Footprint:** two modules with `dlclark/regexp2`, which uses MIT.
  chroma has no `unsafe`, and regexp2 has it in 3 files for its regular expression engine.
  One lexer has an `init` function, which only sets how it recognizes its language.
  The linked packages have no `os/exec` and no startup network access.
- **Maintenance:** more than one active contributor in both, with releases in December 2026.
- **Security:** no published advisories for chroma.
  GHSA-wq9v-j77v-qr26 affects regexp2 up to v1.12.0, and margit links v2.10.1.
  Some lexers panic, change the text or take minutes on crafted input.
  margit runs them in a child process and drops the colors when the text differs.

### golang.org/x/net

Vetted 2026-12-26.

- **Need:** an HTML parser that builds the same tree as a browser, for the filter of [ADR 0103](adr/0103-rendered-repository-text.md).
  Only the package `html` is linked.
- **Footprint:** no `unsafe`, `init` functions or `os/exec` in the linked packages.
- **Maintenance:** the Go team.
- **Security:** `govulncheck` finds no open advisory in the pinned version.

### porcupine

- **Need:** checks recorded histories against a sequential model.
- **Footprint:** one package of about 1,200 lines, never in a binary.
- **Maintenance:** one main author.
- **Security:** one advisory in 2026, for script injection in its HTML visualization, fixed in the version margit uses.
- **Replacement:** none known.
  A fork is practical at this size.

### Rejected: templ

Reviewed on 2026-12-22 for the first web UI pages, as [ADR 0074](adr/0074-web-ui-architecture.md#rendering-and-dependencies) requires.

- **Need:** not met, so the UI uses the `html/template` fallback that the ADR allows.
  The pages use short templates with a shared header and breadcrumbs, and no hand-written wrappers that templ would replace.
  `html/template` escapes by context, and the tests render every template, which finds a wrong field or template name.
  templ would add a generator, a runtime module and a drift check in CI.
- **Other criteria:** not reviewed, because a missing need already rejects.
- **Review again** when file and diff views share components with several inputs.

## Inventory

### Indirect Go modules

| Pulled in by | Modules | In a binary |
|---|---|---|
| `aws-sdk-go-v2/service/s3` | `eventstream`, `configsources`, `endpoints/v2`, `v4a`, `accept-encoding`, `checksum`, `presigned-url`, `s3shared` | `margit-store` |
| `aws-sdk-go-v2/config` | `imds`, `signin`, `sso`, `ssooidc`, `sts` | `margit-store` |
| `golang.org/x/oauth2/google` | `cloud.google.com/go/compute/metadata` | `margit-store` |
| `cobra` | `pflag`, and `mousetrap` on Windows | `margit` (`pflag`) |
| `pgx` | `pgpassfile`, `pgservicefile`, `puddle/v2`, `x/sync`, `x/text` | Yes |
| `chroma` | `regexp2/v2` | `margit-forge` |
| `oapi-codegen` | `kin-openapi`, `jsonpointer`, `oasdiff/yaml`, `oasdiff/yaml3`, `jsonschema/v6`, `jsonpath`, `yaml/v4`, `x/mod`, `x/text`, `x/tools` | No |
| `govulncheck` | `x/vuln`, `x/telemetry`, `x/sync`, and also `x/mod` and `x/tools` | No |

Their licences are MIT, BSD or Apache-2.0.

### Tools

| Tool | Purpose | Pinned in |
|---|---|---|
| `oapi-codegen`, `protoc-gen-go` | Generate Go code from the API documents | `go.mod` |
| `govulncheck` | Finds known vulnerabilities in Go code | `go.mod` |
| `buf` | Lints, generates and checks protobuf | `.github/tools/Dockerfile` |
| `gremlins` | Mutation testing | `.github/tools/Dockerfile` |
| `golangci-lint` | Lints Go | `.github/tools/Dockerfile` |
| TLC | Checks the TLA+ model, needs Java | `justfile`, by checksum |
| `just` | Runs the recipes | `.github/actions/setup-just`, by checksum |
| `syft` | SBOMs of the archives | `.github/tools/Dockerfile`, and by checksum in `.github/actions/setup-syft` |
| GoReleaser | Builds the release | `.github/tools/Dockerfile` |
| `zensical` | Builds the documentation site | `.github/requirements-docs.txt`, by checksum |

`.github/tools/Dockerfile` lists tools as images because Dependabot updates image references but not versions in scripts.
It also pins the `markdownlint-cli2`, `binfmt` and `buildkit` images.
Dependabot sends no vulnerability alerts for images, so a security fix for one of these arrives as a regular update.
Dependabot can't update these, so a person checks them at least once a month:

- `just`, which publishes no image
- The PostgreSQL service digest in `.github/workflows/ci.yml`
- The PostgreSQL major version in `compose.yaml`, because a new one can't read the data of the old one
- TLC, which publishes no image
- the checksum of `syft`, so its update pull request fails until someone adds the new one
- `zensical` and its Python dependencies in `.github/requirements-docs.txt`

### GitHub Actions

Every action is pinned by commit SHA, and the repository settings refuse an action that isn't.
Only GitHub's own actions and the three others below may run.

| Action | Purpose |
|---|---|
| `actions/checkout`, `setup-go`, `cache`, `upload-artifact`, `download-artifact` | Check out, build and pass files between jobs |
| `actions/attest` | Signs release provenance |
| `actions/upload-pages-artifact`, `deploy-pages` | Publish the website to GitHub Pages |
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

For the planned [v0.2.0 forge image](adr/0145-forge-release-image.md), `Dockerfile.forge` pins Alpine separately by digest.
It installs `ca-certificates-bundle` for outbound TLS and `tini` to forward signals and reap render children.
The runtime excludes Git and `margit-store`.

### Container images in tests and builds

Only `alpine` ships in a release, but `binfmt` and `buildkit` run in the release job.
The image build also runs Alpine's `abuild` in a stage that doesn't ship, to collect the sources of the packages.

| Image | Purpose |
|---|---|
| `postgres` | Disposable database server for the forge database tests in CI, and the forge database of `just dev-full` |
| `golang` | Builds the servers of `just dev` and `just dev-full` |
| `alpine` | Base of the development servers, and of the release image |
| `versity/versitygw` | S3 store for `just e2e`, `just dev` and `just dev-full` |
| `ghcr.io/dexidp/dex` | Identity provider of `just dev-full` |
| `nginx` | HTTPS proxy of `just dev-full` |
| `fsouza/fake-gcs-server` | GCS store for `just e2e` |
| `chrislusf/seaweedfs`, `rustfs/rustfs` | S3 stores in the [backend matrix](adr/0006-backend-matrix.md) |
| `davidanson/markdownlint-cli2` | Lints Markdown in CI |
| `tonistiigi/binfmt` | Emulates `arm64` for the image build |
| `moby/buildkit` | Builds the image |

## CI and repository settings

Checked on 2026-12-15.

| Setting | State |
|---|---|
| Changes to `main` | By squashed pull request, with signed commits, linear history and seven required checks. No force push and no deletion |
| Review | No approval required, because the project has one maintainer |
| Bypass | Nobody can bypass the ruleset for `main`, but an admin can edit it. Admins can bypass the one for `v*` tags, which is what lets only them create a release tag |
| Release tags | Only admins create, move or delete `v*` tags |
| Releases | Immutable once published |
| Actions | Only allowlisted actions, pinned by SHA |
| Workflow token | Read-only by default, and workflows can't approve pull requests |
| Fork pull requests | Every external contributor's run waits for approval |
| Secrets | None in Actions or Dependabot |
| Scanning | CodeQL, secret scanning with push protection, Dependabot alerts and security updates |
| Vulnerability reports | Private reporting is on |

No workflow uses a long-lived credential.
These jobs have more than read access:

| Workflow and job | Write permissions | Use |
|---|---|---|
| `release.yml`, `release` | `contents`, `packages` | Creates the draft release and pushes each image |
| `release.yml`, `attest-files` | `id-token`, `attestations` | Signs the provenance of the files and stores it on GitHub |
| `release.yml`, `attest-image` | `id-token`, `attestations`, `packages` | Runs once per image, signs its index provenance, stores it on GitHub and pushes it to GHCR |
| `release.yml`, `publish` | `contents` | Adds the provenance and source archives to the draft and publishes it |
| `scorecard.yml`, `scorecard` | `id-token`, `security-events` | Publishes the Scorecard result |
| `website.yml`, `deploy` | `pages`, `id-token` | Publishes the website and documentation site to GitHub Pages |

Three Scorecard alerts are open:

| Alert | Decision |
|---|---|
| Code-Review | Accepted. One maintainer can't approve their own pull requests |
| Branch-Protection | Accepted. The approvals are missing for the same reason. Branches don't have to be up to date with `main`, because every merge would then rerun the checks of every other open pull request |
| Maintained | Accepted. The repository is less than 90 days old, so the alert closes with time |

Require approvals when a second maintainer joins.

## Releases

### SLSA

The target is [SLSA](https://slsa.dev/spec/v1.0/levels) Build Level 2, as [ADR 0015](adr/0015-release-pipeline.md) decided.
`release.yml` meets it:

| Level | Requirement | How |
|---|---|---|
| 1 | Provenance exists and names the source, the builder and how it was built | `actions/attest` writes SLSA v1 provenance for every release file and each image index |
| 2 | A hosted platform builds the release and signs the provenance | GitHub-hosted runners build it. Sigstore certificates issued to the workflow's identity sign the provenance |
| 3 | The build is isolated, and its steps can't reach the signing identity | Not a target. The build job has no `id-token` permission, but the attest jobs sign whatever files and digest it hands them |

Provenance therefore shows which workflow run built a release.
It doesn't show that the tools in that run were honest, which is why they are pinned and why a rebuild is worth comparing.
ADR 0015 describes the route to Level 3.

### Reproducibility

- **Binaries** are reproducible.
  All four `margit` binaries and both `margit-store` binaries of `v0.0.0-alpha.1` were rebuilt on macOS from the tag and are identical to the released ones.
- **The image** isn't.
  Its layers have timestamps, and the version of an Alpine package depends on the day of the build.
  The `margit-store` binary inside it can be compared with a rebuild.

Rebuild a binary in a clean clone at the tag, with the Go version that `go version -m` prints for the released one:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '-s -w' -o margit ./cmd/margit
```

### SBOM

- Each archive has an SPDX file next to it, which lists the Go modules.
- Each image has an SPDX document for each architecture, attached to its index.
  In `v0.1.0-rc.1` it lists `git` and the other Alpine packages.

### Licences and sources

Each CLI archive holds margit's `LICENSE` and `THIRD_PARTY_LICENSES.txt`, and each image has both in `/usr/share/licenses/margit/`.
`third-party-licences.sh` writes the second file during the release build.
It collects the licence, notice and patent files of Go and of every module linked into a binary, and it fails if a module has no licence.

Each image also holds its own Alpine licence texts in `/usr/share/licenses/<source package>/`.
Alpine sources for storage ship as `margit-store_<version>_linux_<arch>_sources.tar.gz` ([ADR 0058](adr/0058-image-package-sources.md)).
The [v0.2.0 plan](releasing.md#planned-v020-publication) adds `margit-forge_<version>_linux_<arch>_sources.tar.gz` for `amd64` and `arm64`.
Use the version without the leading `v`.
The build fails if a package has no licence file.
Then read the package's licence, and add it to the exceptions in `fetch-image-sources.sh`.

Keep each image's source archives available while that image is public, as GPL-2.0 requires.

### Verifying a release

`gh attestation verify` checks that a file or image came from margit's release workflow.
Name the workflow and the tag, because without them any workflow in the repository passes:

```sh
tag=<tag>
gh attestation verify <file> -R KimNorgaard/margit \
  --signer-workflow KimNorgaard/margit/.github/workflows/release.yml --source-ref "refs/tags/$tag"
gh attestation verify "oci://ghcr.io/kimnorgaard/margit-store:$tag" -R KimNorgaard/margit \
  --signer-workflow KimNorgaard/margit/.github/workflows/release.yml --source-ref "refs/tags/$tag"
```

It works for the archives, their SBOM files, the source files and `checksums.txt`.
Each image's provenance covers its SBOMs, because they are part of the index.

### Verifying both images for an air-gapped installation

This procedure applies only to the planned two-image release under [ADR 0145](adr/0145-forge-release-image.md).
The 0.1.x releases have only the storage image.

1. On a connected host, confirm the release is published and verify its signed Git tag with a trusted maintainer key.
   Set `$tag` to the published tag name and `$commit` to the full commit ID it names.
   An unpublished attempt can reuse a tag name.
1. Authenticate to GHCR and repeat the following for `ghcr.io/kimnorgaard/margit-store` and `ghcr.io/kimnorgaard/margit-forge`.
   Set `$image` to the original name and `$digest` to the SHA-256 index digest of its release tag, including `sha256:`.
   There is no `latest` tag.

   ```sh
   gh attestation verify "oci://$image@$digest" -R KimNorgaard/margit \
     --signer-workflow KimNorgaard/margit/.github/workflows/release.yml \
     --source-ref "refs/tags/$tag" --source-digest "$commit" --format json
   gh attestation download "oci://$image@$digest" -R KimNorgaard/margit
   skopeo copy --all --preserve-digests "docker://$image@$digest" "oci:${image##*/}:$tag"
   ```

   Check `verificationResult.statement.subject` for the original image name and index digest.
   Keep both downloaded bundles separately because copying an index omits its provenance.
1. Transfer the signed tag and commit, both complete indexes, all referenced manifests and blobs, both image bundles, the four source archives and `margit_<version>_provenance.sigstore.json`.
   Use a copy tool that preserves every digest and platform, such as `skopeo copy --all --preserve-digests`.
1. Offline, verify the tag again and use independently trusted Sigstore roots.
   Verify each source archive with `gh attestation verify` using `--bundle` for the file bundle and `--custom-trusted-root` for the roots.
   For each expected archive name, find the subject with that name in the verified statement and match its SHA-256 digest to the local file.
   Verify each image bundle against the exact index bytes from the copy.
   An `oci://` reference to GHCR still needs registry access even with a local bundle.
   For each original `$image` and `$digest`, set `$roots` to the independently trusted root file and run the following commands in the transfer directory.

   ```sh
   skopeo inspect --raw "oci:${image##*/}:$tag" > index.json
   gh attestation verify index.json -R KimNorgaard/margit \
     --bundle "$digest.jsonl" --custom-trusted-root "$roots" \
     --signer-workflow KimNorgaard/margit/.github/workflows/release.yml \
     --source-ref "refs/tags/$tag" --source-digest "$commit" --format json
   ```

   Require the same repository, workflow, tag ref and exact signed commit for all three bundles.
   Check both original subject names even if the mirror uses different names.
1. For each verified layout, set `$mirror` to the destination registry and namespace, for example `registry.example.org/git`.
   Import the image and read the index back.

   ```sh
   skopeo copy --all --preserve-digests "oci:${image##*/}:$tag" "docker://$mirror/${image##*/}:$tag"
   skopeo inspect --raw "docker://$mirror/${image##*/}:$tag" > mirrored-index.json
   ```

   Compare the SHA-256 digest of `mirrored-index.json` with the verified subject.
   Check the digest and size of every referenced manifest and blob recursively.
   Reject a rewritten index, a missing `linux/amd64` or `linux/arm64` manifest, a missing SBOM or any failed check.
   Deploy each mirrored image by its verified index digest.
