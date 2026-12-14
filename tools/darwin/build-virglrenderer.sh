#!/bin/sh
# Builds virglrenderer with only the Venus (Vulkan) renderer, for
# `bacon run --gpus all` on macOS, and installs it into PREFIX (default
# ./virgl, giving PREFIX/lib/libvirglrenderer.1.dylib and
# PREFIX/libexec/virgl_render_server).
#
# Needs: brew install molten-vk vulkan-loader vulkan-headers meson ninja
# and Python's mako (a venv is made for it here).
#
# Run bacon with BACON_VIRGL_LIB=PREFIX/lib/libvirglrenderer.1.dylib, or put
# PREFIX/lib beside bacon's bin/ directory.
set -eu
PREFIX=$(cd "$(dirname "${1:-./virgl}")" && pwd)/$(basename "${1:-./virgl}")
WORK=${WORK:-$(mktemp -d)}
REV=${VIRGL_REV:-9dd172116e7939ebb570b2b2f32633c968ca35e3} # tested with bacon

python3 -m venv "$WORK/venv"
"$WORK/venv/bin/pip" -q install mako pyyaml
git clone -q https://gitlab.freedesktop.org/virgl/virglrenderer.git "$WORK/virglrenderer"
cd "$WORK/virglrenderer"
git checkout -q "$REV"
PATH="$WORK/venv/bin:$PATH" meson setup build \
	-Dvenus=true -Dvrend=false -Dplatforms= -Ddrm-renderers= \
	-Dprefix="$PREFIX"
ninja -C build install
echo "installed into $PREFIX"
