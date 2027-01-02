# bacon

A Docker-compatible container runtime for Windows that runs unmodified Linux programs
**without a Linux kernel**, on ARM64 (linux/arm64 images) and x86-64 (linux/amd64 images).
Each host runs the images of its own architecture only: there is no emulation of the other one.

Each container is a Windows Hypervisor Platform (WHP) partition with no guest kernel. Guest
programs run natively in user mode and every system call, page fault or other exception exits
to the host process, which implements the Linux system call interface in Go (similar in spirit
to gVisor, and to dockless on macOS). See [DESIGN.md](DESIGN.md).

- **ARM64**: guest code runs at EL0; EL1 only holds an exception vector table whose entries
  execute `hvc`.
- **x86-64**: guest code runs at CPL 3 with no ring-0 code at all. EFER.SCE is cleared so
  `syscall` raises `#UD`, and all exception vectors exit to the host. Tested on one AMD Zen 2
  machine so far; see [docs/x64-testing.md](docs/x64-testing.md). On Linux (KVM) a small
  ring-0 stub reports exceptions and system calls instead; see below.

## Requirements

- Windows 11 on ARM64, or Windows 10/11 x64
- Optional feature **Windows Hypervisor Platform**. On ARM64 without it (such as GitHub's
  windows-11-arm runners), bacon runs guest code natively in processes that it debugs, slower to
  start programs; see [docs/windows-without-whp.md](docs/windows-without-whp.md)
- Go 1.27+ (windows/arm64 or windows/amd64) to build

## Install

The [releases](https://github.com/shibukawa/bacon/releases) have installers. Each installs the
`bacon` command, which takes the commands of docker, with the [docker CLI](#docker-command) that it
runs for compose, build and the like. The name `docker` stays Docker's own: `bacon install docker`
gives it to bacon. On Windows and macOS they also install the [app](#app) that keeps bacon in the
tray: bacon in the Start menu, `/Applications/bacon.app`. On Linux the app is a package of its own,
`bacon-desktop`.

| System | File | Where |
|---|---|---|
| Windows ARM64, x64 | `bacon-VERSION-windows-arm64.msi`, `-x64.msi` | for you (`%LOCALAPPDATA%\Programs\bacon`, no administrator) or for all users (Program Files), as you choose; on `Path` |
| macOS (Apple Silicon) | `bacon-VERSION-macos-arm64.pkg` | `/usr/local/bacon`, as `/usr/local/bin/bacon` |
| Linux x64, ARM64 | `bacon_VERSION_amd64.deb`, `_arm64.deb`, `bacon-VERSION-1.x86_64.rpm`, `.aarch64.rpm` | `/usr/bin/bacon`, `/usr/lib/bacon` |
| Linux, the app | `bacon-desktop_VERSION_amd64.deb`, `_arm64.deb`, `bacon-desktop-VERSION-1.x86_64.rpm`, `.aarch64.rpm` | `/usr/bin/bacon-desktop`, bacon among the applications; needs GTK 4 and WebKitGTK 6.0 |

On macOS (Apple Silicon) and Linux, [Homebrew](https://brew.sh) installs the same, and macOS has
nothing to allow first:

```
brew install shibukawa/tap/bacon-engine
```

The command is `bacon`. Homebrew's own `bacon` is another program, a checker for Rust with a command
of the same name, so the two cannot be installed together. Homebrew does not put the app into
Applications; it says how to.

The installers are not signed yet. Windows SmartScreen warns about the MSI ("More info", then "Run
anyway"); macOS refuses to open the package until you allow it in System Settings > Privacy &
Security ("Open Anyway"). The `bacon` command of the macOS package is signed ad hoc with the
hypervisor entitlement, which it needs.

Without the dialogs: `msiexec /i bacon-….msi /qn MSIINSTALLPERUSER=1 ALLUSERS=2` installs for you,
`ALLUSERS=1` (as administrator) for all users.
Removing bacon (Apps in Windows' settings, `sudo /usr/local/bacon/uninstall`, `sudo apt remove`,
`sudo dnf remove`) stops `bacon serve` with its containers and the app, and removes the name `docker`
and `bacon service` of the user who removes it (on Linux, the user who ran sudo or pkexec; upgrades
leave them). It leaves your images, containers and volumes ([where](#where-bacon-keeps-its-files)),
and what `bacon install events` and `bacon install names` registered: undo those first. `brew uninstall`
removes only the programs: run `bacon serve stop`, `bacon service uninstall` and `bacon uninstall docker`
before it. [packaging](packaging/README.md) tells how the installers are built.

## Build

```
go build -tags bdf_nowebpenc,bdf_nowoff2enc -o bin/bacon.exe ./cmd/bacon
```

The tags leave two encoders of [bdf](https://github.com/shibukawa/bdf) out of bacon, which makes it
2 MB smaller: the documents that the monitor shows are converted for this machine only, so
their fonts and pictures need not be compressed again (WOFF2, WebP). Without the tags bacon
builds and works as well.

### macOS (experimental)

On Apple Silicon (macOS 13+), bacon runs linux/arm64 images on Hypervisor.framework. It must be
signed with the hypervisor entitlement:

```
go build -tags bdf_nowebpenc,bdf_nowoff2enc -o bin/bacon ./cmd/bacon
codesign -f -s - --entitlements tools/darwin/hypervisor.entitlements bin/bacon
```

bacon is Go only: no C compiler is needed, and another OS can build it for macOS
(`GOOS=darwin GOARCH=arm64`; signing is still done on a Mac). What is C comes built from
[bacon-contrib](https://github.com/shibukawa/bacon-contrib), as the installer takes it, and goes
beside bacon's `bin/`:

- `bin/bacon-stub` runs guest code where Hypervisor.framework cannot create VMs (a Mac that is
  itself a virtual machine, such as a GitHub runner). bacon looks for it next to itself or at
  `BACON_STUB`.
- `lib/libbacon-audio.dylib` is the Core Audio part of sound (`--device /dev/snd`); or
  `BACON_AUDIO_LIB`.
- `lib/` and `libexec/` of virglrenderer, its render server and MoltenVK are for Vulkan
  (`--gpus all`); or `BACON_VIRGL_LIB`.

```
go run ./tools/package macos -out /tmp/bacon-macos
go run ./tools/package virglrenderer -out /tmp/bacon-virgl
cp /tmp/bacon-macos/bin/bacon-stub bin/
cp -R /tmp/bacon-macos/lib /tmp/bacon-virgl/lib /tmp/bacon-virgl/libexec .
# The tests take the stub and the library from these:
BACON_STUB=/tmp/bacon-macos/bin/bacon-stub BACON_AUDIO_LIB=/tmp/bacon-macos/lib/libbacon-audio.dylib \
  go test -tags bdf_nowebpenc,bdf_nowoff2enc -exec "$PWD/tools/darwin/hvexec" ./...   # signs each test binary
```

Without them containers hear silence and what they play is discarded, `--gpus` has no Vulkan, and
a Mac that cannot create VMs cannot run containers. When bacon itself asks for the microphone
(`bacon service`), macOS shows why from an Info.plist in the program; the installer puts it in
before signing: `go run ./tools/package infoplist -plist packaging/macos/bacon.plist bin/bacon`.

In the stub, starting programs is slower (postgres:17-alpine takes 3.7 seconds rather than 1.4) and
running them about as fast; `BACON_BACKEND=stub` forces it. See
[docs/macos-without-hvf.md](docs/macos-without-hvf.md), and [docs/image-authors.md](docs/image-authors.md)
for building images that run at full speed there.

As on Linux, the process that runs a container, and that of each build step, confines itself before
guest code runs, here with a Seatbelt sandbox: it can read only the image layers, the system's own
files and what it binds, write only its own files and its read-write binds, and start only
`bacon-stub` and virglrenderer's render server (`bacon-stub` itself gets next to nothing). Mach
services, IOKit and the network stay open, as Hypervisor.framework, Core Audio and Metal need them.
As on Linux, `BACON_LOCKDOWN=require` makes a start fail that cannot be confined, and
`BACON_LOCKDOWN=off` turns it off.

`bacon run`, `bacon build`, `bacon serve` (with the Docker CLI), `bacon fork`, the shared page cache and
bind mounts following host changes work, and container processes show up in `ps` and Activity
Monitor as `IMAGE@container`. Sound plays and records through Core Audio; macOS asks once whether
the terminal may use the microphone, and, for recording what the host plays (macOS 14.2 or later),
whether it may record system audio (see [docs/audio.md](docs/audio.md#macos)). `bacon run --gpus all` gives Vulkan programs the GPU through
Mesa's Venus driver, virglrenderer and MoltenVK (experimental; the installer and Homebrew bring virglrenderer and MoltenVK, see
[docs/gpu.md](docs/gpu.md#macos-vulkan) for a bacon built from source). H.264 and HEVC encode and
decode on VideoToolbox (see [docs/video.md](docs/video.md)). Not yet on macOS: writing events to the
system log.

### Linux (experimental)

On x86-64 Linux, bacon runs linux/amd64 images on KVM, as an ordinary user: it only needs to open
`/dev/kvm`. On most distributions that takes membership of the `kvm` group
(`sudo usermod -aG kvm $USER`, then log in again).

```
go build -tags bdf_nowebpenc,bdf_nowoff2enc -o bin/bacon ./cmd/bacon
```

KVM delivers guest exceptions to the guest instead of to the host process, so each container's
address spaces share a ring-0 stub in their top 512 GB, out of reach of user mode: an IDT whose
entries and the `syscall` entry report to the host with an `out` instruction (see
[DESIGN.md](DESIGN.md)). `bacon run`, `bacon build`, `bacon serve` with the Docker API, `bacon fork`, the
shared page cache and bind mounts following host changes (inotify) work. Container processes show
up in `ps` and `top` as `IMAGE@container`. The Engine API refuses connections from containers by
finding the process behind each connection in `/proc`.

The shared page cache is a memfd. The kernel frees it when the last bacon process that uses it ends.

Without KVM (no `/dev/kvm`, or no permission to open it: cloud VMs without nested
virtualization, WSL2 on arm64 Windows, CI containers), bacon runs guest code in small processes
instead, whose memory is guest RAM (a memfd) mapped as the guest's page tables say. A seccomp
filter turns every system call of the guest into a signal, whose handler in that process hands it
to bacon through shared memory (systrap, as in gVisor). It needs no privileges and no ptrace.
System calls cost about a quarter of what they cost with KVM on the machine above (which pays for
every exit from a VM), and fork-heavy work is somewhat slower. Where seccomp cannot be used, bacon traces the processes with ptrace (`PTRACE_SYSEMU`)
instead, which is slower. `BACON_BACKEND=systrap`, `ptrace` or `kvm` forces one.
See [docs/linux-without-kvm.md](docs/linux-without-kvm.md).

The process that runs a container, and that of each build step, confines itself before guest code
runs: Landlock lets it reach only the image layers, its own files and what it binds (a build step
hands its new layers to bacon, which checks them before they go into the store), and a seccomp
filter takes away system calls that it never makes (namespaces, mounts, tracing other processes,
BPF, kernel modules). A kernel without Landlock gets a warning;
`BACON_LOCKDOWN=require` makes such a start fail and `BACON_LOCKDOWN=off` turns the confinement off.
On Windows `bacon serve` starts the process with a restricted token: it can read only the image layers
and what every user of the machine may read (Windows, Program Files), and write only its own files;
`bacon serve` opens the files of its binds for it. `BACON_LOCKDOWN` works the same there. On macOS a Seatbelt sandbox confines it (see
[macOS](#macos-experimental)).

On arm64 hosts, bacon runs linux/arm64 images on KVM too. KVM answers a guest's `hvc` itself, so
the EL1 stub reports to bacon with a store to a page that has no memory behind it (an MMIO exit).
This was only tried in QEMU with emulated EL2 (TCG), not on arm64 hardware with KVM. Without KVM
(WSL2 on Windows on ARM, for one), guest code runs in traced processes, for which the kernel must
have 4 KB pages; `BACON_BACKEND=kvm`, `ptrace` or `interp` forces one.

`--gpus all` gives Vulkan programs the GPU (see [docs/gpu.md](docs/gpu.md#linux-vulkan) for what to
install); it is new and was only tried with a software renderer.
Each exit from the guest costs what the host's CPU and mitigations make it cost: a system call took
7 µs on a Zen 5 laptop whose kernel puts an IBPB on every VM exit (VMScape, SRSO).

`bacon install events` (undo with `bacon uninstall events`; no root needed) has containers started
from then on report to the systemd journal what they report to Windows' event log: each program
they start, how it ended, and refused connections to the Engine API. Arguments are left out because they may contain passwords. `journalctl --user -t bacon` shows
them (`journalctl -t bacon` where the journal is not kept on disk), `-o verbose` with fields such as
`CONTAINER_NAME`, `IMAGE_NAME`, `BACON_EXE`, `BACON_EXIT_CODE` and `BACON_SIGNAL`, and
`journalctl --user CONTAINER_NAME=web` those of one container. The setting is the file `events` in
`BACON_HOME`. journald drops entries when a service writes too many (`RateLimitIntervalSec` and
`RateLimitBurst` in journald.conf).

## Usage

```
bacon run --rm -it alpine sh
bacon run -d --name web -p 8080:80 -v C:\data:/data nginx:alpine
bacon ps
bacon logs -f web
bacon exec -it web sh
bacon build -t myapp .
bacon compose up
bacon fork --name copy -p 0:5432 pg      # copy a running container
bacon ui                                 # the monitor, in the browser
```

bacon takes the commands of docker. Containers run in `bacon serve`, which bacon starts in the
background when none runs (its output goes to `serve.log` in `BACON_HOME`) and which ends when no
container has run and no client has been connected for a minute. `bacon serve` runs it in the
foreground instead, `bacon serve stop` ends it with its containers, and `bacon service install`
starts it at login and keeps it (a launch agent on macOS, a `systemd --user` unit on Linux, the Run
key on Windows; `bacon service uninstall` takes that back). It is started again when it crashes, but
not after `bacon serve stop`. A `bacon serve` of another version is
replaced when it has no running containers.

`run`, `exec`, `ps`, `logs`, `start`, `stop`, `restart`, `kill`, `rm`, `pull` and `images` bacon
runs itself, with docker's flags. Other commands (`compose`, `build`, `network`, `volume`,
`inspect`, `cp`, `login`, …) and flags that bacon does not know go to its
[docker CLI](#docker-command), against the same `bacon serve`. `bacon --help` lists what bacon adds.
`init`, which comes only with Docker Desktop, bacon has as well: `bacon init` asks a few questions
about the project in the current directory (Go, Python, Node, Rust, Java, PHP, ASP.NET or other,
told from its files) and writes a `Dockerfile`, `compose.yaml`, `.dockerignore` and
`README.Docker.md`, which it replaces only when you say yes.

`bacon run --strace ...` traces guest system calls to the container's standard error.

The Engine API listens on a socket that only you can use: `docker.sock` (see
[Where bacon keeps its files](#where-bacon-keeps-its-files)), or on Windows a named pipe
`\\.\pipe\bacon-…` (`serve.json` says which), for example for
`DOCKER_HOST=unix://$HOME/.local/share/bacon/docker.sock` on Linux. `bacon serve -H tcp://127.0.0.1:2375` listens on
TCP instead, which has no authentication: whoever can connect to it can mount any of your files
into a container. Keep that on a loopback address. Connections from containers on the same machine
are refused (see below for those that need Docker), but containers can reach other services on the host's loopback address through
`host.docker.internal`. Requests from web pages are refused too, as are those that use another host
name than `localhost`, the computer's name or the one given with `-H`; IP addresses always work.

Containers can use Docker in both usual ways, also with the Dev Container features
`docker-outside-of-docker` and `docker-in-docker`. `-v /var/run/docker.sock:/var/run/docker.sock` gives
a container the Engine API, on every platform, and with it access to all your files: do that only
for images that you trust. In a `--privileged` container such as `docker:dind`, bacon answers in place of
`dockerd`. That daemon has its own images, containers, volumes and networks, and can mount only what
is in a bind mount or volume of the container that runs it.

Each container runs in a process named after its image, so Task Manager and other Windows tools
show for example `nginx@container.exe`; the command line has the container's name and ID. Dev
containers are marked, as in `devcontainer--base@container.exe`.
`Get-Process *@container` lists them. Ending such a process stops the container like
a crash: files created, deleted or renamed since it last stopped are lost. The names are hard links to `bacon.exe` in `%LOCALAPPDATA%\bacon\bin`.

The Linux processes inside are not Windows processes; `docker top` lists them and `docker stats`
shows the CPU, memory and network use. Inside the container `ps`, `top`, `free`, `netstat` and `ss`
work.

To also have a history in Windows' event log, register it once in a terminal opened as
administrator:

```
bacon install events          # undo with: bacon uninstall events
```

Containers then report each program they start, how it ended, and refused connections to the
Engine API, in Event Viewer under Applications and Services Logs > bacon > Operational or with
`Get-WinEvent -LogName bacon/Operational`. Arguments are left out because they may contain
passwords. The log keeps the latest 64 MB. Processes of a container whose Windows process is
ended by force get no exit event.

On macOS the same events go to the unified log without setup (subsystem
`io.github.shibukawa.bacon`; Console, or `log stream --info --predicate
'subsystem == "io.github.shibukawa.bacon"'`). `sudo bacon install events` has macOS keep the
process events on disk as well, for `log show --info`.

Host hardware is available to containers that ask for it:

```
bacon run --device /dev/snd ...          # sound: PulseAudio and ALSA, see docs/audio.md
bacon run --device /dev/video10 ...      # H.264/HEVC codecs of any GPU, see docs/video.md
bacon run --gpus all ...                 # CUDA (Windows) or Vulkan, see docs/gpu.md
```

Containers share the memory of unmodified image file pages (executables, libraries) through
a page cache in a shared memory section that every container's VM maps read-only. It holds
up to 1 GiB by default, 4 GiB on macOS (`BACON_PAGECACHE_MB`, 0 disables it) and lasts while some bacon process
has it open; `bacon serve` keeps it open. On macOS it is a file in the temporary directory
instead, whose pages the system can take back when memory runs low and read again later.

The memory of a container's process grows with what the programs in it use. Memory that they
free goes back to Windows after about 3 to 10 seconds, so that a program that needs it again soon
is not slowed down. It is returned in pieces of 2 MB that are entirely free, so somewhat more
than the container uses stays with the process.

### Where bacon keeps its files

bacon uses the directories that each system has for programs, not one of its own in your home directory:

| | Images, containers, volumes, settings | Pulled layers | `docker.sock` |
|---|---|---|---|
| macOS | `~/Library/Application Support/bacon` | `~/Library/Caches/bacon` | `~/Library/Caches/bacon` |
| Linux | `$XDG_DATA_HOME/bacon` (`~/.local/share/bacon`) | `$XDG_CACHE_HOME/bacon` (`~/.cache/bacon`) | with the images |
| Windows | `%LOCALAPPDATA%\bacon` | with the images | a named pipe |

Pulled layers can be pulled again, so they are in the cache, which backups leave out and which may be
cleared: `bacon pull` gets them back. Layers that an image made here uses (`bacon build`, `commit`,
`load`) are kept with the images. On Windows, `%LOCALAPPDATA%` is not copied over the network as Roaming is.

`BACON_HOME` puts all of it in one directory. A store that older versions made in `~/.bacon` is used
as it is: to use the new places, stop `bacon serve` and move its contents to the first column.

### Container options

Each container has a VM of its own with half of the host's memory (at most 8 GiB), or what `--memory` (`mem_limit`) gives (at
least 256 MB); it takes from the host only what its programs use. `docker stats` shows that size as
the limit; `docker inspect` shows `Memory` as it was given (0 without `-m`, as in Docker), and
`docker info` the memory of the host, which the VMs of all containers share. `--cpus` and
`--cpu-quota` limit how many processors it keeps busy, as the CFS bandwidth control does: once its
threads used the quota of a 100 ms period, none runs until the next one. `--cpuset-cpus` limits
it to as many processors and is a cpuset as well: `sched_getaffinity` (and so `nproc`) reports
those CPUs, `sched_setaffinity` to others fails with `EINVAL`, and the container has no more
virtual processors than that (the host's processors themselves are not chosen). `--pids-limit`
limits its processes and threads: beyond it `fork` fails with `EAGAIN`. `docker update` changes
them, the memory from the next start. As with Docker, the container's processes are in a
cgroup v2 at `/sys/fs/cgroup` (read-only without `--privileged`), whose `memory.max`, `cpu.max`,
`cpuset.cpus` and `pids.max` show the limits, so the JVM, Go, .NET and Node size themselves by
them, and `cpu.stat` counts the periods and the throttling.

These work as in Docker as well: `--init`, `--read-only`, `--tmpfs`, `--ulimit`, `--group-add`,
`--dns`, `--dns-search`, `--dns-option`, `--network none` (only the loopback device, and no published
ports), `-P`, `--volumes-from` and `docker exec --privileged`. The `size` of `--tmpfs` and
`--shm-size` (64 MiB without it, as in Docker) limit those file systems: beyond them writes fail
with `ENOSPC`, and `df` shows their size and use. `--sysctl` is shown to programs, but changes
nothing else. Settings that bacon cannot follow, such as `--cpu-shares`,
`--memory-swap`, limits of disk I/O, `--pid host`, `--ipc host` or other log drivers, give a
warning when the container is created. They stay in `docker inspect`.

With `--network host`, every port that the container listens on is published as the same port of
the host (on `127.0.0.1`, or on all addresses with "Ports on all addresses" of the
[monitor](#monitor)), and connections to its loopback addresses that no program of the container
takes go to the host's. As in Docker, `-p` and `-P` are discarded with a warning there, as with
`--network none`.

`ping` (raw ICMP sockets and Linux's ping sockets, IPv4 and IPv6) and `traceroute`, `tracepath` and
`ping -t` work: each echo request is sent again from the host, and what comes back, the reply or a
router's time exceeded, goes to the container's socket as Linux would give it (with `IP_RECVERR`,
in the error queue). A traceroute's UDP datagrams are followed by echo requests of the same TTL.
macOS needs no privilege for that; Linux needs the user's group in `net.ipv4.ping_group_range`, and
Windows does it for IPv4 only. The container itself, its loopback and the gateway answer pings in
the container. `ip` (link, addr, route, rule, neigh), `ss` and `/proc/net` show the container's
network; other ICMP messages, and tools that capture packets, see nothing.

The DNS server of a container (`127.0.0.11`) forwards names that it does not know to `--dns`, or else
to the DNS servers of the host, as programs on the host would ask: for a domain that has servers of
its own (a VPN, Tailscale's MagicDNS, `/etc/resolver/*` on macOS, the NRPT on Windows) to those,
otherwise to the general ones; on Linux these are the servers of `/etc/resolv.conf`, such as
systemd-resolved's `127.0.0.53`. It reads them again every 2 seconds, and forwards to 8.8.8.8 and
1.1.1.1 only if the host has none. Without `--dns-search`, the search domains are the host's. As in
Docker, on the default network the `--dns` servers are in `/etc/resolv.conf` themselves unless the
container has links, and that of a container without a network lists the host's servers that it
can reach itself (not those on the host's loopback).

A new volume gets the files that the image has at its mount point, with their owners and modes,
unless it is mounted with `nocopy`, so `- /app/node_modules` in a compose file keeps what the image
installed, also below a bind mount of `/app`. `VOLUME` of an image and `-v /path` make anonymous volumes, which `docker rm -v` and `--rm`
delete.

`docker pause`, `commit`, `diff`, `export`, `import` and `search` work (see
[Several containers](#several-containers)). `docker diff` of a running container compares all its
files with the image and may take a moment.

### Several containers

`bacon serve` runs each container in a process of its own, so any number can run together, for
example with `docker compose up`. As in Docker, containers on the same network reach all TCP and
UDP ports of each other, published or not, by container name, service name, alias or `links`
name; a DNS server at `127.0.0.11` in each container resolves them. On the default network there
are only the names given with `--link`, without the environment variables that Docker adds. The
host is `host.docker.internal`, or `host-gateway` in `extra_hosts`.

A network can have an IPv4 subnet (`ipam`, `docker network create --subnet`), on which containers
can have fixed addresses (`ipv4_address`, `docker run --ip`). On all other networks together a
container has one address. IPv6 subnets and `internal` of networks are ignored.

A container can share the network of another that runs (`network_mode: service:...`, `--network
container:...`): they have the same addresses, host name, loopback interface and ports, and what one
listens on is reached through the published ports of the other. Different from Docker, files like
`/proc/net/tcp` list only a container's own sockets, abstract Unix sockets are not shared, and a container
that stays when the other one is restarted is connected with it again.

Published ports (`-p`, `ports:`) can be TCP or UDP, also with the same number
(`-p 5353:5353/tcp -p 5353:5353/udp`). As with TCP, the container sees datagrams to a published
UDP port come from the host (`host.docker.internal`), and its answers go back to the sender. Ports
are published on `127.0.0.1` unless an address is given. Each container port has one host port.

Restart policies (`--restart`, `restart:`) work as in Docker: `always`, `unless-stopped` and
`on-failure[:N]` restart a container that ends, after a delay that starts at 100 ms and doubles up
to a minute, and starts over after a run of 10 seconds. `docker stop` and `docker kill` (with
`SIGKILL` or the stop signal) keep it from restarting until it is started again. When `bacon serve`
starts, it starts the containers with `always`, those with `unless-stopped` that were not stopped
that way, and those with `on-failure` that failed. A `bacon serve` that bacon started in the
background does not end while such a container waits to restart; use `bacon service install` to
have them back after logging in.

Containers stay until `docker rm`, also when `bacon serve` ends: the next one lists them as
stopped, and `docker start` continues with their files. Containers that were running are killed
when it ends. Their output (`docker logs`) is not kept, nor are containers with `--rm` and the
files of those with an in-memory writable layer (`-l bacon.memfs`, `--tmpfs /`). If Windows ends
or the container's process crashes while the container runs, files it created since it was last
stopped are lost.

`docker logs` and `docker events` take `--since` and `--until`, logs also `-t`, and events
`--filter`. `docker ps --filter` takes `id`, `name`, `label`, `status`, `exited`, `health`,
`ancestor` (an image by name, ID or digest, and images built from it), `before`, `since`,
`volume`, `network`, `publish`, `expose`, `is-task` and `isolation`; others are an error, as in
Docker. A container's latest 32 MB of output and the latest 1000 events are kept in memory.

`docker cp` works with running and stopped containers, and with ones that were never started.

`docker pause` stops all threads of a container where they are, as the cgroup freezer does; the
container stays running for `docker ps` and `docker inspect`, and `docker stats` and `docker top`
keep working. As in Docker, `docker exec` (and `docker cp` into it) is refused until
`docker unpause`, other signals wait until then, and `docker stop`, `docker kill` (with `SIGKILL`
or the stop signal) and `docker rm -f` resume it so that it ends.

`docker diff`, `docker commit` (with `--change`, `--author` and `--message`; it pauses the
container meanwhile unless `--pause=false`) and `docker export` work, also with stopped
containers. As with the bind mounts of Docker, `/etc/hosts`, `/etc/hostname` and
`/etc/resolv.conf` are not part of them. `docker import` takes a tar (also compressed) from a
file, standard input or an `http(s)` URL, with `--change`, `--message` and `--platform`; a path on
the machine of `bacon serve` is refused.

`docker update` changes the restart policy, the CPU limits (`--cpus`, `--cpu-quota`,
`--cpu-period`, `--cpuset-cpus`) and `--pids-limit` of a running container at once (see
[Container options](#container-options)). `--memory` is the RAM of the container's machine, which
cannot change while it runs: it is kept and takes effect at the next start, as a warning says. Other values (`--cpu-shares`, …) are
kept and shown by `docker inspect`. What bacon does not keep, like limits of single block
devices, is named in a warning; as in Docker, ulimits cannot be updated.

`docker search` asks Docker Hub, or the registry
that the term starts with, with `--limit` and `--filter` (`stars`, `is-official`,
`is-automated`).

`docker login` checks the login at the registry through `bacon serve`, as Docker does, and the
docker CLI keeps it; `docker pull` and `docker push` then send it along. `bacon serve` keeps no
logins itself.

Other settings for registries are in `settings.json` in `BACON_HOME`, as in Docker's `daemon.json`;
`bacon serve` reads them when it starts and, as dockerd does, again on `SIGHUP` (`kill -HUP`), with
the certificates below. If they are not valid then, the settings stay as they were and the log says
why; `docker events` shows a `daemon reload`. Windows has no `SIGHUP`: there, restart `bacon serve`.

```json
{"InsecureRegistries": ["registry.lan:5000", "192.168.0.0/16"], "RegistryMirrors": ["https://mirror.example.com"]}
```

The certificates of insecure registries are not checked, and they may speak HTTP. Mirrors are asked
first for images of Docker Hub. For a registry with a certificate of your own authority, put that as
`ca.crt` into `certs.d/HOST:PORT` in `BACON_HOME` (on Windows `HOST_PORT`), `~/.docker` or, except on
Windows, `/etc/docker`; `client.cert` and `client.key` there are shown to the registry.

`docker system df` (with `-v`) shows the space of images, containers, volumes and the build cache,
and `docker system prune` (with `-a` and `--volumes`) and `docker network prune` and
`docker volume prune` free it. As in Docker, `docker volume prune` removes only anonymous volumes,
which a container got for a mount without a name, unless `-a` is given; anonymous volumes made by
bacon before it had this have no mark and need `-a`. Layers of less than an hour are kept. The filters
of the `prune` commands (`until`, `label`, `label!`; for `docker builder prune` `until`, `id`,
`type`, `description`, `inuse`, `shared` and `private`) and of `ps`, `images`, `volume ls` and
`network ls` work as in Docker; one that bacon does not know is an error.

Secrets (`file`, `environment`) and configs (`content`) of a compose file work. A `file` secret is a
bind mount, so it has mode 777 in the container, which programs that check permissions, such as
`ssh` with a private key, refuse. For a secret that only one user may read, use `environment` and
set `mode`, `uid` and `gid` where the service uses it. Swarm (`docker secret`, `docker service`) is
not supported.

### Monitor

`bacon serve` has a built-in web page that shows the containers, their logs, process trees,
settings and graphs of CPU, memory, file I/O and network use over the last hour, and the images,
volumes and networks. No container with access to the Docker API is needed for it. Open it with:

```
bacon ui
```

`bacon ui` starts `bacon serve` if it does not run, which then stays while the page is open. The
page listens on `127.0.0.1:2370`; `bacon serve --ui HOST:PORT` changes that (only addresses of this
machine are allowed) and `--ui off` turns it off. On this machine it needs no token, like the
Docker API: containers cannot connect to it, and pages of other sites cannot use it. The page can start, stop, restart and remove containers, pull and remove images,
and remove volumes and networks; it asks before it removes something. It cannot create containers
or run programs in them: that takes the docker CLI. Images that need a login also come with
`docker pull`. Values of environment variables are hidden until you show them, but logs and
command lines appear as they are. Containers never wait for the page: if it cannot keep up
with the output, it says where some is missing. Measurements are kept in memory only.

A docker compose project has buttons for all its containers: start, stop and restart them in the
order of `depends_on` (those that others depend on start first and stop last), and remove the
project like `docker compose down`, with its networks and, if you say so, its volumes
(`down -v`). A removed project comes back with `docker compose up`.

The Settings page also has settings of `bacon serve`, kept in `settings.json` in `BACON_HOME` for
the next one:

| Setting | What it does | Takes effect |
|---|---|---|
| Ports on all addresses | Published ports without an address (`-p 8080:80`) listen on all addresses of the machine, as with Docker, so that a phone or another machine on the network reaches them. `docker ps` shows them as `0.0.0.0`; the monitor shows the addresses that others use: of the local network and, if the machine is on [Tailscale](https://tailscale.com), its Tailscale address. Off (the default): only `127.0.0.1` | For containers that start from then on |
| Send traces also to | Like `bacon serve -otlp`, which comes first if it is given | For containers that start from then on |
| Shared page cache | Its size in MB, 0 for none; `BACON_PAGECACHE_MB` comes first | When `bacon serve` starts again |

### App

On Windows and macOS, the installers also have an app, bacon (a burger full of bacon); on Linux it
is the package `bacon-desktop`. It stays in the tray (the menu bar of macOS) as Docker Desktop does.
It starts `bacon serve`, which then stays while the app runs, and shows the [monitor](#monitor) in a
window; closing the window leaves it in the tray. "Quit bacon" in its menu stops `bacon serve` with
its containers. "Open at Login" starts it when you log in. GNOME shows no tray without an extension
(AppIndicator, which Ubuntu has): there, start bacon again to get the window back. Without the app,
everything works as well: it is only a window on what `bacon ui` shows.

#### Names for containers (experimental)

A running container with a published TCP port can be opened by name: `http://NAME.bacon.local/`.
Containers of docker compose also answer at `http://SERVICE.PROJECT.bacon.local/` and, if nothing
else is called so, at `http://SERVICE.bacon.local/`. `http://bacon.local/` lists the names. Requests go
to the published port that web servers usually take (80, 8080, 3000, …), or the lowest; the label
`bacon.port=9000` on a container names the container port to use.

Turn it on in the monitor under Settings. Windows then asks for an administrator once, to add a rule
to its name resolution (NRPT) that sends names ending in `.bacon.local` to `bacon serve`, which answers
them on `127.0.0.2` (port 53 for the names, port 80 for HTTP), so that it does not get in the way of
other programs on `127.0.0.1`. Turning it off removes the rule. In a terminal opened as
administrator, `bacon install names` and `bacon uninstall names` do the same. The choice is kept in
`settings.json` in `BACON_HOME`.

On macOS, turning it on asks for an administrator's password once, to put the file
`/etc/resolver/bacon.local` that sends these names to `bacon serve` on `127.0.0.1:15353`; turning it off
removes the file (`sudo bacon install names` and `sudo bacon uninstall names` do the same). macOS lets
programs that are not administrators listen on ports 80 and 443 only on all addresses, so bacon does that
and turns away connections from other machines; other programs that use these ports, like kiri, cannot
run at the same time. If a port is taken, the settings page names the program and its process ID.
`http://bacon.local/` itself does not open on macOS, which asks only mDNS for such names; the names of
containers do. Programs built with Go's own resolver (`netgo`) and `dig` do not read `/etc/resolver`.

On Linux, turning it on asks for an administrator's password once (`pkexec`), to put the file
`/etc/systemd/dns-delegate.d/bacon.dns-delegate` that has systemd-resolved send these names to `bacon serve`
on `127.0.0.1:15353`; `sudo bacon install names` and `sudo bacon uninstall names` do the same. This takes
systemd 258 or newer and a system whose programs ask systemd-resolved; bacon says so where it does not work.
Linux lets only administrators listen on ports below 1024, so the addresses there are
`http://NAME.bacon.local:18080/` and `https://NAME.bacon.local:18443/`, unless you allow the usual ports to all
programs (`sudo sysctl net.ipv4.ip_unprivileged_port_start=80`). As on macOS, `http://bacon.local/` itself does
not open where nss-mdns is installed.

"HTTPS for the names" in the same place adds `https://NAME.bacon.local/` (port 443 on `127.0.0.2`).
bacon makes a certificate authority of its own, in `names` in `BACON_HOME`, and signs a certificate for
each name when it is first asked for. The authority can only sign names below `.bacon.local`, so its
key, which any of your programs can read, is of no use against other sites. Windows asks whether to
trust the authority, for your account only, and asks again when you turn HTTPS off, which also
deletes the authority. On macOS the authority goes into your login keychain, trusted for SSL by you
alone, and macOS asks for your password or Touch ID both times. On Linux it goes into the certificates of
the system, for which an administrator is asked, and, if `certutil` is installed, into those of Chrome and
Firefox, which have their own. Programs that do not use the certificates of Windows need the authority as
a file, `names\bacon-ca.crt`: Node.js takes it in `NODE_EXTRA_CA_CERTS`. `curl.exe` of Windows
checks whether certificates were revoked, so on Windows the certificates name a list of revoked
ones, `http://bacon.local/ca.crl`, which bacon serves and keeps empty.

On Linux, only the lookup was tried (systemd 259, with a systemd-resolved of its own), not the settings
page, HTTPS or a browser. On macOS 27 (Apple Silicon), turning both on and off from the settings page was tried, with
`curl`, Go and Node.js (the authority as a file) over HTTP and HTTPS. On Windows 11
(ARM64), the same was tried from the settings page, with `curl.exe`, Go, PowerShell, Chrome and
Edge over HTTP and HTTPS, next to kiri.

#### docker command

For the commands of docker that bacon leaves to others, it runs `bacon-docker`: Docker's CLI with
`compose` and `buildx`, built for bacon by
[bacon-contrib](https://github.com/shibukawa/bacon-contrib/tree/main/docker), against the
`bacon serve` it started. Nobody needs to run it directly, and it is not on `PATH`. The commands for
swarm, the kubernetes driver of buildx and build policies are left out; `login` and all else are
there. The [installers](#install) put it beside bacon (`docker-cli`). With a `bacon` that you built
yourself, get it with:

```
bacon install docker-cli      # undo with: bacon uninstall docker-cli
```

This downloads the package for this machine (about 35 MB) into `docker-cli` in `BACON_HOME`, and
installs it only if it has the SHA-256 that this version of bacon knows (the installers take the
same one).

Whether bacon is also called `docker`, in place of Docker's own command if that is on the machine,
is your choice: `bacon install docker` (or "docker as a name for bacon" in the settings of the
monitor) makes that name, and `bacon uninstall docker` removes it. Started as `docker`, bacon has
only the commands of docker. The name is a symbolic link `~/.local/bin/docker` on Linux and macOS
(bacon does not change `PATH`), and on Windows a small `docker.exe` in `%LOCALAPPDATA%\bacon\alias`,
which goes to the front of your `Path` (the one of the user, in the registry; no administrator is
needed) and runs bacon as docker. The settings say if terminals would not find it, or would find
another `docker` first.

To look at it from another machine, `bacon serve --ui-remote HOST:PORT` (for example
`--ui-remote 100.64.1.2:2371` for an address of Tailscale, or `0.0.0.0:2371`) also serves the page
there, with a token of its own; `bacon ui --remote` prints its addresses with that token. This page has
the map, traces, logs, processes, graphs, health, and the HTTP requests and files that were kept,
but not the values of environment variables, and it cannot change containers, images, volumes,
networks or settings. It is plain HTTP and must be opened
with an IP address, so use it on networks that you trust, such as a VPN.

**Traces.** Programs that use [OpenTelemetry](https://opentelemetry.io/) appear under Traces: each
request with the services it went through and the time spent in each. No collector is needed. bacon
receives what they send to the default address of the SDKs, `localhost:4318` (HTTP) or
`localhost:4317` (gRPC) inside the container, unless a program of the container listens there. The
connection is plain text, as with a local collector: the exporters of Go use TLS unless the program
asks for `WithInsecure()` or `OTEL_EXPORTER_OTLP_INSECURE=true` is set.
Each container also gets the usual `OTEL_*` variables, `OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318`
and its service name among them, so that programs which send only when they are set send too. Those
that the image or you set are kept. To send elsewhere, set `OTEL_EXPORTER_OTLP_ENDPOINT` (or
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`): then bacon adds none of them, and the traces go there and not to
the page. If that is a collector in a container, let it also export to `http://otel.bacon.internal:4318`
(or `:4317` for gRPC). The label `bacon.otel=0` also leaves the variables out.

Spans of at least 10 ms that run while the page is open also show the CPU time and the file I/O of
the **whole container** during the span, which tells computing from reading files and from waiting.
Other requests at the same time have a part in it; their number is shown. To look at the traces
with another tool as well, such as Jaeger on this machine, use
`bacon serve -otlp http://127.0.0.1:4318`.

The spans of a request are joined by the trace ID that the programs pass on, so a service without
OpenTelemetry is missing. Only traces are used, not metrics and logs. The latest 50,000 spans are
kept in memory.

**Map.** The services stand on an isometric map, placed by who calls whom: from traces, and from
`depends_on` and `links`. Requests move between them as coloured cubes in slow motion, 1/100 of the
real speed unless you change it; up to 10 at a time. Click one to see its spans below, and drag
along their axis to move it back and forth. A service that sends no traces, such as a database, is
found by the address in the caller's span. A request appears at once when it goes from one container
to another with HTTP or gRPC and a `traceparent` header, and waits there until its spans arrive. bacon looks for
that header, and the method and path next to it, only while the page is open. Buildings can be dragged; the label
`bacon.ui.shape: db` (`app`, `db`, `cache`, `queue` or `gate`) chooses how one looks.

Programs without OpenTelemetry are shown too, one hop at a time. While the page is open, bacon
sees the HTTP requests (HTTP/1, and HTTP/2 and gRPC without the time of the answer) that arrive in
containers: each becomes a grey cube from the container that sent it, or from outside, to the
one that got it, and a trace of one span in the list, marked "without a trace", which ends when
the answer went out. What a request caused further is not known, so `web` calling `api` while it
handles a request from `client` shows as two requests that stand alone. TCP connections between
containers that carried data, such as to a database, show as roads. At most 100 such requests a
second become traces.

**HTTP and files.** With "Keep HTTP" on the Map or Traces page, bacon keeps the HTTP/1 requests
that containers receive from then on, as long as the page is open, with their answers: the query, the
headers, form fields and the start of the bodies. A span that handled one has 🌏, which shows it over
the page, with the parameters of its route. With "Keep files" as well, it also keeps the files in
them (📎): uploads (also of forms and to S3-compatible storage) and downloads, of up to 100 MB each. Word, Excel, PowerPoint, PDF, CSV and Parquet files
are shown as they look, with [bdf](https://github.com/shibukawa/bdf); Markdown, JSON, HTML, CSS,
text and images as well, and any file can be saved. HTML is shown as text and never runs. This is off
by default, since such files may have private data. They stay on this machine, in memory and in a
temporary directory, and are deleted with the log of the container from that time, with the
container, or when `bacon serve` ends. Connections with TLS and HTTP/2 are not read.

[examples/share](examples/share) is a small file sharing service to try this with.

### Health checks

`bacon serve` runs health checks like Docker: from the image's `HEALTHCHECK`, `docker run
--health-cmd` and the compose file, including the start period and start interval. The state
appears in `docker ps` and `docker inspect`, and `depends_on: condition: service_healthy` and
`docker compose up --wait` work. A check that times out is killed with its process group.

The [monitor](#monitor) says why a check fails: the Health tab of a container has the command, its
settings and the latest runs with duration, exit code and output, and tells a timeout from a command
that is not in the image. Equal results in a row are one line (`ok × 120`), and failures are kept for
longer than successes.

Traces of health checks are left out of the map and the list of traces unless you tick
**Show health checks**. Next to it stands how many there are and which one failed last. These are
requests that start a trace and ask for a path like `/healthz`, `/livez`, `/readyz`, `/health` or
`/actuator/health`, or for `grpc.health.v1.Health`, and those that the container's own check sends
to a URL in its command, such as `curl -f http://localhost:8080/up`, if the span has the address of
the client. Others, like `/ping`, are shown as usual.

### Forking running containers

`bacon fork` copies a running container into a new running container that continues from the
same state: processes, memory, open files and the writable layer. For tests, start and seed a
database once, then fork it for each test and run them in parallel:

```
bacon run -d --name pg --memfs -e POSTGRES_PASSWORD=pw postgres:alpine
bacon exec pg psql -U postgres -f seed.sql
bacon fork --name test1 -p 0:5432 pg      # prints the ID; stderr: 5432/tcp -> 127.0.0.1:56269
bacon fork --name test2 -p 0:5432 --rm pg
```

`-p HOSTPORT:CONTAINERPORT` publishes the copy's ports (host port 0 picks a free one, which
`docker port` and `docker ps` show); the source's port bindings are not taken over. The API is
`POST /containers/{id}/fork?name=NAME` with an optional body
`{"HostConfig":{"PortBindings":{...},"AutoRemove":true},"Labels":{...}}`; it returns the
copy's `Id` and `Ports`.

The source pauses only while its state is written (tens of milliseconds for redis or
PostgreSQL with an in-memory writable layer; a writable layer on disk is copied meanwhile).
The copy runs in a new shim process from that checkpoint. In the copy, connections to the
host (clients of published ports, connections out) are reset, standard input reads nothing,
`docker exec` sessions are not carried over, and bind mounts are shared with the source.
Containers using the GPU, sound or video codec devices cannot be forked.

### Testcontainers

[Testcontainers](https://testcontainers.com/) works with `bacon serve`. It does not look for bacon
by itself: set `DOCKER_HOST` to the socket of `bacon serve` (see [Usage](#usage)), or put it in
`~/.testcontainers.properties` as `docker.host=unix:///Users/me/Library/Caches/bacon/docker.sock`. Testcontainers
does not start `bacon serve`; run `bacon serve`, or `bacon service install` to have it always.

Ports published to host port 0, which Testcontainers asks for, get a free port when the container
starts, as in Docker, so `MappedPort` and wait strategies work at once.

Testcontainers starts **Ryuk**, a container that removes what the tests left behind when they end,
also when they crash. Ryuk wants the Docker socket mounted, but it needs little of the Engine API.
So a container of the image `testcontainers/ryuk` (from any registry) that mounts
`/var/run/docker.sock` gets `DOCKER_HOST` set to an API of its own, on the host's loopback address
with a secret path that only this container knows. That API can only list and remove containers,
networks, volumes and images with labels of Testcontainers (`org.testcontainers…`); it creates,
starts and mounts nothing. A program in any container could still remove what Testcontainers
created if it learned the secret, but nothing else. `TESTCONTAINERS_RYUK_DISABLED=true` turns Ryuk
off as usual.

[examples/testcontainers](examples/testcontainers) has tests for testcontainers-go (a module of its
own). They were run on macOS with testcontainers-go 0.45 and testcontainers-node 12.2: wait for
logs, ports, HTTP and commands, mapped ports, exec, copying files, networks with aliases, and Ryuk
removing a container, a network and a volume that a program left.

For a database that takes long to seed, start it once and give each test a copy with
`bacon fork` ([above](#forking-running-containers)), through the API that bacon adds, instead of a
new container.

For Go tests, the module [bacontest](bacontest) does this: a template container is made and
seeded once, also for later runs and other packages, and each test gets a copy of it with
`tmpl.Fork(t)`, removed when the test ends.

### Terminals and file watching

Containers have pseudo-terminals (`/dev/ptmx`, `/dev/pts`), so `tmux`, `script` and programs
using `openpty` work.

Debuggers work: `strace`, `gdb` and `dlv` run in a container without further options and see the
processes of that container (`ptrace`). Only the 64-bit system calls of the container's own
architecture are there.

### What programs find of the kernel

File locks (`flock`, `fcntl`; see below),
`fallocate`, message queues (System V and POSIX), `splice`, `pidfd_open`, robust futexes, CPU timers,
seccomp filters, Linux AIO (`io_setup`, `io_submit`: libaio, InnoDB, fio) and `/sys/fs/cgroup`
(version 2, with the limits and the use of the container) work. Not there: new namespaces
(`unshare`), `io_uring`, the new mount calls (`fsopen`, `open_tree`), BPF, kernel modules and
`perf_event_open`.
`/proc/config.gz` says which: programs and test suites that read the kernel configuration (the Linux
Test Project's, for one) find what bacon has as built in and the rest as not set.

File locks (`flock`, `fcntl` record locks and OFD locks) on files in bind mounts and volumes also
hold against other containers and host programs, so two containers can share one SQLite
database. Inside a container they keep the semantics of Linux. Between processes there are some
differences. `F_GETLK` reports a lock held outside the container with `l_pid` 0. A deadlock with
another process is not detected (`EDEADLK`). A wait for such a lock checks again every few
milliseconds instead of waking at once. On macOS, a host program's `flock` also conflicts with
`fcntl` locks, as macOS always does. On Windows, locks only hold between containers, not against
Windows programs. A copy made by `bacon fork` loses the locks that the original
still holds.

inotify works, also for changes that Windows programs make in a bind mount: `node --watch`,
`tail -F` and the like notice a file saved in a Windows editor. A file or directory renamed on
Windows is reported as deleted and created. Network drives that cannot report changes are read
once, as a message at the start says.

### Building images

`bacon init` writes a Dockerfile to start from. `bacon build` builds a Dockerfile in `bacon serve`, through buildx, and so do `bacon compose build`
and the classic builder of other clients:

```
bacon build -t myapp .
```

`bacon build --strace` builds without buildx and traces the system calls of the RUN steps.

The Dockerfile frontend is BuildKit's own, compiled in; the steps run in bacon containers.
Multi-stage builds, the build cache, `RUN --mount` (bind, cache, tmpfs, secret), `COPY --link`,
heredocs, `ADD` of URLs, archives and git repositories (needs `git`), and `-o type=local|tar`
work. `docker builder prune` empties the cache. Each RUN step may use 4 GB of memory; set
`BACON_BUILD_MEMORY` (in MB) to change that. The classic builder (`DOCKER_BUILDKIT=0`) pulls base
images with the logins of the client (`X-Registry-Config`), as buildx does.

`# syntax=docker/dockerfile:…` of any version uses that frontend as well (for a labs version a
warning says that its labs features are not there); other frontends are an error.

As with BuildKit's inline cache, `--build-arg BUILDKIT_INLINE_CACHE=1` or `--cache-to type=inline`
puts the cache keys of the steps into the image, and `--cache-from IMAGE` (or
`type=registry,ref=IMAGE`) takes the steps that a build shares with that image from it, here or
pulled from its registry, also on another machine. The keys are in bacon's own format, so only
images built by bacon have them; for other images, and other kinds of caches, a warning says that
they are not used.

Not supported: other platforms than the host's, `--push`, `--ssh`, `--cache-to` with external caches,
attestations, and git submodules.

### Android

```
bacon android run
```

starts an Android emulator (experimental) as a bacon container and opens its screen: Android 17
with Google APIs, of the host's processor (arm64 on Apple Silicon and Windows on ARM64, x86_64
on x64). The first time it makes the image `android:17` from the SDK's system image, which it
downloads from Google (about 2 GB) after showing its license and asking for y (`--accept-license`
agrees unasked, for CI). It boots in a minute or two, on the host's GPU where bacon can serve
it, else on the CPU with a warning that says why; the host's sound, cameras, location and video
codecs come without options. Run again, it starts the same container, `android`; its `/data` starts
empty at each boot, so after `bacon stop android` installed apps are gone.

```
bacon android run -d                       # no window; bacon android view android opens it
bacon android install --launch android app.apk
bacon android logcat -p com.example.app android
bacon exec -it android /system/bin/sh
```

See [docs/android.md](docs/android.md).

## Users and capabilities

Processes get Docker's default capabilities, and user changes, set-user-ID programs (`su`,
`sudo`), file capabilities, `chown` and `kill` follow the Linux rules. `--cap-add`, `--cap-drop`,
`--privileged` and `--security-opt no-new-privileges` work through the Docker API. `--privileged`
gives all capabilities, but no devices of the host. Set-user-ID bits and file capabilities on bind mounts have no effect.

With `--privileged`, programs can mount: `tmpfs` (with `size=`), `proc`, `cgroup2`, `mount --bind`
of directories and files, `mount --move` and `mount -o remount,ro` of a tmpfs. A bind mount shares the
files of its source: what is mounted below one place shows at the other too, a bind mount cannot be
made read-only alone (`-o bind,ro` fails), and `/proc/PID/cwd` below it gives the path of the source. Flags
of a single mount (`nosuid`, `nodev`, `noexec`) are not kept. `/dev/loop-control` and `/dev/loop0`
to `loop7` are there for `losetup` and the like; no file system can be mounted from them.

Files follow their owner, group and mode, and so do directories on the way to them. Files and
directories of a bind mount belong to root with mode 777, as with Docker Desktop, so every user of
the container can write there. In a named volume the mode is 755, so only root can write until the
container changes that. Owners, modes and times that a container sets, symbolic links and named pipes
stay with the files on the host, for other containers too: a file that one container makes with mode
600 is closed to the other users of the next one. On Windows they are kept as WSL keeps them, so WSL
shows the same; on Linux and macOS in the attribute `user.containers.override_stat`, as Podman does.
Sockets, device nodes, extended attributes and, on Linux and macOS, the owner and mode of named
pipes last only as long as the container runs. File names that Windows does not allow (`a:b`,
`con`, a trailing dot) work, and Windows programs see replacement characters in them, as with WSL.

Git refuses to work in a directory of another user. In a bind mount, users other than root need
`git config --global --add safe.directory DIR` once.

The host process of each container is confined to the files that the container needs, in case a guest
takes it over through a bug of bacon's: with Landlock and seccomp on Linux, Seatbelt on macOS and a
restricted token on Windows (see [Linux](#linux-experimental) and [macOS](#macos-experimental)). On
Windows it can still read what every user of the machine may read. bacon is not made for images that
you do not trust.
`BACON_LOCKDOWN=require` makes containers fail to start rather than run unconfined.

## Layout

```
cmd/bacon            CLI (run, build, pull, images, init, serve, fork, rootfs)
internal/scaffold    the files of bacon init: Dockerfile and compose.yaml for each platform
internal/whp         WinHvPlatform.dll bindings (common + arm64/amd64 definitions)
internal/hvf         Hypervisor.framework bindings (macOS)
internal/cfunc       calls to macOS libraries without cgo (purego)
internal/mach        Mach calls without cgo: the stub process, its memory and exceptions (macOS)
internal/winstub     NT calls for the stub process: placeholders, views, debug objects (ARM64 Windows)
internal/a64         AArch64 interpreter (without Hypervisor.framework or WHP)
internal/xlate       translation of Go programs at low addresses (likewise)
internal/kvm         /dev/kvm bindings (Linux, x86-64 and arm64)
internal/vm          partition, guest RAM, vCPUs, trap decoding (vm_arm64.go / vm_amd64.go,
                     one hv_<os>_<arch>.go per hypervisor; sysemu_linux*.go without KVM)
internal/hostos      small OS-dependent helpers (process groups, locks, private files)
internal/arm64       ARM64 stage-1 page tables, instruction encoders
internal/amd64       x86-64 4-level page tables, the ring-0 stub for KVM
internal/pt          selects the page table implementation for the build
internal/linux       Linux ABI constants (syscall numbers and open flags per arch)
internal/mm          address spaces: VMAs, demand paging, COW, mmap
internal/loader      ELF loader, initial stack
internal/kernel      Linux system calls, processes, signals, files, sockets, procfs
internal/audio       sound devices of Windows (WASAPI), macOS (Core Audio) and Linux (PulseAudio)
internal/pulse       PulseAudio server for containers
internal/video       helpers for the V4L2 codec devices
internal/vfs         container file system over image layer tars
internal/image       OCI registry client and image store
internal/container   container assembly (rootfs, mounts, /etc)
internal/build       image builds: executes BuildKit LLB on bacon containers
internal/guestguard  refuses Engine API connections made by containers
internal/procname    names container processes after their image
internal/progdir     where bacon is installed, for what is beside its bin/
internal/winevent    reports processes of containers to the Windows event log, the systemd journal and macOS's unified log
internal/shim        child processes that run the API server's containers
internal/api         Docker Engine API server
```

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
