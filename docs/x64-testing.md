# Testing the x86-64 build

The x86-64 port has been built and partially tested without a hypervisor
(page tables, address space, ELF loader under x64 emulation on ARM64), but it
has **not run on a real x86-64 hypervisor yet**. Follow these steps on an
x64 Windows machine, in order.

## Prerequisites

- Windows 10/11 x64 with the optional feature **Windows Hypervisor Platform**
  (`Get-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform`)
- Go 1.27+ (windows/amd64)

```
git clone https://github.com/shibukawa/tct
cd tct
go build -o bin\tct.exe .\cmd\tct
```

## 1. Hypervisor-free tests

```
go test ./internal/mm ./internal/loader
```

## 2. VM smoke tests (first contact with WHP on x64)

```
go test -v -run X64 ./internal/vm
```

- `TestX64Syscalls`: user-mode code issues `write` and `exit` via `SYSCALL`
  (trapped as `#UD`), and a `push` demand-faults the stack (`#PF`).
- `TestX64Cancel`: a spinning vCPU is stopped with `WHvCancelRunVirtualProcessor`.

If these fail, the error text names the WHP call and HRESULT, or the exit
reason (`unexpected exit`, `invalid VP register value`, `triple fault`).

## 3. Containers

```
bin\tct.exe run --rm alpine echo hello
bin\tct.exe run --rm alpine sh -c "ls / | sort | head -3; uname -m; (sleep 0.2; echo sub) & wait"
bin\tct.exe run --rm -it alpine sh
bin\tct.exe run --rm node:alpine node -e "console.log(process.arch)"
bin\tct.exe run --rm python:3-alpine python -c "import sqlite3; print(sqlite3.sqlite_version)"
```

`--strace` prints every guest system call; set `TCT_TRACE_FAULTS=1` as well
to log page faults.

## 4. Under load

```
bin\tct.exe run --rm -p 18083:80 httpd:alpine
curl http://127.0.0.1:18083/
```

and the two-container variant (`httpd:alpine` and `memcached:alpine`
running at the same time), each for a few minutes.

## Points to watch

- **TLB invalidation**: the x64 port invalidates a vCPU's TLB by writing the
  same CR3 value back through `WHvSetVirtualProcessorRegisters`. If
  multithreaded programs crash randomly after `munmap`/`mprotect` (bad
  pointers, SIGSEGV in libc), this assumption is the first suspect.
- **#UD instruction bytes**: SYSCALL is recognized from the instruction bytes
  in the exception exit context, falling back to reading guest memory.
- **No XSAVE**: CR4.OSXSAVE is off, so glibc/musl use SSE code paths and AVX is
  unavailable to the guest. Programs built to require AVX (x86-64-v3) fail
  with SIGILL.
- 32-bit code (`int 0x80`, compat mode) is not supported.
