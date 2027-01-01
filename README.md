<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/brand/svg/lockup/margit-lockup-horizontal-light.svg">
    <img alt="margit" src="docs/brand/svg/lockup/margit-lockup-horizontal-navy.svg" height="150">
  </picture>
</h1>

[![CI](https://github.com/KimNorgaard/margit/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/KimNorgaard/margit/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/KimNorgaard/margit/badge)](https://scorecard.dev/viewer/?uri=github.com/KimNorgaard/margit)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/17946/badge)](https://www.bestpractices.dev/projects/17946)

margit is an open source Git server for organizations where security, compliance and data sovereignty come first.
Run it in your own data center, your own cloud or a network with no internet access.
Your code stays on storage you control, every push goes into a signed audit log, and the service stays up when a server fails.

Stateless pods serve Git over HTTP and optional SSH from S3 or GCS.
Each repository's [signed log](docs/spec/11-audit-log.md) records the authenticated identity behind each push.
Pipelines that share a token appear under the same identity.

The goal is to enforce change control at the Git server, whether a developer pushes directly, a pipeline updates a deployment or a reviewer merges a pull request.
Today margit controls repository access with scoped tokens.
From v0.1.0-rc.4, storage can protect branches and require approvals and CI checks.
Relationship-based authorization is planned.

## Status

margit is under development and not ready for production.
Core storage is complete and ready for testing.
Test it with repositories you can afford to lose, such as copies of repositories hosted elsewhere.
Any release before `v0.1.0` may change formats and APIs, and rolling upgrades are not supported.
Report what breaks in an [issue](https://github.com/KimNorgaard/margit/issues), and report vulnerabilities as [SECURITY.md](SECURITY.md) describes.

### Try margit

| Goal | Start here |
|---|---|
| Push to a private repository locally | Run `just dev` with the [storage quick start](docs/tutorials/quickstart.md). No forge or PostgreSQL required. |
| Try a pull request locally | Follow the [full stack tutorial](docs/tutorials/full-stack.md) for `just dev-full` with a development identity provider and PostgreSQL. |
| Test on Kubernetes | [Deploy storage](docs/how-to/deploy-storage.md) first. Add [Git over SSH](docs/how-to/authentication.md#enable-git-over-ssh) or [the forge](docs/how-to/deploy-forge.md) as needed. |
| Connect a pipeline | Follow the [Flux and Tekton walkthrough](docs/tutorials/gitops.md) with a private repository. |

The local stacks use development credentials.
For Kubernetes, releases currently provide the storage image.
Build the forge from source for now.

### Release targets and milestones

The [release roadmap](docs/features.md#release-roadmap) targets storage compatibility in v0.1.0, a private GitOps pilot with a Helm chart, web settings and a Crossplane provider for branch protection in v0.2.0, and repository administration, policy and signing in v0.3.0.
These targets can change as we test each release candidate.
The milestones below group related work across releases.

The optional [forge](docs/how-to/deploy-forge.md) supports private browsing, pull requests and reviewer assignment.
Keep browser approvals and merges off in production until the [browser rollout requirements](docs/review-workflow.md#production-rollout) are met.

| Milestone | Goal |
|---|---|
| [Foundations](https://github.com/KimNorgaard/margit/milestone/1) | Project layout, CI, backend contracts and compatibility policy. |
| [Core storage](https://github.com/KimNorgaard/margit/milestone/2) | Serve Git over HTTP from object storage with scoped access, a signed log and disposable caches. |
| [Repository access and browsing](https://github.com/KimNorgaard/margit/milestone/7) | Browse private repositories using built-in access controls. Work on repository lifecycle and recovery in parallel with the browser. |
| [Reviewed changes](https://github.com/KimNorgaard/margit/milestone/4) | Use margit to review its own changes. Protect the target branch, collect approvals and CI results, and merge through the same admission checks as a push. |
| [Production pilot](https://github.com/KimNorgaard/margit/milestone/9) | Run one private GitOps workload in an air-gapped Kubernetes cluster, with Tekton, a registry, Flux and OpenFGA. Measure how competing writers affect it. |
| [Deployment and operations](https://github.com/KimNorgaard/margit/milestone/11) | Choose a tested deployment profile, validate settings before startup and diagnose problems. |
| [Configuration management](https://github.com/KimNorgaard/margit/milestone/10) | Manage branch protection through the same API from the CLI, web UI and an external Crossplane provider. Verify that concurrent edits surface as conflicts. |
| [Relationship-based access and policy](https://github.com/KimNorgaard/margit/milestone/3) | Use OpenFGA for teams and membership. Add workload identity, ownership rules and external admission checks. |
| [Git compatibility](https://github.com/KimNorgaard/margit/milestone/5) | Support SSH, trusted proxies, signed commits, push certificates and Git LFS. |
| [Review tooling](https://github.com/KimNorgaard/margit/milestone/6) | Extend the web review workflow to CLI users with pull requests, status and approvals. |
| [Storage assurance](https://github.com/KimNorgaard/margit/milestone/8) | Check the commit protocol, crash recovery, traceability and build inputs alongside product work. |

Per-feature status is on the [margit project](https://github.com/users/KimNorgaard/projects/2) board.

## Use of AI

AI wrote almost all of the code in margit and did most of the code review.
Separate models review the changes adversarially, usually over several rounds.
I personally reviewed the whole storage layer after the core storage phase was complete.
I haven't reviewed all of the other code line by line.

The [storage audit](docs/storage-audit.md) describes how the storage layer is checked, including a [formal model](model/README.md) of the commit protocol and tests that kill the process between the steps of a push.

## Who margit is for

margit is for teams that need to host Git themselves and keep it available when a server pod or node goes down.
It's a good fit when they already operate highly available object storage.

### Use cases

- **Air-gapped GitOps.** In an isolated network, Flux and Tekton can't reach public Git providers such as GitHub.
  Multiple margit pods can serve the same repositories from an internal S3-compatible store without a shared filesystem or block-level replication.
- **Kubernetes and internal developer platforms.** Platform teams can provision a repository for each service through the Storage API and give pipeline jobs scoped access.
- **Private and sovereign clouds.** Providers can offer Git alongside their existing object storage and keep repository data within their infrastructure.
- **Regulated environments.** Operators can audit ref updates in the signed repository log.
  Ref rules let them require approvals and passing CI checks before a protected branch advances.
- **Embedded Git infrastructure.** A software vendor can use margit behind its own product to version customer configuration.
  The product can create repositories, browse history and compare revisions through the [Storage API](docs/spec/13-storage-api.md) while providing its own user interface.

GitOps alone is rarely a reason to run another Git server if Flux and Tekton can already reach one that meets your availability requirements.
For a homelab or a small team with one server, a disk-backed Git server is simpler.
Teams looking for a full GitHub replacement should also check [what margit leaves out](#not-included).

## Motivation

I needed a Git server for an air-gapped Kubernetes environment where public Git providers are out of reach.
Tekton pipelines build and update artifacts from source repositories.
Several pipelines can then write artifact references to the same GitOps repository, where Flux picks up the changes.
Pipelines that share a branch need to handle rejected pushes and [backend write limits](docs/concepts/limitations.md#write-throughput-and-contention).
Git needs to stay available throughout that process without a shared filesystem or block-level replication.

I also wanted Git to use the same relationship-based authorization (ReBAC) model as the other services in the environment.
For example, membership in a team that owns a service should determine who can update its repository.
The plan is to use OpenFGA for those decisions and enforce ref rules in margit.

Existing projects didn't fit, or I couldn't contribute what was missing:

- **Gitea**: HA needs a shared filesystem.
- **Forgejo**: doesn't accept AI-assisted contributions.
- **walgit**: has the storage model, but development has stalled with data-loss fixes left unmerged.

## Design

- Each repository is a write-ahead log in the bucket.
  A conditional write on a small manifest publishes each push.
- Pods keep a disposable local cache and run the `git` binary for pack work.
- Smart HTTP and [optional Git over SSH](docs/how-to/authentication.md#enable-git-over-ssh) share push checks and hooks.
- The built-in authorizer checks repository visibility and token scopes.
- Push webhooks use at-least-once delivery and stable event IDs so receivers can identify duplicates.
- Storage records approvals and required CI check results in the signed log.
  The Git server enforces ref rules independently of the optional pull request and review UI.

Details are in [docs/concepts/architecture.md](docs/concepts/architecture.md), and the design of unbuilt features is in [docs/planned-design.md](docs/planned-design.md).
How to deploy it is in [docs/how-to/deploy-storage.md](docs/how-to/deploy-storage.md).
The feature list and release targets are in [docs/features.md](docs/features.md).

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

It doesn't support Git LFS or removing pushed data yet, and many concurrent writers on one repository cause frequent conflicts.
Details and plans are in [docs/concepts/limitations.md](docs/concepts/limitations.md).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).
AI-assisted contributions are welcome.
Changes to core parts, such as storage and security, need a human in the loop.
Pull requests must be small, and new features must be listed in [docs/features.md](docs/features.md).

## License

MIT.
See [LICENSE](LICENSE).
The license doesn't cover the margit name and logo.
See [docs/brand/README.md](docs/brand/README.md) for how to use them.
