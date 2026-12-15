# Installers

How the installers of bacon are made. To install bacon, see [Install](../README.md#install).

Each installer has two parts:

- **bacon**: the command, always installed.
- **bacon-docker**: Docker's command for bacon, from
  [bacon-contrib](https://github.com/shibukawa/bacon-contrib), which builds it so that neither
  this repository nor its users need the tools for that. It can be left out. The installers take
  the release and the SHA-256 that `bacon docker install` takes (`internal/dockercli`), so both
  install the same files. Raising the release there raises it here.

Other files of bacon-contrib go in the same way when bacon uses them (virglrenderer, once bacon
runs Vulkan on Windows): `tools/package` fetches and checks them, and each installer gets a part
for them.

| System | Script | Tools | Result |
|---|---|---|---|
| Windows | `windows/build.ps1 -Arch x64\|arm64 -Version X.Y.Z` | Go, [WiX 5](https://wixtoolset.org) | `dist/bacon-X.Y.Z-windows-ARCH.msi` |
| macOS | `VERSION=X.Y.Z macos/build.sh` | Go, Xcode command line tools | `dist/bacon-X.Y.Z-macos-arm64.pkg` |
| Linux | `VERSION=X.Y.Z linux/build.sh` | Go ([nfpm](https://nfpm.goreleaser.com) is run with `go run`) | `dist/bacon_X.Y.Z_amd64.deb`, `dist/bacon-docker_…`, and the same as `.rpm` |

Each script builds bacon with the version (`-X …/internal/api.Version`), which `bacon version` and
the Engine API report. The scripts download bacon-docker for the system that they run on, so build
the MSI on Windows and the package for macOS on a Mac; the Linux packages can be built anywhere.

`.github/workflows/release.yml` runs them, installs every result in each way it can be installed,
and removes it again. A tag `vX.Y.Z` makes a draft release with the installers and `SHA256SUMS`.
Pull requests that change the installers run it too, except for macOS while the repository is
private.

## Windows

`bacon.wxs` is one MSI for x64 and arm64 (`wix build -arch`). It installs for the user
(`%LOCALAPPDATA%\Programs\bacon`, or `Apps\bacon` when chosen in the dialog; no administrator) or for
all users (Program Files), and puts the directory on the `Path` of the same: the user's or the
machine's. `bacon-docker` goes into `docker-cli` below it, which is on `Path` as well. The name
`docker` that the settings of the monitor may add there is removed with it.

The files of bacon-docker (about 550, most of them licenses) are listed by
`go run ./tools/package wxs`, with identifiers made from their paths, so that an upgrade replaces
them. `test-install.ps1` installs for the user, for all users and without bacon-docker.

## macOS

`productbuild` makes one package of two: `io.github.shibukawa.bacon` and
`io.github.shibukawa.bacon.docker`, the second a choice under Customize. bacon goes to
`/usr/local/bacon` (`bin/bacon`, `docker-cli/`, `uninstall`) with links in `/usr/local/bin`.
`/usr/local/bacon/bin` leaves room for `lib/` and `libexec/` beside it, where bacon looks for
virglrenderer.

bacon is signed ad hoc with `tools/darwin/hypervisor.entitlements`; the package is not signed and
not notarized, since there is no Developer ID.

## Linux

Two packages, `bacon` and `bacon-docker`, as `.deb` and `.rpm`: `bacon` recommends `bacon-docker`,
so apt installs both unless told not to. Only x64: bacon does not run containers on Linux on arm64
yet. `postinstall.sh` says how to get access to `/dev/kvm` and changes nothing.
