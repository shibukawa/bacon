# Installs an MSI of bacon in the ways that it offers, checks what it put
# where, and removes it again. For CI, which runs as an administrator.
#
#   packaging\windows\test-install.ps1 dist\bacon-0.0.0-windows-x64.msi
param([Parameter(Mandatory)][string]$Msi)
$ErrorActionPreference = 'Stop'
$Msi = (Resolve-Path $Msi).Path

function Msiexec([string[]]$arguments, [string]$log) {
    $p = Start-Process msiexec.exe -ArgumentList ($arguments + @('/qn', '/l*v', $log)) -Wait -PassThru
    if ($p.ExitCode -ne 0) {
        Get-Content $log -Tail 60
        throw "msiexec $arguments failed: $($p.ExitCode)"
    }
}

function PathOf([string]$scope) {
    if ($scope -eq 'user') {
        (Get-ItemProperty HKCU:\Environment -Name Path -ErrorAction SilentlyContinue).Path
    } else {
        (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' -Name Path).Path
    }
}

function Check([string]$name, [string[]]$properties, [string]$dir, [string]$scope) {
    Write-Output "== $name"
    Msiexec (@('/i', $Msi) + $properties) "$name-install.log"
    $exe = Join-Path $dir 'bacon.exe'
    if (-not (Test-Path $exe)) { throw "${name}: no $exe" }
    & $exe version
    if ($LASTEXITCODE) { throw "${name}: bacon version failed" }

    $path = (PathOf $scope) -split ';'
    if ($path -notcontains $dir.TrimEnd('\') -and $path -notcontains "$dir") { throw "${name}: $dir is not on the $scope Path: $path" }
    $docker_dir = Join-Path $dir 'docker-cli'
    $docker_exe = Join-Path $docker_dir 'bacon-docker.exe'
    & $docker_exe --version
    if ($LASTEXITCODE) { throw "${name}: bacon-docker failed" }
    & $docker_exe compose version
    if ($LASTEXITCODE) { throw "${name}: the compose plugin is not found" }
    if (-not ((PathOf $scope) -split ';' | Where-Object { $_.TrimEnd('\') -eq $docker_dir })) { throw "${name}: $docker_dir is not on Path" }
    # The installer takes no name docker; the settings of the monitor may add
    # it, and uninstalling removes it.
    if (Test-Path (Join-Path $docker_dir 'docker.exe')) { throw "${name}: docker.exe was installed" }
    New-Item -ItemType HardLink -Path (Join-Path $docker_dir 'docker.exe') -Target $docker_exe | Out-Null

    Msiexec @('/x', $Msi) "$name-uninstall.log"
    if (Test-Path $dir) { throw "${name}: $dir is left: $(Get-ChildItem -Recurse $dir | Select-Object -ExpandProperty FullName)" }
    if ((PathOf $scope) -split ';' | Where-Object { $_ -like "$dir*" }) { throw "${name}: Path still has $dir" }
}

Check 'user' @('MSIINSTALLPERUSER=1', 'ALLUSERS=2') "$env:LOCALAPPDATA\Programs\bacon\" 'user'
Check 'machine' @('ALLUSERS=1') "$env:ProgramFiles\bacon\" 'machine'
Write-Output 'ok'
