# Builds bacon-<Version>-windows-<Arch>.msi into -Out, on Windows with Go and
# WiX 5 (dotnet tool install --global wix --version 5.0.2;
# wix extension add --global WixToolset.UI.wixext/5.0.2 WixToolset.Util.wixext/5.0.2).
#
#   packaging\windows\build.ps1 -Arch arm64 -Version 1.2.3
#
# bacon-docker is downloaded from bacon-contrib and checked against the
# SHA-256 that bacon knows (internal/dockercli). The MSI is not signed.
param(
    [ValidateSet('x64', 'arm64')]
    [string]$Arch = $(if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'x64' }),
    # MSI versions are three numbers below 256.256.65536.
    [ValidatePattern('^\d+\.\d+\.\d+$')]
    [string]$Version = '0.0.0',
    [string]$Out = 'dist'
)
$ErrorActionPreference = 'Stop'

function Run {
    & $args[0] $args[1..($args.Count - 1)]
    if ($LASTEXITCODE) { throw "$($args[0]) failed: $LASTEXITCODE" }
}

$root = Resolve-Path "$PSScriptRoot\..\.."
$goarch = @{ x64 = 'amd64'; arm64 = 'arm64' }[$Arch]
$stage = Join-Path $root "packaging\windows\_stage-$Arch"
Push-Location $root
try {
    if (Test-Path $stage) { Remove-Item -Recurse -Force $stage }
    New-Item -ItemType Directory -Force $stage, $Out | Out-Null

    # The commands are built with go-treeshake (pinned in go.mod): go build, then
    # initialization the program never uses is removed (about 14% smaller for bacon).
    # It is built for this machine, before GOARCH is set: go tool would build it for GOARCH.
    $treeshake = Join-Path $stage 'go-treeshake.exe'
    Run go build -o $treeshake github.com/shibukawa/go-treeshake/cmd/go-treeshake

    $env:GOARCH = $goarch
    $env:CGO_ENABLED = '0'
    try {
        Run $treeshake build -tags bdf_nowebpenc,bdf_nowoff2enc `
            -ldflags "-s -w -X github.com/shibukawa/bacon/internal/api.Version=$Version" `
            -o "$stage\bacon.exe" ./cmd/bacon
        Run $treeshake build -ldflags '-s -w' -o "$stage\bacon-alias.exe" ./cmd/bacon-alias
        Run $treeshake build -ldflags '-H windowsgui -s -w' -o "$stage\baconw.exe" ./cmd/baconw
        # The tray app, a module of its own (gui); a GUI program, without a console.
        Run go build -C gui -ldflags '-H windowsgui -s -w' -o "$stage\bacon-desktop.exe" .
    } finally {
        Remove-Item Env:GOARCH, Env:CGO_ENABLED
    }
    Copy-Item LICENSE, NOTICE $stage
    Run go run -C gui ./mkicon -ico "$stage\bacon.ico"
    Run go run ./tools/package rtf -in LICENSE -out "$stage\license.rtf"
    Run go run ./tools/package contrib -goarch $goarch -out "$stage\docker-cli"
    Run go run ./tools/package wxs -dir "$stage\docker-cli" -ref DOCKERCLIFOLDER -group DockerCli -out "$stage\docker-cli.wxs"

    # For Vulkan with --gpus: bacon looks for virglrenderer.dll beside itself.
    Run go run ./tools/package virglrenderer -goarch $goarch -out "$stage\virgl"

    $msi = Join-Path (Resolve-Path $Out) "bacon-$Version-windows-$Arch.msi"
    Run wix build -arch $Arch -ext WixToolset.UI.wixext -ext WixToolset.Util.wixext `
        -d "Version=$Version" -d "Stage=$stage" `
        -o $msi packaging\windows\bacon.wxs "$stage\docker-cli.wxs"
    Write-Output $msi
} finally {
    Pop-Location
}
