# 0108. Credentials for reading merge receipts

- Status: accepted, the challenge in a 401, only for merge ticket issuance, superseded by [0110](0110-merge-ticket-credential.md), the sentence in "Decision" that every other route keeps its credentials and its challenge, only for the two routes for automatic versions, superseded by [0112](0112-automatic-pull-request-versions.md)
- Date: 2026-12-27
- Feature: [Approval attestations #39](https://github.com/KimNorgaard/margit/issues/39) and [Pull requests #51](https://github.com/KimNorgaard/margit/issues/51)
- Supersedes, only for get and list of merge receipts:
    - `Authenticate`, `Check` and the 404 for a missing name in the [wrapper](0033-storage-api-foundation.md#routes-and-authorization) of 0033.
    - The challenge in a 401, which that wrapper takes from [0020](0020-authn-authz-admission.md#smart-http).
    - The decoder's error text in a 400 in [0038](0038-storage-api-openapi.md#wire-changes).
    - The caller's token being optional in [0087](0087-review-storage.md#operations).
    - The sentence in [0101](0101-forge-cancellation-actor.md#decision) that every other review request keeps its credentials.

## Context

A forge that loses the reply to a merge gets or lists its receipts with its forge credential ([ADR 0087](0087-review-storage.md#operations)).
[Recovery](0092-browser-merge.md#recovery) runs without a signed-in person, so ADR 0087 makes the caller's token optional.
It doesn't say what storage does with a token that is sent anyway.
[ADR 0101](0101-forge-cancellation-actor.md#decision) refuses one on a cancellation, but leaves these two reads as they were.
A receipt holds a person's account ID and subject, and the refs and commits of a repository that can be private, so it is [private review data](../prior-art.md#private-review-data).

## Decision

Storage authenticates both reads only by the `Margit-Forge-Client` header, as it does a cancellation.
Both routes stay in the route table, but their check uses the forge credential in place of a principal.
The first row that matches gives the answer.

| Request | Answer |
|---|---|
| Any `Authorization` header, valid or not, or empty | 401, without verifying the token |
| No valid forge credential | 401 |
| The name in the path doesn't exist, or its repository ID isn't in the client's list | 403 |
| The name or the manifest can't be read | 500 |

- Storage does these checks before it reads the body or judges any ID, `limit` or `cursor`.
  It then compares the repository ID in the request with that of the name, as ADR 0087 requires.
- The client ID for the lookup comes from the verified credential, and the request has no field for one.
  Two clients can use the same operation ID, and each gets only its own receipt.
  If this client has no receipt for an ID, the answer is the same whether or not another client has one.
- Neither read needs a body.
  A 400 for a malformed body, or for one with any field, has a fixed message, because the decoder's own text repeats unknown member names.
- Every 401 from these two routes has exactly one challenge, `WWW-Authenticate: Margit-Forge-Client realm="margit"`.
  It replaces the Bearer challenge that [Spec 13](../spec/13-storage-api.md#33-headers) requires on every 401.
  [RFC 9110](https://www.rfc-editor.org/rfc/rfc9110.html#section-15.5.2) requires a challenge that applies to the resource, and Bearer doesn't, because these routes refuse every Bearer token.
- `Margit-Forge-Client` is a new authentication scheme, private to margit and not registered with IANA.
  It tells the client to send the existing `Margit-Forge-Client` header, with its format unchanged, and no `Authorization` header.
  `realm` is its only parameter, and a client ignores any other.
  Responses keep `Cache-Control: no-store`, because a scheme that doesn't use `Authorization` [must disallow caching itself](https://www.rfc-editor.org/rfc/rfc9110.html#section-16.4.2).
- Errors and logs about these reads hold neither the client ID nor any binding value except the repository ID.

Neither read writes a WAL entry, so there is no actor to record.
The rest of ADR 0087 stays, including that these reads compare no marker and also work after a restore.
Every other route keeps its credentials and its challenge.
That includes a cancellation, whose challenge is a separate decision.

## Alternatives

- **Verify a token if one is sent, and require `Read`.**
  The same receipt would have two access rules, and a forge could skip the stricter one by leaving out the token.
- **Require a token with `Read`.**
  Recovery has no person whose token it could send.
- **Ignore the `Authorization` header.**
  A request with a revoked token would succeed, against [ADR 0022](0022-access-tokens.md#verifying).
- **Keep the Bearer challenge, alone or next to the new one.**
  It asks for a token that these routes always refuse.
- **Send no challenge, or answer 403 for a missing credential.**
  HTTP requires a challenge with every 401, and a 403 wouldn't tell the forge that its credential is missing or wrong.
- **Answer 404 for a missing name.**
  Any forge client could then find out which repositories exist.

## Consequences

- Storage checks no person's access on these reads.
  The forge must check it before it shows anyone a value from a receipt.
- A stolen forge credential reads every receipt of that client in its listed repositories, as ADR 0087 already allows.
  It reads no receipt of another client.
- No stored format changes, and nothing breaks, because no release serves these routes yet.
- The implementation updates the architecture, the threat model, Spec 9 and [Spec 13](../spec/13-storage-api.md#44-forge-client-credential).
  Spec 13 defines the scheme and limits the Bearer challenge to the other routes.
  The OpenAPI document gives these two routes their own 401 response, because the shared one names Bearer.
- A generic HTTP client doesn't know the scheme and can't answer the challenge.
  Only a forge calls these routes, and it sends the header with every request.
- Tests, for both reads:
    - Send a valid, a revoked, a malformed and an empty `Authorization` header with a valid forge credential, and expect 401 and no call to the authenticator.
    - Expect exactly the one `Margit-Forge-Client` challenge and `Cache-Control: no-store` on every 401, and no Bearer challenge.
      Expect a 401 from a registration route to keep the Bearer challenge.
      Answer the forge's client with a 401, and expect it to send no request with an `Authorization` header.
    - Send no credential, a wrong one, one for another repository and one for a missing name, and expect the answers in the table.
      Repeat them with a malformed body and malformed IDs, and expect the same answers.
    - Fail the name lookup and the manifest read, and expect 500 with a valid credential and 401 without one.
    - Point the name at another repository in the client's list, and expect a refusal.
    - Read as a second client with access to the same repository.
      Expect its list to leave out the first client's receipts, and a get of one to match the answer for an unknown operation ID.
    - Record receipts with the same operation ID for both clients.
      Expect a get and a list by each client to return its own receipt and not the other's.
    - Send the client ID and each binding value as an unknown member name, and expect the fixed message.
    - Search the errors and logs, and expect no client ID and no binding value except the repository ID.
