# Run margit locally

This tutorial starts a single `margit-store` server on your machine backed by [VersityGW](https://github.com/versity/versitygw), an S3-compatible gateway running in Docker.
You will create an organization and repository, push a commit, replace the storage container to wipe its local disk cache, clone the repository back from object storage, and verify its signed write-ahead log.

The local server uses fixed test credentials and plain HTTP on `localhost`.
For production setup, see [Deploy storage on Kubernetes](../how-to/deploy-storage.md).
To try the web UI, OIDC sign-in, and pull requests locally, continue to [Review a change end-to-end](full-stack.md) afterwards.

## Prerequisites

You need a machine with:

- Docker with Docker Compose, running on a Linux kernel (5.19 or newer) that enables Landlock for the [Git sandbox](../how-to/deploy-storage.md#git-sandbox-requirements) (Docker Desktop and Colima on macOS provide a Linux VM).
- Go, matching the version in `go.mod`.
- [just](https://just.systems).
- Git (`git`) and `curl`.

## Start the server and build the CLI

Clone the repository, start the development stack, and build the `margit` CLI into `bin/`:

```sh
git clone https://github.com/KimNorgaard/margit.git
cd margit
just dev
just build
```

The first build takes a minute or two.
`just dev` generates development signing and token keys, creates the S3 bucket in VersityGW, and waits until `margit-store` passes its readiness check.

When it finishes:

- Git Smart HTTP and the Storage API listen on `http://localhost:8080`.
- Health probes (`/livez`, `/readyz`) and Prometheus metrics (`/metrics`) listen on `http://localhost:8081`.

## Create an organization and repository

Repositories in margit live under `<org>/<repo>`.
Issue a 24-hour development token that carries `host:admin` and admin access to the `demo` organization, then create `demo/hello`:

```sh
export MARGIT_HOST=http://localhost:8080
export MARGIT_TOKEN="$(just dev-token)"
bin/margit org create demo
bin/margit repo create demo/hello
```

`just dev-token` writes the bearer token to standard output and logs its public token ID to standard error.
New repositories are private by default.

## Push a commit and test stateless recovery

Git over HTTP sends the margit access token as the HTTP Basic password and ignores the username.
Embedding a token in a remote URL leaves it in `.git/config` and process arguments, so only pass tokens inline for disposable local tests; in normal use, configure `margit auth setup-git` instead.

Create a commit in a temporary directory and push it to `demo/hello`:

```sh
url="http://dev:$MARGIT_TOKEN@localhost:8080/demo/hello.git"
work="$(mktemp -d)"
git init -b main "$work/hello"
git -C "$work/hello" commit --allow-empty -m "first commit"
git -C "$work/hello" push "$url" main
```

Now recreate the `margit-store` container from scratch, destroying its local repository cache, and clone into a new directory:

```sh
docker compose up -d --force-recreate --wait margit-store
git clone "$url" "$work/copy"
```

The fresh container reconciles `demo/hello` from the S3 bucket before running `git upload-pack`, so `$work/copy` contains your commit.

## Inspect and verify the signed log

Every repository mutation appends a signed entry to the repository's write-ahead log (WAL).
Verify the cryptographic signatures and pack checksums of `demo/hello`, then read its WAL entries through the Storage API:

```sh
bin/margit admin verify demo/hello
curl -sS -H "Authorization: Bearer $MARGIT_TOKEN" \
  "$MARGIT_HOST/-/api/v1/repos/demo/hello/wal"
```

You should see two entries: sequence `1` (`create_repository`) and sequence `2` (`push`), each carrying the authenticated actor and token ID.

## Rebuild after code changes and clean up

If you edit the Go source, run `just dev` again to rebuild `margit-store` while keeping your repositories in VersityGW.
Follow server logs with:

```sh
docker compose logs -f margit-store
```

When you are done, stop the containers and remove their volumes:

```sh
just down
rm -rf "$work"
```

## Troubleshooting

- **Port conflict:** `just dev` binds ports `7070`, `8080`, and `8081` on `localhost`.
- **Container exits during startup:** check `docker compose logs margit-store`.
  If `git-sandbox` fails, your Linux kernel or container seccomp profile is blocking Landlock syscalls.
- **Intermittent missing objects on Linux btrfs:** VersityGW's POSIX backend can omit an object from `LIST` during replacement on btrfs, which is the default filesystem on Fedora.
  Keep Docker volumes on ext4 or mount `tmpfs` at `/tmp` for VersityGW.
