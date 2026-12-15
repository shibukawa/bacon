# Testing the x86-64 build

Follow these steps on an x64 Windows machine, in order.

## Status

| Date | Machine | Steps 1-3 | Step 4 (httpd) |
|------|---------|-----------|----------------|
| 2026-12-12 | AMD Ryzen 9 4900HS (Zen 2), Windows 11 build 26300.9711 | pass, after fixes | pass (see below) |

Step 4: httpd alone served 100,207 requests from the host in 2.5 minutes. With
memcached running at the same time, `ab -c 100` inside the httpd container
completed 536,417 requests in 2.5 minutes (none failed) next to 533,548
memcached operations. Every run completed.

Load tests from Windows should reuse connections: on a machine with 42 days of
uptime TIME_WAIT sockets never expired and the host ran out of ephemeral ports
(also seen without bacon; a reboot cleared it).

Known limitation: with more threads *computing* than there are virtual
processors (on Windows as many per container as the host has CPUs), threads
take turns, and creating threads or changing mappings meanwhile is very slow
(`threads.c` needs more than 150 s with `BACON_VCPUS=64`; 6 s with `BACON_VCPUS=8`).
Blocked threads are not affected.

Not tested yet: Intel CPUs, and the docker CLI (the Engine API was only
exercised with curl: create, start, wait, logs, delete).

## Prerequisites

- Windows 10/11 x64 with the optional feature **Windows Hypervisor Platform**
  (`Get-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform`)
- Go 1.27+ (windows/amd64)
- **Smart App Control** off. It blocks locally built, unsigned executables
  ("An Application Control policy has blocked this file") and has no per-app
  exception. Check with `(Get-MpComputerStatus).SmartAppControlState`. Turning
  it off affects the whole machine and may not be easy to undo.

```
git clone https://github.com/shibukawa/bacon
cd bacon
go build -tags bdf_nowebpenc,bdf_nowoff2enc -o bin\bacon.exe .\cmd\bacon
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
- `TestX64CPUIDTellsTheTruth`, `TestX64AVXState`: the guest can execute the vector
  extensions that CPUID offers, and its YMM registers are kept.
- `TestX64Cancel`: a spinning vCPU is stopped with `WHvCancelRunVirtualProcessor`.

If these fail, the error text names the WHP call and HRESULT, or the exit
reason (`unexpected exit`, `invalid VP register value`, `triple fault`).

## 3. Containers

```
bin\bacon.exe run --rm alpine echo hello
bin\bacon.exe run --rm alpine sh -c "ls / | sort | head -3; uname -m; (sleep 0.2; echo sub) & wait"
bin\bacon.exe run --rm -it alpine sh
bin\bacon.exe run --rm node:alpine node -e "console.log(process.arch)"
bin\bacon.exe run --rm python:3-alpine python -c "import sqlite3; print(sqlite3.sqlite_version)"
```

Stress and semantics checks (signals, TLB shootdown, FPU state, epoll):

```
bin\bacon.exe run --rm -v %CD%\testdata\x64:/t alpine sh -c "apk add gcc musl-dev && gcc -O2 -pthread /t/stress.c -o /tmp/s && gcc /t/epoll.c -o /tmp/e && /tmp/s && /tmp/e"
```

`avx.c` checks that the YMM registers survive signals, fork and (with
`BACON_VCPUS=2`) sharing virtual processors; build it like `stress.c`.
`mmapcache.c` checks that mappings follow writes and truncation of a file.
`threads.c` checks more threads than virtual processors. Set `BACON_VCPUS=2` to
force sharing in any program.

`--strace` prints every guest system call; set `BACON_TRACE_FAULTS=1` as well
to log page faults.

## 4. Under load

```
bin\bacon.exe run --rm -p 18083:80 httpd:alpine
curl http://127.0.0.1:18083/
```

and the two-container variant (`httpd:alpine` and `memcached:alpine`
running at the same time), each for a few minutes.

## Points to watch

- **TLB invalidation**: the x64 port invalidates a vCPU's TLB by writing the
  same CR3 value back through `WHvSetVirtualProcessorRegisters`. Confirmed on
  Zen 2: `stress.c` passes, and fails when the CR3 write is removed. If
  multithreaded programs crash randomly after `munmap`/`mprotect` (bad
  pointers, SIGSEGV in libc), this assumption is the first suspect.
- **#UD instruction bytes**: SYSCALL is recognized from the instruction bytes
  in the exception exit context, falling back to reading guest memory.
- **AVX**: the guest has AVX, AVX2 and FMA if the CPU has them and the hypervisor
  can save their state (CR4.OSXSAVE on, XCR0 = 7). AVX-512, AVX10 and AMX are
  hidden from CPUID, as bacon does not save their registers: programs that require
  them (x86-64-v4) fail with SIGILL. Without AVX, CPUID hides everything that
  depends on it, because some programs (llama.cpp) look only at the feature bits
  and not at OSXSAVE. `TestX64CPUIDTellsTheTruth` executes what CPUID offers.
- 32-bit code (`int 0x80`, compat mode) is not supported.
