# 0064. Workload identity

- Status: proposed
- Date: 2026-12-17
- Feature: Workload identity (phase 2), [#593](https://github.com/KimNorgaard/margit/issues/593)
- Supersedes: in [0023](0023-oidc-login.md), the rule that `/-/auth/token` accepts only ID tokens and exists only with `-oidc-issuer`

## Context

Tekton and other CI systems authenticate with a service-account token from a Secret, which lives up to 366 days ([authentication](../architecture.md#authentication)).
Kubernetes, GitHub Actions, GitLab and Forgejo Actions can each give a job a short-lived signed JWT that names the workload.
The exchange in [ADR 0023](0023-oidc-login.md) can't use these tokens.
It trusts one issuer, takes scopes from a groups claim, and needs OAuth endpoints that a Kubernetes issuer doesn't publish.
Only `host:admin` can issue service-account tokens, and the API can't read one back, so a declarative tool can't manage them.

## Decision

A **workload identity** belongs to an organization.
It names one external issuer and subject, and the scopes a matching workload gets.
A workload sends its JWT to margit and gets a margit access token that lives 1 hour.

### Issuers

`serve` gets the flag `-workload-issuers`, which names a JSON file read at startup, as `-webhooks` and `-oidc-scope-map` do:

```json
{"issuers": [{"url": "https://oidc.cluster-a.example", "ca_file": "/etc/margit/cluster-a.pem"}]}
```

- `ca_file` is optional, for an issuer with a private CA.
- `serve` refuses to start on an unknown field, a repeated URL, or a URL that isn't `https`.
- The flag requires `-public-url` and `-token-issue-key-id`.
- margit fetches an issuer's discovery document and JWKS when a token first needs them, so an unreachable issuer doesn't stop `serve`.
  It reads only `issuer`, which must equal `url`, and `jwks_uri`, which must be `https`.
  The limits, key checks and 15-minute key age of [ADR 0051](0051-idp-key-refresh.md) apply to each issuer.
- The accepted algorithms are the defaults of `-oidc-algorithms`.

Issuers are configuration because margit sends requests to them.
An API caller can only name a configured issuer, and can't make a pod fetch a URL.

### Exchange

`POST /-/auth/token` also accepts `subject_token_type=urn:ietf:params:oauth:token-type:jwt` ([RFC 8693](https://www.rfc-editor.org/rfc/rfc8693)), with a required extra parameter `identity`:

```text
grant_type=urn:ietf:params:oauth:grant-type:token-exchange
subject_token_type=urn:ietf:params:oauth:token-type:jwt
subject_token=<JWT>
identity=acme/ci-builder
```

The `id_token` type keeps its rules, and each type is refused unless its own issuer flag is set.
The pod checks, in order:

1. The JWT's `iss` is a configured issuer.
   No request leaves the pod for any other value.
1. The signature verifies.
1. `aud` holds exactly one value, the `-public-url`, so the token can't also be meant for another service.
1. `exp` is in the future, a present `nbf` isn't, and `iat` is at most 1 hour ago and at most 1 minute ahead.
1. The named identity exists and verifies, and its issuer and subject equal the token's byte for byte.
1. `workload:<org>/<name>` has no revocation whose `before` is after the JWT's `iat` or after margit's clock, as for ID tokens.

- A failed check is `invalid_grant` with no detail, so a caller can't learn which identities exist.
  The reason goes to the server log.
  An unreachable issuer or store, or an identity whose signature doesn't verify, is `server_error`.
- The new token's subject is `workload:<org>/<name>`, and its scopes are the identity's.
  Service accounts have host-wide names, so a separate prefix stops an organization admin from taking one.
- The exchange writes a `TokenIssued` audit event first, as today.
- The exchange keeps no record of used JWTs.
  A stolen JWT can be exchanged until it fails check 4 or the subject is revoked, as with ID tokens (T1.4a in the [threat model](../threat-model.md)).

### API

| Method and path | Success |
|---|---|
| `GET /-/api/v1/orgs/{org}/workload-identities` | 200 and a page of identities |
| `GET /-/api/v1/orgs/{org}/workload-identities/{name}` | 200 and the identity |
| `PUT /-/api/v1/orgs/{org}/workload-identities/{name}` | 201 when created, 200 when it existed |
| `DELETE /-/api/v1/orgs/{org}/workload-identities/{name}` | 204, or 404 when missing |

```json
{
  "id": "01JF...",
  "name": "ci-builder",
  "issuer": "https://oidc.cluster-a.example",
  "subject": "system:serviceaccount:ci:builder",
  "scopes": ["acme/app:write"]
}
```

- Every route checks `Admin` on the organization, which `<org>/*:admin` grants.
- A `PUT` body has `issuer`, `subject` and `scopes`, all required, and replaces the whole identity.
  `name` comes from the path and follows the organization name rule.
  margit assigns `id`, which changes when a deleted identity is created again.
- 422 answers an issuer that isn't configured, an empty subject, or scopes that are empty, repeated, malformed, outside `<org>`, or too long for a 4 KiB token.
  `host:admin` is always refused.
- A `PUT` whose stored or new scopes include `admin` also needs `host:admin`.
  Otherwise a leaked organization admin token could create its own replacement, which [ADR 0036](0036-storage-api-admin.md) prevents for `host:admin`.
  `DELETE` doesn't need it, because it only removes access.
- A page of the list reads at most 100 objects, so it can hold fewer identities than `limit`.

#### What reads return

- An identity holds no secret, so get and list return all of it.
  They need `Admin`, because the subjects describe the organization's CI systems.
- No route returns a token or lists issued tokens.
  margit doesn't store tokens, and only the exchange response holds one.
  The audit log already lists each token's ID, subject, scopes and expiry, for `host:admin`.

#### Declarative tools

The API fits the observe, create, update and delete steps of a [Crossplane provider](https://github.com/crossplane/crossplane/blob/main/contributing/guide-provider-development.md):

- The client chooses the name, so it can find the resource again after a lost response.
- `PUT` is idempotent.
  A `PUT` that changes nothing writes nothing and succeeds, even if its issuer is no longer configured.
- A read returns `issuer`, `subject` and `scopes` as written, in the same order and with no added defaults, so a comparison shows only real drift.
- 404 means that the identity was never created or was deleted.
  A store failure or a signature that doesn't verify is 500, so a tool never recreates an identity because of either.
- No response holds a secret to store or rotate.
- The tool can use a workload identity itself.
  It has the scope `acme/*:admin`, and the tool needs no `host:admin`.
  An operator creates it once, with a token that has both `acme/*:admin` and `host:admin`.
  Such a token comes from the OIDC scope map or `margit-store token issue`.

### Storage

Each identity is one object, `auth/workloads/<org>/<name>`:

```proto
message WorkloadIdentity {
  uint32 schema_version = 1;  // 1
  bytes writer_token = 2;     // 16 random bytes, new on every write
  string org = 3;
  string name = 4;
  string id = 5;              // ULID
  string issuer = 6;
  string subject = 7;
  repeated string scopes = 8;
  bool deleted = 9;
}

message SignedWorkloadIdentity {
  bytes identity = 1;
  repeated Signature signatures = 2;
}
```

- The pod signs it with its hybrid keys, as it signs audit events.
  A bucket writer then can't create an identity or copy one to another name.
- The object is contended.
  It is created create-only, changed by CAS with read-back, and never deleted.
  `DELETE` sets `deleted` and clears the issuer, subject and scopes.
- An identity whose signature doesn't verify is 500 on every route except `DELETE`.
  `DELETE` then also needs `host:admin`, and writes a newly signed deleted state, after which `PUT` works again.
- `key revoke` endorses identities written before its cut-off, in the new scope `workloads`, as it does audit events ([ADR 0031](0031-signing-key-revocation.md)).
  Without that, revoking a key would stop every workload, including the tool that could restore them.
- The exchange reads the object each time, so a change applies to the next exchange on every pod.

A change or a delete stops the next exchange, and leaves issued tokens valid until they expire, at most 1 hour.
To cut them off at once, a host admin deletes the identity and then revokes `workload:<org>/<name>`, which takes effect within 10 seconds.
`POST /-/api/v1/revocations` and `margit-store token revoke` accept this subject form.

`WorkloadIdentityWritten` and `WorkloadIdentityDeleted` are new audit event bodies, written before the change.

### Tekton

A task mounts a projected token and exchanges it in a step before `git-clone`:

```yaml
volumes:
  - name: margit-token
    projected:
      sources:
        - serviceAccountToken: {audience: "https://margit.example", path: token}
```

The step writes the result as `.git-credentials` in the `basic-auth` workspace that the [git-clone task](https://github.com/tektoncd-catalog/git-clone/blob/main/task/git-clone/README.md) reads, or passes it to the CLI as `MARGIT_TOKEN`.
A CLI command for the exchange is left to a later change.

## Alternatives

- **Use the JWT directly as the git and API credential, as [Forgejo](https://forgejo.org/docs/latest/user/api/authorized-integrations/) does.**
  Every request would depend on the issuer's keys, revocation by token ID wouldn't work, and a step that runs longer than the JWT lives would fail.
  [PyPI](https://docs.pypi.org/trusted-publishers/internals/) and Google Cloud exchange the JWT.
- **Issue JWTs as margit tokens.**
  [ADR 0022](0022-access-tokens.md) rejected this, and only margit reads its own tokens.
- **Kubernetes `TokenReview`.**
  It notices a deleted pod at once, but margit would need credentials for every cluster, and it works only for Kubernetes.
- **Client certificates or SPIFFE X.509.**
  The ingress usually ends TLS, and hosted CI systems issue JWTs.
- **Find the identity from the token's issuer and subject.**
  It needs an index, and two identities for one workload would be ambiguous.
- **Wildcards or rules on other claims.**
  A pattern that is too wide lets another workload in.
  [Entra](https://learn.microsoft.com/en-us/entra/workload-id/workload-identity-federation) also matches exactly.
  Claim rules can be added under a new schema version.
- **Issuers through the API.**
  An organization admin could point a pod at internal addresses.
  Octo STS had an [SSRF through token fields](https://github.com/advisories/GHSA-h3qp-hwvr-9xcq).
- **Identities in the configuration file.**
  Every change would need an operator and a restart, and organization admins couldn't manage their own.
- **Revoke issued tokens on every `DELETE`.**
  Organization admins would write to `auth/revocations`, which every pod reads for every organization's tokens and which keeps entries for 367 days.
  Many deletes would slow authentication for the whole host.
- **Make service-account tokens readable and listable.**
  The secret can be returned only once, so a tool that loses the response can't recover it, and the long-lived token remains.

## Consequences

- Tekton needs no margit token in a Secret.
  Flux still does, because it can't call the exchange.
- An organization admin can grant `read` and `write` in the organization without a host admin.
  After an organization admin token leaks, revoking it isn't enough, and the organization's identities must be reviewed too.
- Whoever controls an issuer can act as every identity that names it.
  Anyone who can create pods under a trusted Kubernetes service account gets its scopes.
- The issuer's discovery document and JWKS must be readable without credentials.
  Kubernetes allows only service accounts [by default](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#service-account-issuer-discovery), so an operator binds `system:service-account-issuer-discovery` to `system:unauthenticated` or publishes both documents elsewhere.
- Each cluster needs its own issuer URL.
  Clusters that share a default such as `https://kubernetes.default.svc` can't be told apart.
- GitHub and GitLab put the branch in the default subject, so each branch needs its own identity.
  An older GitHub subject has only names, so a new owner of a released name can match it.
  GitHub's [immutable subjects](https://docs.github.com/en/actions/reference/security/oidc) prevent that.
- A bucket writer can put back an older signed identity, including a deleted one.
  This is worse than removing a revocation, because the identity issues new tokens until someone notices.
  The attacker also needs a JWT for the old subject.
  margit accepts this, and the threat model lists it.
- If one issuer serves both human login and CI, only `aud` separates the two token types.
  A CI job that can choose its `aud` can already pass as a human login under ADR 0023, and gets scopes if its token has a mapped group.
  An operator should use separate issuers.
- Every exchange adds an object under `audit/`, which margit never deletes.
  One exchange per CI job can make these the largest group of audit events.
- OpenFGA (#31) must decide whether an identity created again under an old name keeps the old one's relations.
- Listing `auth/workloads/<org>/` is a new use of LIST, which the [storage invariants](../architecture.md#storage-invariants) limit to named cases.
  Get and the exchange never list, so a stale LIST affects only the list route.
  Deleted identities stay in the bucket and are read by each list.
- New: the `SignedWorkloadIdentity` format, the key prefix `auth/workloads/`, the `workload:` subject, two audit bodies, the routes and the flag.
  Nothing breaks.
- The implementation updates the status of ADR 0023, Specs 3, 4, 7, 9, 11 and 13, `openapi.json`, `docs/architecture.md`, `docs/deployment.md` and the threat model.
- Tests:
    - Each exchange check fails on a token built to break it, and an unknown `iss` causes no outbound request.
    - A human ID token fails as `jwt`, and a workload JWT fails as `id_token`.
    - A discovery document with only the fields Kubernetes sends works.
    - An organization admin can't write an identity with an `admin` scope, take over one that has it, or name another organization's repository.
    - `PUT` twice writes once, and a read returns what was written.
    - A forged, copied or unverifiable identity is 500 on get and list and never yields a token, and only a host admin can clear it.
    - An identity signed by a revoked key works if it was written before the cut-off, and not otherwise.
    - A `PUT` with the stored values succeeds after its issuer is removed from the configuration.
    - Create, update and delete against the fake with dropped replies and 412s end in one state.
    - After a delete and a subject revocation, issued tokens and JWTs issued earlier are refused, also when the identity is created again.
    - The decoder has a fuzz test.
    - Under `e2e`, a JWT from a test issuer clones and pushes, and fails after the delete.
