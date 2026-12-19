# Changelog

Release notes for operators, newest first.
A pull request with a breaking change, or one that needs an operator to act on upgrade, adds its entry under Unreleased.
Before `v0.1.0`, any release may change formats, APIs, flags and configuration, and rolling upgrades are not supported ([ADR 0003](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0003-versioning.md)).
This includes the release candidates `v0.1.0-rc.N` ([ADR 0070](https://github.com/KimNorgaard/margit/blob/main/docs/adr/0070-release-candidates-for-v0.1.0.md)).

## Unreleased

### Known issues

- **Critical:** a client with read access, anonymous on a public repository, who gets code execution in `git upload-pack` can plant a hook in the pod's cache of that repository.
  The next push on that pod runs the hook, which commits ref updates of its own with the pusher's identity and rights ([#642](https://github.com/KimNorgaard/margit/issues/642)).
  It is fixed before `v0.1.0`.

### Buckets

- A bucket from `v0.0.0-alpha.1` works and doesn't need to be recreated.

### Upgrading from v0.0.0-alpha.1

- `serve` requires `-token-key-dir`, a directory with the [token keys](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#token-keys).
- `serve` also listens on `-admin-listen`, `:8081` by default, for probes and metrics.
  It has no authentication, so restrict who can reach it ([ports](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#ports-and-outbound-connections)).
- The bucket credentials must also allow listing and deleting objects, which maintenance needs ([credentials](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#credentials)).
- Nodes need Linux 5.19 or later with Landlock enabled, because every `git` process runs in a sandbox.
  A pod that can't apply the sandbox exits at startup ([git sandbox](https://github.com/KimNorgaard/margit/blob/main/docs/deployment.md#git-sandbox)).
- The cache volume must allow executing files.
  A pod with a `noexec` volume at `-cache-dir` exits at startup ([#374](https://github.com/KimNorgaard/margit/pull/374)).
- **Breaking:** a pod refuses to start on a Ceph RGW bucket with versioning or object lock, because RGW loses concurrent pushes there.
  A pod can still start there by chance, so a successful start doesn't prove that the bucket is safe.
  Use a bucket without either ([#549](https://github.com/KimNorgaard/margit/pull/549)).

### Upgrading from a build of main

The items about Linux, the cache volume and Ceph RGW above also apply to older builds of `main`.
The items below don't affect `v0.0.0-alpha.1`, which had no webhooks and stored no repositories.

- **Breaking:** a pod with a webhook secret under 32 bytes exits at startup.
  Replace it in its `secret_file` and in the receiver before you upgrade ([#491](https://github.com/KimNorgaard/margit/pull/491)).
- **Breaking:** manifests carry a checksum.
  Stop all old pods before you start new ones, because an old pod refuses a repository that a new pod has written to.
  After that write, you can't go back to an older build ([#540](https://github.com/KimNorgaard/margit/pull/540)).
- Check whether the path in `-cache-dir` contains `[`.
  If it does, older builds replaced the packs of repositories with 16 packs or more with an empty pack, and GC deletes the originals 7 days later.
  Stop all pods and copy the bucket before you upgrade, so the originals can be restored ([#565](https://github.com/KimNorgaard/margit/pull/565)).
- **Breaking:** a pod refuses an S3 `GET` reply without a `Content-Length` or an `ETag`.
  Behind a proxy that removes either header, it exits at startup, so configure the proxy to keep them ([#576](https://github.com/KimNorgaard/margit/pull/576)).
