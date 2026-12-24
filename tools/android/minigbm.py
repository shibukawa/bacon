# Patches minigbm's dumb-buffer backend (vkms, bacon's screen) of Android 14
# (libminigbm_gralloc.so of Cuttlefish 17174556) for the emulator's video
# decoders. minigbm.py LIB; a library that is not that one is left alone.
#
# - NV12 buffers may be scanned out (COMPOSER_OVERLAY): Chrome asks for its
#   video frames so, and without it no video plays (dequeueBuffer fails, and
#   the decoder dies on the missing block). bacon's composer composes every
#   layer with the GPU, so the flag is only a hint. One instruction of
#   dumb_driver_init's drv_modify_combination(NV12, ...) gets BO_USE_SCANOUT:
#   mov w3, #0x60c0 -> #0x60c1.
# - The flexible YUV format (YCBCR_420_888) is YV12 for buffers that only
#   the CPU and a decoder use, as the emulator's gralloc has it, and stays
#   NV12 for those of the GPU, the display and cameras. The decoders copy
#   their frames into such a buffer, for an app that reads them
#   (MediaCodec's ByteBuffers, ImageReader), plane by plane by the rows of
#   its layout but without its column step: into NV12 they wrote V over U,
#   and the colours came out wrong. drv_resolve_format_and_use_flags_helper
#   is written anew in its 128 bytes (tools/android/minigbm-resolve.s).
import struct, sys

# (offset, bytes before, bytes after, what it does)
PATCHES = [
    (0x12E28, struct.pack("<I", 0x528C1803), struct.pack("<I", 0x528C1823), "NV12 may be scanned out"),
    (0x12D00, bytes.fromhex("28278752610000b928e7a672820000f93f00086be0010054282787522827a7723f00086be0000054282787522807a7723f00086be10100545f047af2e0000054c8c98a522846a672680000b9c0035fd648f87f9206000014084b88524886a672680000b9880040f908f97192880000f9c0035fd6000000000000000000000000"),
     bytes.fromhex("610000b92827875228e7a6723f00086ba0020054080d08523f00086b40010054080108523f00086b810100545f2040f2e100005442f8729228cb8a522846a672050000145f047af220010054c8c98a522846a672680000b9e80302aa880000f9c0035fd648f87f92fdffff1748f87192094b88524986a672690000b9f8ffff17"),
     "YCBCR_420_888 is YV12 for the CPU"),
]

path = sys.argv[1]
b = bytearray(open(path, "rb").read())
# The instruction before the first loads NV12's fourcc into w20 (mov w20, #0x564e).
if len(b) < 0x12E28 or struct.unpack_from("<I", b, 0x12E24)[0] != 0x528AC9D4:
    print("minigbm: not the library expected; left alone", file=sys.stderr)
    sys.exit(0)
todo = []
for off, old, new, what in PATCHES:
    cur = bytes(b[off:off + len(old)])
    if cur == new:
        print("minigbm: patched already:", what)
    elif cur == old:
        todo.append((off, new, what))
    else:
        print("minigbm: not the library expected; left alone", file=sys.stderr)
        sys.exit(0)
for off, new, what in todo:
    b[off:off + len(new)] = new
    print("minigbm:", what)
if todo:
    open(path, "wb").write(b)
