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
  A pod refuses to start when its startup probe finds conditional writes missing or wrong ([ADR 0007](adr/0007-cas-probe.md), [ADR 0062](adr/0062-probe-concurrent-writers.md)).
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
| Many concurrent writers on one repository | Every push is one conditional write on the repository's manifest. A push that loses that write to a push on other refs retries it, up to 5 times within 10 seconds ([ADR 0043](adr/0043-disjoint-cas-retry.md)), so 5 or more bots on their own branches reach about 4 to 5 pushes per second on one repository with 3 pods. One branch takes about 1 update per second. Two concurrent bots on one branch already retry, and from 5 on p95 latency passes 15 seconds ([performance.md](performance.md#pushes-on-one-repository)). On GCS, plan for 1 push per second on one repository, because GCS throttles faster writes to one object ([performance.md](performance.md#limits-for-operators)). | A merge queue, under [Later](features.md#later). |
| Very many repositories | The webhook and maintenance sweeps read 16 repositories at once by default. At 1,000 repositories the webhook sweep takes about 6 seconds against its 10-second interval, and passes it at about 1,700 repositories ([performance.md](performance.md#many-repositories)). Each idle repository costs about 7 manifest GETs and 6 cursor GETs a minute. | A change feed in the bucket ([event delivery](architecture.md#event-delivery)). |
| Slow clones of large repositories | A fetch holds its repository's lock on its pod until the client has read the response. After a push, a client that reads slowly delays other requests for that repository on that pod, until it falls below about 128 to 245 KiB per second, depending on the socket's send buffer, and loses the clone ([ADR 0065](adr/0065-cache-lock-waits.md), [ADR 0067](adr/0067-tight-deadline-and-send-buffer.md)). For a 1 GiB repository that can take about 2.3 hours. With no push waiting, a client slower than about 16 to 25 KiB per second can lose the clone too ([ADR 0069](adr/0069-slow-readers-under-the-stall-deadline.md)). | Per-request ref views that share one object directory ([architecture.md](architecture.md#local-cache)). |
| Removing pushed data, such as a leaked secret or personal data | History is kept. Compaction copies every object into the pack that replaces the old ones, so a pushed object stays in the repository ([ADR 0029](adr/0029-compaction-and-gc.md)). | Purge ([#147](https://github.com/KimNorgaard/margit/issues/147)). Rotate leaked secrets first ([SECURITY.md](../SECURITY.md)). |
| Deleting a repository | No command or endpoint deletes one. | Delete, restore and archive, under [Later](features.md#later). |
| Teams and relationship-based authorization | The built-in authorizer knows visibility and token scopes. | OpenFGA, teams and members ([#31](https://github.com/KimNorgaard/margit/issues/31), [#32](https://github.com/KimNorgaard/margit/issues/32)). |
| Ref policy: protected branches, required approvals and status checks, CODEOWNERS, signed commits | A ref policy, set through the Storage API, protects exact branches from force pushes and deletion, and can require approvals and status checks. Both need review enabled in the repository, which no release can do yet, so a branch that requires either can't move. CODEOWNERS and signed commits are not enforced. | Reviewed changes, Relationship-based access and policy, and Git compatibility ([features.md](features.md)). |
| SSH | Smart HTTP only. | Git compatibility ([#45](https://github.com/KimNorgaard/margit/issues/45)). |
| Git LFS | Not supported. | Git compatibility ([#48](https://github.com/KimNorgaard/margit/issues/48)). |
| SHA-256 repositories | SHA-1 only. | Not planned yet. |
| Repository browsing limits and merging in the browser | The [web UI](deployment.md#web-ui) lists the directories of public repositories, and of private ones after [sign-in](deployment.md#sign-in), up to 1,000 entries or 1 MiB of names and links per directory. It previews UTF-8 text up to 1 MiB and images up to 5 MiB. Other files show only their size. Raw files and downloads are limited to 5 MiB. Text that takes too long to format or color is shown as it is. Markdown files show images from the same repository and link to external ones. Mermaid diagrams are shown as code. It accepts URLs up to 8 KiB and shows the last 16 path components. Organization listings stop after ten API pages. Each page can require another scan of the organization, including private repositories. Even the first page can exceed the 40-second deadline. Open a known repository directly in that case. Each forge serves up to 16 organization, ref, directory, file, history, commit or pull request pages concurrently and returns 503 when all slots are busy. History shows up to 30 commits per page. If JSON escaping pushes a page over 16 MiB, use Git to continue. Commit pages preview up to 1 MiB of the message and link up to 100 parents. The UI shows patches up to 1 MiB, and those over 20,000 lines or 1,000 files as one text. Storage can classify large text files as binary. With the [pull request API](deployment.md#pull-request-api) on, signed-in users can list pull requests and read current and earlier versions. Versions and comments are listed 30 per page. The pages omit the names of the opener and comment authors. Each version shows up to 250 commits, newest first, and a diff up to 1 MiB. The list of changed files shows up to 300 files, with a diff of one text file at a time, up to 1 MiB. The [pull request forms](deployment.md#pull-request-forms) are off by default. Only the opener can edit the description. [Opening and refreshing](deployment.md#forms-to-open-and-refresh) require a forge credential and registration in storage. Registration and [approval links](deployment.md#approval-links) need review enabled in the repository, which no release can do yet. The [browser merge form](deployment.md#merge-in-the-browser) needs storage confirmation. Keep it off pending [verification](https://github.com/KimNorgaard/margit/issues/1427). | Browser merge ([#51](https://github.com/KimNorgaard/margit/issues/51)). |
| Browser sessions that renew or follow group changes | A web UI session ends 8 hours after sign-in. Its scopes are fixed at sign-in, so a user removed from a group at the IdP keeps read access, and can still use the [pull request forms](deployment.md#pull-request-forms), until the session ends or an operator [revokes it](deployment.md#ending-sessions). Signing out leaves the IdP session alone, so the next sign-in may not ask for a password ([ADR 0075](adr/0075-browser-sessions.md)). | Not planned yet. |
| Forks that share packs | Not available. | Under [Later](features.md#later). |
