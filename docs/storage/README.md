# Storage internals

These pages show how the implemented storage code fits together.
They describe the code as it is, and [architecture.md](../architecture.md) holds the design and its rationale.
Where a page and an ADR differ, the page follows the code.

## Pages

- [objectstore.md](objectstore.md) covers the object store seam, its implementations and the test tooling.
- [bucket.md](bucket.md) covers the objects in the bucket and how they reference each other.
- [startup.md](startup.md) covers what `margit-store serve` does from start to ready.
- [fetch.md](fetch.md) covers clone and fetch over Smart HTTP.
- [push.md](push.md) covers push, from the HTTP request to the manifest CAS.
- [create.md](create.md) covers creating organizations and repositories and setting the default branch.
- [signing.md](signing.md) covers the signer, the verifier and the key set.

## Package map

The arrows are Go imports, taken from `go list -f '{{.ImportPath}} {{join .Imports " "}}' ./...`.
Test-only packages are left out.
The map is split in three, so each diagram stays readable.
The third diagram shows the exact imports between storage packages.

### Server

`cmd/margit-store` builds every part and wires them together.
`transport/smarthttp` serves git, calls `transport/hook` and the `push` use case, and reads the storage packages directly.
An arrow to a box means imports of packages inside it.

```mermaid
flowchart TD
  main["cmd/margit-store"]
  subgraph transport
    smarthttp["transport/smarthttp"]
    hook["transport/hook"]
  end
  push["usecases/push"]
  subgraph storage [storage packages]
    direction LR
    cache
    wal
    manifest
    names
    signing
  end
  subgraph seam [object store]
    direction LR
    objectstore
    s3["objectstore/s3"]
    gcs["objectstore/gcs"]
  end
  main --> transport
  main --> storage
  main --> seam
  smarthttp --> hook
  smarthttp --> push
  smarthttp --> storage
  smarthttp --> objectstore
  push --> storage
  storage --> objectstore
```

- `smarthttp` imports `cache`, `wal`, `names`, `manifest` and `objectstore`, but not `signing`.
- `push` imports `wal` and `manifest`.
- `cmd/margit-store` imports `cache`, `wal`, `signing`, both transports and all three object store packages.

### Admin use cases

No server code imports these use cases yet, because the Storage API isn't implemented yet.
Their tests drive them directly.

```mermaid
flowchart TD
  subgraph usecases [use cases]
    createorg["usecases/createorg"]
    createrepo["usecases/createrepo"]
    setdefaultbranch["usecases/setdefaultbranch"]
  end
  subgraph storage [storage packages]
    createonly
    org
    names
    wal
    manifest
  end
  objectstore
  createorg --> createonly & org & names & wal & objectstore
  createrepo --> createonly & org & names & wal & objectstore
  setdefaultbranch --> names & manifest & wal & objectstore
```

### Storage packages and the seam

Every storage package reaches the bucket through `internal/objectstore`.
Only `cmd/margit-store` imports an implementation.

```mermaid
flowchart TD
  subgraph storage [storage packages]
    wal
    cache
    manifest
    signing
    createonly
    org
    names
  end
  subgraph seam [object store]
    objectstore
    s3["objectstore/s3"]
    gcs["objectstore/gcs"]
  end
  wal --> manifest & objectstore
  cache --> manifest & objectstore
  manifest --> objectstore
  signing --> objectstore
  createonly --> objectstore
  org --> names & objectstore
  names --> objectstore
  s3 --> objectstore
  gcs --> objectstore
```

### Rules

- `wal` doesn't import `signing`.
  It defines its own `wal.Signer` and `wal.Verifier` interfaces, and `cmd/margit-store` passes a `*signing.Signer` to `wal.NewWriter`.
- Leaf packages are left out of the diagrams.
  `internal/refname` checks ref names for `manifest`, `wal`, `push`, `createrepo` and `setdefaultbranch`.
  `internal/ulid` makes and checks IDs for `cache`, `names`, `org`, `wal`, `createorg` and `createrepo`.
  `internal/gitexec` runs git for `smarthttp` and `push`.
  `pkg/api/margit/v1` holds the generated protobuf types.
- Consumers take `objectstore.Getter`, `objectstore.Putter` or an unexported interface of both.
  No package outside `internal/objectstore` uses `Lister` or `Deleter` yet, because GC isn't implemented yet.
- `.golangci.yaml` enforces the layers with depguard.
  Use cases don't import transports, storage packages import neither, and only `cmd/` and tests import an object store implementation.
- `internal/objectstore/fake`, `internal/objectstore/objectstoretest`, `internal/faultproxy` and `internal/signing/signingtest` are imported only by tests.
  [objectstore.md](objectstore.md) describes the first three.

## Related

- [ADR 0001](../adr/0001-project-layout.md) sets the package layout.
- [principles.md](../principles.md#abstractions-at-known-seams) lists the seams.
- [architecture.md](../architecture.md#components) describes the components.
