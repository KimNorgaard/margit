# GoReleaser builds margit-store and passes it in the context, see .goreleaser.yaml.
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
ARG TARGETPLATFORM
RUN apk add --no-cache git tini && adduser -D -u 65532 margit
COPY $TARGETPLATFORM/margit-store /usr/local/bin/margit-store
USER 65532:65532
# tini runs as PID 1 and reaps git processes orphaned when a request's
# process group is killed.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/margit-store"]
