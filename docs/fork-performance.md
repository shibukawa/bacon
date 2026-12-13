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
| `tct fork` (CLI) | ~170 ms | ~70 ms |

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

## What changed, and what it means for each OS

| change | where | macOS | Windows | Linux |
|---|---|---|---|---|
| clone the writable layer at once | `vfs/clone_*.go` (`cloneDir`) | done (APFS `clonefile` of the directory) | **to do**: copies file by file | **to do**: copies file by file |
| open restored layer files on first use | `vfs/image.go` | done | done (portable) | done (portable) |
| shared-cache page copies out of the gob records | `vm/image.go` | done | done (portable) | done (portable) |
| map RAM from the checkpoint instead of reading it | `vm/hostmem_*.go` (`hostMapFile`) | done (`mmap MAP_PRIVATE`) | **to do**: reads | done in `hostmem_unix.go`; needs the KVM backend |
| cheaper flush when replacing small files | `image/sync_*.go` (`syncFile`) | done (`fsync` instead of `F_FULLFSYNC`) | **to measure** | not needed |

### 1. Copying the writable layer (the largest cost left on Windows and Linux)

The writable layer is a directory of host files (`f<id>`). A fork must give
the copy its own files, as they are while the source is stopped.

Measured on macOS for 973 files (38 MB):

| method | time |
|---|---|
| read and write each file (the old code) | ~95 ms |
| `clonefile` for each file | ~92 ms (not faster: the cost is per file) |
| `clonefile` of the directory | ~10 ms |

`cloneDir(src, dst)` returns `errors.ErrUnsupported` where it cannot clone,
and `Saver.hostData` then copies file by file (now with one reused buffer
instead of a new 1 MB one per file).

- **Windows:** NTFS cannot clone. ReFS (and Dev Drive, which is ReFS) can,
  file by file, with `FSCTL_DUPLICATE_EXTENTS_TO_FILE`; the `CopyFile`
  functions do this by themselves since Windows 11 24H2. A per-file clone
  needs a second hook beside `cloneDir` (e.g. `cloneFile(src, dst string)
  error`, used in `hostData` when `cloneDir` is unsupported). On NTFS the
  copy stays, and file creation plus antivirus scanning likely make it
  slower than on macOS.
- **Linux:** there is no directory clone. `ioctl(FICLONE)` clones a file on
  btrfs, XFS (with reflink) and bcachefs; `copy_file_range` copies inside the
  kernel and reflinks where it can. ext4 and tmpfs copy.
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

- **Linux (KVM backend):** `hostmem_unix.go` already does it. Map the file
  *before* the memory slot covers the chunk (as `commitFile` does), and
  check that KVM is fine with file-backed private memory (it is for
  ordinary `KVM_SET_USER_MEMORY_REGION` slots).
- **Windows:** `hostMapFile` returns `ErrUnsupported`. It needs the guest
  RAM reservation to consist of placeholders: `VirtualAlloc2` with
  `MEM_RESERVE_PLACEHOLDER`, splitting a placeholder per chunk
  (`VirtualFree` with `MEM_PRESERVE_PLACEHOLDER`), a section from
  `CreateFileMapping` with `PAGE_WRITECOPY`, and `MapViewOfFile3` with
  `MEM_REPLACE_PLACEHOLDER` and `PAGE_WRITECOPY`; then `WHvMapGpaRange`.
  Decommitting such a chunk must turn it back into a placeholder
  (`UnmapViewOfFile2` with `MEM_PRESERVE_PLACEHOLDER`). View offsets must be
  multiples of 64 KB, which `vm.SaveAlign` ensures.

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
- **Linux opportunity:** `memfd_create` memory can be mapped `MAP_PRIVATE`.
  Saving into a memfd and passing it to the new shim could save several
  milliseconds there; the format would have to keep RAM in its own object.

### 4. Flushing small files

`image.WriteFile` replaces files (such as `container.json`, written when a
container starts) through a temporary file that it flushes first. On macOS,
`os.File.Sync` is `F_FULLFSYNC`, which also waits for the drive's cache
(~7 ms). `syncFile` uses plain `fsync` there, which is enough for the
rename to be atomic (SQLite does the same by default).

- **Windows:** `FlushFileBuffers` is a full flush too; worth measuring. If
  it is slow, `NtFlushBuffersFileEx` with `FLUSH_FLAGS_FILE_DATA_SYNC_ONLY`
  is the lighter variant.
- **Linux:** `fsync` is fine.

## Next steps (every OS)

- **Snapshot once, fork many times:** keep a checkpoint and restore it for
  each fork, like a test database template. That removes the checkpoint
  side (~23 ms) from every fork.
- **Start shims ahead of time:** a shim process waiting for a restore saves
  its start (~8 ms on macOS; Windows starts processes more slowly).
- **Smaller records:** the gob records of ~4,700 inodes take ~3 ms to write
  and ~3 ms to read.
