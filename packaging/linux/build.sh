#!/bin/sh
# Builds the package bacon, with bacon-docker, as .deb and .rpm, and as .tar.gz
# for Homebrew, and the package bacon-desktop, the tray app, into $OUT.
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

# The commands are built with go-treeshake (pinned in go.mod): go build, then
# initialization the program never uses is removed (about 14% smaller for bacon).
# It is built for this machine: go tool would build it for GOOS and GOARCH.
treeshake=$PWD/$stage/go-treeshake
GOOS= GOARCH= go build -o "$treeshake" github.com/shibukawa/go-treeshake/cmd/go-treeshake
CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH "$treeshake" build -tags bdf_nowebpenc,bdf_nowoff2enc \
	-ldflags "-s -w -X github.com/shibukawa/bacon/internal/api.Version=$VERSION" \
	-o "$stage/bacon" ./cmd/bacon
# The helper for --gpus, which loads the GPU drivers of the distribution.
CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH "$treeshake" build -trimpath -ldflags "-s -w" -o "$stage/bacon-gpu" ./cmd/bacon-gpu
go run ./tools/package contrib -goos linux -goarch "$ARCH" -out "$stage/docker-cli"
# purego: Wails loads GTK and WebKit when the app starts, so building needs
# neither them nor a C compiler.
CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -C gui -tags purego -trimpath -ldflags "-s -w" \
	-o "../$stage/bacon-desktop" .
go run -C gui ./mkicon -hicolor "../$stage/icons"

for p in bacon bacon-desktop; do
	for f in deb rpm; do
		go run "$NFPM" package -f "packaging/linux/$p.yaml" -p "$f" -t "$OUT"
	done
done

# The archive for Homebrew (packaging/homebrew).
case $ARCH in
amd64) arch=x64 ;;
*) arch=$ARCH ;;
esac
name=bacon-$VERSION
mkdir -p "$stage/brew/$name/bin"
cp "$stage/bacon" "$stage/bacon-gpu" "$stage/brew/$name/bin/"
cp -R "$stage/docker-cli" LICENSE NOTICE "$stage/brew/$name/"
tar -C "$stage/brew" -czf "$OUT/bacon-$VERSION-linux-$arch.tar.gz" "$name"
