<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/svg/margit-wordmark-light.svg">
    <img alt="margit" src="docs/brand/svg/margit-wordmark-navy.svg" width="280">
  </picture>
</h1>

[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/17946/badge)](https://www.bestpractices.dev/projects/17946)

margit is a Git server that keeps repositories in S3.
Server pods are stateless and the bucket is the only storage they need.
Authorization and ref policy run inside the server, and a pull request layer can be deployed separately on top.

The feature set is narrow and opinionated.
It covers what I needed and couldn't get from existing servers.

**Status:** design phase.
There is no code yet.
See [docs/](docs/).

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

Details are in [docs/architecture.md](docs/architecture.md).
The feature list and phases are in [docs/features.md](docs/features.md).

## Not included

Issues, wikis, CI and package registries are out of scope.
Use the tools you already have.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).
AI-assisted contributions are welcome with a human in the loop, and pull requests must be small and cover a feature listed in [docs/features.md](docs/features.md).

## License

MIT.
See [LICENSE](LICENSE).
The license doesn't cover the margit name and logo.
See [docs/brand/README.md](docs/brand/README.md) for how to use them.
