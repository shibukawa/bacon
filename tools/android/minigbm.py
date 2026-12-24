# Lets minigbm's dumb-buffer backend (vkms, bacon's screen) make NV12
# buffers that may be scanned out (COMPOSER_OVERLAY): Chrome asks for its
# video frames so, and without it no video plays (dequeueBuffer fails, and
# the emulator's decoder dies on the missing block). bacon's composer
# composes every layer with the GPU, so the flag is only a hint. One
# instruction of dumb_driver_init's drv_modify_combination(NV12, ...) gets
# BO_USE_SCANOUT: its usage 0x60c0 becomes 0x60c1. minigbm.py LIB (Android
# 14's libminigbm_gralloc.so of Cuttlefish 17174556, arm64 or x86_64); a
# library that is not one of those is left alone.
import struct, sys

path = sys.argv[1]
b = bytearray(open(path, "rb").read())

# arm64: mov w20, #0x564e (NV12's fourcc, low half) before mov w3, #0x60c0
# -> #0x60c1, at a known place.
off, old, new = 0x12E28, 0x528C1803, 0x528C1823
if len(b) >= off + 8 and struct.unpack_from("<II", b, off - 4) == (0x528AC9D4, old):
    struct.pack_into("<I", b, off, new)
    open(path, "wb").write(b)
    print("minigbm: NV12 may be scanned out")
    sys.exit(0)
if len(b) >= off + 4 and struct.unpack_from("<I", b, off)[0] == new:
    print("minigbm: patched already")
    sys.exit(0)

# x86_64: mov ecx, 0x60c0; mov rdi, rbx; mov esi, 'NV12', with NV21's call
# (mov ecx, 0x4000; ...; mov esi, 'NV21') right after: that order is
# dumb_driver_init's, whose backends have the same NV12 call.
nv12 = bytes.fromhex("b9c06000004889dfbe4e563132")
nv21 = bytes.fromhex("b9004000004889dfbe4e563231")
done = nv12[:1] + b"\xc1" + nv12[2:]
found = [i for i in range(len(b)) if b.startswith(nv12, i) and nv21 in b[i + len(nv12):i + 64]]
patched = [i for i in range(len(b)) if b.startswith(done, i) and nv21 in b[i + len(done):i + 64]]
if len(found) == 1 and not patched:
    b[found[0] + 1] = 0xC1
    open(path, "wb").write(b)
    print("minigbm: NV12 may be scanned out")
elif len(patched) == 1 and not found:
    print("minigbm: patched already")
else:
    print("minigbm: not the library expected; left alone", file=sys.stderr)
