#!/bin/sh
# Builds the package bacon, with bacon-docker, as .deb and .rpm, and as .tar.gz
# for Homebrew, into $OUT.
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
	-ldflags "-s -w -X github.com/shibukawa/bacon/internal/api.Version=$VERSION" \
	-o "$stage/bacon" ./cmd/bacon
go run ./tools/package contrib -goos linux -goarch "$ARCH" -out "$stage/docker-cli"

for f in deb rpm; do
	go run "$NFPM" package -f packaging/linux/bacon.yaml -p "$f" -t "$OUT"
done

# The archive for Homebrew (packaging/homebrew).
case $ARCH in
amd64) arch=x64 ;;
*) arch=$ARCH ;;
esac
name=bacon-$VERSION
mkdir -p "$stage/brew/$name/bin"
cp "$stage/bacon" "$stage/brew/$name/bin/"
cp -R "$stage/docker-cli" LICENSE NOTICE "$stage/brew/$name/"
tar -C "$stage/brew" -czf "$OUT/bacon-$VERSION-linux-$arch.tar.gz" "$name"
