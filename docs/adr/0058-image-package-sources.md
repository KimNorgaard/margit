# 0058. Licences and sources of image packages

- Status: accepted
- Date: 2026-12-15
- Feature: none, this resolves an audit finding, [#494](https://github.com/KimNorgaard/margit/issues/494)

## Context

The `margit-store` image holds unmodified Alpine packages, and publishing the image distributes them.
Alpine doesn't install their licence texts.
Most of the licences, such as MIT, BSD, Apache-2.0 and GPL-2.0, require a copy of the text with the binary.
GPL-2.0, which covers `git`, `busybox` and `apk-tools`, also requires the corresponding source, or a written offer for it that is valid for three years.
A link to Alpine's servers isn't enough, because nobody has agreed to keep the source there for as long as margit's image exists ([GPL FAQ](https://www.gnu.org/licenses/old-licenses/gpl-2.0-faq.html#TOCSourceAndBinaryOnDifferentSites)).
This is an engineer's reading of the licences and not legal advice.

## Decision

Each release publishes the source of every Alpine package in its image, and the image holds the licence texts.
This adds to [ADR 0015](0015-release-pipeline.md) and [ADR 0018](0018-release-attestations.md).

### Collecting

The `Dockerfile` gets two new stages next to `os`, from [ADR 0055](0055-image-package-check.md).

| Stage | Contents |
|---|---|
| `fetch` | Runs on the build platform, installs `abuild`, and runs a new script, `.github/scripts/fetch-image-sources.sh` |
| `sources` | Only the collected sources, for export |

The script reads `/lib/apk/db/installed` from the `os` stage.
That file records the source package, the version and the commit in Alpine's `aports` repository for each package.
For each source package, the script:

1. Downloads its directory in `aports` at that commit, which holds the build script and the patches.
1. Runs `abuild fetch verify`, which downloads the upstream source and checks it against the SHA-512 in the build script.
1. Copies the licence, copyright and notice files from the upstream source.

It also writes the list of source packages, versions and commits to `packages.txt`.
Any failed step fails the build, before an image is pushed.

A package without a licence file also fails the build, unless the script lists it as an exception.
The exceptions are `alpine-base`, `alpine-baselayout`, `alpine-keys` and `ca-certificates`, whose sources have no licence file to copy.
They get the standard texts of their licences, MIT, GPL-2.0 and MPL-2.0, from a new directory, `.github/licences/`.
The files that the image takes from them state no MIT copyright line, so none is added.

### Publishing

- The final image gets the licence texts in `/usr/share/licenses/<source package>/`.
- The script also writes `/usr/share/licenses/README`.
  It says that the sources are on margit's GitHub releases page.
  It also says that the source of `ca-certificates` is under MPL-2.0, because that licence requires the notice.
- The `release` job exports the `sources` stage for both platforms before it runs `just release`, with the same builder.
  A failed download therefore stops the release before anything is public.
  `just release` then takes the stages from BuildKit's cache, so the image has the packages that the sources belong to.
- After the push, the job compares `packages.txt` with the package database in the image for each platform, and fails if they differ.
- Each platform gets its own release asset, `margit-store_<version>_linux_<arch>_sources.tar.gz`.
  Alpine builds each architecture separately, so the commits can differ between them.
- The assets join the `release-files` workflow artifact, so `attest-files` signs them.
  The `publish` job uploads them to the draft with `--clobber`, as it does with the provenance bundle.
- The `snapshot` job runs the export too, and compares it with the images that GoReleaser loads locally.

### The existing release

`v0.0.0-alpha.1` is immutable and can't get new assets.
An admin deletes its image from GHCR when the next release is published.

## Alternatives

- **A written offer.**
  Someone has to answer requests for at least three years.
  The sources still have to be stored, because Alpine and upstream can remove them.
- **Only the GPL packages.**
  It shrinks the assets, mostly because of `openssl`.
  The script would have to interpret licence expressions, and a mistake would leave out a source that a licence requires.
- **Sources inside the image.**
  Every pull would download about 88 MB that the server doesn't use.
  The `v0.0.0-alpha.1` image is about 16 MB per platform, compressed.
- **A second image with the sources.**
  It needs its own attestation job, because [ADR 0018](0018-release-attestations.md) allows one attestation per job.
  An image is also harder to open than an archive.
- **Download the sources after the image is pushed.**
  A failed download would leave a public image without its sources.

## Consequences

- Each release grows by two assets of about 88 MB each.
  The image grows by about 0.4 MB before compression.
- The release build needs `gitlab.alpinelinux.org` and either the upstream servers or Alpine's source mirror.
  If one is down, the release fails and an admin reruns it.
- The image is public before the draft is published.
  If `attest-files`, `attest-image` or `publish` fails, rerunning it completes the release.
  If the comparison fails, an admin deletes the image and the draft, as for any other failure in `release` after the push.
- Deleting a release's source assets while its image is still public breaks the licence terms again.
- A new package in the image needs no change here, unless it has no licence file.
- The release asset contract gains two files.
  Nothing breaks for users, except that the `v0.0.0-alpha.1` image is deleted.
- No storage format or API changes.
- `docs/dependencies.md` and [#494](https://github.com/KimNorgaard/margit/issues/494) are updated with the code.
- `docs/prior-art.md` has no lessons for release tooling, and its sources cover git servers, so no lessons were collected.
- The `snapshot` job tests the collecting, the licence texts in the image, the export and the comparison with local images.
  The comparison with GHCR, the signing and the upload are tested only by a tag push.
- The script is also run with an unknown commit, a wrong checksum, a package without a licence file and a `packages.txt` that doesn't match the image.
  A trial build for both platforms fetched the sources of all 22 source packages in two minutes, and the exported list matched the image.
