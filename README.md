# tct

A Docker-compatible container runtime for Windows on ARM64 that runs unmodified Linux arm64
programs **without a Linux kernel**.

Each container is a Windows Hypervisor Platform (WHP) partition with no guest kernel. Guest
programs run natively at EL0; EL1 only holds an exception vector table whose entries execute
`hvc`. System calls, page faults and other exceptions therefore exit to the host process, which
implements the Linux system call interface in Go (similar in spirit to gVisor, and to dockless
on macOS). See [DESIGN.md](DESIGN.md).

## Requirements

- Windows 11 on ARM64
- Optional feature **Windows Hypervisor Platform**
- Go 1.27+ (windows/arm64) to build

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
internal/whp         WinHvPlatform.dll bindings (ARM64)
internal/vm          partition, guest RAM, EL1 stub, vCPUs
internal/arm64       stage-1 page tables, instruction encoders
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
