set shell := ["bash", "-euo", "pipefail", "-c"]

buf := "go run github.com/bufbuild/buf/cmd/buf@v1.76.0"

default:
    @just --list

# Build every binary into bin/.
build:
    go build -o bin/ ./cmd/...

# Run one binary, for example `just run margit-store`.
[positional-arguments]
run name *args:
    go run "./cmd/$1" "${@:2}"

# Run tests with fakes.
test:
    go test ./...

# Run tests with the race detector.
race:
    go test -race ./...

# Run tests against the local servers, which `just up` starts.
e2e:
    go test -race -tags e2e ./...

# Run every fuzz target for the given time, and fail at the end if any failed.
fuzz time="1m":
    #!/usr/bin/env bash
    set -euo pipefail

    # go test -list prints a package's target names before its "ok" line.
    targets="$(go test -list '^Fuzz' ./... | awk '/^Fuzz/ { names[++n] = $1 } /^ok / { for (i = 1; i <= n; i++) print $2, names[i]; n = 0 }')"
    failed=()
    while read -r pkg name; do
        [[ -n "$pkg" ]] || continue
        echo "fuzzing $pkg $name"

        # -fuzz takes one target in one package per run.
        go test -run '^$' -fuzz "^$name\$" -fuzztime "{{ time }}" "$pkg" || failed+=("$pkg $name")
    done <<< "$targets"
    if (( ${#failed[@]} )); then
        printf 'failed: %s\n' "${failed[@]}" >&2
        exit 1
    fi

# Start the local servers for `just e2e`.
up:
    docker compose up -d --wait

# Stop the local servers and delete their data.
down:
    docker compose down

# Generate Go code from the protobuf files in pkg/api.
generate:
    {{ buf }} generate

# Lint Go and protobuf, and check that generated code is up to date.
lint:
    golangci-lint run
    {{ buf }} lint
    tmp="$(mktemp -d)" && trap 'rm -rf "$tmp"' EXIT && {{ buf }} generate -o "$tmp" && diff -r -x '*.proto' "$tmp/pkg/api" pkg/api

fmt:
    golangci-lint fmt

# Check dependencies and the standard library for known vulnerabilities.
vuln:
    go tool govulncheck ./...
