# Fork performance

How long `POST /containers/{id}/fork` takes, where the time goes, and what is
left to do on each OS. The numbers are for a PostgreSQL container
(`postgres:17-alpine`, 100,000 rows); its writable layer has about 1,000
files (the data directory) and it uses 24 MB of guest RAM. They were
measured on an Apple M2 (macOS) through the API with curl, at steady state.
The first fork after the source wrote a lot is slower (about 95 ms on
macOS), because the file system first writes the dirty data out before it
can clone it.

| | before | now (macOS) |
|---|---|---|
| fork via the API | 162–179 ms | 45–47 ms |
| `bacon fork` (CLI) | ~170 ms | ~70 ms |

On Linux (KVM, the backend of PR #28; AMD Ryzen AI, x86-64, ext4 on NVMe)
the same container uses 35 MB of guest RAM and its writable layer has 985
files (64 MB):

| | fork via the API |
|---|---|
| before | 225–260 ms |
| with the changes for every OS | 80–86 ms |
| now (with the Linux changes below) | 66–74 ms |

On Windows (Snapdragon X2 Plus, Windows 11 arm64, NTFS, Windows Defender
real-time protection on), with the same container, one fork at a time:

| | without the Windows changes | now (Windows) |
|---|---|---|
| fork via the API | 640–750 ms | 220–300 ms (median ~265 ms) |

## How a fork works

The source container's shim stops the guest, writes a checkpoint
(`kernel.Checkpoint`) and lets it continue. A new shim process starts
and restores the checkpoint (`container.Restore`, `kernel.Checkpoint.Restore`).
Hypervisors map guest memory for one VM per process, so the copy always runs
in another process.

The checkpoint file is:

| part | contents |
|---|---|
| header | magic, padded to `vm.SaveAlign` (64 KB) |
| RAM | the chunks of guest RAM in use (2 MB each, the last may be smaller), then the pages of the shared page cache the container uses |
| blob | in-memory file contents |
| records | gob: kernel objects, file tree, memory description |
| trailer | lengths and magic |

## Where the time goes now (macOS)

| step | time |
|---|---|
| checkpoint: save 24 MB of RAM (`write`) | ~9 ms |
| checkpoint: clone the writable layer | ~10 ms |
| checkpoint: kernel records and gob | ~4 ms |
| start the new shim process | ~8 ms |
| restore: read the records | ~3 ms |
| restore: new VM | ~1.5 ms |
| restore: map RAM from the checkpoint | ~0.6 ms |
| restore: shared page cache lookups | ~2 ms |
| restore: kernel objects | ~3 ms |
| the rest (API, IPC, container.json) | ~4 ms |

## Where the time goes now (Linux)

| step | time |
|---|---|
| checkpoint: save 35 MB of RAM (`write`, to tmpfs) | 7–12 ms |
| checkpoint: copy the writable layer (985 files, 64 MB, ext4) | ~16 ms |
| checkpoint: the rest of the file tree and kernel objects | ~5 ms |
| checkpoint: gob | ~4–5 ms |
| start the new shim process | ~8 ms |
| restore: read the records (1 MB of gob) | ~7 ms |
| restore: new VM | ~2 ms |
| restore: RAM (13 chunks mapped, 1 read) | ~1.7 ms |
| restore: shared page cache lookups (2,046 pages) | ~2.8 ms |
| restore: kernel objects | ~3.7 ms |

## Where the time goes (Windows)

Before the Windows changes below, a fork took ~670 ms:

| step | time |
|---|---|
| checkpoint: save 24 MB of RAM (`write`) | ~10 ms |
| checkpoint: copy the writable layer (977 files) | 155–185 ms |
| checkpoint: kernel records and gob | ~4 ms |
| restore: **open the checkpoint file** | **420–480 ms** |
| restore: read the records | ~3 ms |
| restore: new VM | 4–8 ms |
| restore: kernel objects (RAM read, not mapped) | 6–8 ms |
| start the new shim process, API, IPC | ~40 ms |

Opening the checkpoint was waiting for Windows Defender, which scans a newly
written file when it is next opened. The same wait shows when the source
reopens the file right after closing it, and it is specific to the file: a
small file written at the same moment opens in 0.06 ms, and reading through
a handle that stayed open does not wait at all. A copy of the same
checkpoint written by a test program reopens in 3–30 ms, so the wait
depends on more than the contents; it was not narrowed down further. The
copy now never opens the file (see 5.), and the layer copy runs in parallel,
which leaves roughly (estimated from the steps above, not measured one by
one): layer copy ~120 ms, the rest of the checkpoint ~15 ms, shim start and
API ~40 ms, restore ~15 ms.

## What changed, and what it means for each OS

| change | where | macOS | Windows | Linux |
|---|---|---|---|---|
| clone the writable layer at once | `vfs/clone_*.go` (`cloneDir`) | done (APFS `clonefile` of the directory) | **to do**: copies file by file, 8 at a time | done: 4 files at a time with `copy_file_range` (reflinks on btrfs/XFS) |
| open restored layer files on first use | `vfs/image.go` | done | done (portable) | done (portable) |
| shared-cache page copies out of the gob records | `vm/image.go` | done | done (portable) | done (portable) |
| map RAM from the checkpoint instead of reading it | `vm/hostmem_*.go` (`hostMapFile`) | done (`mmap MAP_PRIVATE`) | done (placeholders, `MapViewOfFile3` `PAGE_WRITECOPY`) | done (`hostmem_unix.go`; works with the KVM backend) |
| cheaper flush when replacing small files | `image/sync_*.go` (`syncFile`) | done (`fsync` instead of `F_FULLFSYNC`) | done (`NtFlushBuffersFileEx` `FLUSH_FLAGS_NO_SYNC`) | not needed |
| checkpoint in memory, not on disk | `container/ckdir_*.go` (`memCheckpointDir`) | not needed | not looked at | done (`/dev/shm/bacon-UID`) |
| hand the open checkpoint to the copy | `container/ckfile_*.go`, `shim` | not needed (opens it) | done (`DuplicateHandle`) | not needed |

### 1. Copying the writable layer (the largest cost left on Windows and Linux)

The writable layer is a directory of host files (`f<id>`). A fork must give
the copy its own files, as they are while the source is stopped.

Measured on macOS for 973 files (38 MB):

| method | time |
|---|---|
| read and write each file (the old code) | ~95 ms |
| `clonefile` for each file | ~92 ms (not faster: the cost is per file) |
| `clonefile` of the directory | ~10 ms |

`cloneDir(src, dst)` returns `errors.ErrUnsupported` where it cannot clone
(Windows), and `Saver.hostData` then has the file copied by one of 8 goroutines, each
with its own 1 MB buffer; `Saver.Wait` waits for them before the source
continues.

- **Windows:** measured on NTFS for 973 files (29 MB), the source files
  open as in a running container:

  | method | time |
  |---|---|
  | create and close each file, no data | 73–84 ms |
  | read and write each file (one at a time) | 141–156 ms |
  | read and write, 8 files at once (used) | 110–118 ms |
  | `CopyFileW` for each file | 202–214 ms |

  The cost is creating files (~80 µs each, with Defender), and NTFS lets few
  creations in one directory run at once, so more parallelism does not
  help (16 at once: 116–128 ms). Through the API the parallel copy took
  the median fork from ~316 ms to ~266 ms. NTFS cannot clone. ReFS (and
  Dev Drive, which is ReFS) can, file by file, with
  `FSCTL_DUPLICATE_EXTENTS_TO_FILE`; the `CopyFile` functions do this by
  themselves since Windows 11 24H2. That needs a per-file hook beside
  `cloneDir`, used only on ReFS (`GetVolumeInformationByHandleW`), since
  `CopyFileW` is slower than the plain copy on NTFS. Not done: it could not
  be tested without a ReFS volume. A clone would still create the files, so
  on Windows only not copying at all (below) removes most of this cost.
- **Linux (done):** there is no directory clone, so `clone_linux.go` copies
  the files of the directory itself, 4 at a time, each with `io.Copy`, which
  uses `copy_file_range`. That shares the blocks on btrfs, XFS (with
  reflink) and bcachefs (the kernel tries `remap_file_range` first) and
  copies inside the kernel on ext4. It refuses (`ErrUnsupported`, nothing
  copied) a directory that holds anything but regular files. Measured on
  ext4 for 985 files (64 MB, in the page cache):

  | method | time |
  |---|---|
  | read and write each file, one by one | 38–42 ms |
  | `copy_file_range`, one by one | 30–39 ms |
  | `FICLONE` (unsupported on ext4) + `copy_file_range`, one by one | ~31 ms |
  | `copy_file_range`, 2 / 4 / 8 at a time | ~22 / ~15 / ~15 ms |
  | the same, largest files first | no better |

  Most files are small, so the time goes into creating them, which ext4
  does one at a time in a directory; more workers or another order do not
  help. ext4 also writes the copy to the disk (~65 MB per fork here).
- **Every OS, later:** not copying at fork at all. The copy would share the
  source's layer files and copy one when either side first writes it
  (copy-on-write in `vfs`). Both sides need it, since the source keeps
  running; it removes this cost everywhere.

### 2. Mapping guest RAM from the checkpoint

`PhysMem.Load` gets an `io.SectionReader` of the checkpoint file. For each
saved chunk that is still a hole it calls `commitFile`, which maps the file
at the chunk's offset over guest RAM, copy-on-write, and only then maps the
chunk into the VM (`mapFn`). Chunks that were already committed, or where
`hostMapFile` fails, are read as before. Pages the guest never writes stay
file cache; written ones become private memory and are given back with
their chunk as usual. The header padding makes every chunk's offset a
multiple of 64 KB.

Loading 24 MB went from ~6 ms to ~0.6 ms.

- **Linux (KVM backend):** works as it is. The KVM backend has one memory
  slot for all of RAM, and KVM follows the host mappings under it, so
  mapping a file over a chunk needs nothing more (13 of 14 chunks of the
  PostgreSQL container are mapped; the other one the new VM had already
  used). A fork of a fork, whose RAM is partly mapped from the earlier
  checkpoint, works too.
- **Windows:** guest RAM is reserved as one placeholder (`VirtualAlloc2`
  with `MEM_RESERVE_PLACEHOLDER`). When a chunk first gets memory, it is
  split off as a placeholder of its own (`VirtualFree` with
  `MEM_RELEASE | MEM_PRESERVE_PLACEHOLDER`), which is then replaced by
  committed memory (`VirtualAlloc2` with `MEM_REPLACE_PLACEHOLDER`) or by a
  view of the checkpoint (`CreateFileMapping` and `MapViewOfFile3` with
  `PAGE_WRITECOPY`); then `WHvMapGpaRange` maps it. Releasing a chunk turns
  it back into its placeholder (`VirtualFree` or `UnmapViewOfFile2` with
  `MEM_PRESERVE_PLACEHOLDER`, chosen by `VirtualQuery`). Splitting every
  chunk up front would cost ~2 µs a chunk both to reserve and to release
  (2.7 ms for 1 GB, 170 ms for 64 GB), more than mapping saves.
  `TestLoadFileGuestWrite` checks that the guest, through WHP, reads the
  saved contents of a mapped page and that its writes stay in this process
  and do not reach the file. Loading 24 MB went from ~3.1 ms to ~1.0 ms;
  creating a section and a view takes 15–30 µs a chunk, the rest is
  `WHvMapGpaRange`. The checkpoint file can be deleted while it is mapped.

### 3. Saving guest RAM (tried, not adopted)

Saving still uses `write`. Two faster-looking ways were measured on macOS
(32 MB):

| method | write | `close` |
|---|---|---|
| `write` (used) | 7–8 ms | 0.5–3 ms |
| `ftruncate` + `mmap MAP_SHARED` + copy | 4–6 ms | **7–8 ms** |
| POSIX shared memory (`shm_open`) + copy | ~3 ms | 0 ms |

- A shared file mapping is quicker to fill, but macOS then writes the
  dirty pages to disk when the file is closed: slower overall, and 30 MB
  of disk writes per fork.
- macOS refuses to map a POSIX shared memory object `MAP_PRIVATE`
  (`EINVAL`), so the copy would have to copy out of it again, or map it
  shared, which keeps the memory from being given back chunk by chunk.
- **Linux:** measured, memory is *not* faster to write than ext4's page
  cache (24 MB: ~3 ms to ext4, ~4.3 ms to tmpfs, which allocates and clears
  page by page). But mapping the checkpoint makes a disk file expensive
  in another way, see below. A memfd would behave like a tmpfs file and
  would need the descriptor passed from shim to shim, so a tmpfs file is
  used.

### 3a. The checkpoint in memory (Linux)

The copy maps its RAM from the checkpoint and removes the file, but the
mapping keeps the file alive. On ext4 its pages are dirty, and the kernel
writes them out some 30 seconds later all the same: measured with the disk
statistics (`/sys/block/*/stat`), 10 forks wrote 1,030 MB with the
checkpoint on ext4, and 653 MB with it on tmpfs: 38 MB less per fork, the
size of the checkpoint (the rest is the writable layer copy). The fork
time stays the same (66–74 ms either way, within noise).

So on Linux `CheckpointPath` is `/dev/shm/bacon-UID/ID.checkpoint`
(`container/ckdir_linux.go`). /dev/shm is shared by all users, so it is
used only if it is tmpfs and `bacon-UID` is a directory (not a link) of this
user with mode 0700; otherwise the checkpoint stays in the container's
directory as before. The daemon removes the file if the copy never
restored it. While the copy runs, the pages it has not written stay in
tmpfs (as they would stay in the page cache on ext4; only that tmpfs pages
can go to swap, not be dropped).

### 4. Flushing small files

`image.WriteFile` replaces files (such as `container.json`, written when a
container starts) through a temporary file that it flushes first. On macOS,
`os.File.Sync` is `F_FULLFSYNC`, which also waits for the drive's cache
(~7 ms). `syncFile` uses plain `fsync` there, which is enough for the
rename to be atomic (SQLite does the same by default).

- **Windows:** `FlushFileBuffers` (`os.File.Sync`) also waits for the
  drive's cache. Measured for a 2 KB file on NTFS (average of 30):

  | flush | time |
  |---|---|
  | `FlushFileBuffers` | 0.93 ms |
  | `NtFlushBuffersFileEx`, `FLUSH_FLAGS_FILE_DATA_SYNC_ONLY` | 0.57 ms |
  | `NtFlushBuffersFileEx`, `FLUSH_FLAGS_NO_SYNC` (used) | 0.08 ms |

  `FLUSH_FLAGS_NO_SYNC` writes the data to the drive without asking it to
  empty its cache, like `fsync` on macOS; file systems that do not support
  it get `FlushFileBuffers`.
- **Linux:** `fsync` is fine.

### 5. Handing the open checkpoint to the copy (Windows)

So that the copy does not open the checkpoint file (and wait ~450 ms for
Defender, see above), the source creates it with `DELETE` access and
`FILE_SHARE_DELETE`, and keeps a second handle when it closes it
(`container.Checkpoint` returns it). Closing the first is not the last close,
so it starts no scan. The shim sends the handle's value with its reply;
`bacon serve` moves it into its own process (`DuplicateHandle` with
`DUPLICATE_CLOSE_SOURCE`) and, once the copy's shim runs, duplicates it into
that process (`startRequest.Checkpoint`). `container.Restore` reads and maps
the checkpoint through it and deletes the file through it
(`FileDispositionInfoEx`, POSIX semantics), since deleting by name opens the
file too. Where a step fails, the copy opens the file by name as before.

## Next steps (Windows)

- **Not copying the writable layer:** the ~120 ms left for creating ~1,000
  files is now most of a fork. Copy-on-write in `vfs` (below) would remove
  it; a cheaper step would be to put the layer files' contents into the
  checkpoint (one sequential write) and have the copy create its files in
  the background, or on first use, from the checkpoint it keeps open.
- **Start shims ahead of time:** process start, API and IPC take ~40 ms.

## Next steps (every OS)

- **Snapshot once, fork many times:** keep a checkpoint and restore it for
  each fork, like a test database template. That removes the checkpoint
  side (~23 ms) from every fork.
- **Start shims ahead of time:** a shim process waiting for a restore saves
  its start (~8 ms on macOS; Windows starts processes more slowly).
- **Smaller records:** the gob records of ~4,700 inodes take ~3 ms to write
  and ~3 ms to read (~5 ms and ~7 ms on the Linux machine above).
- **Shared page cache lookups in one go:** `PhysMem.Load` looks up each
  saved shared page by itself, and every lookup that the new process's own
  map misses takes the cross-process lock (`flock` on Linux and macOS):
  ~2.8 ms for 2,046 pages on Linux. Taking the lock once for all of them
  would save most of it.
