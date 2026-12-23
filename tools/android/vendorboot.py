# Takes the vendor ramdisk and the bootconfig out of a vendor_boot.img
# (version 3 or 4): vendorboot.py IMAGE OUTDIR -> ramdisk.img, bootconfig.
import struct, sys, os
b = open(sys.argv[1], 'rb').read()
assert b[:8] == b'VNDRBOOT', b[:8]
ver, page, _, _, rsize = struct.unpack_from('<IIIII', b, 8)
off = 8 + 20 + 2048 + 4 + 16
hsize, dtbsize = struct.unpack_from('<II', b, off)
tblsize = bootsize = 0
if ver >= 4:
    tblsize, _, _, bootsize = struct.unpack_from('<IIII', b, off + 16)
up = lambda n: (n + page - 1) // page * page
at = up(hsize)
open(os.path.join(sys.argv[2], 'ramdisk.img'), 'wb').write(b[at:at + rsize])
at += up(rsize) + up(dtbsize) + up(tblsize)
open(os.path.join(sys.argv[2], 'bootconfig'), 'wb').write(b[at:at + bootsize])
print('vendor_boot v%d: ramdisk %d, bootconfig %d' % (ver, rsize, bootsize))
