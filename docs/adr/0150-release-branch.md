# 0150. Keep the v0.1.0 trial on a release branch

- Status: proposed
- Date: 2027-01-02
- Feature: none, release policy [#8](https://github.com/KimNorgaard/margit/issues/8) and tag verification [#1513](https://github.com/KimNorgaard/margit/issues/1513)

## Context

[ADR 0070](0070-release-candidates-for-v0.1.0.md#from-rc-to-v010) counts changes on `main` when deciding whether the last candidate can become v0.1.0.
A v0.2.0 API change there would require another candidate even if the release code stayed the same.
[rc.6](https://github.com/KimNorgaard/margit/releases/tag/v0.1.0-rc.6) already checks its ancestry against `main` and reads its [stability approval](0140-stable-release-tag.md) there.

## Decision

- Protect `release/v0.1` with the same rules as `main` and create it at the verified rc.6 commit `ce592472af225a66924be7ef8cbf62f01f228381`.
  Verify the branch tip, required checks and CodeQL coverage before opening `main` to v0.2.0 contract changes.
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
  To admit a fix, first abandon the candidate, cancel outstanding publication jobs and remove any unpublished tag and draft under the release procedure.
  Never rerun an abandoned release.
  Restore the lock at the new tip before testing a new candidate.
  Before signing or rerunning a job, verify the lock and tip again.
  Any interruption of the lock invalidates the trial.
- Verify the locked tip against the candidate and record the commit ID for each result.
  Require push CI and CodeQL on that commit, and dispatch fuzz, vulnerability and image package checks on the release branch when scheduled runs cover a different commit.
  Repeat the rebuild in [the release procedure](../releasing.md) before signing.
- rc.6 remains an ancestor of `main` and uses its original scripts.
  Before cutting any later v0.1.0 candidate, change its tag verifier on the release branch to require the exact tip of `release/v0.1` for that candidate and its stable tag.
  Keep the signature, approval and publication checks.
  This replaces only the ancestry rule in [ADR 0015](0015-release-pipeline.md) for those tags.

## Alternatives

- A separate v0.2.0 branch postpones integration with the default branch and requires a second set of development checks.

## Consequences

- This supersedes the branch used for the trial in ADRs 0070 and 0140.
  It changes no bucket format, API or configuration.
- For the transition, configuration covers deployment inputs, their defaults and validation.
  The new CLI options and rejection of a flag as a host value ([#1580](https://github.com/KimNorgaard/margit/pull/1580)) affect command invocation.
  Moving the SSH link ([#1576](https://github.com/KimNorgaard/margit/pull/1576)) preserves the setting, default and destination.
  Neither changes how operators configure a server.
- Test the release procedure against the published candidate without pushing a tag.
  Before a later candidate, test that the verifier rejects a development commit, a stale tip and an unavailable branch.
