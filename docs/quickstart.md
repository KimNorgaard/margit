# Quick start

Run margit on your own machine, for development or to try it out.
The stack has one `margit-store`, built from your checkout, and [versitygw](https://github.com/versity/versitygw) as its S3 store.
It uses fixed store credentials and plain HTTP, and listens only on localhost.
For a real deployment, see [deployment.md](deployment.md).
To work on the web UI, sign-in or pull requests, [run the full stack](#run-the-full-stack).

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

## Run the full stack

`just dev-full` runs storage and the forge from your checkout with every feature that a deployment can turn on for them, except [these](#not-included).
It adds PostgreSQL, the identity provider [Dex](https://dexidp.io) and an HTTPS proxy, and doesn't need `just dev`.

Run it in a Compose project of its own, so that deleting its data can't delete that of `just dev`.
Both projects publish port 7070, so the first command stops the local servers of the default project and keeps their volumes.

```sh
docker compose --profile '*' stop
export COMPOSE_PROJECT_NAME=margit-full
just dev-full
just build
```

Set `COMPOSE_PROJECT_NAME` in every shell where you run `just` or `docker compose` for the full stack, and unset it before `just dev`, `just up` or `just down` for the other servers.

| Address | Server |
|---|---|
| <https://forge.localhost:8443> | Web UI and Forge API |
| <https://store.localhost:8443> | Git, Storage API and approval page |
| <https://id.localhost:8443> | Dex |
| <http://localhost:8082/metrics>, <http://localhost:8092/metrics> | Metrics of storage and the forge |

The first start creates the private repository `demo/hello`, enables review in it and protects `main`, which then needs one approval and refuses direct pushes.
Review works only in this repository.

### Trust the certificate

The first start also creates a CA, signs the server certificates with it and deletes its key.
The CA is valid only for names under `localhost`.
Nothing on your machine trusts it until you say so, and `just dev-full` doesn't change that.

```sh
just dev-full-ca > ~/margit-dev-ca.crt
```

- **Browser:** create a separate Firefox profile in `about:profiles`, and import the file there under **Settings**, **Certificates**, **View Certificates**, **Authorities**.
  Other browsers can take their CAs from the operating system, so a CA for them can apply to the whole machine.
- **Git and curl:** pass the file with `http.sslCAInfo` and `--cacert`, as below.
- **`margit` CLI:** set `SSL_CERT_FILE` to the file for that shell only.
  This works on macOS too, because `just build` uses Go 1.27 or later.
  Programs built with an older Go ignore the variable there.
  On macOS the file replaces the system's CAs, so other Go programs that honor the variable don't trust public sites in that shell.

### Sign in

| User | Groups | Access |
|---|---|---|
| `alice@margit.localhost` | `maintainers` | Administers the host and the organization `demo` |
| `bob@margit.localhost` | `developers` | Writes to `demo` |

Both have the random password that `just dev-full-password` prints.
Sign in on the web UI, which creates the account and a profile with the handle `alice` or `bob`.
Use a private window or another profile for the second person, because approving needs somebody else than the author.

### Review a change

1. As Alice, log in with the CLI and push a branch.
   Storage counts an approval only if it knows who pushed each commit, so don't push it with a service-account token.

   ```sh
   export SSL_CERT_FILE=~/margit-dev-ca.crt MARGIT_HOST=https://store.localhost:8443
   export PATH="$PWD/bin:$PATH"
   unset MARGIT_TOKEN
   margit auth login

   work="$(mktemp -d)"
   git clone -c http.sslCAInfo="$SSL_CERT_FILE" \
     -c credential.helper= -c credential.helper='!margit auth git-credential' \
     https://store.localhost:8443/demo/hello.git "$work/hello"
   git -C "$work/hello" switch -c topic
   git -C "$work/hello" commit --allow-empty -m "feat: try a review"
   git -C "$work/hello" push origin topic
   ```

1. As Alice, open a pull request from `refs/heads/topic` to `refs/heads/main` on <https://forge.localhost:8443/demo/hello/pulls>.
1. As Bob, list yourself on <https://forge.localhost:8443/demo/hello/reviewers>.
1. As Alice, assign `bob` from the page of the pull request.
1. As Bob, comment on the pull request, follow its approval link and approve.
1. As Alice, wait for Bob's approval before choosing **Reserve merge**.
   Reserving hides the approval link until the merge finishes or the reservation is cancelled, which can take over 15 minutes.
1. Follow **Confirm merge** in the same browser profile.
   On the storage server, check the account and the commits, then choose **Merge this version**.
   Reload the pull request until the forge shows **Merged**.

The full development stack enables [browser merges](deployment.md#merge-in-the-browser) on both servers.
You can also [merge through the API](deployment.md#merge-through-the-api) with the token that <https://store.localhost:8443/-/auth/login> shows.

### Data and changes to the code

Run `just dev-full` again after a change.
It rebuilds storage and the forge, migrates the database and keeps all data and certificates.
`docker compose --profile full stop` stops the stack and keeps its data too, and `just dev-full` starts it again.

The data, keys, passwords and certificates are only in Docker volumes.
The certificates are valid for 825 days, and only a new stack gets new ones.
If only the secrets, only the keys, only the database or only the bucket is lost, the stack refuses to start.
If all `full-*` volumes are lost but the bucket remains, the next start can create new secrets, certificates and an empty database.
Storage still refuses to start, because it doesn't set up a new deployment in an existing bucket.

## Stop

`just down` stops every server of the current Compose project, and deletes its repositories, databases and keys.
To delete only the full stack, name its project:

```sh
COMPOSE_PROJECT_NAME=margit-full just down
```

If you imported the CA of the full stack into a browser profile, delete that profile or the certificate.

## Troubleshooting

- **A port is already in use:** `just dev` needs 7070, 8080 and 8081 on localhost, and `just dev-full` needs 7070, 8082, 8092 and 8443.
- **The server doesn't get ready:** read `docker compose logs margit-store`, or `docker compose --profile full logs` for the full stack.
  An error from the Git sandbox means that the kernel or the container runtime lacks Landlock.
- **The full stack refuses to start:** its first start failed and can't resume, or part of its data is lost.
  `docker compose --profile full logs` then shows `an earlier first start failed, or the keys are lost`, `the certificates and secrets are missing`, `the key … is missing`, `the bucket … is not available` or `no collaboration schema`.
  Stop it with `docker compose --profile full stop`, which deletes nothing, and start a new stack under an unused project name, for example `export COMPOSE_PROJECT_NAME=margit-full-2`.
  The new stack has a new CA and password.
  Once you don't need the old data, delete it with `just down` under the old name, but only if that project holds nothing else.
- **PostgreSQL exits with `there appears to be PostgreSQL data in`:** an older major version created the database of the full stack, and the new one can't read it.
  The data is still in the volume.
  Start a new stack under an unused project name, as above.
- **A name under `localhost` doesn't resolve:** browsers and curl resolve these names themselves, but Git and the CLI ask the operating system.
- **Listings miss objects:** versitygw keeps its data in a Docker volume, which must not be on btrfs ([CONTRIBUTING.md](../CONTRIBUTING.md#tests)).

## Not included

`just dev` has no web UI and no OIDC login, so the token above is the only way in.

The full stack leaves these out:

- **Automatic pull request versions:** storage refuses the setting ([ADR 0112](adr/0112-automatic-pull-request-versions.md)).
  Refresh the pull request after a push.
- **Review in other repositories:** storage reads the repositories with review from files at startup, and the stack writes them once.
- **[Webhooks](deployment.md#webhooks):** they need a receiver.
