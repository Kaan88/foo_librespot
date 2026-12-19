# Builds Release Win32 and x64 and produces dist/foo_librespot.fb2k-component.
#
# foobar2000 v2 package layout for a component with both architectures:
#   foo_librespot.dll          x86 DLL, loaded by 32-bit foobar2000
#   librespot-bridge.exe       its helper, next to the DLL
#   x64/foo_librespot.dll      x64 DLL, loaded by 64-bit foobar2000
#   x64/librespot-bridge.exe   its helper, next to the DLL
#
# The bridge is a separate process, so the same 64-bit librespot-bridge.exe
# serves both DLLs (32-bit foobar2000 on 64-bit Windows). The component looks
# for it next to its own DLL and then in the parent folder.
#
#   .\scripts\package.ps1
#   .\scripts\package.ps1 -BridgeExe ..\bridge\bin\librespot-bridge.exe
#   .\scripts\package.ps1 -SkipBuild

param(
    [ValidateSet("Debug", "Release")]
    [string]$Configuration = "Release",
    [string]$BridgeExe = (Join-Path $PSScriptRoot "..\..\bridge\bin\librespot-bridge.exe"),
    [switch]$SkipBuild
)

$ErrorActionPreference = "Stop"

$componentDir = Split-Path -Parent $PSScriptRoot
$win32Dll = Join-Path $componentDir "build\$Configuration\Win32\foo_librespot.dll"
$x64Dll = Join-Path $componentDir "build\$Configuration\x64\foo_librespot.dll"
$distDir = Join-Path $componentDir "dist"
$stage = Join-Path $componentDir "build\package"
$zip = Join-Path $distDir "foo_librespot.fb2k-component"

if (-not $SkipBuild) {
    & (Join-Path $PSScriptRoot "build.ps1") -Configuration $Configuration -Platform Win32
    & (Join-Path $PSScriptRoot "build.ps1") -Configuration $Configuration -Platform x64
}

$versionHeader = Get-Content -LiteralPath (Join-Path $componentDir "src\version.h") -Raw
if ($versionHeader -notmatch '#define FLP_VERSION "([^"]+)"') { throw "FLP_VERSION not found in src\version.h" }
$componentVersion = $Matches[1]
$expected = [version]$componentVersion
$expected = [version]::new($expected.Major, $expected.Minor, [Math]::Max($expected.Build, 0), [Math]::Max($expected.Revision, 0))

foreach ($dll in @($win32Dll, $x64Dll)) {
    if (-not (Test-Path -LiteralPath $dll)) { throw "component DLL not found: $dll (run build.ps1 first)" }
    # A DLL from an older build (-SkipBuild) would be packaged as this version.
    $info = (Get-Item -LiteralPath $dll).VersionInfo
    $dllVersion = [version]::new($info.FileMajorPart, $info.FileMinorPart, $info.FileBuildPart, $info.FilePrivatePart)
    if ($dllVersion -ne $expected) {
        throw "$dll is version $dllVersion, expected $componentVersion; rebuild it with build.ps1"
    }
}

if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force }
$x64Stage = Join-Path $stage "x64"
$null = [IO.Directory]::CreateDirectory($x64Stage)

Copy-Item -LiteralPath $win32Dll -Destination (Join-Path $stage "foo_librespot.dll")
Copy-Item -LiteralPath $x64Dll -Destination (Join-Path $x64Stage "foo_librespot.dll")

$resolvedBridge = $null
if ($BridgeExe -and (Test-Path -LiteralPath $BridgeExe)) {
    $resolvedBridge = (Get-Item -LiteralPath $BridgeExe).FullName
    # A bridge left over from another build would be packaged silently, and
    # the component then refuses it at runtime (version mismatch).
    # Windows PowerShell 5.1 turns stderr output into a terminating error
    # under "Stop"; the message below says more.
    try {
        $bridgeVersion = (& $resolvedBridge --version 2>&1 | Out-String).Trim()
    } catch {
        $bridgeVersion = "$_".Trim()
    }
    if ($bridgeVersion -ne "librespot-bridge $componentVersion") {
        throw "$resolvedBridge reports '$bridgeVersion', expected 'librespot-bridge $componentVersion'; rebuild it with bridge\build.ps1"
    }
    Copy-Item -LiteralPath $resolvedBridge -Destination (Join-Path $stage "librespot-bridge.exe")
    Copy-Item -LiteralPath $resolvedBridge -Destination (Join-Path $x64Stage "librespot-bridge.exe")
} else {
    Write-Warning "librespot-bridge.exe not found at '$BridgeExe'; packaging the DLLs only."
    Write-Warning "Pass -BridgeExe <path> to include the helper."
}

$null = [IO.Directory]::CreateDirectory($distDir)
if (Test-Path -LiteralPath $zip) { Remove-Item -LiteralPath $zip -Force }

Add-Type -AssemblyName System.IO.Compression
Add-Type -AssemblyName System.IO.Compression.FileSystem
# Entries are added one by one with "/" separators. ZipFile.CreateFromDirectory
# in Windows PowerShell 5 (.NET Framework) writes "x64\file", which foobar2000
# does not recognise as its x64 folder: it then keeps the 32-bit DLL in the
# root and 64-bit foobar2000 fails with "Not a valid Win32 application".
# FullName on both sides: Resolve-Path would prefix a UNC path with
# "Microsoft.PowerShell.Core\FileSystem::".
$stageRoot = (Get-Item -LiteralPath $stage).FullName.TrimEnd('\') + '\'
$archive = [System.IO.Compression.ZipFile]::Open($zip, [System.IO.Compression.ZipArchiveMode]::Create)
try {
    Get-ChildItem -LiteralPath $stage -Recurse -File | Sort-Object FullName | ForEach-Object {
        $name = $_.FullName.Substring($stageRoot.Length).Replace('\', '/')
        [void][System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile(
            $archive, $_.FullName, $name, [System.IO.Compression.CompressionLevel]::Optimal)
    }
} finally {
    $archive.Dispose()
}

Write-Host "Created $zip"
Write-Host "Contents:"
$archive = [System.IO.Compression.ZipFile]::OpenRead($zip)
try {
    foreach ($entry in $archive.Entries) {
        if ($entry.FullName.Contains('\')) { throw "Zip entry uses a backslash: $($entry.FullName)" }
        Write-Host ("  {0}  ({1} bytes)" -f $entry.FullName, $entry.Length)
    }
} finally {
    $archive.Dispose()
}

if (-not $resolvedBridge) {
    Write-Warning "Package does not contain librespot-bridge.exe; it will not work until the helper is supplied."
}
