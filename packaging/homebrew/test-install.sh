#!/bin/sh
# Installs bacon-engine from the archive in a directory with brew, as from the
# tap, checks it and removes it again. For CI: it makes a tap of its own.
#
#   VERSION=1.2.3 packaging/homebrew/test-install.sh dist
set -eux
VERSION=${VERSION:-0.0.0}
dist=$(cd "$1" && pwd)
cd "$(dirname "$0")/../.."
export HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1

work=$(mktemp -d)
# The archives of the other systems are not here; their sums are not looked at.
zeros=0000000000000000000000000000000000000000000000000000000000000000
for f in "bacon-$VERSION-macos-arm64.tar.gz" "bacon-$VERSION-linux-x64.tar.gz" "bacon-$VERSION-linux-arm64.tar.gz"; do
	if [ -f "$dist/$f" ]; then
		s=$(shasum -a 256 "$dist/$f" | cut -d' ' -f1)
	else
		s=$zeros
	fi
	echo "$s  $f" >>"$work/SHA256SUMS"
done

brew tap-new --no-git bacon-ci/test
formula=$(brew --repository bacon-ci/test)/Formula/bacon-engine.rb
sh packaging/homebrew/formula.sh "$VERSION" "file://$dist" "$work/SHA256SUMS" >"$formula"
brew style "$formula"
brew install bacon-ci/test/bacon-engine
brew test bacon-ci/test/bacon-engine

opt=$(brew --prefix)/opt/bacon-engine
bacon=$(brew --prefix)/bin/bacon
"$bacon" version
"$bacon" compose version
test ! -e "$(brew --prefix)/bin/bacon-docker"
test ! -e "$(brew --prefix)/bin/bacon-stub"
if [ "$(uname)" = Darwin ]; then
	# Homebrew left the signatures with their entitlements.
	codesign -d --entitlements - "$opt/libexec/bin/bacon" | grep -q com.apple.security.hypervisor
	codesign -d --entitlements - "$opt/libexec/bin/bacon-stub" | grep -q allow-unsigned-executable-memory
	codesign --verify "$opt/libexec/lib/libbacon-audio.dylib"
	otool -P "$opt/libexec/bin/bacon" | grep -q NSMicrophoneUsageDescription
	codesign --verify "$opt/bacon.app"
	test "$("$bacon" run --rm alpine echo ok)" = ok
fi
# The name docker leads to a path that brew upgrade keeps.
"$bacon" install docker
test "$(readlink "$HOME/.local/bin/docker")" = "$opt/libexec/bin/bacon"
"$bacon" uninstall docker
"$bacon" serve stop

brew uninstall bacon-ci/test/bacon-engine
test ! -e "$bacon"
brew untap bacon-ci/test
rm -rf "$work"
