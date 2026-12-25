FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /grafana-sidecar ./cmd/grafana-sidecar

# Not distroless, because the script hook needs a shell.
FROM alpine:3.23
COPY --from=build /grafana-sidecar /usr/local/bin/grafana-sidecar
# The user of the official Grafana image, so that both can share a volume.
USER 472:0
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/grafana-sidecar"]
