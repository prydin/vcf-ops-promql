FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /opsql ./cmd/opsql

# Has CA certificates and runs as an unprivileged user, without a shell.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /opsql /opsql
ENV OPSQL_LISTEN=0.0.0.0:9095
EXPOSE 9095
ENTRYPOINT ["/opsql"]
