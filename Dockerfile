# GoReleaser builds the binaries. Use "make image" to build the image locally.
FROM gcr.io/distroless/static-debian13:nonroot
WORKDIR /
ARG TARGETPLATFORM
EXPOSE 8080
ENTRYPOINT ["/grafana-sidecar"]
COPY $TARGETPLATFORM/grafana-sidecar /
