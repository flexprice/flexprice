# syntax=docker/dockerfile:experimental
# Build stage
# Pin the builder to the runner's native arch ($BUILDPLATFORM) and
# cross-compile to the requested $TARGETARCH. Avoids QEMU emulation of
# the Go toolchain, which is 10-20x slower on multi-arch builds.
#
# Pinned to an exact patch: the image sets GOTOOLCHAIN=local, so the builder
# Go version must be >= the `go` directive in go.mod or `go mod download`
# hard-fails. Bump this whenever that directive moves.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS builder
WORKDIR /app

RUN apk add --no-cache git

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# TARGETARCH is provided automatically by buildx (e.g. amd64, arm64)
ARG TARGETARCH
ARG VERSION=dev
ARG GIT_SHA=unknown
ARG BUILD_VARIANT=Enterprise
ENV CGO_ENABLED=0 \
    GOOS=linux
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    BI=github.com/flexprice/flexprice/internal/buildinfo && \
    GOARCH=$TARGETARCH go build -ldflags="-w -s -X ${BI}.Version=${VERSION} -X ${BI}.GitSHA=${GIT_SHA} -X ${BI}.BuildVariant=${BUILD_VARIANT}" -trimpath -o server ./cmd/server && \
    GOARCH=$TARGETARCH go build -ldflags="-w -s" -trimpath -o migrate ./cmd/migrate

# dbmate stage
#
# dbmate applies the reviewed .sql files in migrations/versioned/ and records
# them in schema_migrations. It ships as a BINARY rather than a Go dependency:
# its module carries drivers the application has no use for (gorm, BigQuery,
# MySQL, SQLite), and importing it would pull all of that into go.mod for every
# build. Built in its own throwaway module so the app's go.mod/go.sum are
# untouched, and pinned -- Go verifies the checksum against sum.golang.org.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS dbmate
ARG TARGETARCH
ARG DBMATE_VERSION=v2.35.0
RUN apk add --no-cache git
WORKDIR /dbmate-build
ENV CGO_ENABLED=0 \
    GOOS=linux
RUN go mod init flexprice.local/dbmate-build && \
    go get github.com/amacneil/dbmate/v2@${DBMATE_VERSION} && \
    # dbmate transitively pulls older deps that Trivy flags as HIGH-severity
    # CVEs; x/net also lifts x/crypto and x/text. Force the fixed versions.
    go get golang.org/x/net@v0.64.0 github.com/klauspost/compress@v1.20.2 \
      google.golang.org/grpc@v1.83.2 && \
    GOARCH=$TARGETARCH go build -ldflags="-w -s" -trimpath \
      -o /out/dbmate github.com/amacneil/dbmate/v2

# e2eprobe stage
#
# The probe is its own Go module, so it builds in its own stage: BuildKit runs
# it in parallel with the server build, and a server change never rebuilds it.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS probe
WORKDIR /app
RUN apk add --no-cache git
COPY internal/ee/e2eprobe/go.mod internal/ee/e2eprobe/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY internal/ee/e2eprobe/ .
ARG TARGETARCH
ARG GIT_SHA
ENV CGO_ENABLED=0 \
    GOOS=linux
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOARCH=$TARGETARCH go build -ldflags="-w -s -X main.version=${GIT_SHA}" -trimpath -o e2eprobe ./cmd/e2eprobe

# Typst stage
FROM ghcr.io/typst/typst:0.15.1 AS typst

# Final stage
FROM alpine:3.25
# Pick up base-package fixes the tag lags.
RUN apk --no-cache upgrade && \
    apk --no-cache add ca-certificates tzdata && \
    addgroup -S app && adduser -S -G app app && \
    mkdir -p /var/lib/e2eprobe && chown app:app /var/lib/e2eprobe

WORKDIR /app
COPY --chown=app:app --from=builder /app/server .
COPY --chown=app:app --from=builder /app/migrate .
COPY --chown=app:app --from=probe /app/e2eprobe .
COPY --chown=app:app --from=builder /app/migrations ./migrations
COPY --chown=app:app --from=builder /app/internal/config ./config
COPY --chown=app:app --from=builder /app/assets/fonts ./assets/fonts
COPY --chown=app:app --from=builder /app/assets/typst-templates ./assets/typst-templates
COPY --chown=app:app --from=builder /app/assets/email-templates ./assets/email-templates
COPY --from=typst /bin/typst /usr/local/bin/
# `./migrate postgres up` execs this; keep it on PATH.
COPY --from=dbmate /out/dbmate /usr/local/bin/dbmate

ENV TZ=UTC
USER app

EXPOSE 8080
CMD ["./server"]