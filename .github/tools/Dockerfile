# The tools that CI and the justfile pin outside go.mod, listed as images so that
# Dependabot updates them. Nothing builds this file.
# .github/scripts/tool-image.sh reads it.

# These run as containers.
FROM davidanson/markdownlint-cli2:v0.24.2@sha256:c768e94d8bb161c449bde28f60656929ca1f02c3010a405f65c9cac71563a889 AS markdownlint-cli2
FROM tonistiigi/binfmt:qemu-v10.2.3@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0 AS binfmt
FROM moby/buildkit:v0.35.2@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c AS buildkit

# Only the version is used for these. They are installed from Go modules or GitHub releases.
FROM bufbuild/buf:1.76.0@sha256:d81ef436d89faaffda2f5241ebccc9e4a5a9c3aed626a2dab1a54086b01487ed AS buf
FROM gogremlins/gremlins:0.8.0@sha256:4c33c0419b3d91b2845dc96081f030cc226e63f6d396912671bda9e693931b29 AS gremlins
FROM golangci/golangci-lint:v2.15.0@sha256:fbfcfd12a6f8d7f1b97b3362ca80fc2a244d46863148c73cb88e7793af96c481 AS golangci-lint
FROM goreleaser/goreleaser:v2.20.6@sha256:c936fa7223dad39e2f0dfee643bfc14d14a55acc96ae8a7bc68f02633e24a223 AS goreleaser

# A new syft version also needs its checksum in .github/actions/setup-syft/action.yml.
FROM anchore/syft:v1.57.2@sha256:e97e20b6e6d1699c60296b66ab337941724f9bd06ac279d893eda89601fc4b2a AS syft
