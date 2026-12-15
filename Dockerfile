# GoReleaser builds margit-store and passes it in the context, see .goreleaser.yaml.
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS os

# upgrade moves the base image's packages past its digest. Alpine's index holds
# one git version, so the build fails when it moves past the pin. See
# docs/adr/0055-image-package-check.md.
RUN apk upgrade --no-cache && apk add --no-cache 'git~2.56.1' tini && adduser -D -u 65532 margit

# Collects the sources and licence texts of the packages in os. It runs on the build
# platform, because it only downloads. See docs/adr/0058-image-package-sources.md.
FROM --platform=$BUILDPLATFORM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc AS fetch
RUN apk add --no-cache abuild curl
COPY .github/licences /licences
COPY .github/scripts/apk-sources.awk .github/scripts/fetch-image-sources.sh /scripts/
COPY --from=os /lib/apk/db/installed /installed
RUN sh /scripts/fetch-image-sources.sh /installed /licences /out/sources /out/licences

# `just image-sources` exports this stage.
FROM scratch AS sources
COPY --from=fetch /out/sources /

FROM os
ARG TARGETPLATFORM
COPY --from=fetch /out/licences /usr/share/licenses
COPY $TARGETPLATFORM/margit-store /usr/local/bin/margit-store
COPY LICENSE THIRD_PARTY_LICENSES.txt /usr/share/licenses/margit/
USER 65532:65532
# tini runs as PID 1 and reaps git processes orphaned when a request's
# process group is killed.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/margit-store"]
