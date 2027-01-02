set shell := ["bash", "-euo", "pipefail", "-c"]

# Versions come from .github/tools/Dockerfile.
buf := "go run github.com/bufbuild/buf/cmd/buf@v" + `.github/scripts/tool-image.sh --version buf`
gremlins := "go run github.com/go-gremlins/gremlins/cmd/gremlins@v" + `.github/scripts/tool-image.sh --version gremlins`

default:
    @just --list

# Build every binary into bin/.
build:
    go build -o bin/ ./cmd/...

# Build the release artifacts into dist/ with GoReleaser. `just release --snapshot` publishes nothing.
release *args:
    goreleaser release --clean {{ args }}

# Build the documentation site into dist/website/docs/ with Zensical.
docs:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v zensical >/dev/null 2>&1; then
        zensical build --clean --strict
    elif [[ -x .venv/bin/zensical ]]; then
        .venv/bin/zensical build --clean --strict
    else
        echo "zensical not found (install into .venv or PATH)" >&2
        exit 1
    fi
    # Rewrite relative links in spec/ HTML that point to excluded repo-only docs (ADRs, prior-art.md).
    python3 - <<'PY'
    import pathlib, re
    base = "https://github.com/KimNorgaard/margit/blob/main/docs/"
    pat = re.compile(r'href="(?:\.\./)+(adr/[^"#?/]+|prior-art)(?:\.md|/)([#?][^"]*)?"')
    for p in pathlib.Path("dist/website/docs").rglob("*.html"):
        s = p.read_text()
        n = pat.sub(lambda m: 'href="' + base + re.sub(r"\.md$", "", m.group(1)) + ".md" + (m.group(2) or "") + '"', s)
        if n != s:
            p.write_text(n)
    PY

# Assemble margit.cloud and margit.cloud/docs/ in dist/website/, with images from docs/brand/.
website:
    rm -rf dist/website
    mkdir -p dist/website
    cp website/index.html docs/brand/favicon/favicon.{ico,svg} docs/brand/favicon/apple-touch-icon.png dist/website/
    cp docs/brand/svg/lockup/margit-lockup-stacked-light.svg dist/website/logo.svg
    cp docs/brand/png/social/margit-social-light.png dist/website/social.png
    just docs

# Write the sources of an image's Alpine packages to image-sources/<image>/ for each named image, or margit-store's to image-sources/ without arguments. A release build on the same buildx builder then uses the same packages.
[positional-arguments]
image-sources *images:
    #!/usr/bin/env bash
    set -euo pipefail
    for image in "$@"; do
        case "$image" in
            margit-store | margit-forge) ;;
            *) echo "unknown image $image, expected margit-store or margit-forge" >&2; exit 1 ;;
        esac
    done

    sources() {
        docker buildx build --platform linux/amd64,linux/arm64 --target sources --output "type=local,dest=$2" --file "$1" .
    }

    # Both layouts share the directory, so remove what an earlier run left.
    rm -rf image-sources
    if (( $# == 0 )); then
        sources Dockerfile image-sources
    fi
    for image in "$@"; do
        dockerfile=Dockerfile
        if [[ "$image" == margit-forge ]]; then dockerfile=Dockerfile.forge; fi
        sources "$dockerfile" "image-sources/$image"
    done

# Run one binary, for example `just run margit-store`.
[positional-arguments]
run name *args:
    go run "./cmd/$1" "${@:2}"

# Run tests with fakes.
test:
    go test ./...

# Run tests with the race detector, and write coverage/unit.out.
[positional-arguments]
race *packages:
    mkdir -p coverage
    go test -race -coverprofile=coverage/unit.out "${@:-./...}"

# Run tests against the local servers, which `just up` starts, and write coverage/e2e.out. Without -count=1, Go would reuse results that depend on the servers and on binaries the tests build. cmd/margit-store takes longer than Go's default timeout of 10 minutes on hosted runners. Only packages with files tagged e2e run, because `just race` runs the tests of the others.
[positional-arguments]
e2e *filters:
    mkdir -p coverage
    go test -race -count=1 -timeout 25m -tags e2e -coverprofile=coverage/e2e.out "$@" \
        $(grep -rlE --include='*.go' '^//go:build .*e2e' cmd internal pkg | xargs -n 1 dirname | sort -u | sed 's|^|./|')

# Write the golden files of the previous release, against the local servers, which `just up` starts. It takes about 6 minutes. A pod signs its hostname into the audit log, so this runs in a container with a fixed one.
golden:
    docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp --hostname golden --network host -v "$PWD:$PWD" -w "$PWD" -e MARGIT_TEST_S3_ENDPOINT \
        "golang:$(awk '/^go / { print $2 }' go.mod)" go test -count=1 -timeout 20m -tags e2e -run '^TestWriteGolden$' -v ./internal/compat -write-golden

# Run tests against the git that the margit-store image ships. It needs a Linux host and a statically linked Go toolchain, like the official one.
image-test:
    #!/usr/bin/env bash
    set -euo pipefail
    image="$(docker build -q --target os - < Dockerfile)"
    goroot="$(go env GOROOT)" gocache="$(go env GOCACHE)" gomodcache="$(go env GOMODCACHE)"
    mkdir -p "$gocache" "$gomodcache"

    # Tests that expect unwritable files fail as root, so run as the caller.
    # tini reaps the orphans that the process group tests wait for, as it does in the image.
    docker run --rm --user "$(id -u):$(id -g)" \
        -v "$PWD:$PWD" -w "$PWD" \
        -v "$goroot:$goroot:ro" -v "$gocache:$gocache" -v "$gomodcache:$gomodcache" \
        -e HOME=/tmp -e CGO_ENABLED=0 -e GOTOOLCHAIN=local -e GOCACHE="$gocache" -e GOMODCACHE="$gomodcache" \
        --entrypoint /sbin/tini "$image" -- "$goroot/bin/go" test ./...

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

# Run every fuzz target for the given time, and fail at the end if any failed. fuzz.yml splits the targets into shards, numbered from 0.
fuzz time="1m" shard="0" shards="1":
    #!/usr/bin/env bash
    set -euo pipefail

    # go test -list prints a package's target names before its "ok" line.
    targets="$(go test -list '^Fuzz' ./... | awk '/^Fuzz/ { names[++n] = $1 } /^ok / { for (i = 1; i <= n; i++) print $2, names[i]; n = 0 }')"
    failed=() n=0
    while read -r pkg name; do
        [[ -n "$pkg" ]] || continue
        (( n++ % {{ shards }} == {{ shard }} )) || continue
        echo "fuzzing $pkg $name"

        # -fuzz takes one target in one package per run.
        go test -run '^$' -fuzz "^$name\$" -fuzztime "{{ time }}" "$pkg" || failed+=("$pkg $name")
    done <<< "$targets"
    if (( ${#failed[@]} )); then
        printf 'failed: %s\n' "${failed[@]}" >&2
        exit 1
    fi

# The storage audit's packages, from ADR 0047.
mutation_packages := "internal/objectstore internal/objectstore/s3 internal/objectstore/gcs internal/wal internal/manifest internal/cache internal/signing internal/authn internal/authn/oidc internal/authn/token internal/authz internal/authz/builtin internal/admission internal/admission/policy internal/gitexec internal/transport/hook internal/eventbridge internal/compact internal/checkpoint internal/gc internal/maintenance internal/lease"

# Run mutation testing on each package, the audit's by default, and write mutation/<package>.json.
mutate *packages=mutation_packages:
    #!/usr/bin/env bash
    set -euo pipefail
    rm -rf mutation
    mkdir -p mutation
    failed=()
    for pkg in {{ packages }}; do
        pkg="${pkg#./}"
        echo "mutating $pkg"

        # One run per package gives each package its own efficacy. gremlins includes subdirectories
        # and matches --exclude-files against paths relative to the package, so "/" drops them.
        # Dots never occur in package paths.
        {{ gremlins }} unleash --output-statuses lt --exclude-files / -o "mutation/${pkg//\//.}.json" "./$pkg" || failed+=("$pkg")
    done
    if (( ${#failed[@]} )); then
        printf 'failed: %s\n' "${failed[@]}" >&2
        exit 1
    fi

# Print the reports in mutation/ as a Markdown table, followed by the lived mutants.
mutate-report:
    #!/usr/bin/env bash
    set -euo pipefail
    shopt -s nullglob
    files=(mutation/*.json)
    if (( ! ${#files[@]} )); then
        echo "No reports in mutation/."
        exit 0
    fi
    echo "| Package | Killed | Lived | Timed out | Not covered | Skipped | Efficacy | Target |"
    echo "|---|---|---|---|---|---|---|---|"
    for f in "${files[@]}"; do
        pkg="$(basename "$f" .json)"
        jq -r --arg pkg "${pkg//.//}" '
            [.files[].mutations[].status] as $s
            | "| `\($pkg)` | \(.mutants_killed) | \(.mutants_lived) | \($s | map(select(. == "TIMED OUT")) | length) | \(.mutants_not_covered) | \($s | map(select(. == "SKIPPED")) | length) | \(if .mutants_killed + .mutants_lived == 0 then "n/a" else "\(.test_efficacy * 100 | round / 100)%" end) | 90% |"
        ' "$f"
    done
    lived="$(jq -r '.files[].mutations[] | select(.status == "LIVED") | "- `\(.id | split(":")[0]):\(.line)` \(.type)"' "${files[@]}")"
    if [[ -n "$lived" ]]; then
        printf '\nLived mutants:\n\n%s\n' "$lived"
    fi

tla_version := "1.7.4"
tla_sha256 := "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"

tlc_jar := "model/.tools/tla2tools-" + tla_version + ".jar"

# Download TLC unless it is there, and check its checksum.
_tlc:
    #!/usr/bin/env bash
    set -euo pipefail
    sha() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }
    if [[ ! -f "{{ tlc_jar }}" ]]; then
        tmp="$(mktemp -d)"
        trap 'rm -rf "$tmp"' EXIT
        mkdir -p model/.tools
        curl -fsSLo "$tmp/tla2tools.jar" "https://github.com/tlaplus/tlaplus/releases/download/v{{ tla_version }}/tla2tools.jar"
        echo "{{ tla_sha256 }}  $tmp/tla2tools.jar" | sha -c - >/dev/null
        mv "$tmp/tla2tools.jar" "{{ tlc_jar }}"
    fi
    echo "{{ tla_sha256 }}  {{ tlc_jar }}" | sha -c - >/dev/null

# Check histories of the Go write path against the TLA+ model. It needs Java and the local servers, which `just up` starts, and keeps the histories in histories/.
conformance: _tlc
    rm -rf histories
    mkdir histories
    MARGIT_TLC_JAR="$PWD/{{ tlc_jar }}" go test -race -count=1 -tags e2e -run '^TestConformance' -v -artifacts -outputdir "$PWD/histories" ./internal/wal/

# Check the TLA+ model in model/ with TLC, which needs Java. Without arguments, run every configuration and every variant in model/broken.txt, about 9 minutes.
[positional-arguments]
model *configs: _tlc
    #!/usr/bin/env bash
    set -euo pipefail
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT

    tlc() {
        local module=model/Margit.tla
        if [[ "$config" == sessions/* ]]; then module=model/sessions/Sessions.tla; fi
        if [[ "$config" == review/* ]]; then module=model/review/Review.tla; fi
        java -XX:+UseParallelGC -cp "{{ tlc_jar }}" tlc2.TLC -workers auto -metadir "$tmp/states" -config "$1" "$module" > "$tmp/out" 2>&1
    }

    failed=()
    if (( $# == 0 )); then
        while read -r config property change; do
            [[ -n "$config" && "$config" != "#" ]] || continue
            name="${change%%=*}"

            # The variant checks only the property it has to violate.
            awk -v name="$name" -v value="${change#*=}" -v property="$property" '
                /^INVARIANTS/ { print; print "  " property; exit }
                $1 == name { print "  " name " = " value; next }
                { print }
            ' "model/$config.cfg" > "$tmp/variant.cfg"
            status=0
            tlc "$tmp/variant.cfg" || status=$?

            # TLC exits with 12 when it finds a violated invariant.
            if (( status == 12 )) && grep -q "^Error: Invariant $property is violated" "$tmp/out"; then
                echo "ok    $config with $change violates $property"
            else
                echo "FAIL  $config with $change doesn't violate $property (TLC exited with $status)"
                tail -n 20 "$tmp/out"
                failed+=("$config with $change")
            fi
            rm -rf "$tmp/states"
        done < model/broken.txt
        set -- model/*.cfg model/sessions/*.cfg model/review/*.cfg
    fi
    for config in "$@"; do
        case "$config" in
            sessions/*|*/sessions/*) config="sessions/$(basename "$config" .cfg)" ;;
            review/*|*/review/*) config="review/$(basename "$config" .cfg)" ;;
            *) config="$(basename "$config" .cfg)" ;;
        esac
        if tlc "model/$config.cfg"; then
            echo "ok    $config, $(grep -o '[0-9]* distinct states found' "$tmp/out" | tail -n 1), $(grep -o '^Finished in [^ ]*' "$tmp/out")"
        else
            echo "FAIL  $config"
            cat "$tmp/out"
            failed+=("$config")
        fi
        rm -rf "$tmp/states"
    done
    if (( ${#failed[@]} )); then
        printf 'failed: %s\n' "${failed[@]}" >&2
        exit 1
    fi

# Start the local servers for `just e2e`.
up:
    docker compose up -d --wait

# Build margit-store from this checkout and serve it on http://localhost:8080, with versitygw as its store. See docs/tutorials/quickstart.md.
dev:
    docker compose up -d --build --wait margit-store

# Print a token for the server that `just dev` starts, valid for 24 hours.
dev-token:
    @docker compose exec -T margit-store margit-dev token

# Build storage and the forge from this checkout and serve them over HTTPS with PostgreSQL and a local identity provider, on https://forge.localhost:8443. See docs/tutorials/full-stack.md.
dev-full:
    docker compose up -d --build --wait full-forge

# Print the password of alice and bob for the servers that `just dev-full` starts.
dev-full-password:
    @docker compose exec -T full-proxy cat /config/login-password && echo

# Print the CA certificate of the servers that `just dev-full` starts.
dev-full-ca:
    @docker compose exec -T full-proxy cat /config/ca.crt

# Stop every local server, those of `just dev` and `just dev-full` included, and delete their data.
down:
    docker compose --profile '*' down -v

oapi := "go tool oapi-codegen -generate types -package storageapiv1 pkg/api/storageapi/v1/openapi.json"

# Generate Go code from the protobuf files and the OpenAPI document in pkg/api.
generate:
    {{ buf }} generate
    {{ oapi }} > pkg/api/storageapi/v1/storageapi.gen.go

# Lint Go and protobuf, and check that generated code is up to date.
lint:
    golangci-lint run
    go test -count=1 ./internal/nolint
    {{ buf }} lint
    tmp="$(mktemp -d)" && trap 'rm -rf "$tmp"' EXIT && {{ buf }} generate -o "$tmp" && diff -r -x '*.proto' "$tmp/pkg/api/margit" pkg/api/margit
    {{ oapi }} | diff - pkg/api/storageapi/v1/storageapi.gen.go

# Lint Markdown with the rules in .markdownlint.yaml.
mdlint:
    markdownlint $(git ls-files '*.md')

# Check that protobuf changes since base keep the wire and JSON encodings compatible.
breaking base=`git merge-base HEAD origin/main`:
    #!/usr/bin/env bash
    set -euo pipefail
    base="$(git rev-parse {{ base }})"

    # An ignore_only entry belongs to the pull request that makes the break, and the next one removes it.
    if git show "$base:buf.yaml" | grep -q ignore_only && grep -q ignore_only buf.yaml; then
        echo "buf.yaml: remove the breaking.ignore_only entry that an earlier pull request added" >&2
        exit 1
    fi
    {{ buf }} breaking --against ".git#ref=$base"

# Check that each MUST line in docs/spec and each storage invariant has exactly one row in docs/traceability, and that no two rows share an ID.
trace:
    #!/usr/bin/env bash
    set -euo pipefail
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT

    # Lines compare without indentation, list markers, \| escapes and link targets.
    norm='{ sub(/^[ \t]+/, ""); sub(/[ \t]+$/, ""); sub(/^(- |[0-9]+\. )/, ""); gsub(/\\\|/, "|"); gsub(/\]\([^)]*\)/, "]"); print }'
    row='/^[ \t]*\|[ \t]*[A-Z]+-[0-9]+[ \t]*\|/'
    cells="$row"' { gsub(/\\\|/, "\001"); split($0, c, "|"); s = c[4]; gsub(/\001/, "|", s); print s }'
    must='/^[ \t]*```/ { code = !code; next } !code && /(^|[^A-Za-z])MUST([^A-Za-z]|$)/ && !/are to be interpreted/'

    fail=0
    check() {
        if ! diff <(sort "$2") <(sort "$3") > "$tmp/diff"; then
            echo "$1" >&2
            sed -n 's/^< /  no row: /p; s/^> /  no line: /p' "$tmp/diff" >&2
            fail=1
        fi
    }

    for spec in docs/spec/[0-9][0-9]-*.md; do
        matrix="docs/traceability/${spec##*/}"
        awk "$must" "$spec" | awk "$norm" > "$tmp/want"
        : > "$tmp/have"
        [[ -f "$matrix" ]] && awk "$cells" "$matrix" | awk "$norm" > "$tmp/have"
        check "$matrix" "$tmp/want" "$tmp/have"
    done
    for matrix in docs/traceability/[0-9][0-9]-*.md; do
        [[ -f "docs/spec/${matrix##*/}" ]] || { echo "$matrix: no spec of that name" >&2; fail=1; }
    done

    awk '/^### Storage invariants/ { on = 1; next } on && /^(#|##|###) / { exit } on && /^(- |  +[^ ])/' docs/concepts/storage.md | awk "$norm" > "$tmp/want"
    {
        awk "$cells" docs/traceability/invariants.md
        awk '/^## Not mapped/ { on = 1; next } on && /^#/ { exit } on && /^- /' docs/traceability/invariants.md
    } | awk "$norm" > "$tmp/have"
    check docs/traceability/invariants.md "$tmp/want" "$tmp/have"

    awk "$row"' {
        split($0, c, "|"); id = c[2]; gsub(/[ \t]/, "", id)
        if (id in seen) { print FILENAME ":" FNR ": duplicate ID " id ", first used at " seen[id]; bad = 1 }
        else seen[id] = FILENAME ":" FNR
    }
    END { exit bad }' docs/traceability/[0-9][0-9]-*.md docs/traceability/invariants.md >&2 || fail=1

    exit "$fail"

fmt:
    golangci-lint fmt

# Check dependencies and the standard library for known vulnerabilities.
vuln:
    go tool govulncheck ./...
