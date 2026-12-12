# Trains a small network on the GPU and compares a matrix product with the CPU.
import torch, time
print(torch.__version__, torch.cuda.is_available(), torch.cuda.get_device_name(0), torch.backends.cpu.get_cpu_capability() if hasattr(torch.backends,"cpu") else "", flush=True)
a=torch.rand(1500,1500); g=a.cuda()
print("matmul ok", torch.allclose((g@g).cpu(), a@a, rtol=1e-3), flush=True)
torch.manual_seed(0)
net=torch.nn.Sequential(torch.nn.Conv2d(1,16,3,padding=1),torch.nn.ReLU(),torch.nn.Flatten(),torch.nn.Linear(16*784,10)).cuda()
x=torch.randn(2048,1,28,28).cuda(); y=(x.mean((1,2,3))*280).long().clamp(-4,5).add(4)
o=torch.optim.Adam(net.parameters(),1e-3); t=time.time()
for i in range(300):
    l=torch.nn.functional.cross_entropy(net(x),y); o.zero_grad(); l.backward(); o.step()
    if i in (0,299): print("step",i,"loss %.4f"%l.item(),flush=True)
print("300 steps %.1f s"%(time.time()-t))
