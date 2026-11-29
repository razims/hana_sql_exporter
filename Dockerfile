# syntax=docker/dockerfile:1

# Build natively on the build platform and cross-compile for the target, so
# multi-arch images need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w \
        -X github.com/prometheus/common/version.Version=${VERSION} \
        -X github.com/prometheus/common/version.Revision=${REVISION}" \
      -o /out/hana_sql_exporter .

# distroless/static: CA certificates and tzdata, no shell, runs as non-root.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/hana_sql_exporter /usr/local/bin/hana_sql_exporter
# Numeric UID/GID (distroless "nonroot"), so Kubernetes can verify runAsNonRoot.
USER 65532:65532
EXPOSE 9658
ENTRYPOINT ["/usr/local/bin/hana_sql_exporter", "web"]
CMD ["--config", "/etc/hana_sql_exporter/hana_sql_exporter.toml"]
