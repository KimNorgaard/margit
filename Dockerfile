# GoReleaser builds margit-store and passes it in the context, see .goreleaser.yaml.
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS os

# upgrade moves the base image's packages past its digest. Alpine's index holds
# one git version, so the build fails when it moves past the pin. See
# docs/adr/0055-image-package-check.md.
RUN apk upgrade --no-cache && apk add --no-cache 'git~2.56.1' tini && adduser -D -u 65532 margit

FROM os
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/margit-store /usr/local/bin/margit-store
COPY LICENSE THIRD_PARTY_LICENSES.txt /usr/share/licenses/margit/
USER 65532:65532
# tini runs as PID 1 and reaps git processes orphaned when a request's
# process group is killed.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/margit-store"]
