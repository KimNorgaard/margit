# Limitations

What margit doesn't suit, and what it doesn't support yet.
margit is built for many small and medium repositories, written by people and bots at a modest rate, and served to Flux and Tekton on Kubernetes from S3 or GCS.
What margit leaves to other tools, such as issues and CI, is in [features.md](features.md#out-of-scope).

## Not a fit

These follow from the design and won't change.
The first two are [non-goals](architecture.md#non-goals).

- **Repositories larger than a pod's disk.**
  A pod serves a repository from a full local copy.
  A pod with an empty cache downloads the repository's whole pack set before it serves the first request, so large repositories also start slowly.
  Use a server with local disks, such as GitLab with Gitaly.
- **Object stores without conditional writes.**
  Every push is published by a conditional write on the repository's manifest.
  A pod refuses to start when its startup probe finds conditional writes missing or wrong ([ADR 0007](adr/0007-cas-probe.md)).
- **Hiding branches or paths from people who can read the repository.**
  The repository is the read boundary.
  Under Git protocol v2, anyone who can read a repository can fetch any object in it by ID, including objects from deleted branches ([ADR 0027](adr/0027-protocol-v2-wants.md)).
  Split the content into separate repositories, or use Gerrit.
- **Atomic changes across repositories.**
  Each repository has its own manifest and log, and nothing updates two at once.
- **A single small server.**
  margit needs an object store and is built to run as several pods.
  It runs against a single-node S3-compatible store, as the tests do, but on one machine with a disk, Gitea is simpler to run.

## Not supported yet

These can be added without giving up margit's goals, and most have a planned feature.

| Gap | Today | Plan |
|---|---|---|
| Many concurrent writers on one repository | Every push is one conditional write on the repository's manifest. Many writers at once, such as bots updating image tags, conflict and retry. | Measure the limit ([#209](https://github.com/KimNorgaard/margit/issues/209)). A merge queue, under [Later](features.md#later). |
| Very many repositories | The webhook sweep reads every matching manifest every 10 seconds, and compaction reads every manifest every minute, so store requests grow with the repository count. | Measure the limit ([#209](https://github.com/KimNorgaard/margit/issues/209)). A change feed in the bucket ([event delivery](architecture.md#event-delivery)). |
| Removing pushed data, such as a leaked secret or personal data | History is kept. Compaction copies every object into the pack that replaces the old ones, so a pushed object stays in the repository ([ADR 0029](adr/0029-compaction-and-gc.md)). | Purge, phase 2 ([#147](https://github.com/KimNorgaard/margit/issues/147)). Rotate leaked secrets first ([SECURITY.md](../SECURITY.md)). |
| Deleting a repository | No command or endpoint deletes one. | Delete, restore and archive, under [Later](features.md#later). |
| Teams and relationship-based authorization | The built-in authorizer knows visibility and token scopes. | OpenFGA, teams and members, phase 2 ([#31](https://github.com/KimNorgaard/margit/issues/31), [#32](https://github.com/KimNorgaard/margit/issues/32)). |
| Ref policy: protected branches, required approvals and status checks, CODEOWNERS, signed commits | Not enforced. | Phase 3, and more signature formats in phase 4 ([features.md](features.md)). |
| SSH | Smart HTTP only. | Phase 4 ([#45](https://github.com/KimNorgaard/margit/issues/45)). |
| Git LFS | Not supported. | Phase 4 ([#48](https://github.com/KimNorgaard/margit/issues/48)). |
| SHA-256 repositories | SHA-1 only. | Not planned yet. |
| Pull requests and a web UI | Not available. | Phases 5 and 6 ([#51](https://github.com/KimNorgaard/margit/issues/51), [#53](https://github.com/KimNorgaard/margit/issues/53)). |
| Forks that share packs | Not available. | Under [Later](features.md#later). |
