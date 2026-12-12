# tct

A Docker-compatible container runtime for Windows that runs unmodified Linux programs
**without a Linux kernel**, on ARM64 (linux/arm64 images) and x86-64 (linux/amd64 images).

Each container is a Windows Hypervisor Platform (WHP) partition with no guest kernel. Guest
programs run natively in user mode and every system call, page fault or other exception exits
to the host process, which implements the Linux system call interface in Go (similar in spirit
to gVisor, and to dockless on macOS). See [DESIGN.md](DESIGN.md).

- **ARM64**: guest code runs at EL0; EL1 only holds an exception vector table whose entries
  execute `hvc`.
- **x86-64**: guest code runs at CPL 3 with no ring-0 code at all. EFER.SCE is cleared so
  `syscall` raises `#UD`, and all exception vectors exit to the host. Tested on one AMD Zen 2
  machine so far; see [docs/x64-testing.md](docs/x64-testing.md).

## Requirements

- Windows 11 on ARM64, or Windows 10/11 x64
- Optional feature **Windows Hypervisor Platform**
- Go 1.27+ (windows/arm64 or windows/amd64) to build

## Build

```
go build -o bin/tct.exe ./cmd/tct
```

## Usage

```
tct pull alpine
tct run --rm -it alpine sh
tct run --rm -p 8080:80 -v C:\data:/data nginx:alpine
tct images
tct serve -H tcp://127.0.0.1:2375      # Docker Engine API for the docker CLI
```

Images are stored under `%USERPROFILE%\.tct` (override with `TCT_HOME`).
`tct run --strace ...` traces guest system calls.

## Layout

```
cmd/tct              CLI (run, pull, images, serve, rootfs)
internal/whp         WinHvPlatform.dll bindings (common + arm64/amd64 definitions)
internal/vm          partition, guest RAM, vCPUs, trap decoding (vm_arm64.go / vm_amd64.go)
internal/arm64       ARM64 stage-1 page tables, instruction encoders
internal/amd64       x86-64 4-level page tables
internal/pt          selects the page table implementation for the build
internal/linux       Linux ABI constants (syscall numbers and open flags per arch)
internal/mm          address spaces: VMAs, demand paging, COW, mmap
internal/loader      ELF loader, initial stack
internal/kernel      Linux system calls, processes, signals, files, sockets, procfs
internal/vfs         container file system over image layer tars
internal/image       OCI registry client and image store
internal/container   container assembly (rootfs, mounts, /etc)
internal/api         Docker Engine API server
```

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
