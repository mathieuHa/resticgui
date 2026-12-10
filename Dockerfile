# syntax=docker/dockerfile:1
# ResticGUI with restic, on Alpine. Build for several platforms with
#   docker buildx build --platform linux/amd64,linux/arm64,linux/arm/v7 .
# The web UI and the Go binary are built on the build machine and
# cross-compiled; only the last stage runs on the target platform.
# The base images are written out, not build arguments, and pinned by
# digest, so that Renovate can update them and a re-pushed tag changes nothing.

FROM --platform=$BUILDPLATFORM docker.io/library/node:24-alpine@sha256:0b019592717d952c939500c73f855a8441f7b6d0b9ad4b4cdcaf086c7de477c4 AS web
WORKDIR /front
COPY front/package.json front/package-lock.json ./
RUN npm ci
COPY front/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
COPY --from=web /front/build internal/webui/ui
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION=dev
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/resticgui ./cmd/resticgui

# restic's release binary (armv7 is linux_arm), checked against its signed
# SHA256SUMS
FROM --platform=$BUILDPLATFORM docker.io/library/alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS restic
# renovate: datasource=github-releases depName=restic/restic
ARG RESTIC_VERSION=0.19.1
ARG TARGETARCH
RUN apk add --no-cache curl bzip2 gnupg
COPY scripts/install-restic.sh scripts/restic-release-key.asc /dl/
RUN /dl/install-restic.sh "$RESTIC_VERSION" "$TARGETARCH" /restic

FROM docker.io/library/alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
ARG VERSION=dev
# ca-certificates for the cloud backends, openssh-client for sftp, tzdata
# so that schedules follow TZ
RUN apk add --no-cache ca-certificates openssh-client tzdata
COPY --from=restic /restic /usr/bin/restic
COPY --from=go /out/resticgui /opt/resticgui
COPY cmd/resticgui/config-docker.yaml /opt/config.yaml
RUN mkdir -p /opt/db
WORKDIR /opt
ENV GIN_MODE=release
EXPOSE 3030
# the store and its key
VOLUME ["/opt/db"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s \
    CMD wget -q -O /dev/null http://127.0.0.1:3030/api/v2/version || exit 1
LABEL org.opencontainers.image.title="ResticGUI" \
      org.opencontainers.image.description="A web interface for restic backups" \
      org.opencontainers.image.source="https://github.com/mathieuHa/resticgui" \
      org.opencontainers.image.licenses="GPL-3.0-only" \
      org.opencontainers.image.version="${VERSION}"
CMD ["/opt/resticgui"]
