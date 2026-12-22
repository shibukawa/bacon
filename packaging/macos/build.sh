#!/bin/sh
# Builds bacon-$VERSION-macos-arm64.pkg, and .tar.gz for Homebrew, into $OUT, on a Mac with the Xcode
# command line tools (codesign, pkgbuild; and cgo for the tray app). bacon itself is Go only: what is
# C (bacon-stub, the Core Audio library) and virglrenderer come built from bacon-contrib.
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
# The commands are built with go-treeshake (pinned in go.mod): go build, then
# initialization the program never uses is removed (about 14% smaller for bacon).
# It is built for this machine: go tool would build it for GOOS and GOARCH.
treeshake=$PWD/$stage/go-treeshake
GOOS= GOARCH= go build -o "$treeshake" github.com/shibukawa/go-treeshake/cmd/go-treeshake
root=$stage/bacon
mkdir -p "$root/$prefix/bin" "$root/usr/local/bin"
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 "$treeshake" build -tags bdf_nowebpenc,bdf_nowoff2enc \
	-ldflags "-s -w -X github.com/shibukawa/bacon/internal/api.Version=$VERSION" \
	-o "$root/$prefix/bin/bacon" ./cmd/bacon
# What macOS says when it asks for the microphone for bacon (bacon service).
go run ./tools/package infoplist -plist packaging/macos/bacon.plist "$root/$prefix/bin/bacon"
codesign -f -s - --entitlements tools/darwin/hypervisor.entitlements "$root/$prefix/bin/bacon"
# bacon's C from bacon-contrib (macos/ there), built and signed there:
# bin/bacon-stub, the process guest code runs in on a Mac that cannot create
# VMs (internal/vm/stub_darwin_arm64.go), and lib/libbacon-audio.dylib, for
# sound (internal/audio).
go run ./tools/package macos -out "$stage/macos"
cp "$stage/macos/bin/bacon-stub" "$root/$prefix/bin/"
# virglrenderer and MoltenVK, for --gpus: bacon looks for them in lib and
# libexec beside its bin.
go run ./tools/package virglrenderer -goos darwin -goarch arm64 -out "$stage/virgl"
cp -R "$stage/virgl/lib" "$stage/virgl/libexec" "$root/$prefix/"
cp "$stage/macos/lib/libbacon-audio.dylib" "$root/$prefix/lib/"
mkdir -p "$root/$prefix/licenses"
cp -R "$stage/virgl/licenses" "$root/$prefix/licenses/virglrenderer"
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

# The package of the app, bacon.app in /Applications: the tray app, which
# runs bacon serve while it runs (gui/). It must stay where it is installed:
# a package would otherwise move the install to a copy found elsewhere.
root=$stage/app
app=$root/Applications/bacon.app
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
(cd gui && CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 CGO_LDFLAGS=-mmacosx-version-min=13.0 \
	go build -ldflags "-s -w" -o "../$app/Contents/MacOS/bacon-desktop" .)
(cd gui && go run ./mkicon -iconset "../$stage/bacon.iconset")
iconutil -c icns "$stage/bacon.iconset" -o "$app/Contents/Resources/bacon.icns"
sed "s/@VERSION@/$VERSION/g" packaging/macos/Info.plist >"$app/Contents/Info.plist"
codesign -f -s - "$app"
xattr -cr "$root"
pkgbuild --analyze --root "$root" "$stage/app.plist"
plutil -replace 0.BundleIsRelocatable -bool NO "$stage/app.plist"
pkgbuild --root "$root" --component-plist "$stage/app.plist" --identifier io.github.shibukawa.bacon.app \
	--version "$VERSION" --install-location / "$stage/bacon-app.pkg"

# The installer with all three.
mkdir -p "$stage/resources"
cp packaging/macos/resources/* "$stage/resources/"
# In a fixed-width font, so that the license keeps its indentation.
go run ./tools/package rtf -font Menlo -in LICENSE -out "$stage/resources/license.rtf"
sed "s/@VERSION@/$VERSION/g" packaging/macos/Distribution.xml >"$stage/Distribution.xml"
productbuild --distribution "$stage/Distribution.xml" --package-path "$stage" \
	--resources "$stage/resources" "$OUT/bacon-$VERSION-macos-arm64.pkg"

# The archive for Homebrew (packaging/homebrew): the same files, without the
# uninstaller. Without COPYFILE_DISABLE tar adds ._ files.
name=bacon-$VERSION
mkdir -p "$stage/brew/$name"
cp -R "$stage/bacon/$prefix/bin" "$stage/bacon/$prefix/lib" "$stage/bacon/$prefix/libexec" \
	"$stage/bacon/$prefix/licenses" "$stage/docker/$prefix/docker-cli" "$app" LICENSE NOTICE "$stage/brew/$name/"
COPYFILE_DISABLE=1 tar -C "$stage/brew" -czf "$OUT/bacon-$VERSION-macos-arm64.tar.gz" "$name"
