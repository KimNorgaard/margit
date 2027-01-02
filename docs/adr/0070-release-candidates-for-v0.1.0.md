# 0070. Release candidates for v0.1.0

- Status: accepted, unconditional refusal of `v0.1.0` superseded by [0140](0140-stable-release-tag.md), the branch used for the v0.1.0 trial superseded by [0150](0150-release-branch.md)
- Date: 2026-12-19
- Feature: none, supersedes the tag rule of Versioning and compatibility policy ([#8](https://github.com/KimNorgaard/margit/issues/8)) and Release pipeline ([#9](https://github.com/KimNorgaard/margit/issues/9)), [#669](https://github.com/KimNorgaard/margit/issues/669)

## Context

[ADR 0003](0003-versioning.md) makes every release before `v0.1.0` a pre-release of `0.0.0`, and releases `v0.1.0` only when a new ADR declares the bucket formats and the Storage API stable.
[ADR 0015](0015-release-pipeline.md) refuses every tag that isn't `v0.0.0-<pre-release>`.
The next release is meant to show whether the formats and the Storage API are ready to be declared stable.
A `v0.0.0-` tag doesn't say that, and no tag that says it is allowed.

## Decision

### Tags

- `verify` in `.github/workflows/release.yml` accepts two tag forms.

  | Form | Example | Rule |
  |---|---|---|
  | `v0.0.0-<pre-release>` | `v0.0.0-alpha.2` | Unchanged from ADR 0015 |
  | `v0.1.0-rc.N` | `v0.1.0-rc.1` | `N` is a positive integer without a leading zero |

- `v0.1.0-rc.0`, `v0.1.0-rc`, `v0.1.0-rc.01`, other `v0.1.0-` pre-releases and `v0.1.0` itself are refused.
- `.github/scripts/check-tag-name.sh` implements the rule, and `check-tag-name_test.sh` tests both forms.

### Release candidates

- A `v0.1.0-rc.N` is a pre-release and follows the "Before v0.1.0" rules of ADR 0003.
  It has no compatibility with any other release, upgrades use `Recreate`, and its release notes say when buckets must be recreated.
- Any change may merge to `main` between rcs, including a change to a bucket format, the Storage API or the configuration.
  Such a change ships in the next rc, and that rc's release notes name it.
- After `v0.1.0-rc.1`, the admin tags only rcs.
  `check-tag-name.sh` checks a name without the list of earlier tags, so it still accepts `v0.0.0-` tags.
- The "From v0.1.0" rules of ADR 0003 and ADR 0008, such as `buf breaking` against the previous release, start at `v0.1.0` and not at an rc.

### From rc to v0.1.0

- `v0.1.0` is tagged only after a separate ADR declares the bucket formats and the Storage API stable.
  That ADR is the one ADR 0003 asks for, and it allows the `v0.1.0` tag.
- That ADR is written only when the last rc has run and two conditions hold.
  No change to a bucket format, the Storage API or the configuration has merged to `main` since that rc's tag.
  No critical or high finding is open.
  This ADR sets no minimum time.
  The stability ADR states how long the last rc ran.
- `v0.1.0` tags the commit of the last rc.
  A change that must ship in `v0.1.0` ships in a new rc first.

### Relation to ADR 0003 and ADR 0015

This ADR supersedes the sentence "Until margit is declared stable, every release is a pre-release of `0.0.0`" in ADR 0003 and the tag name rule in `verify` in ADR 0015.
Their other rules still hold.
When this ADR is accepted, their status lines name the superseded parts.

## Alternatives

- **Keep `v0.0.0-rc.N`.**
  It reads as a candidate for `0.0.0`, which is never released.
- **Declare stability in this ADR.**
  The declaration would come before any rc has run, so the rc could no longer change a format.
- **Supersede all of ADR 0003.**
  Only its tag rule changes, and restating the rest copies text that doesn't change.
- **Allow `v0.1.0-rc.0`.**
  Numbering from 1 is the common convention, and `rc.1` reads as the first candidate.
- **Set a minimum run time for the last rc.**
  No time can be justified before any rc has run, so the stability ADR records the time instead.

## Consequences

- No format changes.
  The release tag contract of ADR 0015 widens, and nothing is breaking.
- `v0.1.0-rc.N` sorts above every `v0.0.0-` pre-release under SemVer and below `v0.1.0`.
- GoReleaser's `prerelease: auto` marks an rc as a pre-release on GitHub, as it does for `v0.0.0-` tags.
- Spec 4 §6.2, `docs/releasing.md`, `CHANGELOG.md` and the comment in `check-tag-name.sh` describe both tag forms in the change that implements this ADR.
- Tested by `check-tag-name_test.sh` in the release workflow, and by the `v0.1.0-rc.1` tag push.
