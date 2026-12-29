# 0124. Forge host and token for the reviewer commands

- Status: accepted, the limit of three routes on `Forge` in "Client", only for `margit pr list` and `margit pr view`, superseded by [0126](0126-cli-pull-request-reads.md), the route limit on `Forge` and the allowance for loopback HTTP to storage, only for CLI writes that need `Margit-Write-Intent`, superseded by [0127](0127-cli-write-destinations.md)
- Date: 2026-12-29
- Feature: [CLI: pr #52](https://github.com/KimNorgaard/margit/issues/52)
- Supersedes, only for the reviewer commands below: the sources of the host and `http` on a loopback address in [0040](0040-cli-commands-and-client.md#host) and [0041](0041-cli-login-and-git-credentials.md#hosts-and-tokens), and the sources of the token in 0041

## Context

The CLI calls only storage today, and `MARGIT_HOST`, `MARGIT_TOKEN` and `margit auth login` all describe a storage host.
The forge has a host of its own and takes a storage access token, so it sees that token with all of its scopes ([Spec 14](../spec/14-forge-api.md#8-security-considerations)).
A token must go only to the host that the user gave it for ([prior art](../prior-art.md#a-token-goes-only-to-its-own-host)).
[ADR 0076](0076-pull-request-versions.md) requires HTTPS for API clients of the forge.
D10 of the [review workflow](../review-workflow.md) adds commands that call the forge.
This ADR decides where the two reviewer commands send their requests and which token they carry.

## Decision

### Host and token

The reviewer commands take the forge's host from `MARGIT_FORGE_HOST` and its token from `MARGIT_FORGE_TOKEN`, both new.

- They need both variables.
  If one is missing or empty, it is a usage error before any request.
- The host goes through the normalizer of ADR 0041 and must then be `https`, also on a loopback address.
  An `http` host is a usage error before any request.
- The CLI treats the token as opaque.
  It sends the token unchanged and never decodes it.
- `MARGIT_HOST` and `MARGIT_TOKEN` never replace a missing forge variable, and the forge's variables never replace them.
  The CLI never sends the forge's token to storage, and never sends `MARGIT_TOKEN` or a stored token to the forge.
- The CLI doesn't look for the forge in storage's answers, the git remote or the repository.
- The CLI doesn't store or refresh the forge's token, and `margit auth` ignores both new variables.
- Commands that call storage keep the host and token rules of ADR 0041.

### Reviewer commands

| New command | Routes under `/-/forge/v1/repos/{org}/{repo}` |
|---|---|
| `margit pr reviewer opt-in <org>/<repo>` | `GET`, then `POST /reviewers/self` |
| `margit pr reviewer opt-out <org>/<repo>` | `GET`, then `DELETE /reviewers/self` |

- They call only the forge, and don't read `MARGIT_HOST`, `MARGIT_TOKEN` or `hosts.json`.
- They refuse `--host` with any value as a usage error, because that flag names storage.
- They follow the [client rules of ADR 0097](0097-reviewer-consent-after-restore.md#client).
  They ask for confirmation only after the GET has answered, and no flag skips the question.

### Commands that need both hosts

This ADR doesn't decide how a command that needs both the forge and storage chooses its hosts and tokens.
That includes the writes under [ADR 0099](0099-forge-writes-after-restore.md#client), whose client needs the account ID and repository ID from storage.
Those commands wait for a separate ADR, and the rules of ADR 0099 stay in force.

### Client

`pkg/client` gets a new type `Forge`, made by `client.NewForge` from an origin and a token.
Like `NewSessions`, it refuses an origin that isn't `https`.
Like `Sessions`, `Forge` wraps an unexported `Client`, so it shares the transport, error handling and refusal of redirects.
It has only methods for the three routes above, and `Client` gets none of them, so neither can call the other host's routes.

### Getting a token

1. Before the first opt-in, sign in at `https://<forge host>/-/login` in a browser.
   This normally creates the [forge profile](0082-forge-profiles.md) that a listing needs.
   Check that `/-/profile` on the forge shows a handle, because a sign-in can also [succeed without a profile](../spec/09-auth.md#766-profiles).
1. Open `https://<storage host>/-/auth/login`, on the storage that the forge uses, and sign in as the same person.
   Storage shows an [access token](../spec/09-auth.md#74-browser-login-and-loginstate-cookie) once.
1. Set `MARGIT_FORGE_TOKEN` to it, and `MARGIT_FORGE_HOST` to the forge.

The token works for 8 hours.
Its person needs an account and write access to the repository, and for an opt-in also the profile.
Without a profile, the forge answers the opt-in with 422, and the command shows the forge's message and exits 1.
A token from `margit admin token issue` gets 403, because it belongs to a service account.

### Scope

This ADR adds no approval policy.
A listing only lets other writers find and assign the person, and storage still decides which approvals count.
`margit status` and `margit approve` call storage and are not affected.

## Alternatives

- **`MARGIT_HOST` and `MARGIT_TOKEN` for the forge.**
  Their meaning would depend on the command, so a token set for storage could reach the forge.
- **Send storage's token to a forge named by a flag.**
  A wrong or malicious host name would get a token that the user gave to another host.
- **Let storage or the repository name the forge.**
  Whoever controls that answer or the repository would choose where the token goes.
- **A login for the forge.**
  It needs a new way to issue tokens, and two variables are enough for these commands.

## Consequences

- Users can keep both pairs set, but get a new forge token by hand every 8 hours.
- The CLI can't check that `MARGIT_FORGE_HOST` is a forge, or that it uses the storage that issued the token.
  A wrong value gives the token to that host.
- The commands can't call a forge without TLS, also in local tests, which need a TLS server.
- No server route, stored format or existing command changes, so nothing breaks.
- The implementation updates the architecture, threat model and deployment guide.
- Tests of the reviewer commands:
    - Leave out each new variable with storage's pair and a stored login present, and expect exit 2 and no request.
    - Give `--host`, also with the forge's own host, and expect exit 2 and no request.
    - Set both pairs and store a login for the forge's host.
      Expect only `MARGIT_FORGE_TOKEN` at the forge, no request to storage and no read of the store.
    - Redirect each route to a second server, and expect an error and no request there.
    - Use an `http` host, also on a loopback address, and expect exit 2 and no request.
    - Use a token that isn't in margit's format, and expect it unchanged at the forge.
    - Answer the opt-in with the 422 for a missing profile, and expect the forge's message and exit 1.
    - Hold the GET, and expect no question, POST or DELETE until it answers.
      Decline, and expect neither.
    - Run the client cases of ADR 0097 for a stale value, with and without an earlier send.
