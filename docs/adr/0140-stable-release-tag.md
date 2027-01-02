# 0140. Approve the v0.1.0 tag after the final candidate runs

- Status: accepted, the branch used for the v0.1.0 trial superseded by [0150](0150-release-branch.md)
- Date: 2027-01-01
- Feature: none, [stable tag check #1513](https://github.com/KimNorgaard/margit/issues/1513)
- Supersedes only the unconditional refusal of `v0.1.0` in [ADR 0070](0070-release-candidates-for-v0.1.0.md#tags).

## Context

[ADR 0070](0070-release-candidates-for-v0.1.0.md#from-rc-to-v010) requires the stable tag to name the final candidate commit.
The release workflow runs the scripts from that commit.
Changing the scripts after the trial leaves the tested commit unable to publish.
The tag name matters too.
[rc.3](https://github.com/KimNorgaard/margit/releases/tag/v0.1.0-rc.3) rebuilt rc.2 from the same commit with different release notes.

## Decision

1. Ship the name change and approval check together before cutting the final candidate.
   `check-tag-name.sh` recognizes one additional name, `v0.1.0`.
   Keep the [ADR 0015](0015-release-pipeline.md) signature, commit and publication checks.
1. After the trial, a maintainer reviews a separate ADR declaring the bucket formats and Storage API stable.
   It records the actual trial duration, confirms no bucket format, Storage API or configuration change merged since the candidate and lists any unresolved findings.
   An open critical or high finding blocks approval.
1. Before signing, the maintainer runs the same approval check that the read-only `verify` job in `.github/workflows/release.yml` runs on a stable tag push.
   Both read a fresh snapshot of `main` as data and run only the candidate's scripts.
   They require exactly one `docs/adr/NNNN-v0.1.0-stability.md` with status `accepted` and an explicit approval naming `v0.1.0`, the latest published candidate tag and its full commit ID.
   The check compares that commit with the candidate tag target and the intended release commit.
   On push, `verify-tag.sh` also checks that the signed stable tag points directly to that commit.
   Missing, ambiguous or inconsistent evidence [fails closed](../principles.md#fail-closed).
1. The maintainer rebuilds the candidate image and rechecks the trial conditions before pushing.
   Alpine packages can change between builds.
   If a build fix needs a commit, cut and test a new candidate.
   The signed stable tag takes its notes from the reviewed `v0.1.0` changelog entry on the approval revision of `main`.
   GoReleaser uses the pushed tag and its message, so the candidate keeps its own notes.

## Alternatives

- Tag the stability ADR commit. This changes the revision after the trial.
- Accept a signed stable tag alone. An admin could publish before the stability decision.

## Consequences

- The release tag contract widens without breaking existing releases or changing storage formats.
  This decision alone authorizes no release.
- After publication, pin `previousRelease` and the golden files to `v0.1.0` on `main`, as for [rc.5](https://github.com/KimNorgaard/margit/pull/1522).
  Run the [compatibility checks](../releasing.md#previous-release) against that baseline.
- For subsequent releases, fetch the previous stable tag and run [just breaking](0008-protobuf-formats.md) against it before tagging.
  A failure blocks release.
  [ADR 0053](0053-ci-drift-checks.md) still checks each change against `HEAD^1`.
  Its one-PR exceptions cannot waive the release check.
- Test approval and refusal with local fixtures and rehearse both tags on one commit without publishing.
  Build the candidate before adding the stable tag.
  Check each version, its notes and its prerelease status.
