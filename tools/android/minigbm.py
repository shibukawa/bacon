# Lets minigbm's dumb-buffer backend (vkms, bacon's screen) make NV12
# buffers that may be scanned out (COMPOSER_OVERLAY): Chrome asks for its
# video frames so, and without it no video plays (dequeueBuffer fails, and
# the emulator's decoder dies on the missing block). bacon's composer
# composes every layer with the GPU, so the flag is only a hint. One
# instruction of dumb_driver_init's drv_modify_combination(NV12, ...) gets
# BO_USE_SCANOUT: mov w3, #0x60c0 -> #0x60c1. minigbm.py LIB (Android 14's
# libminigbm_gralloc.so of Cuttlefish 17174556); a library that is not that
# one is left alone.
import struct, sys

path = sys.argv[1]
b = bytearray(open(path, "rb").read())
off, old, new = 0x12E28, 0x528C1803, 0x528C1823
# The instruction before it loads NV12's fourcc into w20 (mov w20, #0x564e).
if len(b) >= off + 8 and struct.unpack_from("<II", b, off - 4) == (0x528AC9D4, old):
    struct.pack_into("<I", b, off, new)
    open(path, "wb").write(b)
    print("minigbm: NV12 may be scanned out")
elif len(b) >= off + 4 and struct.unpack_from("<I", b, off)[0] == new:
    print("minigbm: patched already")
else:
    print("minigbm: not the library expected; left alone", file=sys.stderr)
