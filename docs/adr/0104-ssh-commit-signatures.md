# 0104. SSH signatures on commits and tags

- Status: accepted
- Date: 2026-12-26
- Feature: [Commit signature verification (SSH) #37](https://github.com/KimNorgaard/margit/issues/37) and [Web UI #53](https://github.com/KimNorgaard/margit/issues/53)
- Supersedes, only for the new action below, the list of actions in [0021](0021-visibility-and-builtin-authorizer.md), [0033](0033-storage-api-foundation.md) and [0081](0081-caller-identity.md)
- Supersedes, only for signers, the rule in [0082](0082-forge-profiles.md) that others see a handle only beside a collaboration record

## Context

git can sign commits and tags with an SSH key, and margit stores those signatures without checking them.
A valid signature alone only shows that somebody held a key.
Saying who signed needs a record of whose key it is, and margit has none.
[Prior failures](../prior-art.md#signature-trust) include a CI token that added a trusted key, and a trust check that skipped SSH signatures.
Other servers also verified a commit that they had parsed differently from git ([GHSA-389r-gv7p-r3rp](https://github.com/advisories/GHSA-389r-gv7p-r3rp)).

## Decision

People register the SSH keys they sign with, called signer keys.
Storage keeps them, checks signatures when a client asks, and returns the result with the commit or tag.
Nothing in this ADR refuses a push.
Rules that require signatures on a protected branch need their own ADR, which also decides which algorithms an operator can turn off.

### Results

| State | Meaning |
|---|---|
| `verified` | The signature is valid, and its key is registered to an account |
| `unknown_key` | The signature is valid, but its key isn't registered or was removed |
| `invalid` | The signature is malformed or doesn't match the object, or a tag object names another tag than its ref |
| `unsupported` | It isn't an SSH signature, or this ADR doesn't cover its form |
| `unavailable` | Storage couldn't read the registered keys, whatever the signature, or the whole object |
| `none` | The object has no signature |

- `verified` says who signed.
  It says nothing about the author and committer names or email addresses in the object, which margit never compares.
- Each result is computed on request and not stored, so it changes when a key is registered or removed.
- A suspended account keeps `verified`, because the answer would otherwise show who is suspended.
- `verified` and `unknown_key` come with the key's `SHA256:` fingerprint and the algorithm.
- `verified` comes with the signer's `account_id` only for a caller with a token.
  It links all keys of a person, and an anonymous reader of a public repository need not learn that.

### Algorithms

| Key | Signature |
|---|---|
| `ssh-ed25519` | The same |
| `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521` | The same |
| `ssh-rsa` with 2048 to 8192 bits | `rsa-sha2-256`, `rsa-sha2-512` |
| `sk-ssh-ed25519@openssh.com`, `sk-ecdsa-sha2-nistp256@openssh.com` | The same. Without the touch flag it is `invalid` |
| `ssh-mldsa44-ed25519` | The same. Both halves must verify |

- The list is a constant in the code.
  Certificates, DSA, a smaller or larger RSA key and every other algorithm are `unsupported`.
- `ssh-mldsa87-p384` waits, and #37 stays open for it and for protected branches.
  On 2026-12-26 no OpenSSH release and no version of `golang.org/x/crypto/ssh` has it, and the [draft](https://datatracker.ietf.org/doc/draft-ietf-sshm-composite-sigs/) that defines both composites (version 04) isn't final.
- `golang.org/x/crypto/ssh` parses keys and verifies signatures.
  It needs a record under the [dependency criteria](../dependencies.md#adding-a-dependency).
- The new package `internal/sshsig` parses the [SSHSIG envelope](https://github.com/openssh/openssh-portable/blob/master/PROTOCOL.sshsig).
  It accepts version 1, `sha256` and `sha512`, the namespace that the caller names, an empty `reserved` field, no bytes after the last field, and at most 16 KiB.
  Anything else is `invalid`.

### What is checked

Storage reads the object's bytes from `git cat-file --batch` and never rebuilds them from parsed fields.

- **Commit.** The signature is the value of the header `gpgsig`, and the signed text is the object without that header.
  With a second `gpgsig` the result is `invalid`, and with another header that starts with `gpgsig` it is `unsupported`.
  git leaves all of those out of the signed text and shows no error, so somebody could add one later.
  Repositories in git's SHA-256 compatibility mode have such a header on honest commits too.
- **Annotated tag.** The signature starts at the last line that begins a signature of any format git knows, which are SSH, OpenPGP and X.509.
  The signed text is everything before it.
  Any header that starts with `gpgsig` makes it `unsupported`, because git accepts one that somebody else added.
  The name in the object must be the name of the ref after `refs/tags/`, because git accepts a signed `v1` under the name `v2`.
- **Lightweight tag.** The result is `none`, also if the commit it names is signed, because nobody signed the tag.
- The end line of the signature must be the last line, although git accepts text after it.
- The namespace is `git`.

### Signer keys

- One new object, `auth/signer-keys`, holds all of them, in the space that Spec 3 reserves for people's SSH public keys.
  Keys for SSH login ([#45](https://github.com/KimNorgaard/margit/issues/45)) will need an object of their own, so a signer key never gives access.
- `SignedSignerKeys` has the encoded `SignerKeys` and one ML-DSA-87 and one ECDSA P-384 signature by the pod's [signing keys](0012-signing.md), over the prefix `margit.v1.SignerKeys`, a zero byte and those bytes.
- `SignerKeys` has `schema_version`, `writer_token`, the `directory_id` of the [account directory](0079-storage-account-directory.md), a `generation` that rises by one with each write, and the keys.
  Each key has its SHA-256 fingerprint, algorithm, account ID, a title of up to 100 characters, the time it was added, the time it was removed if it was, and the audit event ID of the last change.
- Only `margit-store signer-keys init` creates the object, once for a deployment, as `account init` does for the directory.
  Until then every signature is `unavailable`, no page shows a label, and the routes answer 503.
  The command asks the operator to confirm that the deployment never had the object.
  Creating it on demand would turn a lost object into an empty one, and then anyone could register a removed key.
- Writes use `If-Match`, keep unknown fields and resolve an unknown outcome by reading back the `writer_token`.
  Nothing deletes the object.
- A pod treats the object as unavailable if it is missing, has an unknown `schema_version`, doesn't verify against the trusted keys, names another directory, or has a lower generation than the highest one that this pod knew before it sent the request.
- Results use a copy that a pod revalidates after 10 seconds, like the [revocations](0022-access-tokens.md).
  A change reads the object and the caller's account anew.
- An account can have 50 keys and 200 including removed ones, and the object can have 4 MiB.
  Keys that a host admin removed don't count toward the 200, so a thief with a stolen token can't fill it for good.
  Past a limit, adding a key is 422.
- A fingerprint belongs to one account for good.
  A removed key stays in the object, so nobody else can register it, and only its own account can add it again.

### Routes

All need accounts to be on ([ADR 0077](0077-storage-accounts.md)) and a person with an account.
A service account, a person without an account and a browser session get 403.

| Route | Effect |
|---|---|
| `GET /-/api/v1/signer-keys` | Lists the caller's keys, removed ones included |
| `POST /-/api/v1/signer-keys` | Adds a key from `public_key`, `title` and `proof` |
| `DELETE /-/api/v1/signer-keys/{fingerprint}` | Removes one of the caller's keys, or with `host:admin` anyone's |

- The routes check a new action, `WriteSelf`, on the host.
  The built-in authorizer allows it for a human whose token holds a `write` or `admin` repository scope.
  The tokens of a browser session only read, so a compromised forge can't add a key for its visitors.
- `DELETE` needs `WriteSelf` for the caller's own key.
  For any other fingerprint it needs `HostAdmin` instead, and answers 404 without it, whether the key exists or not.
- `proof` is an SSH signature by the new key, in the namespace `margit-signer-key`, over the three lines `margit-signer-key-v1`, the server's `-public-url` and the account ID, each with a newline.
  The URL is scheme, host in lowercase and a port that isn't the default, and nothing after it.
  Without it, somebody could register another person's public key and appear as the signer of their commits.
  The CLI writes the URL that it connects to, so a proof given to one server is refused by another.
- The fingerprint is unpadded base64url in the path.
- Adding a key answers 201.
  Adding one that the caller already has, and removing one that is already removed, change nothing and answer 200.
  A key of another account is 409, after the proof has verified.
- Each attempt to write the object writes a signed audit event first, `SignerKeyAdded` or `SignerKeyRemoved`, as a token issue does.
  It has the fingerprint, algorithm, owner's account ID, directory ID and proposed generation, besides the actor.
  The event alone doesn't prove that the change took effect.
- `margit signer-key list`, `add <file>` and `remove <fingerprint>` call the routes.
  `add` runs `ssh-keygen -Y sign` for the proof, and margit never reads the private key.
  It first says that every signed-in reader of a signed commit will see who signed it.

### Results in the Storage API

- `GET .../commits`, `.../commits/{oid}` and `.../compare` take `signatures=true`, and any other value is 422.
  Each `Commit` then has `signature` with `state`, `fingerprint`, `algorithm` and `account_id`.
  Without the parameter nothing is read or checked, and links to further pages keep it.
  An older pod ignores it and sends no `signature`, which means that nothing was checked.
- The new route `GET .../tags` takes `prefix`, `limit` and `cursor` like `.../refs`, with full ref names, and returns the tags of one page.
  It follows the rules of Spec 13 for routes that read git objects, so it checks access to the same manifest that it reads the tags from.
  Each has `name`, `name_raw`, `oid` and `signature` and, for an annotated tag, `tagger` and `target_oid`, the object that it names directly.
- A request reads at most 8 MiB of objects for this.
  The objects past that are `unavailable`.
- With accounts off, every signature is `unavailable`.

### Web UI

- History, commit, tag and pull request commit lists have a label on each signed object.

| Case | Label |
|---|---|
| `verified`, and the forge has a [profile](0082-forge-profiles.md) for the account | "Verified" and the signer's handle |
| `verified` for an anonymous visitor, or without a profile | "Signed", in a neutral color |
| `unknown_key`, `invalid` or `unsupported` | "Unverified", in a neutral color |
| `unavailable` or `none` | Nothing in a list. The commit page says `unavailable` in words |

- The handle is in the label because an author name can be anyone's.
  A commit that names Alice as author and is signed by Eve shows "Verified" and Eve's handle.
- The label opens a popover with the state in words, the handle, the fingerprint, the algorithm and a note that the author isn't checked.
- A handle beside a signature is an exception to [ADR 0082](0082-forge-profiles.md).
  Its owner agrees by registering the key, and only signed-in visitors see it.

### Rotation and recovery

- To change keys, a person adds the new one and keeps the old one, so earlier commits stay verified.
- Removing a key makes all its commits `unknown_key`, earlier ones too.
  The dates in a commit are the signer's choice, so nothing shows which commits were signed before a key leaked.
- Before the operator stops trusting a retired signing key of margit, `margit-store signer-keys sign` signs the object again with the current one, raises the generation and writes an audit event.
  It verifies the object first, with the trusted keys in its own flags.
- `margit-store signer-keys restore` replaces an object that was lost, or that somebody with a stolen signing key may have written.
    - The operator stops all storage pods first and starts them again afterwards, so no pod remembers a higher generation.
    - It takes a copy from a backup and the copy's SHA-256 digest, which the operator keeps outside the bucket.
      The digest is what makes the copy trusted, because its signature can be from the stolen key.
    - It takes the fingerprints that were removed since the copy, which the audit log names, and marks them as removed.
      Otherwise those keys would count again.
    - It signs the result with the current key, raises the copy's generation by one and writes it create-only, or with `If-Match` over an object that it doesn't trust.
    - People add later keys again.

## Alternatives

- Storing results at push time, as other servers do, keeps "Verified" after a key is removed.
  It needs a stored fact for each commit, a rule for commits pushed before the key was registered, and trust in an old answer after a leak.
- Matching the commit's email address makes the identity provider's email a proof, and an address can move to another person.
- `git verify-commit` with an allowed signers file starts two processes per commit, accepts the headers and tag names that this ADR refuses, and reports results as text.
- Keys in the account directory would share its recovery archive, but every key change would then need a new directory version and an archive write.
- Keys in the forge's database would leave storage unable to use them in a later push rule.
- `account_id` for everyone would be simpler, but Spec 13 already keeps the accounts behind pushes from anonymous readers.
- An unsigned object, like the revocations, would let anyone with write access to the bucket make commits look signed by someone else.

## Consequences

- The bucket gets one object, the Storage API four routes and one parameter, and the audit log the events `SignerKeyAdded`, `SignerKeyRemoved`, `SignerKeysInitialized`, `SignerKeysSigned` and `SignerKeysRestored`.
  All are additive, and nobody sees a result until an operator runs `signer-keys init`.
  They run it after every pod is upgraded, because an older pod answers 404 on the routes.
- A stolen token of a person with a write scope can register the thief's key, also if a CI job held it.
  Commits by that key show the victim as signer until it is removed, even after the token has expired.
  The deployment guide tells operators to check a person's signer keys when they revoke the person's tokens.
- A bucket writer can put back an older signed object, which brings back a removed key on pods that haven't seen a newer one.
  margit accepts this for revocations as well.
- Specs 3, 4, 7, 9, 11 and 13, the traceability tables, the architecture, the [planned design](../planned-design.md), which says that a commit signature proves the author, the threat model, and the deployment and recovery guides change with the implementation.
- The work ships in three pull requests, which are the keys with their routes and CLI commands, the results in the Storage API, and the web UI.
- Tests:
    - Signatures made by `ssh-keygen` for each algorithm on the list, on a commit and a tag, and by git itself.
    - For each algorithm, a valid signature by an unregistered key.
      For the composite, one broken half at a time.
    - A lightweight tag on a signed commit, a signed tag with an added `gpgsig` header, and a link to a second page.
    - A restore after a lost object, after a forged one with the highest generation, and with a key that was removed since the copy.
    - Commits with a repeated `gpgsig`, `gpgsig-sha256`, `gpgsigx`, a `mergetag` with its own signature, no newline at the end, and another namespace.
      Tags with a signature of another format after the SSH one, text after the end line, and another name than the ref.
      Each result is compared with `git verify-commit` or `git verify-tag`, and margit may only be stricter.
    - Adding a key with a service token, a session token, a read-only token, no account, another person's proof, a proof for another server and another person's key.
    - Removing another person's key with and without `host:admin`.
    - An anonymous caller, who gets no `account_id`.
    - Two pods that add and remove at once, a lost reply, a missing or forged object, an unknown schema version, an older generation and another directory.
    - Fuzz targets for the envelope, the object parsing and `SignerKeys`.
