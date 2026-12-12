# Server startup

`margit-store serve` loads its keys, empties the cache, checks the store and publishes its public keys before it opens the HTTP listener.
The code is `serve` in `cmd/margit-store/serve.go`.

## Start to ready

```mermaid
sequenceDiagram
  participant main as cmd/margit-store
  participant signing
  participant cache
  participant store as s3.Store or gcs.Store
  participant bucket as Bucket
  participant hook as hook.Server
  participant http as http.Server
  main->>main: parseFlags
  main->>signing: LoadSigner(-signing-key-dir)
  main->>main: own KeyIDs in -trusted-key-ids?
  main->>cache: cache.Clean(-cache-dir)
  main->>main: EvalSymlinks, recreate .run/
  main->>store: newStore: s3.New or gcs.New
  main->>store: objectstore.Probe
  store->>bucket: 5 Puts, 3 Gets on probe/<hex>
  main->>signing: Publish(PublicKeys), 30 s
  signing->>bucket: Get auth/signing-keys, Put if keys are missing
  main->>main: listen on -listen
  main->>hook: hook.Listen(.run/)
  main->>http: smarthttp.New(Config), serveHTTP
```

- `serve` returns at the first error, and `main` logs it and exits 1.
  An invalid command line exits 2.
- Steps up to the cache cleanup do no network I/O, so a bad key directory, trust list or cache directory fails before the pod touches the bucket.
- The TCP listener opens only after `Probe` and `Publish`, so a TCP readiness probe reports ready only after both.
- `prepareCacheDir` resolves `-cache-dir` with `filepath.Abs` and `filepath.EvalSymlinks`, because git resolves a relative `core.hooksPath` from the repository and reports quarantine paths with symlinks resolved.
- `.run/` under the cache directory is recreated with mode 0700.
  It holds `hooks/pre-receive`, `hook.sock` and the `push-*` spool files.
- `hook.Listen` writes `hooks/pre-receive` as a script that runs `margit-store hook pre-receive`, using the path from `os.Executable`.
  `main` runs that subcommand with `hook.Run` before it sets up signal handling, see [push.md](push.md).
- `smarthttp.Config` gets the store, `cache.New(cacheDir, st)`, `wal.NewWriter(st, signer, time.Now)`, the hook server, the spool directory and `smarthttp.DenyAll`.
  Authorization isn't implemented yet, so the server answers 401 to every git request.
- `serve` builds no `signing.Verifier`.
  No server path reads WAL entries yet, see [signing.md](signing.md).
- On SIGTERM or SIGINT, `serveHTTP` calls `http.Server.Shutdown` and waits for running requests.

## Related

- [ADR 0014](../adr/0014-server-startup.md) sets the commands, flags and startup order.
- [ADR 0007](../adr/0007-cas-probe.md), [ADR 0012](../adr/0012-signing.md), [ADR 0016](../adr/0016-local-cache.md) and [ADR 0019](../adr/0019-push.md) add steps to it.
- [architecture.md, transports](../architecture.md#transports).
