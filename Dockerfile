# The build runs on this platform and compiles for the target. The default is
# for the classic builder, which does not set it.
ARG BUILDPLATFORM=linux/amd64
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/opsql ./cmd/opsql
COPY internal ./internal
# Set by buildx. Empty means the platform of the build.
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /opsql ./cmd/opsql

# Has CA certificates and runs as an unprivileged user, without a shell.
FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="opsql" \
      org.opencontainers.image.description="PromQL for VCF Operations, as a Prometheus data source for Grafana" \
      org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.revision="$REVISION"
COPY --from=build /opsql /opsql
# There is no host, user or password in here: set OPS_HOST, OPS_USER and
# OPS_PASSWORD or OPS_PASSWORD_FILE when you start the container.
ENV OPSQL_LISTEN=0.0.0.0:9095
EXPOSE 9095
ENTRYPOINT ["/opsql"]
