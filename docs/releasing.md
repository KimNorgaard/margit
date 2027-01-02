# Releasing

How an admin cuts a release.
The pipeline is described in [ADR 0015](adr/0015-release-pipeline.md) and [ADR 0018](adr/0018-release-attestations.md), and the version rules in [ADR 0003](adr/0003-versioning.md) and [ADR 0070](adr/0070-release-candidates-for-v0.1.0.md).

A pushed tag starts the release.
Once it is published, its tag and files can't be changed.
The tag message becomes the release notes.

## Version

- Every release before `v0.1.0` is `v0.0.0-<pre-release>`, such as `v0.0.0-alpha.2`, or a release candidate `v0.1.0-rc.N`, such as `v0.1.0-rc.1`.
  `N` starts at 1 and has no leading zero.
- After `v0.1.0-rc.1`, tag only release candidates until stability approval.
  The check below still accepts `v0.0.0-` names.
- `v0.1.0` needs the ADR that declares the bucket formats and the Storage API stable, and tags the commit of the last release candidate.
  Follow [the stable release procedure](#v010-and-later) for the changelog and tag.
- `.github/scripts/check-tag-name.sh <tag>` checks a name.

## v0.1.0 release branch

[ADR 0150](adr/0150-release-branch.md) moves the trial to `release/v0.1` at `v0.1.0-rc.6` (`ce592472af225a66924be7ef8cbf62f01f228381`).
Before any v0.2.0 contract change on `main`, verify the tip and CodeQL coverage.
Check that the branch has the same protections and required checks as `main`.
Record the last `main` commit before the switch and review every merge since rc.6 through that commit.
A bucket format, Storage API or configuration change in that interval requires a new candidate.
After the switch, only changes to `release/v0.1` count toward the trial.

Keep an active GitHub ruleset blocking all updates to `release/v0.1` without bypass or expiry from branch creation through stable publication, including failed runs and reruns.
Before signing either tag or rerunning any job, verify the lock and compare the intended commit with the live branch tip.
Stop if either check fails or the branch is unavailable.
Any interruption of the lock invalidates the trial, even if the tip stays the same.
Any advance requires a new candidate and trial.

A tag runs the workflow and scripts from its own commit.
On `main`, `.github/scripts/verify-tag.sh` requires the exact release tip for both candidate and stable tags.
At rc.6 the verifier still checks ancestry against `main` and reads stability approval there.
Before pushing the stable tag at rc.6, the admin must compare the signed tag's target with the locked tip.

To change the branch, [abandon the release](#abandon-a-release) before unlocking it.
Accept only release fixes through reviewed pull requests.
The first change must enable push CI and applicable backend checks on that branch.
Before cutting another candidate, install the same exact-tip verifier there, retaining the signature, approval and publication checks.
Port applicable fixes to `main` separately and never merge development work into the release branch.

## Before the tag

1. Check that no open issue blocks the release.
1. Read every commit since the last release, and check that each breaking change has an entry in [CHANGELOG.md](../CHANGELOG.md):

   ```sh
   git fetch origin
   prev=v0.1.0-rc.6
   git log --format='- %s' "$prev..origin/release/v0.1" | grep -E '^- [a-z]+(\([^)]*\))?!:'
   ```

1. Check the Buckets entry against the code.
   It says whether a bucket from the last release works or must be recreated.
   Start the last release and then the release branch on one bucket, and push to a repository that the last release created.
1. For a new candidate, prepare `CHANGELOG.md` in a pull request against `release/v0.1`:
    - Rename Unreleased to `## <tag> (<date>)`, and add an empty Unreleased section above it.
    - Add a Changes section that summarizes the other changes users notice.
      This lists the candidates:

      ```sh
      git log --format='- %s' "$prev..origin/release/v0.1" | grep -E '^- (feat|fix|perf)' | sort
      ```

   Merge it and restore the lock at the new tip before testing the new candidate.
1. Check that the candidate commit matches the locked tip.
   Require successful push CI, CodeQL and applicable backend checks on that commit.
   For rc.6, use the push results from `main` at the same commit.
   Record the full commit ID with each result.
1. Check the latest scheduled runs of `fuzz`, `vuln` and `image-packages`.
   Dispatch each workflow whose scheduled run is missing or covers a different commit.
   Verify each run's `headSha` against the locked tip and require successful results.
   Only a corrective candidate qualifies for the package exception below.

   ```sh
   gh run list --event schedule --json workflowName,headSha,conclusion
   gh workflow run fuzz.yml --ref release/v0.1
   gh workflow run vuln.yml --ref release/v0.1
   gh workflow run image-packages.yml --ref release/v0.1
   gh run list --branch release/v0.1 --event workflow_dispatch --json workflowName,headSha,conclusion
   ```

   `image-packages` compares a fresh build with the latest *published* image.
   If only that comparison fails because the published packages are outdated, [ADR 0055](adr/0055-image-package-check.md) calls for a new release candidate.
   A failed build, missing package or unexplained difference still blocks publication.
   For a corrective candidate, run `.github/scripts/check-image-packages.sh <fresh-os-image> <candidate-store-image>` on amd64 and arm64 using fresh builds from the locked commit.
   Require both comparisons to pass and record the results alongside the failed run.
   These two passes allow publication of that corrective candidate while the comparison against the old image still fails.
   After publishing the candidate, dispatch `image-packages` again on the locked branch and require success before stable approval.

### Review performance gate

Before the first release that enables review, check [R2](review-workflow.md) under [ADR 0087](adr/0087-review-storage.md).
For the burst in `TestPerfReview` with 20 writers on separate branches, the p95 of a complete update must be under 8 seconds.
Count the fetch, local commit, push and retries.
The 1,000-commit merge must still finish within 60 seconds.
Check the abandoned update count separately, since the percentile covers completed updates only.
The two recorded runs at `1e5bf413` with no abandoned updates satisfy R2 for release N+1.
No rerun on the release commit is required for R2.

## Tag

For a candidate only, follow these steps.

1. Write the notes to a file and create a signed, annotated tag on the merge commit of the changelog pull request.
   Use the full commit ID of the locked tip:

   ```sh
   tag=v0.1.0-rc.N
   commit=<merge commit SHA>
   git fetch origin
   notes="$(mktemp)"
   { printf 'margit %s\n' "$tag"
     git show "$commit:CHANGELOG.md" | awk -v h="## $tag " '/^## / { p = index($0, h) == 1; next } p'
   } > "$notes"
   git tag -s --cleanup=whitespace -F "$notes" "$tag" "$commit"
   ```

   Without `--cleanup=whitespace`, git removes every line that starts with `#`, which drops the Markdown headings.
1. Read the tag before you push it, and check its commit and notes: `git tag -v "$tag"`.
1. Push it: `git push --no-follow-tags origin "refs/tags/$tag"`.

## Watch the run

The 0.1.x workflow publishes only the storage image.

| Job | Does |
|---|---|
| `verify` | Checks the tag's name, signature and commit, and that no image exists for it |
| `release` | Builds everything, pushes the image and creates a draft release |
| `attest-files`, `attest-image` | Sign the provenance of the files and of the image |
| `publish` | Adds the provenance and the image's sources to the draft, and publishes it |

### Planned v0.2.0 publication

[ADR 0145](adr/0145-forge-release-image.md) covers both images.
The tag check still refuses `v0.2.0` pending a separate decision.
Snapshots build both images without publishing.

1. Both `verify` and `release` require GHCR to return 404 for both image tags before the build.
   The signed tag and draft checks still apply.
1. `release` collects Alpine sources for both images before pushing either one.
   GoReleaser builds `margit-store` and `margit-forge` from the same signed commit.
   The job reads one index digest per image by name and checks each platform manifest by digest against its own `packages.txt`.
1. `attest-files` signs one provenance bundle for all files in the immutable `release-files` artifact, including all four source archives.
   Two separate `attest-image` jobs each push provenance for one index to GHCR.
1. After the first push, an admin links the `margit-forge` package to `KimNorgaard/margit` and makes it public in the package settings.
   If the visibility check failed, rerun the failed job.
1. Only `publish` makes the draft public.
   It waits for all three attestations and checks the original tag object and draft ID before uploading and again before publication.
   Every uploaded name and SHA-256 digest must match the files from the build and the provenance bundle.
   Anonymous reads of both tags must return indexes matching the recorded digests.
   For each index, the job checks that the amd64 and arm64 manifests each have a downloadable SPDX document for the matching platform digest.
   Each document must name at least one package.

Keep the draft, its assets and both image tags unchanged while the job runs.
GitHub checks and publishes in separate requests.
If the tag or draft changed, stop and investigate before retrying.

## After the release

1. Verify an archive and each published image as [Verifying a release](dependencies.md#verifying-a-release) describes.
   For both images, follow the [connected verification steps](dependencies.md#verifying-both-images-for-an-air-gapped-installation).
1. Read the notes on the release page.
1. If the release becomes the [previous release](#previous-release), set `previousRelease` in `internal/compat/golden_test.go` to it.
   Then replace the golden files.
   `just golden` lets that release write new ones, against the servers that `just up` starts:

   ```sh
   just up
   git rm internal/compat/testdata/*.zip
   just golden
   git add internal/compat/testdata
   just race
   ```

   `just golden` writes the file only if the current code can read it and no stored object contains one of these values as plain text:

    - the admin token and the push token
    - for a release after `v0.1.0-rc.1`, also the OIDC client secret, the ID token, the browser session's secret, the forge's shared secret, the archive's secret access key, the access token of the account and the private half of its signer key

   It doesn't search for the webhook secret, the live store's secret access key or the private signing keys.
   The pin of the account directory isn't in the bucket, so it is the comment of the zip file.

### Previous release

`just e2e` runs `previousRelease` and the current code on one bucket, and `just race` reads the golden files, which hold a bucket that `previousRelease` wrote.

- Before `v0.1.0`, it is the last release candidate.
  Release candidates promise no compatibility, so a pull request that breaks it on purpose sets `previousRelease` to `""`, which skips both tests, and says so in its description.
- From `v0.1.0`, it is the latest patch release of the newest minor version, such as `v0.2.3` while `main` holds the changes for `v0.3.0`.
  A release candidate or a patch release of an older minor version doesn't change it, and it is never empty.

`TestOlderReleaseRefuses` in `internal/compat` runs a release that doesn't know manifest versions 3 and 4, and expects it to refuse both.
It also expects that release to refuse a push to and a merge into a branch with required checks ([ADR 0098](adr/0098-required-status-checks.md#consequences)).
That release is the constant `beforeVersion3`, which stays the same when `previousRelease` changes, also when `previousRelease` is `""`.

`TestReviewAcrossReleases` in `internal/compat` runs `v0.1.0-rc.2` and the current code on one bucket.
The current code enables review and sets a ref policy with an approval and a check, and the test expects `v0.1.0-rc.2` to enforce both, merge and compact the repository.
That release is release N of [ADR 0087](adr/0087-review-storage.md#rollout), which can't enable review itself.
It is the constant `beforeReviewEnable`, which also stays the same when `previousRelease` changes.

`TestPreviousReviewReader` in `internal/wal` checks that a build that knows only manifest versions up to 4 refuses a version 5 manifest stored as version 3 or 4 because of its review hash ([ADR 0114](adr/0114-version-five-review-hash.md#releases-that-dont-know-version-5)).
No release is such a build, so the test is skipped by default and runs by hand in a checkout of commit `5e569068`.
Run it after a change to the review hash or to the way a push commits to a version 5 manifest.
Set `old` to the absolute path of that checkout, and run this from the root of the current one:

```sh
(
  set -eu
  : "${old:?}"
  f=internal/wal/previous_review_internal_test.go
  dir="$(mktemp -d)"
  trap 'rm -rf "$dir"' EXIT
  trap 'exit 1' HUP INT TERM
  export MARGIT_TEST_PREVIOUS_REVIEW_DIR="$dir"
  printf '{"Replace":{"%s":"%s"}}\n' "$old/$f" "$PWD/$f" > "$dir/overlay.json"
  go test -count=1 -run '^TestPushRetryAcrossVersion5$' ./internal/wal
  go test -C "$old" -overlay "$dir/overlay.json" -count=1 -v -run '^TestPreviousReviewReader$' ./internal/wal
)
```

The first test writes the buckets with the current code, and the second reads them with the old code.
The overlay adds the test file to the build only, so the old checkout doesn't change.
The subshell stops at the first failure and removes its temporary directory when it exits.
The test fails if the build it runs in knows version 5.

`TestSignInAcrossUpgrade` in `internal/compat` checks a browser sign-in that starts on a pod of the current code and ends on an older one, as it can during a rolling upgrade ([ADR 0091](adr/0091-browser-approval.md)).
The older pod runs commit `c610b2b0`, which doesn't know the sign-in for an approval.
It must complete an ordinary sign-in.
It must answer one for an approval with 400, log the reason `login schema version 2` and issue nothing.
The current code then completes a new sign-in for the same approval, as a control.
No release with accounts is such a build, so the test is skipped by default.
Run it after a change to the login cookie or the callback, in a clone that has the commit, with the servers that `just up` starts:

```sh
MARGIT_TEST_OLD_SIGNIN=1 go test -count=1 -race -tags e2e -v -run '^TestSignInAcrossUpgrade$' ./internal/compat
```

The test builds the commit from `git archive` in a temporary directory, so it changes nothing in the clone.
That build downloads no modules, and fails if the module cache lacks one.

A patch release must also share a bucket with the minor version before its own.
Before you tag `v0.2.1`, set `previousRelease` to the latest `v0.1.x` locally and run `go test -count=1 -race -tags e2e -run TestAdjacentReleases ./internal/compat`.

## When a run fails

Keep the v0.1 release branch locked.
Before retrying, recheck the lock and tip because rerunning failed jobs can skip `verify`.
If the trial is invalid or a fix needs a commit, [abandon the release](#abandon-a-release) instead.

Check publication before deleting anything or retrying a job.
An image can be public even if the draft is missing.

```sh
gh release view "$tag" --json isDraft --jq .isDraft
```

If it prints `false`, the release is published and must stay intact.
Fix a broken published release in the next version.
If the lookup fails, stop until an admin confirms whether a release or draft exists.

| Failed before publication | Do |
|---|---|
| `verify` | Investigate any existing image or draft. If only this attempt's Git tag exists, delete it, fix the cause and tag again. |
| `release` | Clean up only the unpublished attempt as described below. If the fix needs a commit, follow the abandonment procedure and start a new trial. |
| `attest-files`, any `attest-image` job or `publish` while still a draft | Choose "Re-run failed jobs" to reuse the same build outputs. Delete nothing. |

For an unpublished build failure, [check each package](#delete-an-image) even if only one push finished.
Remove the failed attempt's unshared versions first, then its draft if present and its Git tag before pushing again:

```sh
gh release delete "$tag"
git push origin ":refs/tags/$tag"
```

To create the tag again on another commit, also run `git tag -d "$tag"`.

### Abandon a release

Before unlocking for a fix, cancel all outstanding publication jobs and wait for them to stop.
Remove any unpublished tag, draft and image as above.
Leave published candidates intact.
Supersede any stability approval for the abandoned candidate on `main`.
Never rerun an abandoned release.

### Delete an image

An image is several package versions in GHCR, and most of them have no tag.
They are the index, the two platform images and their SBOMs, and the provenance attestation with its own index.
An untagged version can still be pulled by digest.
Repeat the inventory for `margit-store` and, for a two-image build, `margit-forge`.
If a push stopped before the tag appeared, match partial uploads by digest against the build log.
Keep any version shared with another release or whose ownership is uncertain.

1. Set `package` to the package under review.
   For a tagged image, list the digests that belong to it.
   Skip the attestation lines if the run failed before `attest-image`.

   ```sh
   package=margit-store
   image=ghcr.io/kimnorgaard/$package
   index="$(docker buildx imagetools inspect "$image:$tag" --format '{{.Manifest.Digest}}')"
   echo "$index"
   docker buildx imagetools inspect --raw "$image@$index" | jq -r '.manifests[].digest'

   # The attestation's index has the tag sha256-<hex>.
   attestation="$image:${index/:/-}"
   echo "$(docker buildx imagetools inspect "$attestation" --format '{{.Manifest.Digest}}')"
   docker buildx imagetools inspect --raw "$attestation" | jq -r '.manifests[].digest'
   ```

1. Find the version ID of each digest.
   Other releases have untagged versions in the same list, so match by digest and never by a missing tag:

   ```sh
   versions=/users/KimNorgaard/packages/container/$package/versions
   gh api --paginate "$versions" --jq '.[] | [.id, .name, (.metadata.container.tags | join(","))] | @tsv'
   ```

1. Delete only confirmed unshared versions of the failed attempt with `gh api -X DELETE "$versions/<id>"`.
   It needs a token with the `delete:packages` scope.

Never delete the image of a published release, except as [ADR 0058](adr/0058-image-package-sources.md) decides for `v0.0.0-alpha.1`.

## v0.1.0 and later

[ADR 0140](adr/0140-stable-release-tag.md) separates preparing the release tooling from declaring stability.
Before cutting the final candidate, run `.github/scripts/check-stability_test.sh` and `.github/scripts/release-tags_test.sh`.
The second test builds a small program twice in a temporary Git repository with GoReleaser publishing disabled.

1. Run the final candidate and record the duration.
   Check the [usual release conditions](#before-the-tag).
   Verify that the [release branch](#v010-release-branch) has stayed locked at the candidate commit throughout the trial.
   Resolve all critical and high findings before approval.
1. Prepare the `## v0.1.0 (<date>)` entry in `CHANGELOG.md` on `main`.
   Keep the candidate entry intact and exclude changes since the candidate.
   Merge the reviewed notes before recording acceptance of the stability ADR.
1. Follow the ADR process for `docs/adr/NNNN-v0.1.0-stability.md`.
   Record the trial duration, checks and unresolved findings on `main`.
   The maintainer may accept the ADR only while the branch remains locked at the tested commit.
   Declare the bucket formats and Storage API stable.
   After maintainer acceptance, the first four lines must have this form, with the actual number, candidate and full commit ID:

   ```text
   # NNNN. Stability of v0.1.0

   - Status: accepted
   - Approval: v0.1.0 v0.1.0-rc.N <40-character commit ID>
   ```

1. In a clean disposable checkout, fetch the latest published candidate and run its check.
   Use the highest published candidate number even if two tags share a commit.

   ```sh
   rc=v0.1.0-rc.N
   git fetch origin main "refs/tags/$rc:refs/tags/$rc"
   git tag -v "$rc"
   git switch --detach "refs/tags/$rc"
   commit=$(git rev-parse HEAD)
   REPO=KimNorgaard/margit SHA="$commit" .github/scripts/check-stability.sh
   ```

1. Stop on any failure.
   Check that the printed revision of `main` contains the reviewed approval and notes.
   Rebuild with `just image-sources` and `just release --snapshot`.
   Alpine packages can change since the trial.
   Recheck the lock and tip before signing.
1. Sign the candidate commit with the stable notes from the printed revision.
   Before pushing, recheck the trial conditions and CI.
   Check that the notes are complete and the signed tag points to both the approved commit and the locked tip.

   ```sh
   approval=<printed revision>
   tag=v0.1.0
   notes=$(mktemp)
   git show "$approval:CHANGELOG.md" | awk '/^## / { p = /^## v0[.]1[.]0 /; next } p' > "$notes"
   test -s "$notes" && git tag -s --cleanup=whitespace -m "margit $tag" -m "$(cat "$notes")" "$tag" "$commit"
   git tag -v "$tag"
   ```

   Push with `git push --no-follow-tags origin refs/tags/v0.1.0`.
   The workflow repeats the approval check and uses the pushed tag for release notes.
1. [Watch the run](#watch-the-run) and follow the post-release checks.
   Pin [the previous release](#previous-release) and golden files to `v0.1.0` on `main`.
   Run `just race` and `just e2e` with that baseline.
   Two adjacent minor releases must work on one bucket at the same time ([Spec 4](spec/04-formats.md#62-release-compatibility-policy)).
1. Before each subsequent release, fetch the previous stable tag and run `just breaking <previous-stable-tag>` without exemptions.
   Stop if `buf.yaml` contains `ignore_only`, even when `just breaking` passes.
   A failure blocks the release.
   This supplements the per-change check against `HEAD^1`.
   Later tag names still need a separate decision.
