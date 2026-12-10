set shell := ["bash", "-euo", "pipefail", "-c"]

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

# Start the local servers for `just e2e`.
up:
    docker compose up -d --wait

# Stop the local servers and delete their data.
down:
    docker compose down

lint:
    golangci-lint run

fmt:
    golangci-lint fmt

# Check dependencies and the standard library for known vulnerabilities.
vuln:
    go tool govulncheck ./...
