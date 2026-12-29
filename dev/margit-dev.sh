#!/bin/sh
# Runs margit-store for development, against the versitygw service in
# compose.yaml. Never use it for data you want to keep.
#
#   margit-dev serve [flags]   create the keys and the bucket if needed, and serve
#   margit-dev token           print a token with host:admin and admin on the org demo
#   margit-dev store <command> <subcommand> [flags]
#                              run another margit-store command with the server's keys
#
# MARGIT_BUCKET names the bucket, by default margit-dev.
set -eu
umask 077

signing=/keys/signing
tokens=/keys/token
bucket=${MARGIT_BUCKET:-margit-dev}
store="-store=s3 -bucket=$bucket -s3-endpoint=$S3_ENDPOINT -s3-path-style"

# create writes a command's output to a file that doesn't exist yet.
create() {
    file=$1
    shift
    [ -f "$file" ] && return
    "$@" > "$file.tmp"
    mv "$file.tmp" "$file"
}

signing_key_id() {
    openssl pkey -in "$signing/$1" -pubout -outform DER | openssl dgst -sha384 -r | cut -d' ' -f1
}

trusted_key_ids() {
    echo "$(signing_key_id ml-dsa-87.pem),$(signing_key_id ecdsa-p384.pem)"
}

token_key_id() {
    { printf 'margit.v1.TokenKeyID\0'; cat "$tokens/key"; } | openssl dgst -sha384 -r | cut -d' ' -f1
}

case "${1:-}" in
serve)
    shift
    mkdir -p "$signing" "$tokens"
    create "$signing/ml-dsa-87.pem" openssl genpkey -algorithm ML-DSA-87 -provparam ml-dsa.output_formats=seed-only
    create "$signing/ecdsa-p384.pem" openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384
    create "$tokens/key" head -c 48 /dev/urandom

    # 409 means the bucket exists.
    status=$(curl -sS -o /dev/null -w '%{http_code}' -X PUT --aws-sigv4 "aws:amz:$AWS_REGION:s3" \
        --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" "$S3_ENDPOINT/$bucket")
    case "$status" in
    200 | 409) ;;
    *)
        echo "margit-dev: creating the bucket returned HTTP $status" >&2
        exit 1
        ;;
    esac

    # shellcheck disable=SC2086 # store holds several flags.
    exec margit-store serve $store -signing-key-dir="$signing" -token-key-dir="$tokens" \
        -trusted-key-ids="$(trusted_key_ids)" -token-issue-key-id="$(token_key_id)" "$@"
    ;;
token)
    # shellcheck disable=SC2086 # store holds several flags.
    exec margit-store token issue $store -signing-key-dir="$signing" -token-key-dir="$tokens" \
        -key-id="$(token_key_id)" -name=dev -scope=host:admin -scope='demo/*:admin' -ttl=24h
    ;;
store)
    command=$2 subcommand=$3
    shift 3

    # shellcheck disable=SC2086 # store holds several flags.
    exec margit-store "$command" "$subcommand" $store -signing-key-dir="$signing" \
        -trusted-key-ids="$(trusted_key_ids)" "$@"
    ;;
*)
    echo "usage: margit-dev serve|token|store" >&2
    exit 2
    ;;
esac
