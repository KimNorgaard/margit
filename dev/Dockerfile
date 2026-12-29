# The image that `just dev` and `just dev-full` run. Releases use the Dockerfile in the root.
FROM golang:1.27.5-alpine3.25@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY pkg pkg
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 go build -o /out/ ./cmd/...

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache apache2-utils curl git openssl postgresql17-client tini \
    && adduser -D -u 65532 margit \
    && install -d -o margit -g margit /keys /var/lib/margit
COPY --from=build /out/ /usr/local/bin/
COPY dev/margit-dev.sh /usr/local/bin/margit-dev
COPY dev/full/margit-dev-full.sh /usr/local/bin/margit-dev-full
COPY dev/full/grants.sql /usr/local/share/margit/grants.sql
USER 65532:65532
ENTRYPOINT ["/sbin/tini", "--", "margit-dev"]
CMD ["serve"]
