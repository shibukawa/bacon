#!/bin/sh
# Builds the packages bacon and bacon-docker, as .deb and .rpm, into $OUT.
#
#   VERSION=1.2.3 packaging/linux/build.sh
#
# Runs on any system with Go. bacon-docker is downloaded from bacon-contrib
# and checked against the SHA-256 that bacon knows (internal/dockercli).
set -eu
VERSION=${VERSION:-0.0.0}
ARCH=${ARCH:-amd64} # as Go calls it; nfpm names it for deb and rpm
OUT=${OUT:-dist}
NFPM=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2
export VERSION ARCH

cd "$(dirname "$0")/../.."
stage=packaging/linux/_stage # go ignores _ directories; bacon-docker's licenses have .go files
rm -rf "$stage"
mkdir -p "$stage" "$OUT"

CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -tags bdf_nowebpenc,bdf_nowoff2enc \
	-ldflags "-X github.com/shibukawa/bacon/internal/api.Version=$VERSION" \
	-o "$stage/bacon" ./cmd/bacon
go run ./tools/package contrib -goos linux -goarch "$ARCH" -out "$stage/docker-cli"

for p in bacon bacon-docker; do
	for f in deb rpm; do
		go run "$NFPM" package -f "packaging/linux/$p.yaml" -p "$f" -t "$OUT"
	done
done
