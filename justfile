set shell := ["bash", "-euo", "pipefail", "-c"]

buf := "go run github.com/bufbuild/buf/cmd/buf@v1.76.0"

default:
    @just --list

# Build every binary into bin/.
build:
    go build -o bin/ ./cmd/...

# Build the release artifacts into dist/ with GoReleaser. `just release --snapshot` publishes nothing.
release *args:
    goreleaser release --clean {{ args }}

# Run one binary, for example `just run margit-store`.
[positional-arguments]
run name *args:
    go run "./cmd/$1" "${@:2}"

# Run tests with fakes.
test:
    go test ./...

# Run tests with the race detector, and write coverage/unit.out.
race:
    mkdir -p coverage
    go test -race -coverprofile=coverage/unit.out ./...

# Run tests against the local servers, which `just up` starts, and write coverage/e2e.out.
e2e:
    mkdir -p coverage
    go test -race -tags e2e -coverprofile=coverage/e2e.out ./...

# Run the load measurements against the local servers, which `just up` starts. They run without -race, which would distort the timings, and print their results as Markdown tables.
perf run="^TestPerf" *args:
    go test -count=1 -tags e2e,perf -run '{{ run }}' -timeout 4h -v {{ args }} ./cmd/margit-store/

# Merge the coverage profiles, print coverage per package, and fail on exported functions at 0%.
cover:
    #!/usr/bin/env bash
    set -euo pipefail
    profiles=()
    for p in coverage/*.out; do
        [[ -e "$p" && "$p" != coverage/cover.out ]] && profiles+=("$p")
    done
    if (( ${#profiles[@]} == 0 )); then
        echo "no profiles in coverage/, run just race or just e2e first" >&2
        exit 1
    fi

    # go tool cover sums the counts of blocks that appear in more than one profile.
    { head -n 1 "${profiles[0]}"; for p in "${profiles[@]}"; do tail -n +2 "$p"; done; } > coverage/cover.out

    # A block counts once per package, covered if any profile hit it.
    awk 'NR > 1 {
        pkg = $1; sub(/\/[^\/]*$/, "", pkg)
        owner[$1] = pkg; stmts[$1] = $2
        if ($3 > 0) hit[$1] = 1
    }
    END {
        for (b in owner) { total[owner[b]] += stmts[b]; if (b in hit) covered[owner[b]] += stmts[b] }
        for (p in total) printf "%-70s %5.1f%%\n", p, total[p] ? 100 * covered[p] / total[p] : 0
    }' coverage/cover.out | sort

    untested="$(go tool cover -func=coverage/cover.out | awk -v mod="$(go list -m)" '
        index($1, mod "/internal/") == 1 || index($1, mod "/pkg/") == 1 {
            if ($1 !~ /\.(pb|gen)\.go:/ && $2 ~ /^[A-Z]/ && $3 == "0.0%") print $1 " " $2
        }')"
    if [[ -n "$untested" ]]; then
        printf '\nexported functions with no coverage:\n%s\n' "$untested" >&2
        exit 1
    fi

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

oapi := "go tool oapi-codegen -generate types -package storageapiv1 pkg/api/storageapi/v1/openapi.json"

# Generate Go code from the protobuf files and the OpenAPI document in pkg/api.
generate:
    {{ buf }} generate
    {{ oapi }} > pkg/api/storageapi/v1/storageapi.gen.go

# Lint Go and protobuf, and check that generated code is up to date.
lint:
    golangci-lint run
    {{ buf }} lint
    tmp="$(mktemp -d)" && trap 'rm -rf "$tmp"' EXIT && {{ buf }} generate -o "$tmp" && diff -r -x '*.proto' "$tmp/pkg/api/margit" pkg/api/margit
    {{ oapi }} | diff - pkg/api/storageapi/v1/storageapi.gen.go

# Lint Markdown with the rules in .markdownlint.yaml.
mdlint:
    markdownlint $(git ls-files '*.md')

fmt:
    golangci-lint fmt

# Check dependencies and the standard library for known vulnerabilities.
vuln:
    go tool govulncheck ./...
