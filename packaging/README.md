# Installers

How the installers of bacon are made. To install bacon, see [Install](../README.md#install).

Each installer has **bacon** and **bacon-docker**, the docker CLI that bacon runs for compose,
build and the like, from [bacon-contrib](https://github.com/shibukawa/bacon-contrib), which builds
it so that neither this repository nor its users need the tools for that. bacon-docker is beside
bacon, not on `PATH`. The installers take the release and the SHA-256 that `bacon install
docker-cli` takes (`internal/dockercli`), so both install the same files. Raising the release there
raises it here. No installer takes the name `docker`: that stays Docker's own until `bacon install
docker`. Removing bacon stops `bacon serve` of the user who removes it, which runs from the
installed program, and removes that user's name `docker` and `bacon service`. The installers for
Windows and macOS also have the tray app, bacon-desktop (on Linux a package of its
own), built from `gui` (a module of its own, for [Wails](https://wails.io)); its icon is drawn by `gui/icon` and written by `gui/mkicon`.

Other files of bacon-contrib go in the same way when bacon uses them (virglrenderer on Windows and macOS, for
Vulkan with `--gpus`): `tools/package` fetches and checks them, and the installers carry them.

| System | Script | Tools | Result |
|---|---|---|---|
| Windows | `windows/build.ps1 -Arch x64\|arm64 -Version X.Y.Z` | Go, [WiX 5](https://wixtoolset.org) | `dist/bacon-X.Y.Z-windows-ARCH.msi` |
| macOS | `VERSION=X.Y.Z macos/build.sh` | Go, Xcode command line tools | `dist/bacon-X.Y.Z-macos-arm64.pkg`, `.tar.gz` for Homebrew |
| Linux | `VERSION=X.Y.Z ARCH=amd64\|arm64 linux/build.sh` | Go ([nfpm](https://nfpm.goreleaser.com) is run with `go run`) | `dist/bacon_X.Y.Z_ARCH.deb`, `dist/bacon-X.Y.Z-1.x86_64.rpm` or `.aarch64.rpm`, `dist/bacon-X.Y.Z-linux-x64.tar.gz` or `-arm64.tar.gz` for Homebrew; `bacon-desktop` as `.deb` and `.rpm` |

Each script builds bacon with the version (`-X …/internal/api.Version`), which `bacon version` and
the Engine API report, and without the symbol table and debug information (`-s -w`): that leaves
out about 15 MB (55 MB to 39 MB on Linux x64), and panics still print their stack. The scripts download bacon-docker for the system that they run on, so build
the MSI on Windows and the package for macOS on a Mac; the Linux packages can be built anywhere.

`.github/workflows/release.yml` runs them, installs every result in each way it can be installed,
and removes it again. A tag `vX.Y.Z` makes a draft release with the installers and `SHA256SUMS`.
Pull requests that change the installers run it too, except for macOS while the repository is
private.

## Windows

`bacon.wxs` is one MSI for x64 and arm64 (`wix build -arch`). It installs for the user
(`%LOCALAPPDATA%\Programs\bacon`; no administrator) or for
all users (Program Files), and puts the directory on the `Path` of the same: the user's or the
machine's. `bacon-docker` goes into `docker-cli` below it, and `bacon-alias.exe` beside bacon: the
small program that `bacon install docker` copies as `docker.exe`. `bacon-desktop.exe` (built with
`-H windowsgui`, so without a console) is in the Start menu of the same (user or all users) as
bacon, with `bacon.ico`, which is also the icon in Apps. The installation records its
directory (`InstallDir` in `Software\bacon`); before an update or removal, custom actions end
`bacon-desktop.exe` (`taskkill`) and run the installed `bacon.exe serve stop`, since Windows cannot
replace a program that runs, and on removal `bacon.exe uninstall docker`, `bacon.exe service
uninstall` and the app's start at login. They run with `WixQuietExec` of WiX's util extension,
without a console window, and their output goes to the log of msiexec. `baconw.exe` (built with
`-H windowsgui`) runs `bacon.exe` beside it without a console window, as pythonw does python:
`bacon service` puts it in the Run key.

The files of bacon-docker (about 550, most of them licenses) are listed by
`go run ./tools/package wxs`, with identifiers made from their paths, so that an upgrade replaces
them. `test-install.ps1` installs for the user and for all users.

## macOS

`productbuild` makes one package of three, `io.github.shibukawa.bacon`,
`io.github.shibukawa.bacon.docker` and `io.github.shibukawa.bacon.app`, installed together. The
last is `/Applications/bacon.app`, the tray app (`Contents/MacOS/bacon-desktop`, with `Info.plist`
from `Info.plist` here and `bacon.icns` made by `gui/mkicon` and `iconutil`), signed ad hoc and not
relocatable, so that the installer does not put it where another copy was found. bacon goes to
`/usr/local/bacon` (`bin/bacon`, `docker-cli/`, `uninstall`) with the link `/usr/local/bin/bacon`.
`lib/` and `libexec/` beside `bin/` have virglrenderer and MoltenVK for `--gpus`, from
bacon-contrib (`tools/package virglrenderer`). `bin/bacon-stub` and `lib/libbacon-audio.dylib`
are bacon's own C, built there too (`tools/package macos`): bacon is built without cgo.

What newer macOS than 13 has (process taps, 14.2) is looked up when used. The `Info.plist` that
`tools/package infoplist` puts into bacon (`bacon.plist` here) and the app's say why it asks for the microphone and for system
audio. bacon is signed ad hoc with `tools/darwin/hypervisor.entitlements`; the package is not
signed and not notarized, since there is no Developer ID.

## Linux

One package, `bacon`, as `.deb` and `.rpm`: `/usr/bin/bacon`, and bacon-docker in
`/usr/lib/bacon/docker-cli`. `/usr/lib/bacon/bacon-gpu` is the helper for `--gpus`; the packages
that it needs are only suggested. For x64 and arm64. `postinstall.sh` says how to get access to `/dev/kvm` and changes nothing;
`preremove.sh` runs `bacon serve stop` for every user with a running one, and for the user who
removes the package (through sudo or pkexec) also `bacon service uninstall` and `bacon uninstall
docker`, but not on upgrades.

The tray app is the package `bacon-desktop` (`bacon-desktop.yaml`): it needs GTK 4 and WebKitGTK 6.0,
which do not belong on a server. It is built with Wails' `purego` tag, so without cgo and for any
architecture; it loads the libraries when it starts, and the package depends on them by name
(Ubuntu 24.04, Debian 13, Fedora, or later). The `.deb` has an AppArmor profile: WebKit's sandbox
takes user namespaces, which Ubuntu refuses to programs without one.

## Homebrew

`brew install shibukawa/tap/bacon-engine`, on macOS (Apple Silicon) and Linux. The formula is
called bacon-engine since Homebrew has a `bacon`, a checker for Rust; the command is `bacon` all the
same, so the two conflict. It installs the `.tar.gz` that the scripts above make, with the files of
the packages: `bin` and `docker-cli` go to `libexec`, only `bacon` is linked into Homebrew's `bin`,
and `bacon.app` stays in the formula's directory. It is a formula and not a cask of the `.pkg`, since
Homebrew does not quarantine what formulas download: the programs run though they are not notarized.

`homebrew/formula.sh` writes the formula from a release's `SHA256SUMS`. Publishing the draft release
runs `.github/workflows/homebrew.yml`, which commits it to
[homebrew-tap](https://github.com/shibukawa/homebrew-tap); that needs the secret
`HOMEBREW_TAP_TOKEN`, a token with "Contents: Read and write" on the tap. If it failed, run the
workflow by hand with the tag. `homebrew/test-install.sh` installs the archive from a tap of its own;
`release.yml` runs it.

`brew upgrade` removes the directory of the version before (`Cellar/bacon-engine/VERSION`), so
`bacon service` and `bacon install docker` use the path through `opt/bacon-engine`
(`internal/brewpath`).
