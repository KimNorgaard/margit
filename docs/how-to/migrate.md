# Migrate off margit

Repositories in margit are standard SHA-1 Git repositories, so moving off margit requires no proprietary export format.
You can migrate either from a running `margit-store` deployment over Smart HTTP or directly from the object store bucket if no server is running.

Because `margit-store` has no per-repository read-only switch, a clean cutover freezes writes across the whole host.
The examples below migrate `acme/widgets`.

## Migrate with `margit-store` running

### 1. Inventory and freeze writes

Before the maintenance window, list every repository across all organizations and compare its configured default branch with `git ls-remote --symref <url>`.
Plan how you will handle completely empty repositories (which have no commits on their default branch yet) and any repository whose configured default branch does not exist.

At the start of the window:

1. Pause CI/CD pipelines, stop any `margit-store` CLI maintenance jobs, close `margit-forge` to client writes, let pending merge operations settle, and stop `margit-forge`.
1. [Close `margit-store` on the network](recovery.md#order-of-a-manifest-bucket-or-database-restore), removing public ingress routes and in-cluster `NetworkPolicy` rules while keeping pods running and reachable only from the migration administrator's connection.
   Probe `/acme/widgets.git/info/refs?service=git-receive-pack` from outside the cluster and from previously permitted namespaces; stop if any probe receives an HTTP response from `margit-store` (even a `401` or `403`).
1. Wait for active requests to drain and verify that no push had an unknown outcome.
1. Verify every repository with `margit admin verify --git acme/widgets` (stopping on any error) and archive the latest signed WAL head outside the bucket (`GET /-/api/v1/repos/acme/widgets/wal?limit=1`), confirming its `repository_id`, `seq`, and `entry_id` match the verification output.

### 2. Mirror-clone and verify every object and ref

On the destination Git host, run the following script in an empty, mode-`0700` directory on a case-sensitive filesystem using a Git credential helper over your private admin connection:

```bash
set -euo pipefail
umask 077
export LC_ALL=C GIT_NO_REPLACE_OBJECTS=1

src=https://git.example.org/acme/widgets.git
dst="$PWD/widgets.git"

mkdir "$dst"
git init --bare --object-format=sha1 "$dst"
git ls-remote --symref "$src" | sort > before
git clone --mirror --no-local "$src" source.git

head=$(git --git-dir=source.git symbolic-ref HEAD)
git --git-dir=source.git rev-parse --verify HEAD
git --git-dir=source.git push --atomic "$dst" 'refs/*:refs/*'
git --git-dir="$dst" symbolic-ref HEAD "$head"
git --git-dir="$dst" fsck --full

git --git-dir=source.git rev-list --objects --all --no-object-names | sort > source.objects
git --git-dir="$dst" rev-list --objects --all --no-object-names | sort > destination.objects
diff -u source.objects destination.objects

git ls-remote --symref "$src" | sort > after
git ls-remote --symref "$dst" | sort > destination
diff -u before after
diff -u after destination
```

All three `diff` checks must produce empty output, confirming that no ref moved during the clone and that every reachable commit, tree, blob, annotated tag, peeled target, and symbolic `HEAD` arrived intact.

### 3. Cut over or roll back

Before opening the new server to writers:

- Export each repository's [ref policy](../spec/13-storage-api.md#63-ref-policy), visibility, group/token access rules, and webhook definitions, and recreate branch protections and required status checks on the destination server.
- Check canonical account bindings and [account suspensions](authentication.md#suspend-and-reactivate-an-account) so suspended users stay disabled on the new server, issue fresh CI tokens on the destination, and ask developers to register their SSH commit signing keys there (existing Git commit signatures travel inside the commits themselves).
- Take a final [bucket backup](recovery.md#back-up-the-bucket) (and [PostgreSQL dump](recovery.md#back-up-and-restore-the-forge-database) if used) to preserve your signed WAL history, host audit log, and pull request comments before shutting down margit.

If you need to **roll back** to margit instead of opening the destination, close the destination first, verify that `git ls-remote --symref "$dst" | LC_ALL=C sort` still matches the saved `destination` file (and check destination audit logs to confirm zero intervening writes), then point clients back to margit and reopen network access.

## Rebuild offline from the bucket alone

If `margit-store` cannot be started (for example, you only have read-only access to a bucket backup, where the startup probe cannot write `probe/` keys), any tool that reads margit's documented [protobuf formats](../spec/04-formats.md) can reconstruct standard bare Git repositories directly from the bucket:

1. Ensure no writer is modifying the bucket, read `names/<org>/<repo>` to obtain the repository ULID, and fetch `repos/<id>/manifest` (never discover live packs or WAL entries by `LIST`).
1. Follow the manifest's unfolded WAL entry descriptors and checkpoint chain back to sequence `1`, verifying both ML-DSA-87 and ECDSA P-384 [signatures](../spec/07-signatures.md) against `auth/signing-keys`, your externally saved `-trusted-key-ids` / `-revoked-key-ids`, and any endorsements.
   Verify the repository's `<org>` and `<repo>` inside the signed `CreateRepository` entry at sequence `1` (since `names/` claims are unsigned), verify the manifest's state hashes against the signed head WAL entry ([Spec 5, §2.1](../spec/05-wal.md#21-checking-a-manifest)), and compare `seq` and `entry_id` against any externally retained log record so an older bucket snapshot is not mistaken for the latest state.
1. Download every live `.pack` and `.idx` listed in the verified manifest into `objects/pack/` of a fresh `--bare --object-format=sha1` Git directory, checking every file's byte length and SHA-384 digest before use.
1. Write the manifest's refs and symbolic `HEAD`, run `git verify-pack` on every `.idx` and `git fsck --full --strict`, and run the [mirror-copy and diff script](#2-mirror-clone-and-verify-every-object-and-ref) with `src=file:///absolute/path/to/rebuilt.git`.
1. Read `visibility` and `ref_policy` from the verified manifest (keeping the repository private unless `visibility` is explicitly `public`).
