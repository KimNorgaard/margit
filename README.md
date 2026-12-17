<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/svg/lockup/margit-lockup-horizontal-light.svg">
    <img alt="margit" src="docs/brand/svg/lockup/margit-lockup-horizontal-navy.svg" height="150">
  </picture>
</h1>

[![CI](https://github.com/KimNorgaard/margit/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/KimNorgaard/margit/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/KimNorgaard/margit/badge)](https://scorecard.dev/viewer/?uri=github.com/KimNorgaard/margit)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/17946/badge)](https://www.bestpractices.dev/projects/17946)

margit is a Git server that keeps repositories in S3.
Server pods are stateless and the bucket is the only storage they need.
Authorization and ref policy run inside the server, and a pull request layer can be deployed separately on top.

The feature set is narrow and opinionated.
It covers what I needed and couldn't get from existing servers.

## Status

margit is under development and not ready for use.
Phase 1 is being built.

| Phase | Milestone | Status |
|---|---|---|
| 0 | [Foundations](https://github.com/KimNorgaard/margit/milestone/1) | Done |
| 1 | [Core storage](https://github.com/KimNorgaard/margit/milestone/2) | In progress |
| 2 | [ReBAC and lifecycle](https://github.com/KimNorgaard/margit/milestone/3) | Planned |
| 3 | [Ref policy](https://github.com/KimNorgaard/margit/milestone/4) | Planned |
| 4 | [Transports and signatures](https://github.com/KimNorgaard/margit/milestone/5) | Planned |
| 5 | [Forge](https://github.com/KimNorgaard/margit/milestone/6) | Planned |
| 6 | [Web UI](https://github.com/KimNorgaard/margit/milestone/7) | Planned |

Phases 1 to 3 cover the core use case.
Per-feature status is on the [margit project](https://github.com/users/KimNorgaard/projects/2) board.

## Motivation

I needed a Git server for Flux and Tekton on Kubernetes with:

- highly available storage without block-level replication or a shared filesystem
- relationship-based authorization (ReBAC)
- enforceable ref rules, signed commits and attributable pushes
- no built-in CI, because Tekton already does that

Existing projects didn't fit, or I couldn't contribute what was missing:

- **Gitea**: HA needs a shared filesystem.
- **Forgejo**: doesn't accept AI-assisted contributions and I'm not a savage.
- **walgit**: has the storage model, but development has stalled with data-loss fixes left unmerged.

## Design

- Each repository is a write-ahead log in the bucket.
  A conditional write on a small manifest publishes each push.
- Pods keep a disposable local cache and run the `git` binary for pack work.
- Smart HTTP first, SSH later.
- Authorization goes through OpenFGA, or a built-in authorizer for small deployments.
- Approvals and status checks are signed entries in the repository's WAL, so ref rules are enforced without a database.
- Pull requests, review and the web UI are an optional layer that reads the WAL.
- Webhooks are delivered at least once, for Tekton Triggers and Flux receivers.

Details are in [docs/architecture.md](docs/architecture.md), and the design of unbuilt features is in [docs/planned-design.md](docs/planned-design.md).
How to deploy it is in [docs/deployment.md](docs/deployment.md).
The feature list and phases are in [docs/features.md](docs/features.md).

## Not included

Issues, wikis, CI and package registries are out of scope.
Use the tools you already have.

## Limitations

margit is built for many small and medium repositories, served to Flux and Tekton on Kubernetes from S3 or GCS.
It doesn't suit:

- repositories larger than a pod's local disk
- object stores without conditional writes
- hiding some branches from people who can read the repository
- a single small server, where Gitea on one machine is simpler

It doesn't support SSH, Git LFS or removing pushed data yet, and many concurrent writers on one repository cause frequent conflicts.
Details and plans are in [docs/limitations.md](docs/limitations.md).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).
AI-assisted contributions are welcome with a human in the loop, and pull requests must be small and cover a feature listed in [docs/features.md](docs/features.md).

## License

MIT.
See [LICENSE](LICENSE).
The license doesn't cover the margit name and logo.
See [docs/brand/README.md](docs/brand/README.md) for how to use them.
