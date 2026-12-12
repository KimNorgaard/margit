# 0008. Protobuf formats

- Status: accepted
- Date: 2026-12-10
- Feature: Versioned formats (phase 1), [#10](https://github.com/KimNorgaard/margit/issues/10)

## Context

The manifest and WAL entries are the authoritative state of a repository ([storage invariants](../architecture.md#storage-invariants)).
ADR 0003 makes WAL entries, attestations and events typed protobuf messages, and gives the manifest and the admission contract a schema version.
From v0.1.0, unknown fields must survive a rewrite, such as the manifest CAS.
WAL entries get signatures in #17, and adding them must not change the entry format.
ADR 0001 puts protobuf types in `pkg/api/`, which never imports `internal/`.

## Decision

### Toolchain

- `.proto` files and the generated `.pb.go` files live together in `pkg/api/margit/v1/`, Go package `margitv1`, proto package `margit.v1`.
- Generated code is committed.
- `buf` generates and lints.
  `just generate` runs `go run github.com/bufbuild/buf/cmd/buf@vX.Y.Z generate`, so the justfile pins buf's version and the Go checksum database verifies it.
- `protoc-gen-go` is a `tool` directive in `go.mod`.
  Its version then always matches the `google.golang.org/protobuf` runtime, which becomes a new dependency.
- `just lint` also runs `buf lint` with the `STANDARD` rules, regenerates the code and fails if it differs from the committed code.

### Messages

```proto
// manifest.proto
message Manifest {
  uint32 schema_version = 1;      // 1
  bytes writer_token = 2;         // 16 random bytes, new on every write
  uint64 seq = 3;                 // sequence of the newest WAL entry
  repeated Ref refs = 4;          // sorted by name, no duplicates
  repeated Pack packs = 5;        // live packs
  repeated ObjectRef entries = 6; // WAL entries above the latest checkpoint, oldest first
}

message Ref {
  bytes name = 1;  // git allows ref names that aren't UTF-8
  string oid = 2;  // hex object ID
}

message ObjectRef {
  string key = 1;
  uint64 size = 2;
  bytes sha384 = 3;
}

message Pack {
  ObjectRef data = 1;
  ObjectRef index = 2;
}

// wal.proto
message SignedEntry {
  bytes entry = 1;                    // an encoded Entry
  repeated Signature signatures = 2;  // empty until #17
}

message Signature {
  string algorithm = 1;
  string key_id = 2;
  bytes value = 3;
}

message Entry {
  uint64 seq = 1;
  google.protobuf.Timestamp time = 2; // pod clock
  string repo_id = 3;
  oneof body {
    Push push = 16;
  }
}

message Push {
  repeated RefUpdate updates = 1;
  Pack pack = 2; // unset when the push adds no objects
}

message RefUpdate {
  bytes ref = 1;
  string old_oid = 2; // empty for a new ref
  string new_oid = 3; // empty for a deleted ref
}
```

- A WAL object holds one `SignedEntry`.
  Signatures cover the exact `entry` bytes, so verifying never re-encodes a message.
  #17 decides the algorithm names and any prefix it adds to those bytes before signing.
- `Entry` carries its repository ID, so a signed entry can't be copied into another repository.
- `writer_token` makes every manifest version unique ([ADR 0004](0004-object-store.md)).
  A writer finds its own entry after an unknown outcome by its key in `entries`.
  Each key holds a fresh ULID, so the key is that entry's writer token.
- A new WAL entry type is a new `oneof` case.
  A reader that doesn't know the case sees no body and skips the entry.
- Attestations are WAL entry types, added by #39 and #40.
  Events are added by #20, as a message with an ID, the repository, the sequence and a `oneof` payload.
  The admission request is added by #18, with its own `schema_version`.
  All of them follow these rules.
- Fields this ADR leaves out, such as the pusher, HEAD and visibility, are added by the features that need them.

### Encoding and decoding

- `internal/manifest` has `Encode` and `Decode`.
  `Decode` refuses a `schema_version` of 0 or above 1 with `ErrSchemaVersion`, and the pod then refuses to serve that repository.
  It also refuses refs that are unsorted or duplicated.
- `internal/wal` has `Encode` and `Decode` for `SignedEntry` and the `Entry` inside it.
- Both use `proto.Marshal` and `proto.Unmarshal`, which keep unknown fields (tested with protobuf v1.36.12).
- The keys, hashes and the CAS that use these messages are in the next ADR, for #12.

## Alternatives

- **`protoc` with `protoc-gen-go`.**
  `protoc` is a C++ binary that each machine installs on its own.
  Its version is written into every generated file, so the generated-code check fails across machines.
- **buf as a `tool` directive in `go.mod`.**
  Adds buf's whole dependency tree to `go.mod` and `go.sum`.
- **Generated code not committed.**
  Importing `pkg/api` with `go get` would fail.
- **A JSON manifest.**
  `encoding/json` drops unknown fields on a rewrite, and margit would carry two encodings.
- **Signatures as a field of `Entry`.**
  Protobuf encoding isn't canonical, so a verifier that re-encodes a decoded entry can get different bytes.
- **SHA-256 for object hashes.**
  CNSA 2.0 requires SHA-384, and margit already uses it for token MACs.
- **`map<string, string>` for refs.**
  Proto3 strings must be UTF-8, and a map key can't be `bytes`.
- **A separate writer token in each entry descriptor.**
  The key is already unique per write, and two fields for one fact can disagree.
- **A schema version on every WAL entry.**
  Entries are typed, and a new type is a new `oneof` case that old readers skip.

## Consequences

- The manifest and the WAL entry are new formats.
  Buckets from earlier releases have neither, so nothing breaks.
- New dependency `google.golang.org/protobuf`.
- Dependabot doesn't update the buf version in the justfile.
- `docs/architecture.md` adds the schema version refusal to the storage invariants, and says that an entry's key is its writer token, in the implementation change.
- From v0.1.0, `buf breaking` against the previous release enforces the field rules from ADR 0003.
- Tests:
    - `manifest.Decode` refuses schema versions 0 and 2, and duplicate or unsorted refs.
    - A manifest with an unknown field keeps it through `Decode` and `Encode`, and so does a `SignedEntry`.
    - An entry with an unknown `oneof` case decodes with no body.
    - Fuzz tests for `manifest.Decode` and `wal.Decode`.
