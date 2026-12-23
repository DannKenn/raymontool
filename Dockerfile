# raymontool — single static Go binary, no CGo (modernc.org/sqlite), scratch runtime.
# Build multi-arch: docker buildx build --platform linux/amd64,linux/arm64 .

# Pinned to 1.27 to match server/go.mod's `go 1.27.5` line. GO_IMAGE defaults to
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-bookworm AS build
WORKDIR /src

# NOTE: the golang:1.27 tag can lag the patch release, and stdlib CVEs are
# baked into the binary at build time.
# WHY: GOTOOLCHAIN pins the patched toolchain so the binary is built with it
# regardless of how old the base image is. Keep equal to go.mod's go line.
ENV GOTOOLCHAIN=go1.27.5

# Dependencies come from the Go module proxy (no vendor/ directory): copying
# only go.mod/go.sum first keeps this layer cached until they change.
COPY server/go.mod server/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY server/ ./

ARG TARGETOS
ARG TARGETARCH
# VERSION: the pushed git tag (see .github/workflows/ci.yml's "resolve image
# tag" step and build-push.sh's VERSION_TAG) — baked into the binary so the UI footer
# shows what's actually running instead of nothing. Defaults to "dev" so
# a plain `docker build` with no --build-arg still produces a working
# image, just an honestly-labeled one.
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
	CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/raymontool ./cmd/raymontool

# /data is created here (scratch has no mkdir) and owned by the non-root
# user so a fresh named volume inherits that ownership - this is why the
# compose files keep the DB in a named volume. NOTE: a host bind mount of
# /data keeps the HOST's ownership and must be writable by uid/gid 65532
# (chown -R 65532:65532 <dir>) or the DB cannot open.
RUN mkdir -p /out/data/smart && chown -R 65532:65532 /out/data

FROM scratch
COPY --from=build /out/raymontool /raymontool
COPY --from=build --chown=65532:65532 /out/data /data

# WHY: trivy DS-0002 — the server only listens on :2222 (>1024) and writes
# /data, so it needs no root. 65532 is the conventional "nonroot" uid.
# COUPLING: cmd/collector/access.go (serverGID) hands the collector's
# /data/smart output to group 65532 (dirs 2750, files 0640, read-only for this
# user). Change the gid here and there together.
USER 65532:65532

EXPOSE 2222 2224
VOLUME ["/data"]

# exec form, no shell — scratch has none. The binary checks itself via
# -healthcheck (see cmd/raymontool/main.go), since scratch also has no
# curl/wget to run an HTTP probe with.
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
	CMD ["/raymontool", "-healthcheck"]

ENTRYPOINT ["/raymontool"]
