# Writes the partitions of a super partition (Android dynamic partitions, LP
# metadata) as NAME.img: lp.py DISK FIRST_SECTOR_OF_SUPER OUTDIR.
import struct,sys,os
img,base,out=sys.argv[1],int(sys.argv[2])*512,sys.argv[3]
f=open(img,'rb')
f.seek(base+4096); g=f.read(64); assert struct.unpack_from('<I',g)[0]==0x616c4467, hex(struct.unpack_from('<I',g)[0])
msize,slots=struct.unpack_from('<II',g,40)
hoff=base+4096+8192
f.seek(hoff); h=f.read(256)
magic,maj,mnr,hsize=struct.unpack_from('<IHHI',h); assert magic==0x414C5030
tsize=struct.unpack_from('<I',h,44)[0]
descs=[struct.unpack_from('<III',h,80+12*i) for i in range(4)]
f.seek(hoff+hsize); t=f.read(tsize)
def ents(d): o,n,s=d; return [t[o+i*s:o+(i+1)*s] for i in range(n)]
exts=[struct.unpack_from('<QIQI',e) for e in ents(descs[1])]
for p in ents(descs[0]):
    name=p[:36].rstrip(b'\0').decode(); attr,fi,ne,gi=struct.unpack_from('<IIII',p,36)
    if ne==0: print(name,'empty'); continue
    path=os.path.join(out,name+'.img'); w=open(path,'wb'); total=0
    for ns,tt,td,ts in exts[fi:fi+ne]:
        if tt==0:
            f.seek(base+td*512); left=ns*512
            while left: b=f.read(min(left,1<<24)); w.write(b); left-=len(b)
        else: w.write(b'\0'*(ns*512))
        total+=ns*512
    w.close()
    w=open(path,'rb'); w.seek(1024); sb=w.read(4); w.seek(1024+56); m=w.read(2)
    print(name,total,'ext4' if m==b'\x53\xef' else ('erofs' if sb==b'\xe2\xe1\xf5\xe0' else '?'))
