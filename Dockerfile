# GoReleaser builds the binaries. Use "make image" to build the image locally.
FROM gcr.io/distroless/static-debian13:nonroot
WORKDIR /
ARG TARGETPLATFORM
ENTRYPOINT ["/grafana-sidecar"]
COPY $TARGETPLATFORM/grafana-sidecar /
