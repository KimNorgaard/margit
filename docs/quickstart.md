# Quick start

Run margit on your own machine, for development or to try it out.
The stack has one `margit-store`, built from your checkout, and [versitygw](https://github.com/versity/versitygw) as its S3 store.
It uses fixed store credentials and plain HTTP, and listens only on localhost.
For a real deployment, see [deployment.md](deployment.md).

You need:

- Docker with Compose, on a Linux kernel that supports the [Git sandbox](deployment.md#git-sandbox)
- Go, in the version that `go.mod` names
- [just](https://just.systems)
- Git

## Start the server

```sh
git clone https://github.com/KimNorgaard/margit.git
cd margit
just dev
just build
```

`just dev` creates the keys and the bucket, and returns when the server is ready.
The first build takes a few minutes.
Git and the Storage API are on <http://localhost:8080>, and the probes and metrics on <http://localhost:8081>.
`just build` writes the `margit` CLI to `bin/`.

## Create a repository

The commands below are for bash or zsh.
`just dev-token` issues a token that is valid for 24 hours and administers the host and the organization `demo`.

```sh
export MARGIT_HOST=http://localhost:8080
export MARGIT_TOKEN="$(just dev-token)"
bin/margit org create demo
bin/margit repo create demo/hello
```

`just dev-token` also prints the token's ID, which isn't secret.

## Push and clone

Git sends the token as the password, and margit ignores the user name.
A token in a URL ends up in `.git/config` and the process list, so do this only with a development token.

```sh
url="http://dev:$MARGIT_TOKEN@localhost:8080/demo/hello.git"
work="$(mktemp -d)"
git init -b main "$work/hello"
git -C "$work/hello" commit --allow-empty -m "first commit"
git -C "$work/hello" push "$url" main
```

Replace the server's container, which deletes its cache, and clone the repository from the new one:

```sh
docker compose up -d --force-recreate --wait margit-store
git clone "$url" "$work/copy"
```

The bucket holds the repository, so the clone has the commit.

## Read the signed log

Check the repository's log against its state, and list the entries:

```sh
bin/margit admin verify demo/hello
curl -H "Authorization: Bearer $MARGIT_TOKEN" "$MARGIT_HOST/-/api/v1/repos/demo/hello/wal"
```

## Change the code

Run `just dev` again after a change.
It rebuilds the server and keeps the repositories.

```sh
docker compose logs -f margit-store
```

The tests are described in [CONTRIBUTING.md](../CONTRIBUTING.md#tests).
`just e2e` can use the same versitygw, but it also needs the servers that `just up` starts.

## Stop

`just down` stops every local server and deletes the repositories and keys.

## Troubleshooting

- **A port is already in use:** the stack needs 7070, 8080 and 8081 on localhost.
- **The server doesn't get ready:** read `docker compose logs margit-store`.
  An error from the Git sandbox means that the kernel or the container runtime lacks Landlock.
- **Listings miss objects:** versitygw keeps its data in a Docker volume, which must not be on btrfs ([CONTRIBUTING.md](../CONTRIBUTING.md#tests)).

## Not included

The web UI isn't part of this stack, because `margit-forge` accepts only an HTTPS storage URL.
[Web UI](deployment.md#web-ui) describes how to run it.
OIDC login isn't configured either, so the token above is the only way in.
