# Security

Report vulnerabilities privately through [GitHub's private vulnerability reporting](https://github.com/KimNorgaard/margit/security/advisories/new).
Don't open a public issue.

Until `v0.1.0`, every release is a pre-release, and security fixes ship only in the next pre-release ([ADR 0003](docs/adr/0003-versioning.md)).
Taking a fix may require recreating buckets, and the release notes say when.

## Data exposure

The repository is the read boundary.
Anyone who can read a repository can fetch every object stored in it, including commits from deleted or force-pushed refs, because Git protocol v2 accepts a request for any object by its ID ([Spec 8](docs/spec/08-git-http.md)).
GitLab and Gitea also serve such objects by ID.

Today nothing removes these objects.
Compaction and garbage collection ([#21](https://github.com/KimNorgaard/margit/issues/21)) will, but never inside the retention window.
Readers added later, and the public once a repository becomes public, can fetch them too.
Deleting a ref or rewriting history therefore doesn't make a repository safe to share or publish.

If a secret is pushed, rotate it first.
Clients that already fetched it keep their copy.
Removing the objects needs an admin purge ([#147](https://github.com/KimNorgaard/margit/issues/147)), which isn't built yet, so data that can't be rotated, such as personal data, can't be removed from a repository today.
Bucket versioning, object lock and backups outside margit keep their own copies.
