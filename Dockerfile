# Multi-stage build for the Relay gateway.
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /out/relay-aggregator ./cmd/relay-aggregator

# BusyBox keeps the runtime layer small and provides wget for the container
# healthcheck without apt/apk network access at build time.
FROM busybox:1.36
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/relay-aggregator /usr/local/bin/relay-aggregator
USER 65534:65534
EXPOSE 8788
ENTRYPOINT ["/usr/local/bin/relay-aggregator"]
