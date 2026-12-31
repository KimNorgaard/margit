#!/bin/sh
# Sets up and runs the full development stack of compose.yaml, which
# docs/tutorials/full-stack.md describes. Never use it for data you want to keep.
#
#   margit-dev-full init       create the certificates and secrets in /config
#   margit-dev-full database   migrate the forge database and grant its role
#   margit-dev-full store      create the demo repository if needed, and serve
set -eu
umask 077

random() { openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'; }

# certificate writes a server certificate for the names $2, separated by
# spaces, to the directory $1.
certificate() {
    san=
    for name in $2; do san="$san,DNS:$name"; done
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 825 \
        -CA /config/ca.crt -CAkey "$tmp/ca.key" -subj "/CN=${2%% *}" \
        -addext basicConstraints=critical,CA:FALSE -addext extendedKeyUsage=serverAuth \
        -addext "subjectAltName=${san#,}" -keyout "$1/tls.key" -out "$1/tls.crt" 2> /dev/null
}

init() {
    [ -f /config/ready ] && return

    # New secrets don't fit data that was created with the old ones. The
    # assignment also stops the script if a directory can't be read.
    used=$(ls -A /keys && ls -A /postgres)
    if [ -n "$used" ]; then
        echo "margit-dev-full: the certificates and secrets are missing, but keys or a database exist. Not replacing them. See the troubleshooting section of docs/tutorials/full-stack.md." >&2
        exit 1
    fi

    # An interrupted run left files that no service has used yet.
    rm -rf /config/*
    chmod 755 /config
    cd /config
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    mkdir archive database forge idp postgres proxy store

    # The CA can sign only for names under localhost, and its key is deleted
    # with $tmp, so nobody can use it for anything else.
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 825 \
        -subj "/CN=margit local development" -addext basicConstraints=critical,CA:TRUE,pathlen:0 \
        -addext keyUsage=critical,keyCertSign -addext "nameConstraints=critical,permitted;DNS:localhost" \
        -keyout "$tmp/ca.key" -out ca.crt 2> /dev/null
    chmod 644 ca.crt
    certificate proxy "store.localhost forge.localhost id.localhost"
    certificate archive archive.localhost
    certificate postgres postgres.localhost

    random > archive/secret-key
    printf '[default]\naws_access_key_id = archive\naws_secret_access_key = %s\n' "$(cat archive/secret-key)" \
        > store/archive-credentials

    random > postgres/admin-password
    random > postgres/owner-password
    random > postgres/serve-password
    cp postgres/owner-password database/password
    dsn() { echo "postgres://$1:$2@postgres.localhost:5432/forge?sslmode=verify-full&sslrootcert=/config/ca.crt"; }
    dsn forge_owner "$(cat postgres/owner-password)" > database/dsn
    dsn forge_serve "$(cat postgres/serve-password)" > forge/dsn

    random > store/oidc-client-secret
    random > forge/oidc-client-secret
    random > store/session-secret
    random > store/reviewer-secret
    cp store/session-secret store/reviewer-secret forge/
    random > forge/login-key
    random > forge/csrf-key

    # Storage gets only the digest of the forge's credential.
    openssl rand -out "$tmp/client" 32
    printf 'forge:%s\n' "$(openssl base64 -A -in "$tmp/client" | tr '+/' '-_' | tr -d '=')" > forge/credential
    openssl dgst -sha384 -r "$tmp/client" | cut -d' ' -f1 > store/forge-client-digest
    echo '{"maintainers": ["host:admin", "demo/*:admin"], "developers": ["demo/*:write"]}' > store/scope-map.json

    random > login-password
    hash=$(htpasswd -niB -C 10 x < login-password | cut -d: -f2)
    cat > idp/dex.yaml << END
issuer: https://id.localhost:8443
storage:
  type: sqlite3
  config:
    file: /var/dex/dex.db
web:
  http: 0.0.0.0:5556
oauth2:
  skipApprovalScreen: true
enablePasswordDB: true
staticClients:
  - id: margit-store
    name: margit storage
    secret: $(cat store/oidc-client-secret)
    redirectURIs: ["https://store.localhost:8443/-/auth/callback"]
  - id: margit-forge
    name: margit
    secret: $(cat forge/oidc-client-secret)
    redirectURIs: ["https://forge.localhost:8443/-/callback"]
  - id: margit-cli
    name: margit CLI
    public: true
staticPasswords:
  - email: alice@margit.localhost
    emailVerified: true
    username: alice
    userID: alice
    hash: $hash
    groups: [maintainers]
  - email: bob@margit.localhost
    emailVerified: true
    username: bob
    userID: bob
    hash: $hash
    groups: [developers]
END

    # Each service reads only its own directory, by the user it runs as.
    chown -R 70:70 postgres
    chown -R 1001:1001 idp
    chown -R 65532:65532 store
    chown -R 65533:65533 forge
    chown -R 65534:65534 database
    touch ready
}

database() {
    export PGHOST=postgres.localhost PGUSER=forge_owner PGDATABASE=forge PGSSLMODE=verify-full PGSSLROOTCERT=/config/ca.crt
    PGPASSWORD=$(cat /config/database/password)
    export PGPASSWORD

    # The marker is outside the database's volume. Once it exists, an empty
    # database means lost data, which migrate refuses. The forge starts only
    # after this command, so a database without the marker holds no forge data.
    if [ ! -f /config/database/initialized ]; then
        missing=$(psql -XAtc "SELECT to_regnamespace('margit_collaboration') IS NULL")
        if [ "$missing" = t ]; then margit-forge database bootstrap -database-dsn-file=/config/database/dsn; fi
        touch /config/database/initialized
    fi
    margit-forge database migrate -database-dsn-file=/config/database/dsn
    psql -XqAt -v ON_ERROR_STOP=1 -f /usr/local/share/margit/grants.sql
}

# archive_put sends a PUT for the path $1 of the archive with the other
# arguments. curl resolves names under localhost to the container itself, so
# --connect-to names the service. TLS still verifies archive.localhost.
archive_put() {
    path=$1
    shift
    curl -fsS --retry 30 --retry-delay 1 --retry-connrefused -o /dev/null -X PUT --aws-sigv4 aws:amz:us-east-1:s3 \
        --cacert /config/ca.crt --connect-to archive.localhost:7443:full-archive:7443 \
        -K - "$@" "https://archive.localhost:7443/$path" << END
user = "archive:$(sed -n 's/^aws_secret_access_key = //p' /config/store/archive-credentials)"
END
}

# bucket_status prints the HTTP status of a HEAD request for storage's bucket.
bucket_status() {
    curl -sS -o /dev/null -w '%{http_code}' --head --aws-sigv4 "aws:amz:$AWS_REGION:s3" \
        --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" "$S3_ENDPOINT/$MARGIT_BUCKET"
}

# bootstrap creates what a fresh deployment needs. It runs once, because
# account init and review enable must never run on restored data.
bootstrap() {
    # The marker is outside the keys' volume, so it survives the loss of the keys.
    if [ -f /config/store/started ]; then
        echo "margit-dev-full: an earlier first start failed, or the keys are lost. Not starting over. See the troubleshooting section of docs/tutorials/full-stack.md." >&2
        exit 1
    fi

    # The bucket's volume can outlive both the marker and the keys.
    status=$(bucket_status)
    if [ "$status" != 404 ]; then
        echo "margit-dev-full: an earlier first start failed, or the keys are lost. The bucket $MARGIT_BUCKET must not exist yet, but its check returned HTTP $status, not 404. Not writing to it. See the troubleshooting section of docs/tutorials/full-stack.md." >&2
        exit 1
    fi
    touch /config/store/started

    # The marker and client files need the repository's ID, and storage reads them
    # at startup, so a server without OIDC creates the repository first.
    margit-dev serve -listen=127.0.0.1:8080 -admin-listen=127.0.0.1:8083 &
    server=$!
    trap 'kill "$server" 2> /dev/null || true' EXIT
    curl -fsS --retry 60 --retry-delay 1 --retry-all-errors -o /dev/null http://127.0.0.1:8083/readyz 2> /dev/null
    MARGIT_HOST=http://127.0.0.1:8080
    MARGIT_TOKEN=$(margit-dev token 2> /dev/null)
    export MARGIT_HOST MARGIT_TOKEN
    margit org create demo > /dev/null
    id=$(margit --json repo create demo/hello | grep -oE '"id": *"[0-9A-Z]{26}"' | cut -d'"' -f4)

    work=$(mktemp -d)
    git init -q -b main "$work"

    # shellcheck disable=SC2016 # The backticks are Markdown.
    printf '# hello\n\nA private repository with review enabled.\n`main` needs one approval, so change it through a pull request.\n' > "$work/README.md"
    git -C "$work" add README.md
    git -C "$work" -c user.name=margit -c user.email=dev@margit.localhost commit -qm "docs: add a README"
    GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0="Authorization: Bearer $MARGIT_TOKEN" \
        git -C "$work" push -q "$MARGIT_HOST/demo/hello.git" main
    rm -rf "$work"
    curl -fsS -o /dev/null -X PUT -H 'Content-Type: application/json' -K - "$MARGIT_HOST/-/api/v1/repos/demo/hello/ref-policy" \
        -d "{\"revision\": \"\", \"rules\": [{\"ref_raw\": \"$(printf refs/heads/main | base64)\", \"required_approvals\": 1}]}" << END
header = "Authorization: Bearer $MARGIT_TOKEN"
END
    unset MARGIT_HOST MARGIT_TOKEN
    kill "$server"
    wait "$server" || true
    trap - EXIT

    marker=initial-0$(LC_ALL=C tr -dc '0-9A-HJKMNP-TV-Z' < /dev/urandom | head -c 25)
    echo "{\"$id\": \"$marker\"}" > /keys/review-markers.json
    echo "{\"clients\": [{\"id\": \"forge\", \"secret_sha384\": [\"$(cat /config/store/forge-client-digest)\"], \"repositories\": [\"$id\"]}]}" \
        > /keys/forge-clients.json

    # Storage refuses an archive record whose retention has ended, so the
    # retention has to outlast the stack. Deleting the volume still works.
    archive_put margit-accounts -H 'x-amz-bucket-object-lock-enabled: true'
    lock='<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>3650</Days></DefaultRetention></Rule></ObjectLockConfiguration>'
    archive_put 'margit-accounts?object-lock=' -H "Content-MD5: $(printf %s "$lock" | openssl md5 -binary | base64)" -d "$lock"

    # shellcheck disable=SC2086 # accounts holds several flags.
    margit-dev store account init $accounts \
        -confirm-fresh-install -confirm-common-namespace -confirm-complete-client-set > /keys/account.pin
    margit-dev store signer-keys init -pin-file=/keys/account.pin -confirm-fresh-install
    # shellcheck disable=SC2086
    margit-dev store review enable -repo=demo/hello $accounts -pin-file=/keys/account.pin \
        -review-markers-file=/keys/review-markers.json -confirm-never-restored
    touch /keys/ready
}

# require_data refuses to serve if a key or the bucket is gone, because
# margit-dev serve would create a new one.
require_data() {
    for key in signing/ml-dsa-87.pem signing/ecdsa-p384.pem token/key; do
        if [ ! -s "/keys/$key" ]; then
            echo "margit-dev-full: the key /keys/$key is missing. Not replacing it. See the troubleshooting section of docs/tutorials/full-stack.md." >&2
            exit 1
        fi
    done
    status=$(bucket_status)
    if [ "$status" != 200 ]; then
        echo "margit-dev-full: the bucket $MARGIT_BUCKET is not available (HTTP $status). Not creating it. See the troubleshooting section of docs/tutorials/full-stack.md." >&2
        exit 1
    fi
}

store() {
    accounts="-oidc-issuer=https://id.localhost:8443 -oidc-client-id=margit-store -oidc-cli-client-id=margit-cli
        -oidc-forge-client-id=margit-forge -archive-bucket=margit-accounts -archive-region=us-east-1
        -archive-endpoint=https://archive.localhost:7443 -archive-credentials-file=/config/store/archive-credentials"
    [ -f /keys/ready ] || bootstrap
    require_data

    # shellcheck disable=SC2086 # accounts holds several flags.
    exec margit-dev serve $accounts \
        -public-url=https://store.localhost:8443 \
        -oidc-client-secret-file=/config/store/oidc-client-secret \
        -oidc-scopes=openid,groups,offline_access \
        -oidc-scope-map=/config/store/scope-map.json \
        -session-secret-file=/config/store/session-secret \
        -reviewer-secret-file=/config/store/reviewer-secret \
        -account-pin-file=/keys/account.pin \
        -account-provisioning=automatic \
        -review-markers-file=/keys/review-markers.json \
        -forge-clients-file=/keys/forge-clients.json \
        -review-forge-url=https://forge.localhost:8443 \
        -browser-merge
}

case "${1:-}" in
init | database | store) "$1" ;;
*)
    echo "usage: margit-dev-full init|database|store" >&2
    exit 2
    ;;
esac
