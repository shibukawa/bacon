# Exercises /dev/dxg on every adapter without any vendor library or private
# driver data: device, paging queue, monitored fence (signal, CPU mapping,
# blocking wait), and program memory made resident and mapped for the GPU.
import ctypes, fcntl, mmap, os, select, struct, threading, time
fd=os.open("/dev/dxg",os.O_RDWR)
def io(nr,fmt,*v):
    b=bytearray(struct.pack("<"+fmt,*v)); r=fcntl.ioctl(fd,0xC0004700|len(b)<<16|nr,b)
    return (r,)+struct.unpack("<"+fmt,b)
def ptr(b): return ctypes.addressof(ctypes.c_char.from_buffer(b))
L=ctypes.CDLL(None); L.mmap.restype=ctypes.c_void_p
def info(a,typ,size):
    d=bytearray(size); io(9,"IIQII",a,typ,ptr(d),size,0); return d
n=io(0x14,"IIQ",0,0,0)[1]; ad=bytearray(20*n); io(0x14,"IIQ",n,0,ptr(ad))
bad=0
for i in range(n):
    a=struct.unpack_from("<I",ad,20*i)[0]
    ids=struct.unpack_from("<II",info(a,31,28),4)  # PHYSICALADAPTERDEVICEIDS: index, vendor, device
    print("adapter %04x:%04x wddm %d"%(*ids,struct.unpack("<I",info(a,13,4))[0]),flush=True)
    def step(name,f):
        global bad
        try: r=f(); print("  ok  ",name,flush=True); return r
        except Exception as e: bad+=1; print("  FAIL",name,e,flush=True)
    dev=step("device",lambda: io(2,"IIIIQIIQIIQII",a,0,0,0,0,0,0,0,0,0,0,0,0)[4])
    if not dev: continue
    pq=step("paging queue",lambda: io(7,"IiIIQII",dev,0,0,0,0,0,0)[3:6])
    sy=step("monitored fence",lambda: io(0x10,"IIIIQQQ14I",dev,0,5,0,7,0,0,*[0]*14))
    if sy:
        cpu,h=sy[6],sy[-2]
        val=lambda: ctypes.c_uint64.from_address(cpu).value
        def sig(v):
            o=bytearray(struct.pack("<I",h)); w=bytearray(struct.pack("<Q",v)); io(0x31,"IIQQII",dev,1,ptr(o),ptr(w),0,0)
        def fence():
            assert val()==7,val(); sig(9); t=time.time()
            while val()!=9: assert time.time()-t<1,val()  # WSL2 signals asynchronously
        step("fence signal seen through mapping",fence)
        def wait():
            threading.Timer(.2,sig,(20,)).start(); t=time.time()
            o=bytearray(struct.pack("<I",h)); w=bytearray(struct.pack("<Q",20)); io(0x3a,"IIQQQII",dev,1,ptr(o),ptr(w),0,0,0)
            assert .1<time.time()-t<2 and val()==20,(time.time()-t,val())
        step("blocking wait",wait)
    def alloc():
        S=1<<16; m=mmap.mmap(-1,S*2); m[:]=b"\x5a"*(S*2); va=(ptr(m)+S-1)&~(S-1)
        std=bytearray(struct.pack("<IIQII",1,0,S,0,0)); inf=bytearray(96); struct.pack_into("<Q",inf,8,va)
        r=io(6,"IIIIQIIQIIQIIQ",dev,0,0,0,0,0,0,ptr(std),0,1,ptr(inf),1|1<<5|1<<16,0,0)
        al=struct.unpack_from("<I",inf)[0]; assert al and m[0]==0x5a and m[S]==0x5a
        l=bytearray(struct.pack("<I",al)); io(0xb,"IIQQIIQQ",pq[0],1,ptr(l),0,0,0,0,0)
        g=io(0xc,"IIQQQIIQQQQIIQQQ",pq[0],0,0,0,0,al,0,0,16,1,0,0,0,0,0,0)
        t=time.time()
        while ctypes.c_uint64.from_address(pq[2]).value<g[-1]:
            assert time.time()-t<5,"paging fence timeout"
        assert g[-2]; io(0x13,"IIQII",dev,r[2],0,0,0); assert m[S]==0x5a
    if pq: step("program memory resident and mapped on GPU",alloc)
    if sy:
        u32=lambda *v: bytearray(struct.pack("<%dI"%len(v),*v)); u64=lambda *v: bytearray(struct.pack("<%dQ"%len(v),*v))
        def event():  # wait that signals an eventfd
            e=os.eventfd(0); o,w=u32(h),u64(30); io(0x3a,"IIQQQII",dev,1,ptr(o),ptr(w),e,0,0); sig(30)
            assert select.select([e],[],[],2)[0],"no event"; os.close(e)
        step("event wait",event)
        def share():  # fence shared through a file descriptor
            r=io(0x10,"IIIIQQQ14I",dev,0,5,3,3,0,0,*[0]*14); s=r[-2]; o,out=u32(s),u64(0)
            io(0x3f,"IIQQIIQ",1,0,ptr(o),0,0x10000000,0,ptr(out)); f=struct.unpack("<Q",out)[0]
            q=io(0x40,"QIIIIQQ12I",f,dev,3,0,0,0,0,*[0]*12); s2,va=q[4],q[6]
            assert s2!=s; o=u32(s); w=u64(44); io(0x31,"IIQQII",dev,1,ptr(o),ptr(w),0,0); t=time.time()
            while ctypes.c_uint64.from_address(va).value!=44: assert time.time()-t<1,"not shared"
            os.close(f); io(0x1d,"I",s2); io(0x1d,"I",s)
        step("shared fence",share)
    def query():
        assert io(0xa,"QIIQQQQII",0,a,0,0,0,0,0,0,0)[4]>0,"no memory budget"
        assert io(0xe,"II12I",dev,1,*[0]*12)[3]==1,"device not active"
        io(0x43,"I2IIQ784s",0,*struct.unpack_from("<II",ad,20*i+4),0,0,b"")
    step("memory, device and statistics queries",query)
    if sy: step("destroy fence",lambda: io(0x1d,"I",h))
    if pq: step("destroy paging queue",lambda: io(0x1c,"I",pq[0]))
    step("destroy device",lambda: io(0x19,"I",dev))
print("failures",bad)
