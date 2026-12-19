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
    # bacon-docker is for bacon to run, not on Path.
    $docker_dir = Join-Path $dir 'docker-cli'
    if (-not (Test-Path (Join-Path $docker_dir 'bacon-docker.exe'))) { throw "${name}: no bacon-docker.exe" }
    if ((PathOf $scope) -split ';' | Where-Object { $_.TrimEnd('\') -eq $docker_dir }) { throw "${name}: $docker_dir is on Path" }
    # bacon starts bacon serve and leaves compose to bacon-docker.
    & $exe compose version
    if ($LASTEXITCODE) { throw "${name}: bacon compose version failed" }
    # The name docker: only when asked for, and removing bacon removes it.
    if (Get-Command docker -ErrorAction SilentlyContinue | Where-Object { $_.Source -like "$dir*" }) { throw "${name}: docker was installed" }
    & $exe install docker
    if ($LASTEXITCODE) { throw "${name}: bacon install docker failed" }
    $alias = "$env:LOCALAPPDATA\bacon\alias"
    & "$alias\docker.exe" version
    if ($LASTEXITCODE) { throw "${name}: docker (bacon) version failed" }
    # The tray app, and bacon in the Start menu (the user's or all users').
    $desktop = Join-Path $dir 'bacon-desktop.exe'
    if (-not (Test-Path $desktop)) { throw "${name}: no $desktop" }
    if (-not (Test-Path (Join-Path $dir 'virglrenderer.dll'))) { throw "${name}: no virglrenderer.dll" }
    $menu = if ($scope -eq 'user') { [Environment]::GetFolderPath('Programs') } else { [Environment]::GetFolderPath('CommonPrograms') }
    $shortcut = Join-Path $menu 'bacon.lnk'
    if (-not (Test-Path $shortcut)) { throw "${name}: no $shortcut" }
    # A bacon serve and a tray app that run from the installation must not
    # keep it from being removed. (The app may not get far without a desktop,
    # which is fine: it is only to be there, if it is.)
    # bacon service: at login without a console window, through baconw.exe.
    & $exe service install
    if ($LASTEXITCODE) { throw "${name}: bacon service install failed" }
    $run = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
    $login = (Get-ItemProperty $run -Name bacon -ErrorAction SilentlyContinue).bacon
    if ($login -notlike "*baconw.exe*") { throw "${name}: bacon service starts $login, not baconw.exe" }
    Start-Process $desktop
    Start-Sleep 3

    Msiexec @('/x', $Msi) "$name-uninstall.log"
    if (Test-Path $dir) { throw "${name}: $dir is left: $(Get-ChildItem -Recurse $dir | Select-Object -ExpandProperty FullName)" }
    if ((PathOf $scope) -split ';' | Where-Object { $_ -like "$dir*" }) { throw "${name}: Path still has $dir" }
    if (Test-Path "$alias\docker.exe") { throw "${name}: the name docker is left" }
    if ((PathOf 'user') -split ';' | Where-Object { $_.TrimEnd('\') -eq $alias }) { throw "${name}: the user's Path still has $alias" }
    if (Test-Path $shortcut) { throw "${name}: $shortcut is left" }
    if ((Get-ItemProperty $run -ErrorAction SilentlyContinue).PSObject.Properties.Name -contains 'bacon') { throw "${name}: bacon service is left" }
    if (Get-Process bacon -ErrorAction SilentlyContinue) { throw "${name}: bacon serve still runs" }
    if (Get-Process bacon-desktop -ErrorAction SilentlyContinue) { throw "${name}: the tray app still runs" }
}

Check 'user' @('MSIINSTALLPERUSER=1', 'ALLUSERS=2') "$env:LOCALAPPDATA\Programs\bacon\" 'user'
Check 'machine' @('ALLUSERS=1') "$env:ProgramFiles\bacon\" 'machine'
Write-Output 'ok'
