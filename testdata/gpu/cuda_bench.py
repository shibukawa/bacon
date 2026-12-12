# CUDA checks with verified results and timings. Usage: cuda_bench.py [MiB]
import ctypes as C, sys, time, hashlib, os
c=C.CDLL("libcuda.so.1")
def ck(n,*a):
    r=getattr(c,n)(*a)
    if r: print("FAIL",n,r,flush=True); sys.exit(1)
S=C.c_size_t
MB=int(sys.argv[1]) if len(sys.argv)>1 else 256
ck("cuInit",0)
ctx=C.c_void_p(); t=time.time(); ck("cuCtxCreate_v2",C.byref(ctx),4,0)  # blocking sync
print("context %.0f ms"%((time.time()-t)*1e3))
N=MB<<20
src=bytearray(os.urandom(1<<20)*MB); dst=bytearray(N)
sp=(C.c_char*N).from_buffer(src); dp=(C.c_char*N).from_buffer(dst)
p=C.c_uint64(); ck("cuMemAlloc_v2",C.byref(p),S(N))
for name,pin in (("pageable",0),("pinned",1)):
    if pin:
        h=C.c_void_p(); ck("cuMemAllocHost_v2",C.byref(h),S(N)); C.memmove(h,sp,N); a=b=h
    else: a,b=sp,dp
    t=time.time(); ck("cuMemcpyHtoD_v2",p,a,S(N)); u=time.time()-t
    if pin: C.memset(h,0,N)
    t=time.time(); ck("cuMemcpyDtoH_v2",b,p,S(N)); d=time.time()-t
    got=C.string_at(b,N)
    print("%s copy %s up %.1f GB/s down %.1f GB/s"%(name,"ok" if got==bytes(src) else "FAIL",N/u/1e9,N/d/1e9),flush=True)
ptx=b""".version 6.0
.target sm_30
.address_size 64
.visible .entry lcg(.param .u64 a,.param .u32 n){
.reg .u64 %d<4>; .reg .u32 %r<8>; .reg .pred %p<2>;
ld.param.u64 %d1,[a]; ld.param.u32 %r5,[n]; cvta.to.global.u64 %d1,%d1;
mov.u32 %r1,%tid.x; mov.u32 %r2,%ctaid.x; mov.u32 %r3,%ntid.x; mad.lo.u32 %r1,%r2,%r3,%r1;
mul.wide.u32 %d2,%r1,4; add.u64 %d1,%d1,%d2; mov.u32 %r4,%r1;
L: mul.lo.u32 %r4,%r4,1664525; add.u32 %r4,%r4,1013904223; sub.u32 %r5,%r5,1;
setp.ne.u32 %p1,%r5,0; @%p1 bra L;
st.global.u32 [%d1],%r4; ret;}
"""
m=C.c_void_p(); ck("cuModuleLoadData",C.byref(m),ptx)
f=C.c_void_p(); ck("cuModuleGetFunction",C.byref(f),m,b"lcg")
def launch(blocks,n):
    it=C.c_uint(n); args=(C.c_void_p*2)(C.cast(C.pointer(p),C.c_void_p),C.cast(C.pointer(it),C.c_void_p))
    ck("cuLaunchKernel",f,blocks,1,1,256,1,1,0,None,args,None)
t=time.time(); launch(4096,200000); ck("cuCtxSynchronize"); t=time.time()-t
out=(C.c_uint*4096)(); ck("cuMemcpyDtoH_v2",out,p,S(16384))
A,B=1,0  # compose x*1664525+1013904223 200000 times
for _ in range(200000): A,B=A*1664525&0xffffffff,(B*1664525+1013904223)&0xffffffff
print("compute %s %.0f ms"%("ok" if all(out[i]==(i*A+B)&0xffffffff for i in range(4096)) else "FAIL",t*1e3),flush=True)
t=time.time()
for _ in range(2000): launch(1,1); ck("cuCtxSynchronize")
print("launch+sync %.0f us"%((time.time()-t)/2000*1e6))
t=time.time()
for _ in range(200):
    q=C.c_uint64(); ck("cuMemAlloc_v2",C.byref(q),S(8<<20)); ck("cuMemsetD32_v2",q,1,S(2<<20)); ck("cuMemFree_v2",q)
print("alloc+free 8MiB %.2f ms"%((time.time()-t)/200*1e3))
ck("cuCtxDestroy_v2",ctx); print("done")
