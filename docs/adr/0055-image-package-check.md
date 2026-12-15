# 0055. Image package check

- Status: proposed
- Date: 2026-12-15
- Feature: Image package check (phase 2), [#449](https://github.com/KimNorgaard/margit/issues/449)

## Context

The `margit-store` image installs `git` and `tini` from Alpine ([ADR 0015](0015-release-pipeline.md)).
`git` and the libraries it links, `pcre2`, `zlib` and `musl`, are the only OS packages that handle data from clients.
`margit-store` also reads the root certificates in `ca-certificates-bundle` for its outbound TLS connections.
`govulncheck` covers Go code only, so nothing reports that a released image has an outdated `git`.
The `Dockerfile` doesn't pin `git`, so each build takes the version Alpine has that day.
CI tests run against the `git` on the Ubuntu runner, and no test runs against the version margit ships.

## Decision

### Pin

- The `Dockerfile` runs `apk upgrade` and then installs `git~2.56.1` and `tini`.
  `apk add` alone leaves the packages in the base image, such as `musl` and `zlib`, at the version of the pinned digest.
- Alpine's rebuilds of 2.56.1 still install, and the build fails when Alpine moves to another `git` version.
  Alpine's index then no longer offers the old version.
- A person moves the pin in a pull request, after reading the `git` release notes.
  The 7-day wait in [dependencies.md](../dependencies.md#updating-a-dependency) doesn't apply to Alpine packages.
- The other packages stay unpinned.
  Alpine chooses library versions that fit its `git`.

### Tests

- The `Dockerfile` gets a first stage named `os`, which holds the packages and the user.
  The final stage starts from `os` and adds `margit-store`.
- A new `just image-test` recipe builds the `os` stage and runs `go test ./...` inside it, with the host's Go toolchain mounted and `CGO_ENABLED=0`.
  It runs on Linux only, and needs a statically linked Go toolchain, such as the one `actions/setup-go` installs.
  It runs as the calling user, because tests that expect unwritable files fail as root.
- A new `image` job in `ci.yml` runs the recipe when code changes.
  It isn't a required check, because a new `git` in Alpine would then block every pull request.

### Daily check

`.github/workflows/image-packages.yml` runs daily and on `workflow_dispatch`, with `contents: read`.
It runs once on an `amd64` runner and once on an `arm64` runner, because Alpine publishes each architecture separately.

1. It builds the `os` stage without a cache, which fails when the pin no longer matches Alpine.
1. `.github/scripts/check-image-packages.sh` compares that stage with the image of the newest release, pre-releases included.
   It runs `apk info -e -v git pcre2 zlib musl ca-certificates-bundle` in both and fails when the output differs.
   The command exits 1 when a package is missing, and the script then fails too.

On a pull request that changes the workflow or the script, the script compares the `os` stage with itself, so an outdated release doesn't block the change.

A failed check means a new release is needed, after moving the pin if the build failed.
The person who handles it reads the advisories to pick the deadline in `dependencies.md`.
For an Alpine package, the deadline counts from Alpine's fix.

### Advisories before Alpine has a fix

The check can't report a vulnerability that Alpine hasn't fixed.
The maintainer subscribes to security alerts on [git/git](https://github.com/git/git) for those.

## Alternatives

- **A scanner such as grype.**
  It adds severities and CVE numbers, and one more tool to pin and update.
  On the `v0.0.0-alpha.1` image it reported three CVEs, all in `busybox` and none with a fix in Alpine.
- **Pin the exact package, `git=2.56.1-r0`.**
  The build would also fail on each Alpine rebuild of the same `git` version.
- **No pin.**
  A new `git` version would ship without a decision or a test.
- **Copy `git` and its libraries into an empty image.**
  It removes unused packages, and also the package database that this check reads.
- **Run `apk version -l '<'` in the release image.**
  It compares only with the release's own Alpine branch, so it misses a move to a newer branch.
  It also exits 0 without network and for a package that isn't installed.
- **Check every package in the image.**
  An update of `apk-tools`, which margit never runs, would have failed the check within four days of `v0.0.0-alpha.1`.

## Consequences

- The check stays red until a release has the same packages as `main`, also after `main` moves to a newer Alpine branch.
  Dependabot proposes those moves.
- The check doesn't cover `busybox`, `tini` or the libraries margit doesn't use.
  They get their updates when a release builds the image.
  `docs/dependencies.md` limits its deadlines for image packages to the five that the check covers.
- The release build fails while the pin is behind Alpine, before it pushes an image.
- The image still isn't reproducible, because the libraries aren't pinned and the layers have timestamps.
- The `image` job runs the tests without `-race`, which needs cgo.
  The `race` job still covers that.
- `docs/dependencies.md` changes in the same pull request as the code.
- No storage format, API or other contract changes, and nothing breaks for users.
- `docs/prior-art.md` has no lessons for CI tooling, and its sources cover git servers, so no lessons were collected.
- Tested by running the script on two equal images, on an image with an outdated package and on one with a package missing, and by building with a pin that Alpine doesn't have.
