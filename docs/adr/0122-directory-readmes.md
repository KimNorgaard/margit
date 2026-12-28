# 0122. READMEs of all directories

- Status: accepted
- Date: 2026-12-28
- Feature: Web UI, [#53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for where a README is shown: "also as the README of the root directory" in [0103](0103-rendered-repository-text.md#decision)

## Context

The web UI shows a README below the files of the root directory only.
Repositories with many modules, such as Terraform modules or Helm charts, document each one in the README of its directory.
A visitor has to find and open that file.
[ADR 0103](0103-rendered-repository-text.md) allows formatted Markdown for the root README and for the page of a file, and doesn't cover other directories.

## Decision

The page of every directory shows its README below the files, in the same way as the root directory.

- The names, their order of preference, the 1 MiB limit, the time limit of 5 seconds and the message for a README that can't be read stay the same.
- Markdown has the profile `file` of ADR 0103, with the same filter and limits.
  Relative links and images start at the directory of the README, as they do on the page of that file.
- Only the listed directory counts.
  A directory without a README doesn't show the one of its parent.

## Alternatives

- A link to the README saves a storage call, but the file is already in the list right above it.
- Showing the nearest README of a parent directory would describe another directory than the page does.

## Consequences

- The page of a directory with a README makes one more storage call, and formats one more text in the child process of ADR 0103.
  That is what the root directory costs today, and the limits on pages and on formatting apply.
- No format, route or public contract changes, and nothing breaks.
- Tests cover a README in a directory, its relative links and images, a directory without one, and a README that can't be read.
