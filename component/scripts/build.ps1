# Builds foo_librespot and (optionally) the test tools with MSBuild.
#
#   .\scripts\build.ps1                      # Release x64
#   .\scripts\build.ps1 -Configuration Debug -Platform x64
#   .\scripts\build.ps1 -WithTools           # also build tools/fake_bridge, bridge_probe, metadata_probe, sync_plan_test
#
# The version of the SDK projects is retargeted to the locally installed
# platform toolset with /p:PlatformToolset (VS 2026 = v145), without editing
# the SDK files.

param(
    [ValidateSet("Debug", "Release")]
    [string]$Configuration = "Release",
    [ValidateSet("Win32", "x64", "ARM64")]
    [string]$Platform = "x64",
    [string]$PlatformToolset = "",
    [switch]$WithTools,
    [switch]$Clean
)

$ErrorActionPreference = "Stop"

$componentDir = Split-Path -Parent $PSScriptRoot

& (Join-Path $PSScriptRoot "fetch_sdk.ps1")
& (Join-Path $PSScriptRoot "fetch_cui_sdk.ps1")

$vswhere = Join-Path ${env:ProgramFiles(x86)} "Microsoft Visual Studio\Installer\vswhere.exe"
if (-not (Test-Path $vswhere)) { throw "vswhere.exe not found; install Visual Studio C++ tools" }

$vsPath = & $vswhere -latest -products * -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath
if (-not $vsPath) { $vsPath = & $vswhere -latest -property installationPath }
if (-not $vsPath) { throw "Visual Studio installation not found" }

$msbuild = Join-Path $vsPath "MSBuild\Current\Bin\MSBuild.exe"
if (-not (Test-Path $msbuild)) { throw "MSBuild not found at $msbuild" }

if (-not $PlatformToolset) {
    $msvcRoot = Join-Path $vsPath "VC\Tools\MSVC"
    # Version folders only (14.52.37025), newest by version, not by name:
    # "14.9" sorts after "14.52" as text.
    $parsed = $null
    $latest = Get-ChildItem $msvcRoot -Directory |
        Where-Object { [version]::TryParse($_.Name, [ref]$parsed) } |
        Sort-Object { [version]$_.Name } -Descending |
        Select-Object -First 1
    if ($latest) {
        # MSVC 14.50 and later (14.51, 14.52, ...) ship with VS 2026 (v145),
        # 14.3x and 14.4x with VS 2022 (v143), 14.2x with VS 2019 (v142) and
        # 14.1x with VS 2017 (v141).
        $version = [version]$latest.Name
        if ($version -ge [version]"14.50") { $PlatformToolset = "v145" }
        elseif ($version -ge [version]"14.30") { $PlatformToolset = "v143" }
        elseif ($version -ge [version]"14.20") { $PlatformToolset = "v142" }
        elseif ($version -ge [version]"14.10") { $PlatformToolset = "v141" }
        else { throw "MSVC $($latest.Name) is too old to build foo_librespot" }
    } else {
        $PlatformToolset = "v143"
    }
}

function Invoke-MSBuild([string]$project) {
    Write-Host "Building $project ($Configuration|$Platform, toolset $PlatformToolset)"
    $arguments = @(
        $project,
        "/m",
        "/nologo",
        "/v:minimal",
        "/p:Configuration=$Configuration",
        "/p:Platform=$Platform",
        "/p:PlatformToolset=$PlatformToolset"
    )
    if ($Clean) { $arguments += "/t:Rebuild" }
    & $msbuild @arguments
    if ($LASTEXITCODE -ne 0) { throw "MSBuild failed for $project (exit code $LASTEXITCODE)" }
}

Invoke-MSBuild (Join-Path $componentDir "foo_librespot.vcxproj")

if ($WithTools) {
    Invoke-MSBuild (Join-Path $componentDir "tools\fake_bridge\fake_bridge.vcxproj")
    Invoke-MSBuild (Join-Path $componentDir "tools\bridge_probe\bridge_probe.vcxproj")
    Invoke-MSBuild (Join-Path $componentDir "tools\metadata_probe\metadata_probe.vcxproj")
    Invoke-MSBuild (Join-Path $componentDir "tools\sync_plan_test\sync_plan_test.vcxproj")
}

Write-Host "Build OK: $(Join-Path $componentDir "build\$Configuration\$Platform\foo_librespot.dll")"
