# ghvk bridge, multi-stage build.
#
# CGO_ENABLED=0 with pure-Go modernc.org/sqlite yields a fully static binary.
# distroless static rather than scratch, because calling the GitHub API needs
# CA certificates. No tzdata: every timestamp is UTC (DEPLOY 4.7).

# ---------- build ----------
# Pinning the builder to BUILDPLATFORM keeps it native and varies only GOARCH.
# Without it buildx emulates the target under QEMU, which is very slow for
# riscv64.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build

WORKDIR /src

# Dependency layer caching: copy go.mod and go.sum on their own first.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/ghvk ./cmd/ghvk

# ---------- runtime ----------
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/ghvk /usr/local/bin/ghvk

# Config is mounted read-only; /data is the writable volume.
VOLUME ["/data"]

USER nonroot:nonroot
EXPOSE 8088

# Distroless has neither a shell nor curl, so the binary probes itself
# (DEPLOY 4.3).
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/usr/local/bin/ghvk", "-config", "/etc/ghvk/config.yaml", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/ghvk"]
CMD ["-config", "/etc/ghvk/config.yaml"]
