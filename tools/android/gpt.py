# Lists the partitions of a GPT disk image: name, first and last sector, size.
import struct,sys
f=open(sys.argv[1],'rb')
f.seek(512); h=f.read(92)
lba,n,sz=struct.unpack_from('<QII',h,72)
f.seek(lba*512)
for i in range(n):
    e=f.read(sz)
    if e[:16]==b'\0'*16: continue
    first,last=struct.unpack_from('<QQ',e,32)
    name=e[56:128].decode('utf-16le').rstrip('\0')
    print(name, first, last, (last-first+1)*512)
