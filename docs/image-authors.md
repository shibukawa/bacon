# Building linux/arm64 images that run well on bacon for macOS

bacon runs linux/arm64 images as they are. This page is for people who build images and want
their programs to run at full speed on every bacon backend, including the one for Macs that
cannot use Hypervisor.framework (such as CI runners on GitHub, which are virtual machines). The
design is in [macos-without-hvf.md](macos-without-hvf.md) (in Japanese).

## The short version

- Build executables as **position-independent executables (PIE)**, or, for static executables
  that cannot be PIE, **link them above 1 TB** (`0x100_0000_0000`).
- Keep `PT_LOAD` segments aligned to **64 KB** (the default for arm64 toolchains).

Executables that do not follow this still run: executables at low addresses (Go, C, C++,
Rust; static, or dynamically linked but not PIE, such as Go programs built with cgo) are
translated (once, then cached) and run somewhat more slowly than native code.

## Why

Without Hypervisor.framework, bacon runs the code of a container directly in a macOS process.
macOS reserves the lowest 4 GB of every arm64 process, and on macOS 27 the range from 64 GB to
448 GB as well; its own libraries take more address space between them. An executable that
must be loaded at a fixed address below 448 GB cannot run directly:

| Executable | Where it is loaded | Runs directly |
|---|---|---|
| Dynamically linked C/C++ (PIE, the default on Debian, Ubuntu, Alpine, Fedora) | where bacon chooses | yes |
| Static C with `-static-pie` | where bacon chooses | yes |
| Static C/C++ with `-static` (not PIE) | `0x400000` | no, translated |
| Rust, `aarch64-unknown-linux-musl` (static, not PIE by default) | `0x400000` | no, translated |
| Dynamically linked C/C++ with `-no-pie` | `0x400000` | no, translated (its libraries run directly) |
| Go, default build (`CGO_ENABLED=0`) | `0x10000` | no, translated |
| Go with cgo (`CGO_ENABLED=1`, the default where gcc is installed, as in the `golang` images) | `0x10000` or `0x400000`, dynamically linked | no, translated (its libraries run directly) |
| Go, `-buildmode=pie` | where bacon chooses | yes, but needs glibc's loader (below) |
| Go or static C linked above 1 TB (below) | `0x100_0000_0000` and up | yes |

Small helpers that `exec` the real program at once (`gosu`, `su-exec`, `tini`, `dumb-init`)
hardly notice either way. In 26 popular images (Docker Hub's `latest` of postgres, mysql,
redis, node, python, nginx, grafana, traefik and others; 17,000 arm64 ELF files), 58
executables are static at a fixed address (Go's, mostly) and 93 are dynamically linked and not
PIE: Debian's own gcc (`cc1`, `cc1plus`, `collect2`, `lto1`, in every image based on
`buildpack-deps`, such as `golang`, `node` and `python`), Debian's `python3.13`, and `mysqld`
and the client tools of `mysql`.

A translated program runs its computations at native speed; memory accesses below 4 GB and
calls through function values cost more. Translated Go programs that allocate a lot run a few
times slower than natively. Translated C programs (Lua and SQLite, measured) run within
10-15% of the same programs built as static PIE, and 1.2 to 2 times slower than with
Hypervisor.framework, most of which is the stub backend itself.

## Go

Static executables (the usual `CGO_ENABLED=0` build) are loaded at `0x10000` on linux/arm64.
They are translated, but to run natively, link them higher:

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

With cgo (`CGO_ENABLED=1`; `net` and `os/user` use it, and so do packages such as
`mattn/go-sqlite3`), the executable is dynamically linked and still at a low address. It is
translated, and libc and the other shared libraries run directly; calls between them cost
little. To run it natively, build it as PIE (`-buildmode=pie`), which with cgo works with
musl and glibc alike.

## C, C++ and Rust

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

Static executables that are not PIE are translated, but hand-written assembly in them must
follow the AAPCS64 in one respect the translation relies on: nothing is passed in `x16` or
`x17` across a call (`bl`, `blr`) or a return, which veneers and PLTs may change anyway.
Compiled code and the assembly in musl and glibc do so.

Dynamically linked executables built with `-no-pie` are translated too; their dynamic loader
and shared libraries run directly. The libraries cannot reach the executable's own memory (its
data and strings, below 4 GB) directly: each instruction of a library that does pays about
20 µs the first time, and little after. Prefer PIE all the same.

Rust's `aarch64-unknown-linux-gnu` target builds PIE (and static PIE). Its
`aarch64-unknown-linux-musl` target links statically and, as of Rust 1.100, not as PIE, so its
executables are at a fixed low address and are translated; to run them natively, link them
high as for C (not checked yet).

## Page size

Programs still see 4 KB pages, as on Linux elsewhere. A Mac maps memory in 16 KB pages,
though, so bacon runs code natively in 16 KB blocks whose 4 KB pages fit together. Blocks
whose pages differ in protection are mapped as well as they can be, and some accesses to them
are emulated, which is slow if the block is used often:

- **Segment alignment.** Keep `PT_LOAD` segments aligned to 64 KB (the arm64 default of GNU ld
  and lld), so that code and data do not share a block. Do not link with
  `-z max-page-size=4096`.
- **`mprotect`** of 16 KB or more, aligned to 16 KB, where you choose the size. Inaccessible
  pages (`PROT_NONE`, such as guard pages and reserved memory) cost nothing; but in a block
  with accessible pages, touching them does not fault as it should.

## Checking an executable

```sh
readelf -lW ./tool | grep -E 'Type:|LOAD|INTERP'
```

- `Type: DYN` is PIE: fine.
- `Type: EXEC` is fine when the first `LOAD` address is `0x10000000000` or higher.
- The last column of the `LOAD` lines (alignment) should be `0x10000` (64 KB), or at least
  `0x4000` (16 KB).
