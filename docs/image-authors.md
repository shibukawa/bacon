# Building linux/arm64 images that run well on bacon for macOS

bacon runs linux/arm64 images as they are. This page is for people who build images and want
their programs to run at full speed on every bacon backend, including the one planned for Macs
that cannot use Hypervisor.framework (such as CI runners on GitHub, which are virtual machines).
That backend is not written yet; this page says what it will need. The design is in
[macos-without-hvf.md](macos-without-hvf.md) (in Japanese).

## The short version

- Build executables as **position-independent executables (PIE)**, or, for static executables
  that cannot be PIE, **link them above 1 TB** (`0x100_0000_0000`).
- Keep `PT_LOAD` segments aligned to **64 KB** (the default for arm64 toolchains).

Executables that do not follow this will still run: bacon will translate them once and cache
the result, and run the translation a little more slowly than native code.

## Why

Without Hypervisor.framework, bacon runs the code of a container directly in a macOS process.
macOS reserves the lowest 4 GB of every arm64 process, and its own libraries take more address
space between 6 GB and about 13.6 GB. An executable that must be loaded at a fixed address
there cannot run directly:

| Executable | Where it is loaded | Runs directly |
|---|---|---|
| Dynamically linked C/C++ (PIE, the default on Debian, Ubuntu, Alpine, Fedora) | where bacon chooses | yes |
| Static C with `-static-pie` | where bacon chooses | yes |
| Static C with `-static` | `0x400000` | no, translated |
| Go, default build (`CGO_ENABLED=0`) | `0x10000` | no, translated |
| Go, `-buildmode=pie` | where bacon chooses | yes, but needs glibc's loader (below) |
| Go or static C linked above 1 TB (below) | `0x100_0000_0000` and up | yes |

Such executables are translated (once, then cached) and run a little more slowly. Small helpers
that `exec` the real program at once (`gosu`, `su-exec`, `tini`, `dumb-init`) hardly notice.

## Go

Static executables (the usual `CGO_ENABLED=0` build) are loaded at `0x10000` on linux/arm64.
Link them higher instead:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags='-T=0x10000011000' ./cmd/server
```

`-T` is the address of the text section. The first segment starts `0x1000` below it, so this
puts the program at `0x100_0001_0000`. The result is still an ordinary static executable: it
runs on any Linux and in any image, `scratch` and `distroless/static` included. Only set it for
`GOARCH=arm64`; other architectures have other defaults.

`-buildmode=pie` also works, but even with `CGO_ENABLED=0` the result asks for glibc's dynamic
loader (`/lib/ld-linux-aarch64.so.1`). It runs on Debian or Ubuntu based images, and fails with
"Exec format error" on Alpine, `scratch` and `distroless/static`.

Go itself is fine otherwise: it reads the page size at run time and does not use register x18.

## C and C++

Dynamically linked executables are PIE by default on current distributions; nothing to do.

For static executables, prefer static PIE:

```sh
gcc -O2 -static-pie -fPIE -o tool tool.c
```

If a static executable cannot be PIE, link it high:

```sh
gcc -O2 -static -no-pie -Wl,-Ttext-segment=0x10000000000 -o tool tool.c
```

Both were checked with musl (Alpine) on bacon, in Alpine and Debian based images.

## Page size

Programs still see 4 KB pages, as on Linux elsewhere. A Mac maps memory in 16 KB pages,
though, so bacon runs code natively only in 16 KB blocks whose 4 KB pages all have the same
protection. In blocks where they differ (a 4 KB guard page, an `mprotect` of part of a block),
each access is emulated, which is slow if the block is used often. Two things help:

- **Segment alignment.** Keep `PT_LOAD` segments aligned to 64 KB (the arm64 default of GNU ld
  and lld), so that code and data do not share a block. Do not link with
  `-z max-page-size=4096`.
- **Guard pages and `mprotect`** of 16 KB or more, aligned to 16 KB, where you choose the size.

## Checking an executable

```sh
readelf -lW ./tool | grep -E 'Type:|LOAD|INTERP'
```

- `Type: DYN` is PIE: fine.
- `Type: EXEC` is fine when the first `LOAD` address is `0x10000000000` or higher.
- The last column of the `LOAD` lines (alignment) should be `0x10000` (64 KB), or at least
  `0x4000` (16 KB).
