# The standalone server (cmd/hetchy), for Cloud Run services, other clouds,
# Kubernetes, and on-prem. Configure it with the environment variables in
# docs/DEPLOY.md; it listens on $PORT (default 8080).
#
#   podman build -t hetchy .
#   podman build --platform linux/amd64,linux/arm64 --manifest hetchy .
#
# Both base images are pinned by digest (Dependabot proposes new ones), and
# the build is reproducible: the same source, version and base images give
# the same binary.

# Go cross-compiles, so the build always runs on the builder's own platform.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/hetchy ./cmd/hetchy \
    && mkdir /out/licenses \
    && scripts/third-party-notices >/out/licenses/THIRD-PARTY-NOTICES \
    && cp LICENSE NOTICE /out/licenses/

# CA certificates, time zones and a non-root user; no shell, no packages.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/ /
EXPOSE 8080
# By number, so Kubernetes' runAsNonRoot can tell it is not root.
USER 65532:65532
ENTRYPOINT ["/hetchy"]
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="Hetchy" \
      org.opencontainers.image.description="A Git server that keeps all of its data in object storage (GCS, S3 or compatible)" \
      org.opencontainers.image.url="https://github.com/amutable/hetchy" \
      org.opencontainers.image.source="https://github.com/amutable/hetchy" \
      org.opencontainers.image.documentation="https://github.com/amutable/hetchy/blob/main/docs/DEPLOY.md" \
      org.opencontainers.image.vendor="Amutable" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"
