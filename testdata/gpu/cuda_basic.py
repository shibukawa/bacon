# Minimal CUDA check through libcuda: memory round trip on the GPU.
import ctypes as C, sys
c=C.CDLL("libcuda.so.1")
def ck(n,*a):
    r=getattr(c,n)(*a); print(n,r,flush=True)
    if r: sys.exit(1)
ck("cuInit",0)
n=C.c_int(); ck("cuDeviceGetCount",C.byref(n)); print("devices",n.value)
ctx=C.c_void_p(); ck("cuCtxCreate_v2",C.byref(ctx),0,0)
N=1<<20
p=C.c_uint64(); ck("cuMemAlloc_v2",C.byref(p),C.c_size_t(N))
ck("cuMemsetD32_v2",p,C.c_uint(0x12345678),C.c_size_t(N//4))
b=(C.c_uint*(N//4))(); ck("cuMemcpyDtoH_v2",b,p,C.c_size_t(N))
print("memset ok",all(x==0x12345678 for x in b))
ptx=b""".version 6.0
.target sm_30
.address_size 64
.visible .entry sq(.param .u64 a){
.reg .u64 %d<4>; .reg .u32 %r<4>;
ld.param.u64 %d1,[a]; cvta.to.global.u64 %d1,%d1;
mov.u32 %r1,%tid.x; mul.wide.u32 %d2,%r1,4; add.u64 %d1,%d1,%d2;
mul.lo.u32 %r2,%r1,%r1; st.global.u32 [%d1],%r2; ret;}
"""
m=C.c_void_p(); ck("cuModuleLoadData",C.byref(m),ptx)
f=C.c_void_p(); ck("cuModuleGetFunction",C.byref(f),m,b"sq")
args=(C.c_void_p*1)(C.cast(C.pointer(p),C.c_void_p))
ck("cuLaunchKernel",f,1,1,1,256,1,1,0,None,args,None)
ck("cuCtxSynchronize")
ck("cuMemcpyDtoH_v2",b,p,C.c_size_t(1024))
print("kernel ok",all(b[i]==i*i for i in range(256)))
ck("cuMemFree_v2",p); ck("cuCtxDestroy_v2",ctx)
