# 0121. Return to the same page after sign-in

- Status: accepted
- Date: 2026-12-28
- Feature: Web UI, [#53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the target after sign-in: "Redirect to a fixed local page" in [0075](0075-browser-sessions.md#login)

## Context

Sign-in to the web UI always ends on the front page.
A person who opens a link to a file in a private repository gets "Not found", signs in, and then has to open the link again.
The same happens when a session ends while somebody reads a page.

A sign-in that takes its target from the request can send people to another site, which is an open redirect.
The target must also not start an action or leak to the identity provider.

## Decision

A sign-in link has the address of its page, as in `/-/login?to=/acme/app/blob/main.go`, and a completed sign-in leads back there.

- `GET /-/login` checks `to` and puts it in the sealed login cookie with the state, nonce and verifier.
  The callback reads it only from that cookie.
  The identity provider gets the random state as before, and never the address.
- The target is the path and query of a page on this host.
  It starts with one `/` and has no scheme, host or backslash.
- The login cookie keeps its limit of 1,024 bytes, which leaves room for a target of about 500.
  A longer one is left out, by the page that has the link as well, because an address over 8,192 bytes is refused.
- The target is never a path under `/-/`, except `/-/profile`, and never the link that continues a merge.
  Sign-in, sign-out and that link do more than show a page, and their addresses can hold codes.
  This is checked on the decoded path, and a path with a `.` or `..` segment or an empty one is refused, because a browser or the router would turn it into another path.
- A missing, repeated, refused or left out `to` is no error.
  The sign-in then ends on the front page, as today.
- The browser keeps the part of an address after `#` to itself, so marked lines are lost.
- The page of a request that isn't a GET has a link without `to`, because its address isn't a page.
  Links that open sign-in in a new tab beside an unsent form are such links.
- "Not found" and "Session ended" have the address too.
  Each repeats only what the visitor asked for, so a private repository still gives the same page as a missing one.
- The page of a failed sign-in links to a sign-in without `to`.
  A callback with another state still leaves the login cookie, so it can't cancel a sign-in.
- Sign-out still ends on the front page.

## Alternatives

- The `Referer` header is never sent, because pages have the policy `no-referrer`.
- The target in the state parameter would show private paths to the identity provider.
- A second cookie for the target needs its own protection and can belong to another sign-in.
- A script could keep the address, but sign-in must work without JavaScript.

## Consequences

- Another site can link to a sign-in with a target of its choice on this host.
  It could link to that page directly, and the pages that can be a target change nothing.
- The path of a private file is in the address of the sign-in request, so a proxy in front of the forge can log it.
  The same proxy already sees the address of the page.
- Pods of the previous release accept the cookie, ignore the new field and end on the front page, so a rolling upgrade needs no action.
- [Spec 9](../spec/09-auth.md#762-login) describes the new target.
  No bucket key or storage route changes, and nothing breaks.
- Tests cover a full sign-in back to a page with a query, each refused target, a target over the limit, a forged cookie, a sign-in that starts on one pod and ends on another, and equal pages for a private and a missing repository.
  A fuzz test checks that no accepted target leaves the host or reaches a refused route.
