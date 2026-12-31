# Review a change end-to-end

This tutorial starts the full local development stack: `margit-store`, `margit-forge` (the web UI and pull request API), VersityGW, PostgreSQL, [Dex](https://dexidp.io) as a local OpenID Connect provider, and an HTTPS reverse proxy.
You will sign in as two different users, push a branch, open a pull request, assign a reviewer, approve the change on storage's confirmation page, and merge it into a protected branch.

## Start the full stack

Run the full stack under its own Docker Compose project name so stopping or wiping it never touches volumes created by `just dev`:

```sh
docker compose --profile '*' stop
export COMPOSE_PROJECT_NAME=margit-full
just dev-full
just build
```

Keep `COMPOSE_PROJECT_NAME=margit-full` set in every shell you use with this stack.

Once ready, the stack exposes four endpoints:

| URL | Service |
|---|---|
| `https://forge.localhost:8443` | Web UI and Forge API (`margit-forge`) |
| `https://store.localhost:8443` | Git Smart HTTP, Storage API, and browser approval page (`margit-store`) |
| `https://id.localhost:8443` | Dex OIDC provider |
| `http://localhost:8082/metrics`, `http://localhost:8092/metrics` | Prometheus metrics for storage and the forge |

On first boot, the setup container creates the private repository `demo/hello`, initializes the canonical account directory, enables review storage on `demo/hello`, and configures a branch policy on `refs/heads/main` requiring one independent approval and forbidding direct pushes.

## Trust the local CA certificate

First boot generates a temporary certificate authority valid only for names under `localhost`, signs the TLS certificates for `forge.localhost`, `store.localhost`, and `id.localhost`, and deletes the CA private key.
Export the public CA certificate so your browser, Git, and the CLI trust those endpoints:

```sh
just dev-full-ca > ~/margit-dev-ca.crt
```

- **Browser:** create a dedicated Firefox profile (`about:profiles`) and import `~/margit-dev-ca.crt` under **Settings > Privacy & Security > Certificates > View Certificates > Authorities**.
  Using an isolated Firefox profile avoids adding a local development CA to your operating system's global trust store.
- **Git and curl:** pass `-c http.sslCAInfo="$SSL_CERT_FILE"` to `git` and `--cacert` to `curl`.
- **`margit` CLI:** export `SSL_CERT_FILE=~/margit-dev-ca.crt` in your shell.
  Note that on macOS, setting `SSL_CERT_FILE` overrides the system root bundle for Go binaries in that shell session.

## Sign in as Alice and Bob

Dex comes with two preconfigured accounts that share the random password printed by `just dev-full-password`:

| Email | Group | Permissions |
|---|---|---|
| `alice@margit.localhost` | `maintainers` | Host administrator and `demo/*:admin` |
| `bob@margit.localhost` | `developers` | `demo/*:write` |

```sh
just dev-full-password
```

Open `https://forge.localhost:8443` in your Firefox profile and sign in as Alice, which provisions her storage account and assigns the handle `alice`.
Open a private window in the same profile (so cookies stay separate while trusting the CA) and sign in as Bob to provision the handle `bob`.
Independent review requires an approver who neither opened the pull request nor pushed any commit in it, so you need both accounts.

## Push a branch and open a pull request

1. In your terminal, authenticate the `margit` CLI as Alice via the OIDC device flow, clone `demo/hello`, and push a branch named `topic`.
   Do not use a service-account token here: storage only counts approvals when every commit on the branch was introduced by a known human account.

   ```sh
   export SSL_CERT_FILE=~/margit-dev-ca.crt
   export MARGIT_HOST=https://store.localhost:8443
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

1. In Alice's browser window, open `https://forge.localhost:8443/demo/hello/pulls` and create a pull request from `refs/heads/topic` into `refs/heads/main`.
   The forge registers the pull request and its first version in `margit-store`.

## Review, approve, and merge

1. In Bob's private window, visit `https://forge.localhost:8443/demo/hello/reviewers` and opt in as a reviewer for `demo/hello`.
1. In Alice's window, open the pull request's **Reviewers** link and assign `bob`.
1. In Bob's window, open the pull request, leave a comment, and follow the **Approve** link.
   That link opens on `store.localhost:8443`, where Bob authenticates directly with `margit-store`, inspects the diff, and submits his approval into the repository's signed WAL.
1. In Alice's window, wait for Bob's approval, then choose **Reserve merge** and follow **Confirm merge** in the same browser profile.
   Reserving hides the approval link until the merge finishes or the reservation is cancelled (which can take over 15 minutes).
   On `store.localhost:8443`, verify the account and commits, choose **Merge this version**, and reload the pull request on the forge until it shows **Merged**.

   The full stack enables `-browser-merge` on both servers.
   You can also merge through the CLI as Alice by obtaining a token from `https://store.localhost:8443/-/auth/login`:

   ```sh
   read -rs MARGIT_FORGE_TOKEN
   export MARGIT_FORGE_TOKEN
   export MARGIT_FORGE_HOST=https://forge.localhost:8443

   margit pr list demo/hello
   margit pr view demo/hello <pull-request-id>
   margit pr merge demo/hello <pull-request-id> <version-id> --host https://store.localhost:8443
   ```

## Stop and clean up

To stop the stack without losing its volumes, run `docker compose --profile full stop` and bring it back later with `just dev-full`.
To delete all containers, volumes, keys, and databases for the full stack:

```sh
COMPOSE_PROJECT_NAME=margit-full just down
rm -f ~/margit-dev-ca.crt
```

Delete the temporary Firefox profile if you created one for the local CA.

## Troubleshooting

- **PostgreSQL exits with `there appears to be PostgreSQL data in`:** an older PostgreSQL major version created the local volume, and the newer image cannot read it.
  The data remains in the volume; start a fresh stack under a new project name (for example `COMPOSE_PROJECT_NAME=margit-full-2 just dev-full`).

## What this local stack leaves out

- **Automatic pull request versions:** pushing new commits to `topic` requires clicking **Refresh** on the pull request page (or running `margit pr refresh`).
- **Review in additional repositories:** the startup script writes the review marker file once for `demo/hello`.
- **Webhooks:** no receiver is configured by default; see [GitOps with Flux and Tekton](gitops.md) for webhook setup.
