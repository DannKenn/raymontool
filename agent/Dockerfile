# raymontool-agent. Needs smartctl and raw disk access, like raymontool's collector.
# Build multi-arch: docker buildx build --platform linux/amd64,linux/arm64,linux/arm/v7 agent

# GO_IMAGE and RUNTIME_IMAGE default to the public images; the Gitea CI
# overrides them with its registry mirror (see scripts/mirror-base-images.sh).
ARG GO_IMAGE=docker.io/library/golang:1.27-bookworm
# NOTE: trixie, not bookworm: NVMe self-tests need smartmontools 7.4; 7.3
# accepts the command and silently runs nothing.
ARG RUNTIME_IMAGE=docker.io/library/debian:trixie-slim

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
# why: pins the patched toolchain regardless of the base image; keep equal to
# go.mod's go line. The module has no dependencies to download.
ENV GOTOOLCHAIN=go1.27.5
COPY go.mod *.go ./
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
# note: TARGETVARIANT is "v7" for linux/arm/v7 and becomes GOARM=7.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} \
	go build -trimpath -ldflags="-s -w" -o /out/raymontool-agent .

FROM ${RUNTIME_IMAGE}
RUN apt-get update && apt-get install -y --no-install-recommends smartmontools \
	&& rm -rf /var/lib/apt/lists/*
COPY --from=build /out/raymontool-agent /raymontool-agent
# note: snapshots waiting for the server and the healthcheck's timestamp.
# why: they survive an upgrade when a volume is mounted here.
ENV RAYMON_STATE=/state
VOLUME ["/state"]
# why: the agent listens on no port; -healthcheck fails once no report has been
# delivered for 3 minutes.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/raymontool-agent", "-healthcheck"]
ENTRYPOINT ["/raymontool-agent"]
