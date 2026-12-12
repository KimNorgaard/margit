# 0027. Wants under protocol v2

- Status: proposed
- Date: 2026-12-12
- Feature: Smart HTTP (clone, fetch, push) (phase 1), [#11](https://github.com/KimNorgaard/margit/issues/11)
- Supersedes: the want check in "Pods and manifests" in [0017](0017-clone-and-fetch.md)

## Context

[ADR 0017](0017-clone-and-fetch.md) says `upload-pack` refuses a want that is no longer a ref tip, so a client can only fetch what a ref names.
That is wrong for both protocol versions over HTTP, where margit runs `git upload-pack --stateless-rpc` ([#165](https://github.com/KimNorgaard/margit/issues/165)).
Under protocol v0 in that mode, `check_non_tip` in git's `upload-pack.c` accepts any want that a current ref reaches.
Under protocol v2, `parse_want` accepts any object present in the repository and checks no ref, whatever `uploadpack.allow*SHA1InWant` says.
[#148](https://github.com/KimNorgaard/margit/pull/148) already decided how margit handles this, in `SECURITY.md` "Data exposure" and [Spec 8](../spec/08-git-http.md) section 5, and this ADR records that decision.

## Decision

- margit runs stock `git upload-pack` and adds no check of its own on wants.
- Under protocol v0, a want that no current ref reaches fails, and the client can retry.
  This covers a ref rewound or deleted between the advertisement and the negotiation request.
- Under protocol v2, a reader can fetch any object in the repository's live packs by its ID, including objects no ref reaches.
- The repository is the read boundary.
  A reader who may read the repository may read every object in it.
- `uploadpack.allowTipSHA1InWant`, `uploadpack.allowReachableSHA1InWant` and `uploadpack.allowAnySHA1InWant` keep git's defaults.
- A future feature that restricts some refs from some readers must check that every want is reachable from refs the reader may read, as Spec 8 section 5 requires.
  Stock `git upload-pack` under protocol v2 doesn't do that check.
- Removing a leaked object is [purge (#147)](https://github.com/KimNorgaard/margit/issues/147), in phase 2.

This follows common practice, as #148 checked in the sources of Gitaly, Gitea and JGit.
GitLab (Gitaly) and Gitea set `uploadpack.allowAnySHA1InWant=true`, so they serve objects no ref reaches under both versions.
JGit's `UploadPack` applies a request policy under both versions, and Gerrit configures it to check wants against the refs the caller may read, because Gerrit has per-ref read permissions.
GitHub's behavior is unverified.

## Alternatives

- **Check every want's reachability in margit.**
  It would stop readers added later from fetching objects that no ref reaches, but margit would parse v2 fetch requests and walk history on every fetch.
  That breaks the rule that git's commands negotiate and margit parses only framing ([principles](../principles.md#follow-git-and-common-practice)), and purge (#147) removes those objects for every reader.
- **Serve only protocol v0.**
  v0 limits wants to objects a ref reaches, but it loses v2's ref filtering, and the protocol v2 requirement in ADR 0017 would go.
- **Wait for the next ADR that touches fetch, as #165 first proposed.**
  None is planned in phase 1, and readers of ADR 0017 would keep a false security claim until then.

## Consequences

- No code, format or contract changes, and nothing breaking.
  The behavior is the one margit has had since ADR 0017, now described correctly.
- ADR 0017's status names this ADR for the superseded paragraph.
- `SECURITY.md` and Spec 8 section 5 already describe this behavior and don't change.
- Verified against `upload-pack.c` on git's `master` branch.
  No test is added, because margit adds no behavior to test.
