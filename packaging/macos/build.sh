#!/bin/sh
# Builds bacon-$VERSION-macos-arm64.pkg into $OUT, on a Mac with the Xcode
# command line tools (sound and the GPU need cgo).
#
#   VERSION=1.2.3 packaging/macos/build.sh
#
# bacon is signed ad hoc with the hypervisor entitlement, as the README
# builds it; the package itself is not signed (there is no Developer ID).
set -eu
VERSION=${VERSION:-0.0.0}
OUT=${OUT:-dist}

cd "$(dirname "$0")/../.."
stage=packaging/macos/_stage # go ignores _ directories; bacon-docker's licenses have .go files
rm -rf "$stage"
mkdir -p "$stage" "$OUT"
prefix=usr/local/bacon

# The package bacon: the command, its licence and the uninstaller.
root=$stage/bacon
mkdir -p "$root/$prefix/bin" "$root/usr/local/bin"
CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -tags bdf_nowebpenc,bdf_nowoff2enc \
	-ldflags "-X github.com/shibukawa/bacon/internal/api.Version=$VERSION" \
	-o "$root/$prefix/bin/bacon" ./cmd/bacon
codesign -f -s - --entitlements tools/darwin/hypervisor.entitlements "$root/$prefix/bin/bacon"
cp LICENSE NOTICE "$root/$prefix/"
cp packaging/macos/uninstall.sh "$root/$prefix/uninstall"
chmod 755 "$root/$prefix/uninstall"
ln -s ../bacon/bin/bacon "$root/usr/local/bin/bacon"
xattr -cr "$root" # pkgbuild would carry quarantine and the like into the package
pkgbuild --root "$root" --identifier io.github.shibukawa.bacon --version "$VERSION" \
	--install-location / "$stage/bacon.pkg"

# The package bacon-docker, from bacon-contrib: the docker CLI that bacon runs
# for compose, build and the like, from /usr/local/bacon/docker-cli. It is not
# on PATH; users run bacon.
root=$stage/docker
go run ./tools/package contrib -goos darwin -goarch arm64 -out "$root/$prefix/docker-cli"
xattr -cr "$root"
pkgbuild --root "$root" --identifier io.github.shibukawa.bacon.docker --version "$VERSION" \
	--install-location / "$stage/bacon-docker.pkg"

# The installer with both.
mkdir -p "$stage/resources"
cp packaging/macos/resources/* "$stage/resources/"
# In a fixed-width font, so that the license keeps its indentation.
go run ./tools/package rtf -font Menlo -in LICENSE -out "$stage/resources/license.rtf"
sed "s/@VERSION@/$VERSION/g" packaging/macos/Distribution.xml >"$stage/Distribution.xml"
productbuild --distribution "$stage/Distribution.xml" --package-path "$stage" \
	--resources "$stage/resources" "$OUT/bacon-$VERSION-macos-arm64.pkg"
