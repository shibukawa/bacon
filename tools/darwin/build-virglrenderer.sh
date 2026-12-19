#!/bin/sh
# Builds virglrenderer with only the Venus (Vulkan) renderer, for
# `bacon run --gpus all` on macOS, and installs it into PREFIX (default
# ./virgl) with MoltenVK:
#
#   PREFIX/lib/libvirglrenderer.1.dylib
#   PREFIX/libexec/virgl_render_server
#   PREFIX/lib/libMoltenVK.dylib            (prebuilt release, arm64 only)
#   PREFIX/share/licenses/{virglrenderer,MoltenVK}/
#
# Needs only the Xcode command line tools (cc, git, python3): meson, ninja and
# Python's mako come from PyPI into a venv, MoltenVK from its GitHub release
# (checked against the digest below). Nothing is installed elsewhere.
#
# The render server opens "libvulkan.dylib", "libvulkan.1.dylib", then
# "libMoltenVK.dylib"; bacon lets dyld look beside the library first
# (internal/virgl), so without a Vulkan loader it gets MoltenVK directly.
#
# packaging/macos/build.sh ships PREFIX in the installer. For a build of your
# own, put PREFIX/lib and PREFIX/libexec beside bacon's bin/ directory, or run
# bacon with BACON_VIRGL_LIB=PREFIX/lib/libvirglrenderer.1.dylib.
#
# A PREFIX that already holds this build (same versions) is left as it is.
set -eu
PREFIX=$(mkdir -p "${1:-./virgl}" && cd "${1:-./virgl}" && pwd)
REV=${VIRGL_REV:-9dd172116e7939ebb570b2b2f32633c968ca35e3} # tested with bacon
MVK_VERSION=1.4.2
MVK_SHA256=f95765a6229cb7b915990a2890ce12ebe36a730b021545d3d52ae69ce4c4024e # MoltenVK-macos.tar
# The oldest macOS that the installer supports (packaging/macos/Distribution.xml);
# the compiler would otherwise take the running one.
export MACOSX_DEPLOYMENT_TARGET=${MACOSX_DEPLOYMENT_TARGET:-13.0}
stamp="virglrenderer $REV MoltenVK $MVK_VERSION macOS $MACOSX_DEPLOYMENT_TARGET"
if [ "$(cat "$PREFIX/.bacon-virgl" 2>/dev/null)" = "$stamp" ]; then
	echo "$PREFIX already has $stamp"
	exit 0
fi
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# The tools. pip is updated first: older ones (Python 3.9's) find no wheels
# for ninja and build CMake from source instead.
python3 -m venv "$WORK/venv"
"$WORK/venv/bin/pip" -q install -U pip
"$WORK/venv/bin/pip" -q install 'meson==1.11.2' 'ninja==1.13.2' 'mako==1.3.12' 'pyyaml==6.0.3'
PATH="$WORK/venv/bin:$PATH"

# virglrenderer. It loads libvulkan at run time (vulkan-dload, the default)
# and brings its own Vulkan headers (venus-protocol), so it builds without a
# Vulkan SDK.
git clone -q https://gitlab.freedesktop.org/virgl/virglrenderer.git "$WORK/virglrenderer"
(
	cd "$WORK/virglrenderer"
	git checkout -q "$REV"
	meson setup build -Dvenus=true -Dvrend=false -Dplatforms= -Ddrm-renderers= \
		-Dtests=false -Dprefix="$PREFIX"
	ninja -C build install
)
# bacon opens it by path; the install name would point into PREFIX.
install_name_tool -id @rpath/libvirglrenderer.1.dylib "$PREFIX/lib/libvirglrenderer.1.dylib"
rm -rf "$PREFIX/bin" # virgl_test_server
mkdir -p "$PREFIX/share/licenses/virglrenderer" "$PREFIX/share/licenses/MoltenVK"
cp "$WORK/virglrenderer/COPYING" "$PREFIX/share/licenses/virglrenderer/"

# MoltenVK, from the release: building it needs Xcode, not just the
# command line tools.
mkdir "$WORK/mvk"
curl -fsSL -o "$WORK/mvk/MoltenVK-macos.tar" \
	"https://github.com/KhronosGroup/MoltenVK/releases/download/v$MVK_VERSION/MoltenVK-macos.tar"
echo "$MVK_SHA256  $WORK/mvk/MoltenVK-macos.tar" | shasum -a 256 -c - >/dev/null
tar -xf "$WORK/mvk/MoltenVK-macos.tar" -C "$WORK/mvk"
lipo -thin arm64 "$WORK/mvk/MoltenVK/MoltenVK/dynamic/dylib/macOS/libMoltenVK.dylib" \
	-output "$PREFIX/lib/libMoltenVK.dylib"
cp "$WORK/mvk/MoltenVK/LICENSE" "$PREFIX/share/licenses/MoltenVK/"

# install_name_tool and lipo invalidate the signatures; arm64 code must be signed.
for f in "$PREFIX/lib/libvirglrenderer.1.dylib" "$PREFIX/lib/libMoltenVK.dylib" "$PREFIX/libexec/virgl_render_server"; do
	codesign -f -s - "$f"
done
echo "$stamp" >"$PREFIX/.bacon-virgl"
echo "installed into $PREFIX"
