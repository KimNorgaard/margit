# Limitations and scale

margit is built for organizations running hundreds to low thousands of small-to-medium repositories (typically around 50 MiB, up to 1 GiB) on Kubernetes over S3 or Google Cloud Storage.
Some constraints follow permanently from that architecture, while others are current gaps on the roadmap.

## Architectural non-fits

These boundaries are consequences of storing repositories in object storage with disposable pod caches and will not change:

- **Repositories larger than a pod's local disk.**
  Each pod serves Git requests from a full bare copy on its cache volume, and a cold cache downloads the repository's entire pack set before answering the first request.
  Multi-gigabyte monorepos belong on disk-backed servers such as GitLab with Gitaly.
- **Object stores without atomic conditional writes.**
  Every ref update commits via compare-and-swap on `repos/<id>/manifest`.
  `margit-store` probes conditional writes at startup and exits if `If-Match` or `If-None-Match: *` behaves incorrectly.
  Never enable bucket versioning or Object Lock on Ceph RGW, where concurrent conditional writes silently drop pushes ([#543](https://github.com/KimNorgaard/margit/issues/543)).
- **Per-branch read permissions.**
  The repository is the read boundary.
  Under Git protocol v2, anyone allowed to read a repository can fetch any object in its pack files by SHA-1, including commits from deleted branches.
  Put sensitive material in a separate repository or use Gerrit.
- **Cross-repository atomic transactions.**
  Each repository has an independent manifest and WAL; nothing commits across two repositories at once.
- **Single-node hobby servers.**
  If you have one machine with a local SSD and do not need stateless multi-pod failover, Gitea or Forgejo is simpler to operate.

## Features not built yet

| Area | Current state | Planned |
|---|---|---|
| Transport | Smart HTTP and [optional SSH](../how-to/authentication.md#enable-git-over-ssh) | `ssh-mldsa87-p384` user signatures ([#45](https://github.com/KimNorgaard/margit/issues/45)) |
| Large binary assets | Standard Git packs only | Git LFS with presigned object-store transfers ([#48](https://github.com/KimNorgaard/margit/issues/48)) |
| Hash algorithm | SHA-1 repositories only (with collision detection) | SHA-256 not scheduled |
| Authorization | Built-in visibility and token/group scopes (`read`, `write`, `admin`, `check`, `status`, `host:admin`) | Relationship-based access control (ReBAC) and teams via OpenFGA ([#31](https://github.com/KimNorgaard/margit/issues/31), [#32](https://github.com/KimNorgaard/margit/issues/32)) |
| Branch policy and reviews | Protected branches block force-pushes and deletions and enforce [existing SSH signer pins](../how-to/webhooks-and-checks.md#required-ssh-signatures). From `v0.1.0-rc.4`, operators can enable review and require approvals and CI checks. Keep browser approvals and merges off in production until the [rollout requirements](https://github.com/KimNorgaard/margit/blob/main/docs/review-workflow.md#production-rollout) are met | Reviewed changes milestone, `CODEOWNERS` ([#42](https://github.com/KimNorgaard/margit/issues/42)), adding SSH signer pins and other signature formats ([#37](https://github.com/KimNorgaard/margit/issues/37), [#47](https://github.com/KimNorgaard/margit/issues/47)) |
| Removing leaked objects or deleting repositories | Compaction preserves all historical Git objects, and no command deletes a repository yet | Admin object purge ([#147](https://github.com/KimNorgaard/margit/issues/147)) and soft-delete with retention |

## Scale targets and benchmark summary

margit's storage layer is tested (`just perf`) against a synthetic GitOps workload using 3 `margit-store` pods (`GOMEMLIMIT=2GiB`, 20 GiB cache budget) talking to VersityGW through a proxy adding 20 ms of first-byte latency per store request.

| Dimension | Design target | Measured behavior |
|---|---|---|
| Repository pack size | 50 MiB typical, 1 GiB max | Cold-cache pod downloads the pack set before its first response; `/readyz` answers within seconds of startup |
| Refs per repository | 10,000 | Linear ref validation; manifest size capped at 2 MiB |
| Concurrent clones | 50 concurrent clones, 10 fetches/s | Default `-max-reads=16` serves 50 concurrent clones of a 50 MiB repository without `429` rejections; raise `-max-reads` or add pods for 1 GiB repositories |
| Repositories per deployment | 1,000 | With `-sweep-workers=16`, the 10-second webhook sweep finishes in ~5.7 s at 1,000 repositories (crossing 10 s around ~1,700 repositories), and the 60-second maintenance sweep finishes in ~3.3 s |
| 24-hour soak (3 pods, 100 idle repos + 1 active 50 MiB repo) | Flat goroutines and file descriptors | Over 100,000 pushes and continuous 10/s polling, goroutines stayed at 35–67, open files at 22–40, live packs at 74–86, and peak pod RSS at 99 MiB (138 MiB typical with `git` children, 257 MiB max spike) |
| Request tracing (`-trace-percent=1`) | Negligible overhead | No measurable median latency increase on pushes or merges at 1% sampling |

## Write throughput and contention

Every push to a repository updates that repository's single manifest via conditional `PUT`, regardless of how many `margit-store` pods run behind your ingress.
Adding pods scales read concurrency and availability, not single-repository write rate:

- **One branch (~1 update/s):** a single pipeline bot pushing sequentially to a branch succeeds without retries.
  Two concurrent bots sharing one branch begin retrying non-fast-forward rejections; at five or more concurrent writers on the same branch, p95 latency exceeds 15 seconds and bots must back off with jitter.
  Give high-frequency pipelines separate repositories or batch updates per run.
- **Disjoint branches on one repository:** when writers push to separate branches, `margit-store` retries lost manifest CAS writes server-side (up to 5 retries within 10 s).
  With 3 pods and 20 writers on separate branches, earlier builds measured about 4 to 5 pushes/s without a review index (p95 of 5.0 to 5.5 seconds) and 2.3 to 2.6 pushes/s with review enabled (p95 of 10 to 13 seconds).
  [Two later runs with review enabled](https://github.com/KimNorgaard/margit/pull/1412) on Alpine with Git 2.56.1 and VersityGW reached about 4.5 updates/s.
  The p95 for a complete update, including fetch, local commit, push and retries, was 6.9 to 7.1 seconds.
- **Google Cloud Storage (~1 push/s per repository):** GCS rate-limits overwrites of a single object key to roughly 1 write per second.
  Plan for at most 1 push per second per repository across all branches on GCS, or use an S3 backend for write-heavy repositories.
- **Slow clone readers:** a fetch holds its repository's shared cache lock on that pod while streaming pack data.
  When a push waits for the exclusive lock, `margit-store` disconnects readers slower than roughly 128–245 KiB/s, bounding the maximum delay a slow reader can impose on that pod (~6 minutes for 40 MiB, up to ~2.3 hours for 1 GiB).

## Web UI and API bounds

`margit-forge` bounds memory and response times on every route:

- Each forge pod serves up to 16 repository, commit, or pull request pages concurrently (plus 8 concurrent image or raw-file streams) and returns HTTP `503` when full.
- Directory views list up to 1,000 entries; text previews and commit or pull request patches render up to 1 MiB (diffs over 20,000 lines or 1,000 files render as plain text); images and raw downloads cap at 5 MiB.
- Pull request versions compare up to 250 commits and 300 changed files, and repositories with review enabled refuse a single push that introduces more than 1,000 new commits.
