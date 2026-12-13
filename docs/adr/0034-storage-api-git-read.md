# 0034. Storage API refs, browse and compare

- Status: accepted, the `storageapi.proto` messages superseded by [0038](0038-storage-api-openapi.md)
- Date: 2026-12-13
- Feature: Storage API (phase 1), [#29](https://github.com/KimNorgaard/margit/issues/29)

## Context

The CLI and the forge read refs, trees, files, history and diffs through the Storage API ([APIs](../architecture.md#apis)).
[ADR 0033](0033-storage-api-foundation.md) fixed the conventions, the route table and the authorization wrapper.
Refs are in the manifest, and everything else needs git objects, which only the pod's cache holds ([ADR 0016](0016-local-cache.md)).
margit runs `git` for object work and never parses packs in Go ([principles](../principles.md#follow-git-and-common-practice)).
Ref names, paths and commit messages are bytes that need not be UTF-8, and protojson refuses a `string` that isn't valid UTF-8.

## Decision

### Endpoints

Every route checks `Read` on the repository, with the repository resource kind of ADR 0033.

| Method and path | Source | Returns |
|---|---|---|
| `GET /-/api/v1/repos/{org}/{repo}/refs?prefix=` | Manifest | A page of refs, name order |
| `GET /-/api/v1/repos/{org}/{repo}/refs/{ref...}` | Manifest | One ref. `{ref...}` is the name without `refs/` |
| `GET /-/api/v1/repos/{org}/{repo}/tree?ref=` | `git ls-tree` | The root tree's entries |
| `GET /-/api/v1/repos/{org}/{repo}/tree/{path...}?ref=` | `git ls-tree` | One tree's entries |
| `GET /-/api/v1/repos/{org}/{repo}/blob/{path...}?ref=` | `git cat-file` | The file's bytes |
| `GET /-/api/v1/repos/{org}/{repo}/commits?ref=&path=` | `git log` | A page of commits |
| `GET /-/api/v1/repos/{org}/{repo}/commits/{oid}` | `git log -1` | One commit |
| `GET /-/api/v1/repos/{org}/{repo}/compare?base=&head=` | `git merge-base`, `git log`, `git diff` | Merge base, counts, commits, files |

- A ref and a file path never sit in adjacent path segments ([prior art](../prior-art.md#storage-api-paths-and-names)).
  The ref is always in the query.
- The refs endpoints read the manifest that the wrapper already read, and run no git.

### Revisions

`ref`, `base` and `head` accept only a full ref name that is in the manifest, such as `refs/heads/main`, or a 40-character lowercase hex OID.
The handler resolves a ref name to its OID from the manifest snapshot the git command runs against.
It then peels that OID with `git rev-parse --verify --end-of-options <oid>^{commit}`, so an annotated tag resolves to its commit, and passes git only the commit's OID.
An absent `ref` means the default branch.
A ref that isn't in the manifest, an unborn default branch, an OID that isn't in the repository, and an object that doesn't peel to a commit, such as a tag of a tree, are 404.

git's revision syntax never reaches git.
`HEAD~1`, `@{...}`, `:/text` and `--option` are all refused with 422, because `:/text` searches the whole history and an argument that starts with `-` is an option.
The same check applies to the OID inside a `commits` cursor.

A path, in the URL or in `?path=`, must not hold a NUL byte, and `?path=` must be a clean relative path with no `.` or `..` segment, no empty segment and no leading `/`.
A bad URL path is 404 and a bad `?path=` is 422, before git runs.

### Running git

- Handlers run git through `cache.Read`, under the repository's shared lock, against the snapshot `Read` passes them ([ADR 0016](0016-local-cache.md)).
- Every command gets `GIT_LITERAL_PATHSPECS=1`, `--end-of-options` before revisions, and `--` before paths, so a path is never a pattern or an option.
- Each request's git work stops after 30 seconds.
  The response is 503 if no header was sent yet.
  Fetches hold the same shared lock, so a slow read delays only pushes to that repository on that pod.
- `storageapi.Config` gains `Cache *cache.Cache`, the cache Smart HTTP uses.

### Bytes in JSON

Ref names follow `git check-ref-format`, which allows any byte from `0x80` up, so they can be invalid UTF-8 but never hold a space or a control character.
Tree entry names can hold any byte but NUL and `/`, and paths any byte but NUL.
Commit messages, author names and emails can hold any byte.

| Field | JSON |
|---|---|
| Ref name, tree entry name | `name`, a string with invalid UTF-8 replaced by U+FFFD, and `name_raw`, the exact bytes as base64 |
| Commit message, author and committer name and email | A string with invalid UTF-8 replaced by U+FFFD |

A client addresses a ref or path by percent-encoding its raw bytes in the URL.
One bad name changes only its own entry, never the listing ([prior art](../prior-art.md#storage-api-paths-and-names)).

### Responses

```proto
// storageapi.proto, margit.storageapi.v1
message Ref {
  string name = 1;
  bytes name_raw = 2;
  string oid = 3;
}

message RefList { repeated Ref refs = 1; }

message TreeEntry {
  string name = 1;
  bytes name_raw = 2;
  string type = 3;   // "blob", "tree" or "commit" (a submodule)
  string mode = 4;   // octal, such as "100644"
  string oid = 5;
  int64 size = 6;    // blobs only
}

message Tree {
  string oid = 1;
  repeated TreeEntry entries = 2;
  bool truncated = 3;
}

message Signature {
  string name = 1;
  string email = 2;
  int64 time = 3;       // Unix seconds, as git stores them
  string tz_offset = 4; // such as "+0200"
}

message Commit {
  string oid = 1;
  repeated string parents = 2;
  Signature author = 3;
  Signature committer = 4;
  string message = 5;
}

message CommitList { repeated Commit commits = 1; }

message FileChange {
  string path = 1;
  bytes path_raw = 2;
  string old_path = 3;     // renames only
  bytes old_path_raw = 4;
  string status = 5;       // "added", "modified", "deleted", "renamed", "type_changed"
  int64 additions = 6;     // -1 for binary files
  int64 deletions = 7;
}

message Comparison {
  string merge_base = 1;
  int64 ahead_by = 2;
  int64 behind_by = 3;
  repeated Commit commits = 4;
  repeated FileChange files = 5;
  bool truncated = 6;
}
```

- A tree lists at most 10,000 entries, then sets `truncated`.
  Git's own order is kept.
- `commits` pages with `limit` and `cursor` as in ADR 0033.
  The cursor holds the start OID and the number of commits already returned, and the next page runs `git log --skip`.
  A ref that moves between pages doesn't change the walk, because the start OID is fixed.
  `path` limits the log to commits that touch it.
- A commit's times are Unix seconds and the offset, as git stores them.
  `google.protobuf.Timestamp` stops at the year 9999, and git accepts later times.
- `compare` lists at most 250 commits and 300 files, like GitHub, and sets `truncated` past either.
  Files come from `git diff --find-renames` between the merge base and `head`.
  `base` and `head` with no common ancestor are 404, as on GitHub.
- `compare` with `Accept: text/plain` returns the patch as `text/plain; charset=utf-8`, at most 10 MiB, and 422 past that.
  The patch is read whole before the response starts.

### Raw blobs

`blob` finds the file's OID and size with `git ls-tree -l`, sets `Content-Length`, and streams the file with `git cat-file blob`.
If git fails after the headers are sent, the handler aborts the connection, so the client sees a short body instead of a complete-looking file.
margit picks the content type from the first 8000 bytes, never from the file name, a sniffer or a client header ([prior art](../prior-art.md#raw-content)).

| First 8000 bytes | Headers |
|---|---|
| No NUL, git's binary test, and valid UTF-8, ignoring a sequence cut off at the end | `Content-Type: text/plain; charset=utf-8` |
| Anything else | `Content-Type: application/octet-stream`, `Content-Disposition: attachment` |

A path that names a tree or a submodule is 404, as is a missing path.

Middleware adds `Content-Security-Policy: sandbox` to every Storage API response, next to `nosniff` from ADR 0033, so a raw blob, a patch and an error carry it alike.

### Practice in other servers

| | GitHub | Gitea 1.22 | GitLab |
|---|---|---|---|
| Refs | `/git/refs/{ref}`, `/git/matching-refs/{ref}` | `/git/refs/{ref}` | `/repository/branches`, `/repository/tags` |
| Tree | `/git/trees/{sha}`, `truncated` | `/git/trees/{sha}` | `/repository/tree?path=&ref=` |
| Raw file | `/contents/{path}?ref=` with a raw media type | `/raw/{path}?ref=` | `/repository/files/{path}/raw?ref=` |
| Log | `/commits?sha=&path=`, page numbers | `/commits?sha=&path=` | `/repository/commits?ref_name=&path=` |
| Compare | `/compare/{base}...{head}`, 250 commits, 300 files | `/compare/{basehead}` | `/repository/compare?from=&to=` |

Sources: GitHub's [git trees](https://docs.github.com/en/rest/git/trees), [contents](https://docs.github.com/en/rest/repos/contents), [commits](https://docs.github.com/en/rest/commits/commits) and [compare](https://docs.github.com/en/rest/commits/commits#compare-two-commits), Gitea's [1.22 API](https://docs.gitea.com/api/1.22/), GitLab's [repositories](https://docs.gitlab.com/api/repositories/), [repository files](https://docs.gitlab.com/api/repository_files/) and [commits](https://docs.gitlab.com/api/commits/).
The Gitea paths and GitLab's limits are unverified.

margit follows GitHub's limits and field names.
It deviates in three places.
Revisions go in the query, as GitLab does, because a ref with `/` in a path segment next to a file path resolved the wrong ref in Gitea.
Revisions are full ref names or OIDs only, because git's revision syntax is a search language and an option parser.
Raw blobs get an attachment unless they are plain text, because a stored HTML file served inline from margit's origin is stored XSS.

## Alternatives

- **Parse objects in Go with go-git.**
  The principles leave object work to git, and go-git has missed repository corruptions that git catches ([prior art](../prior-art.md#go-git-is-not-enough-for-pack-work)).
- **Pass `ref` to `git rev-parse`.**
  `:/text` walks the whole history, and git's syntax would become part of the API contract.
- **Page trees by name.**
  Trees are sorted in git's order, which isn't byte order for names that differ only by a trailing tree slash, and few trees reach 10,000 entries.
- **Page the log from the last commit returned.**
  For history with merges, the ancestors of that commit aren't the rest of the walk, so pages would repeat or skip commits.
- **`google.protobuf.Timestamp` for commit times.**
  protojson can't encode a time after the year 9999, so one such commit would fail every page that lists it.
- **Content type from the file extension.**
  An extension is attacker-chosen, and the prior-art rule forbids it.
- **Blob contents base64 in JSON, as GitHub's contents API does.**
  It costs a third more bytes and memory for the whole file, and the raw route covers the CLI's need.
- **String fields only, with invalid bytes replaced.**
  A client couldn't address a ref or file whose name isn't UTF-8.
- **Raise the limits with an option.**
  No phase 1 client needs more, and a later revision can add one.

## Consequences

- New messages in `margit.storageapi.v1`, and Spec 13 gains the refs, browse and compare sections.
  No bucket format changes, and nothing breaks.
- The Storage API now holds the cache's shared lock, so a slow browse or compare delays pushes to that repository on that pod, as a slow fetch does.
  The 30-second limit bounds it.
- A pod with a cold cache downloads a repository's packs on its first browse, as on its first fetch.
- Tests:
    - Each endpoint against a real repository built with `git` in a temp directory and pushed through the fake store, including an empty repository, an unborn default branch, a submodule entry and a symlink.
    - Ref names with invalid UTF-8 and `%`, and paths with invalid UTF-8, a newline, a space and `%`, round-trip through `name_raw` and percent-encoding, and a bad name leaves the rest of the listing intact.
    - `HEAD~1`, `:/x`, `-x`, an abbreviated OID, a ref outside the manifest, and the same values inside a cursor are refused before git runs.
    - A path with `*`, `:` or a leading `-` names exactly that file, and a NUL, `..` or a leading `/` in a path is refused before git runs.
    - An annotated tag resolves to its commit in every endpoint, and a tag of a tree is 404.
    - A commit dated after the year 9999 is listed.
    - Compare of two unrelated histories is 404.
    - The log's pages, with a merge in the history, return every commit once when the ref moves between pages.
    - A blob with HTML, a NUL, invalid UTF-8, plain text, and a multi-byte character across byte 8000 gets the headers in the table, with `Content-Length`.
      Every Storage API response, error responses included, carries `sandbox` and `nosniff`.
    - A blob whose git process dies mid-stream reaches the client as a short body.
    - Compare truncates at 250 commits and 300 files, refuses a patch over 10 MiB with 422, and reports renames.
    - A git command that outlives the limit is killed, and the response is 503.
    - The route test from ADR 0033 covers every new route.
