#!/bin/sh
# Builds static agent binaries for x86 servers and Raspberry Pis into dist/,
# with their SHA256SUMS. Needs Go; without it (or with a Go too old to fetch the
# version go.mod asks for) the same build runs in Docker.
set -eu
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)

# note: Go 1.21 is the first release that downloads the toolchain go.mod names.
# why: Debian bookworm still ships 1.19, which cannot build this module; asked
# outside the module so an old Go does not fail on go.mod first.
go_usable() {
	command -v go >/dev/null 2>&1 || return 1
	version=$(cd / && GOTOOLCHAIN=local go env GOVERSION 2>/dev/null) || return 1
	[ "$(printf 'go1.21\n%s\n' "$version" | sort -V | head -n 1)" = go1.21 ]
}

if ! go_usable; then
	command -v docker >/dev/null 2>&1 || {
		echo "build.sh needs Go 1.21 or newer, or Docker. Neither was found." >&2
		echo "Without them, download the program from the release page instead (see README.md)." >&2
		exit 1
	}
	echo "no usable Go found: building in Docker" >&2
	# note: this script again, inside the Go image, as the calling user.
	# why: dist/ must not end up owned by root; the image sets
	# GOTOOLCHAIN=local, "auto" lets it fetch the version go.mod names.
	exec docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp -e GOTOOLCHAIN=auto \
		-v "$here:/src" -w /src docker.io/library/golang:1.27-bookworm sh /src/build.sh
fi

cd "$here"
for target in amd64 arm64 armv7; do
	case $target in
	armv7) goarch=arm goarm=7 ;;
	*) goarch=$target goarm= ;;
	esac
	CGO_ENABLED=0 GOOS=linux GOARCH=$goarch GOARM=$goarm \
		go build -trimpath -ldflags="-s -w" -o "$here/dist/raymontool-agent-linux-$target" .
done
(cd "$here/dist" && sha256sum raymontool-agent-linux-* >SHA256SUMS)
ls -l "$here/dist"
