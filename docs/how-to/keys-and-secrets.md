# Manage keys and secrets

Mount the same set of Kubernetes Secrets on every storage pod, one Secret for each purpose.

1. **Signing keys** (`-signing-key-dir`): asymmetric private keys (ML-DSA-87 + ECDSA P-384) that sign WAL entries, host audit events, account directory generations, SSH signer-key lists, the SSH login registry, and key endorsements.
   Pods publish the corresponding public keys to `auth/signing-keys` in the bucket so any verifier can check signatures, while trusting only key IDs listed in `-trusted-key-ids`.
1. **Token keys** (`-token-key-dir`): symmetric HMAC-SHA-384 keys that MAC access tokens, browser login state cookies, session records, SSH login confirmations and forms, and review observations.
   Only `margit-store` verifies them.
1. **Push certificate seed** (`-push-cert-seed-file`), only for [signed pushes](deploy-storage.md#enable-signed-pushes).
1. **SSH host key** (`-ssh-host-key`), only for [Git over SSH](authentication.md#enable-git-over-ssh).

Back up the shared Secrets and your `-trusted-key-ids` list securely outside the cluster.

## Push certificate seed

Generate a dedicated seed in a private directory.
Keep the 48 raw bytes unchanged, including any newline bytes.

```sh
umask 077
openssl rand -out seed 48
```

Mount the same file read-only at `/run/secrets/push-cert/seed` on every storage pod, separate from the token keys.
For rotation, replace it everywhere with `Recreate`.
HTTP clients holding an old challenge must start the push again.

## SSH host key

Generate one dedicated Ed25519 host key in OpenSSH format in a private directory.
The server must be able to read it without a passphrase.

```sh
ssh-keygen -t ed25519 -N '' -f host_ed25519
ssh-keygen -lf host_ed25519.pub
```

Mount `host_ed25519` read-only on every storage pod at the same path.
Distribute the public key and fingerprint independently of the SSH service so [clients can pin it](authentication.md#register-and-use-a-login-key).
For planned rotation, distribute and pin the next public key before replacing the Secret and restarting pods.
Remove the old pin after the switch.

## Generate signing keys

`-signing-key-dir` must contain two PKCS#8 PEM private keys named `ml-dsa-87.pem` and `ecdsa-p384.pem`.
Generate them with **OpenSSL 3.5 or newer**, passing `ml-dsa.output_formats=seed-only` because Go's standard library parses seed-only ML-DSA private keys:

```sh
umask 077
openssl genpkey -algorithm ML-DSA-87 \
  -provparam ml-dsa.output_formats=seed-only \
  -out ml-dsa-87.pem
openssl genpkey -algorithm EC \
  -pkeyopt ec_paramgen_curve:P-384 \
  -out ecdsa-p384.pem
```

Compute each key's 96-character hex key ID (the SHA-384 digest of its SubjectPublicKeyInfo DER encoding) to pass in `-trusted-key-ids`:

```sh
for f in ml-dsa-87.pem ecdsa-p384.pem; do
  openssl pkey -in "$f" -pubout -outform DER | openssl dgst -sha384 -r | cut -d' ' -f1
done
```

Pass both comma-separated IDs in `-trusted-key-ids=<ml-dsa-id>,<ecdsa-id>`.
A pod refuses to start if its mounted private keys are absent from `-trusted-key-ids`, or if any ID appears in both `-trusted-key-ids` and `-revoked-key-ids`.

## Rotate signing keys without downtime

Never swap private keys and `-trusted-key-ids` in a single rollout: new pods would immediately sign WAL entries that older pods do not yet trust, causing old pods to reject repositories until their rollout finishes.

Instead, rotate signing keys across **two rollouts**:

1. Generate the new `ml-dsa-87.pem` and `ecdsa-p384.pem` pair offline and compute both new SHA-384 key IDs.
1. Append both new key IDs to `-trusted-key-ids` while keeping the **old** private keys mounted in `-signing-key-dir`, then roll out every storage pod and wait for all old pods to terminate.
1. Replace `ml-dsa-87.pem` and `ecdsa-p384.pem` in the Secret with the new pair and roll out every storage pod again.
1. If you initialized [SSH commit signer keys](authentication.md#ssh-commit-signing-keys), re-sign `auth/signer-keys` from one updated pod:

   ```sh
   margit-store signer-keys sign \
     -store=s3 -bucket=margit-prod \
     -signing-key-dir=/run/secrets/signing \
     -trusted-key-ids="$TRUSTED_KEY_IDS" \
     -pin-file=/etc/margit/account.pin
   ```

1. If you initialized the [SSH login registry](authentication.md#ssh-login-registry), verify and re-sign it from one updated pod while the old and new key IDs are trusted.
   Skip this step if an attacker could have changed the bucket during a signing key compromise.

   ```sh
   margit-store ssh-login-keys sign \
     -store=s3 -bucket=margit-prod \
     -signing-key-dir=/run/secrets/signing \
     -trusted-key-ids="$TRUSTED_KEY_IDS" \
     -pin-file=/etc/margit/account.pin
   ```

Keep retired key IDs in `-trusted-key-ids` permanently so historical WAL entries, audit events, and account directory archive records signed by those keys remain verifiable.

## Revoke a compromised signing key

If a signing private key may have leaked, retiring it is not enough because an attacker who also gains bucket write access could sign forged WAL entries with the leaked key.
Revocation uses a current trusted key pair to endorse legitimate messages signed before a chosen cutoff timestamp (`-before`), then moves the leaked key IDs from `-trusted-key-ids` to `-revoked-key-ids`.

!!! danger "Account directory precaution"

    `margit-store key revoke` does not endorse signatures on `auth/accounts` or its recovery archive.
    Once a key ID moves to `-revoked-key-ids`, pods and `account recover` refuse any account directory epoch containing a record signed by that key.
    If accounts were ever initialized in your deployment, **close accounts on every pod first** ([Close accounts](authentication.md#close-accounts)), preserve both buckets and external evidence untouched for investigation, and keep accounts closed throughout the revocation.
    You can reopen accounts afterwards only if independent evidence proves the compromised key never signed any generation or audit intent in the current epoch.

1. Generate a fresh key pair and rotate all pods onto it using the two-rollout procedure above so no pod signs with the compromised keys.
   **Do not** run `margit-store signer-keys sign` yet if an attacker could have modified `auth/signer-keys`.
   If the holder of the compromised keys could write to the bucket, never re-sign `auth/ssh-login-keys` from that bucket, even if the signatures verify.
   Preserve the [backup and independent audit history](recovery.md#back-up-the-bucket) and keep SSH off.
   Endorsements cannot recover the login registry.
1. Run `margit-store key revoke` **without `-write`** in a pod to inspect what the compromised pair signed before and after your candidate RFC 3339 cutoff timestamp:

   ```sh
   margit-store key revoke \
     -store=s3 -bucket=margit-prod \
     -signing-key-dir=/run/secrets/signing \
     -trusted-key-ids="$TRUSTED_KEY_IDS" \
     -key-ids=<leaked-ml-dsa-id>,<leaked-ecdsa-id> \
     -before=2026-12-31T08:00:00Z
   ```

   Inspect every `not endorsed <scope>: <key>` line in the dry-run output.
   Any repository whose head WAL entry was signed after `-before` prints `newest entry: pods will refuse the repository` and will become unreadable and unwritable once the key is revoked.
1. Once satisfied with `-before`, run the same command with `-write` to publish a signed audit event and create-only endorsements for messages older than `-before`.
1. If you use SSH commit signer keys, either [restore `auth/signer-keys` from a verified backup](recovery.md#restore-ssh-signer-keys) (if bucket write access may also have been compromised) or run `margit-store signer-keys sign` with the new keys.
1. Move both leaked key IDs from `-trusted-key-ids` to `-revoked-key-ids` on every pod and roll out with SSH still off.
1. If the holder could have changed the SSH login registry, stop all storage pods and [restore the registry](recovery.md#restore-the-ssh-login-registry) with these updated trust lists.
   A forged registry can still verify until you revoke the leaked keys.
   Keep SSH off if any required audit event signed by a revoked key lacks an endorsement.

## Generate and rotate token HMAC keys

`-token-key-dir` holds one or more raw random files of 32 to 128 bytes each (hidden dotfiles such as Kubernetes Secret symlinks are ignored).
Generate a 48-byte key and compute its SHA-384 key ID:

```sh
umask 077
head -c 48 /dev/urandom > token-key-1
{ printf 'margit.v1.TokenKeyID\0'; cat token-key-1; } | openssl dgst -sha384 -r | cut -d' ' -f1
```

Every key file present in `-token-key-dir` is accepted for verifying tokens and sessions, while `-token-issue-key-id` selects which key signs new human tokens and Storage API service-account tokens (without `-token-issue-key-id`, `POST /-/api/v1/tokens` returns HTTP `501`).

Rotate token keys in three steps:

1. Add the new key file alongside the existing key in the Secret and roll out all storage pods.
1. Update `-token-issue-key-id` to the new key ID, roll out all storage pods, and reissue long-lived service-account tokens using the new key.
1. Delete the old key file from the Secret once all tokens it signed have been replaced or expired (at most 366 days; deleting a key file immediately invalidates every remaining token and 8-hour browser session signed with it).
