# 0014. Server startup and configuration

- Status: accepted, flags-only input and the command list superseded by [0142](0142-server-configuration-files.md)
- Date: 2026-12-11
- Feature: Stateless pods, disposable cache (phase 1), [#13](https://github.com/KimNorgaard/margit/issues/13), and the startup obligations collected in [#100](https://github.com/KimNorgaard/margit/issues/100)

## Context

`cmd/margit-store` prints its version and does nothing else.
ADR 0007 requires the CAS probe after the store is built and before the pod accepts connections.
ADR 0012 requires the pod to load its private keys, refuse to start unless its own key IDs are trusted, and publish its public keys before it signs anything.
Both ADRs left the configuration to the first server feature.
The [principles](../principles.md#simplicity) require that unknown configuration keys are rejected and that every key has a test showing it changes behavior.

## Decision

### Commands

| Command | Does |
|---|---|
| `margit-store serve [flags]` | Runs the server. |
| `margit-store version` | Prints the version. |

Any other argument prints usage and exits 2.
The push ADR adds `margit-store hook <name>`.

### Configuration

Configuration is command-line flags, parsed with the standard library `flag` package.
`flag` rejects unknown flags.
A missing required flag, an invalid value or any argument left after the flags exits 2.
`flag` stops parsing at the first non-flag argument, so without that check `-s3-path-style false` would set the flag to true and drop every flag after `false`.

| Flag | Default | Meaning |
|---|---|---|
| `-listen` | `:8080` | HTTP listen address. |
| `-store` | required | `s3` or `gcs`. |
| `-bucket` | required | Bucket name. |
| `-s3-endpoint` | empty | Endpoint URL for an S3-compatible store. Empty uses AWS endpoint resolution. |
| `-s3-path-style` | `false` | Path-style addressing, which most S3-compatible stores need. |
| `-signing-key-dir` | required | Directory with `ml-dsa-87.pem` and `ecdsa-p384.pem`, a mounted Secret ([ADR 0012](0012-signing.md)). |
| `-trusted-key-ids` | required | Comma-separated key IDs, each 96 lowercase hex characters. |

- The `-s3-*` flags are refused with `-store=gcs`.
- Credentials never come from flags.
  The S3 store uses the AWS SDK default chain (`config.LoadDefaultConfig`), which covers environment variables, IRSA and EKS Pod Identity.
  Region comes from the same chain, through `AWS_REGION`.
  The GCS store uses `google.DefaultClient` with the `devstorage.read_write` scope and the endpoint `https://storage.googleapis.com` ([ADR 0011](0011-gcs-store.md)), which covers Workload Identity.
- Later features add their own flags, such as the cache directory in the cache ADR.

### Startup

Once the flags are valid, `serve` runs these steps in order and exits 1 with a logged error at the first failure:

1. `signing.LoadSigner(-signing-key-dir)`.
1. Check that both of the signer's key IDs are in `-trusted-key-ids`.
1. Build the store.
1. `objectstore.Probe` ([ADR 0007](0007-cas-probe.md)).
1. `signing.Publish` with the signer's public keys, under a 30 second deadline.
   `Publish` retries until its context ends, so the deadline bounds it.
1. `signing.NewVerifier(store, trusted)`.
1. Listen on `-listen` and serve.

Steps 1 and 2 do no network I/O, so a bad Secret or trust list fails before the pod touches the bucket.
The pod opens its listener only after step 6.
Until #28 adds health endpoints, a TCP readiness probe on the port reports ready only after the probe and key publishing finished.
The server answers 404 to every path until a transport registers its routes.

### Runtime

- Logs are JSON from `log/slog`, written to stderr.
- On SIGTERM or SIGINT, `serve` calls `http.Server.Shutdown`, which stops accepting connections and waits for running requests.
  Kubernetes ends the wait after the termination grace period.
- `main` holds only the wiring.
  It calls `run(ctx, args, stdout, stderr) error`, so tests drive the whole command without a subprocess.

## Alternatives

- **A configuration file.**
  Needs a format, a path flag and strict decoding.
  Flags already reject unknown keys, and Kubernetes passes them as container args.
- **Environment variables for every key.**
  `os.Getenv` doesn't reject unknown or misspelled names.
- **Flags and environment variables, as in some flag libraries.**
  A new dependency and two names for each key.
- **A store URL such as `s3://bucket?endpoint=...`.**
  Query parameters need their own parsing and unknown-key check.
- **Treat a set `-s3-endpoint` as path-style.**
  Some S3-compatible stores and VPC endpoints use virtual-hosted addressing.
- **Probe before loading the signer.**
  A missing Secret would cost eight bucket requests and one probe object per restart.
- **A `-gcs-endpoint` flag for emulators.**
  Only tests would set it, and the GCS store's contract suite already runs against fake-gcs-server.
- **Report ready from a health endpoint now.**
  #28 owns health endpoints.
  A listener that opens after startup gives the same guarantee without new routes.

## Consequences

- New dependencies:
    - `github.com/aws/aws-sdk-go-v2/config`, which brings the SDK's STS, SSO and IMDS credential providers.
    - `golang.org/x/oauth2`, already accepted in ADR 0011 and not yet in `go.mod`.
- No format or contract changes, and nothing breaking.
  `margit-store` with no arguments now prints usage instead of the version.
- Closes #100 once implemented.
- `docs/architecture.md` doesn't change.
- Tests:
    - Each flag error exits 2: unknown flag, missing required flag, unknown store, a key ID that isn't 96 lowercase hex characters, an option of the other store, and an argument left after the flags.
    - A signer whose key IDs aren't all trusted exits 1 before any store request.
      The test points the store at an address that refuses connections.
    - Under `e2e`, `serve` against versitygw with `-s3-endpoint` and `-s3-path-style` passes the probe, publishes both keys, and answers 404 on its listener.
      Without `-s3-path-style` it exits 1 at the probe, which shows the flag changes behavior.
    - `-store=gcs` with `GOOGLE_APPLICATION_CREDENTIALS` pointing at a missing file exits 1 when it builds the store.
      `serve` isn't run against fake-gcs-server.
    - `-listen` is tested by connecting to the chosen port, `-trusted-key-ids` by the trust check, and `-signing-key-dir` by loading the test keys under `internal/signing/testdata/valid/`.
    - SIGTERM during a slow request lets the request finish before `run` returns.
