# Expands an Android sparse image: simg2img.py SPARSE RAW.
import struct, sys
f, out = open(sys.argv[1], 'rb'), open(sys.argv[2], 'wb')
magic, major, minor, fhs, chs, blk, total, chunks, _ = struct.unpack('<IHHHHIIII', f.read(28))
assert magic == 0xed26ff3a, hex(magic)
f.seek(fhs)
for _ in range(chunks):
    typ, _, n, size = struct.unpack('<HHII', f.read(chs))
    if chs > 12:
        f.read(chs - 12)
    data = size - chs
    if typ == 0xCAC1:  # raw
        left = n * blk
        while left:
            b = f.read(min(left, 1 << 24)); out.write(b); left -= len(b)
    elif typ == 0xCAC2:  # fill
        out.write(f.read(4) * (n * blk // 4))
    elif typ == 0xCAC3:  # don't care
        out.seek(n * blk, 1)
    else:  # crc
        f.read(data)
out.truncate(total * blk)
