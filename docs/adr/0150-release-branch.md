# 0150. Keep the v0.1.0 trial on a release branch

- Status: accepted
- Date: 2027-01-02
- Feature: none, release policy [#8](https://github.com/KimNorgaard/margit/issues/8) and tag verification [#1513](https://github.com/KimNorgaard/margit/issues/1513)

## Context

[ADR 0070](0070-release-candidates-for-v0.1.0.md#from-rc-to-v010) counts changes on `main` when deciding whether the last candidate can become v0.1.0.
A v0.2.0 API change there would require another candidate even if the release code stayed the same.
[rc.6](https://github.com/KimNorgaard/margit/releases/tag/v0.1.0-rc.6) already checks its ancestry against `main` and reads its [stability approval](0140-stable-release-tag.md) there.

## Decision

- Protect `release/v0.1` with the same rules as `main` and create it at the verified rc.6 commit `ce592472af225a66924be7ef8cbf62f01f228381`.
  Before any v0.2.0 contract change on `main`, verify the branch tip, required checks and CodeQL coverage.
  In the same window, change `verify-tag.sh` on `main` to require the exact release tip for every v0.1.0 candidate and stable tag.
  A tag runs the verifier from its own commit.
  Record the last `main` commit before the switch and review all merges since rc.6 through that commit under ADR 0070.
  A disqualifying change still requires a new candidate.
- After the switch, apply the trial to `release/v0.1` alone.
  Accept only release fixes there through reviewed pull requests.
  The first release change must enable push CI and the applicable backend checks on this branch before another candidate.
  Port applicable fixes to `main` separately.
  Never merge development work back into the release branch.
- Tag v0.1.0 only at the tested commit, which must still be the tip of `release/v0.1`.
  Any advance requires a new candidate and trial.
  Keep the maintainer's stability decision, trial duration, findings review and release notes on `main` under ADR 0140.
  An active GitHub ruleset blocks all branch updates without bypass or expiry from branch creation through publication, including failed runs.
  Accept a stability ADR only under this lock.
  Before unlocking for a fix, cancel outstanding publication jobs, remove any unpublished tag and draft under the release procedure and supersede any approval of the abandoned candidate on `main`.
  Never rerun an abandoned release.
  Restore the lock at the new tip before testing a new candidate.
  Before signing or rerunning a job, verify the lock and tip again.
  Any interruption of the lock invalidates the trial.
- Verify the locked tip against the candidate and record the commit ID for each result.
  Require push CI and CodeQL on that commit, and dispatch fuzz, vulnerability and image package checks on the release branch when scheduled runs cover a different commit.
  Repeat the rebuild in [the release procedure](../releasing.md) before signing.
- rc.6 remains an ancestor of `main` and uses its original scripts.
  Historical scripts cannot enforce the branch check, so the administrator must compare the tag target with the locked tip before pushing.
  Before cutting any later v0.1.0 candidate, install the same exact-tip verifier on the release branch.
  Keep the signature, approval and publication checks.

## Alternatives

- A separate v0.2.0 branch postpones integration with the default branch and requires a second set of development checks.

## Consequences

- This supersedes the ancestry rule of [ADR 0015](0015-release-pipeline.md) for new v0.1.0 verifiers and the trial branch in ADRs 0070 and 0140.
  It restricts publication without breaking the bucket format, Storage API or configuration contract.
- For the transition, configuration covers deployment inputs, their defaults and validation.
  The new CLI options and rejection of a flag as a host value ([#1580](https://github.com/KimNorgaard/margit/pull/1580)) affect command invocation.
  Moving the SSH link ([#1576](https://github.com/KimNorgaard/margit/pull/1576)) preserves the setting, default and destination.
  Neither changes how operators configure a server.
- Test the release procedure against the published candidate without pushing a tag.
  Test that both new verifiers reject a development commit, a stale tip and an unavailable branch.
