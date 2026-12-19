#requires -Version 7
# Installs a packaged component into portable 32-bit and 64-bit foobar2000
# copies and checks that each one loads it.
#
#   .\scripts\load_check.ps1 -Foobar2000Root D:\fb2k-test
#   .\scripts\load_check.ps1 -Package dist\foo_librespot.fb2k-component
#
# Foobar2000Root (or $env:FOOBAR2000_TEST_ROOT) holds two portable installs,
# x86\ and x64\, each with a portable_mode_enabled file. They are test copies:
# this script replaces foo_librespot in their profiles. Never point it at the
# foobar2000 you listen with. Delete components\foo_out_upnp.dll from both
# copies: it listens on the network, so every new copy makes Windows Firewall
# ask for network access.
#
# The install does what foobar2000's component installer does with the
# package: 32-bit foobar2000 takes the top-level files, 64-bit foobar2000 takes
# the top-level files with those under x64/ in their place. A loaded component
# is one whose DLL is mapped into the foobar2000 process; a component that
# fails to load ("Not a valid Win32 application", a missing dependency) never
# is. Run it in 64-bit PowerShell 7: Windows PowerShell 5.1 does not list the
# modules of a 32-bit process, so the 32-bit check could never pass there.

param(
    [string]$Package = "",
    [string]$Foobar2000Root = $env:FOOBAR2000_TEST_ROOT,
    [int]$TimeoutSec = 30
)

$ErrorActionPreference = "Stop"
if (-not [Environment]::Is64BitProcess) { throw "run this in 64-bit PowerShell: a 32-bit one cannot read a 64-bit process's modules" }
Add-Type -AssemblyName System.IO.Compression.FileSystem

$componentDir = Split-Path -Parent $PSScriptRoot
if (-not $Package) { $Package = Join-Path $componentDir "dist\foo_librespot.fb2k-component" }
# FullName, not Resolve-Path: that prefixes a UNC path with
# "Microsoft.PowerShell.Core\FileSystem::", which matches no module path.
$Package = (Get-Item -LiteralPath $Package).FullName
if (-not $Foobar2000Root) { throw "Pass -Foobar2000Root or set FOOBAR2000_TEST_ROOT to the folder holding the x86 and x64 test copies" }
$Foobar2000Root = (Get-Item -LiteralPath $Foobar2000Root).FullName.TrimEnd('\')

$name = "foo_librespot"
$dll = "$name.dll"

function Get-Machine([string]$path) {
    $bytes = [IO.File]::ReadAllBytes($path)
    $pe = [BitConverter]::ToInt32($bytes, 0x3c)
    return [BitConverter]::ToUInt16($bytes, $pe + 4)
}

# The files foobar2000 of the given architecture installs, by name.
function Get-InstallSet([IO.Compression.ZipArchive]$zip, [string]$arch) {
    $set = @{}
    foreach ($entry in $zip.Entries) {
        if ($entry.FullName.Contains("\")) { throw "zip entry '$($entry.FullName)' uses a backslash; foobar2000 does not read it as a folder" }
        if ($entry.FullName.EndsWith("/")) { continue }
        if (-not $entry.FullName.Contains("/")) {
            if (-not $set.ContainsKey($entry.FullName)) { $set[$entry.FullName] = $entry }
        } elseif ($arch -eq "x64" -and $entry.FullName.StartsWith("x64/") -and $entry.FullName.Split("/").Count -eq 2) {
            $set[$entry.Name] = $entry
        }
    }
    return $set
}

function Test-Load([string]$arch) {
    $root = Join-Path $Foobar2000Root $arch
    $exe = Join-Path $root "foobar2000.exe"
    # -LiteralPath (or .NET) throughout: a folder name with [ ] must not be
    # read as a wildcard and match a different folder.
    if (-not (Test-Path -LiteralPath $exe)) { throw "$exe not found" }
    if (-not (Test-Path -LiteralPath (Join-Path $root "portable_mode_enabled"))) { throw "$root is not a portable install (no portable_mode_enabled)" }
    $machine = Get-Machine $exe
    $expectedMachine = if ($arch -eq "x64") { 0x8664 } else { 0x14c }
    if ($machine -ne $expectedMachine) { throw ("{0} is machine 0x{1:x}, expected 0x{2:x}" -f $exe, $machine, $expectedMachine) }

    # Any foobar2000 running could take the start of this one, so ask for it
    # to be closed rather than test against it.
    $running = Get-CimInstance Win32_Process -Filter "Name = 'foobar2000.exe'"
    if ($running) { throw "foobar2000 is running ($($running.ExecutablePath -join ', ')); close it first" }

    # A copy left running when a test was stopped leaves this marker, and
    # foobar2000 then starts with a "terminated abnormally" prompt instead of
    # loading its components.
    Remove-Item -LiteralPath (Join-Path $root "profile\running") -Force -ErrorAction SilentlyContinue

    $userComponents = if ($arch -eq "x64") { "user-components-x64" } else { "user-components" }
    $target = Join-Path $root "profile\$userComponents\$name"
    if (Test-Path -LiteralPath $target) { Remove-Item -LiteralPath $target -Recurse -Force }
    $null = [IO.Directory]::CreateDirectory($target)

    $zip = [IO.Compression.ZipFile]::OpenRead($Package)
    try {
        $set = Get-InstallSet $zip $arch
        if (-not $set.ContainsKey($dll)) { throw "the package has no $dll for $arch" }
        foreach ($file in $set.Keys) {
            [IO.Compression.ZipFileExtensions]::ExtractToFile($set[$file], (Join-Path $target $file), $true)
        }
    } finally {
        $zip.Dispose()
    }

    $installed = Join-Path $target $dll
    $dllMachine = Get-Machine $installed
    if ($dllMachine -ne $expectedMachine) {
        return [pscustomobject]@{ Arch = $arch; Pass = $false; Detail = ("installed {0} is machine 0x{1:x}, foobar2000 is 0x{2:x}" -f $dll, $dllMachine, $expectedMachine) }
    }
    $version = (Get-Item -LiteralPath $installed).VersionInfo.FileVersion

    $before = @(Get-CimInstance Win32_Process -Filter "Name = 'librespot-bridge.exe'" | ForEach-Object { $_.ProcessId })
    if ($before.Count -gt 0) {
        # The component talks to whatever bridge serves its pipe: the test
        # foobar2000 would use that one, and its login and cache.
        throw "librespot-bridge.exe is running (pid $($before -join ', ')); close foobar2000 (and every bridge) first"
    }
    # Also a bridge under another name: the pipe itself.
    if ([IO.Directory]::GetFiles("\\.\pipe\") -contains "\\.\pipe\foo_librespot") {
        throw "a bridge serves \\.\pipe\foo_librespot; close foobar2000 (and every bridge) first"
    }
    # The bridge keeps its login, log and cache in APPDATA and LOCALAPPDATA,
    # not in foobar2000's portable profile: give the test its own, empty ones,
    # so it never uses the real login or prunes the real cache.
    $isolated = Join-Path ([IO.Path]::GetTempPath()) ("flp-load-check-" + [guid]::NewGuid().ToString("N"))
    $startInfo = [Diagnostics.ProcessStartInfo]::new($exe)
    $startInfo.WorkingDirectory = $root
    $startInfo.UseShellExecute = $false
    foreach ($name in "APPDATA", "LOCALAPPDATA") {
        $folder = Join-Path $isolated $name
        $null = New-Item -ItemType Directory -Force -Path $folder
        $startInfo.Environment[$name] = $folder
    }
    $process = [Diagnostics.Process]::Start($startInfo)
    $loaded = $null
    $stayedUp = $false
    $killed = $false
    $closeAccepted = $false
    $exitCode = $null
    try {
        $deadline = (Get-Date).AddSeconds($TimeoutSec)
        while (-not $loaded -and (Get-Date) -lt $deadline -and -not $process.HasExited) {
            Start-Sleep -Milliseconds 500
            try {
                $process.Refresh()
                $loaded = $process.Modules | Where-Object { $_.FileName -eq $installed } | Select-Object -First 1
            } catch {
                # The module list is not readable while the process starts.
            }
        }
        $exited = $process.HasExited
        # A component that is mapped and then crashes foobar2000 or hangs its
        # startup must not pass: it has to stay up a while, and close below
        # as a user would close it.
        if ($loaded -and -not $exited) {
            $stayedUp = -not $process.WaitForExit(3000)
        }
    } finally {
        # Close it as a user would, so its next start is a normal one; kill it
        # only if it does not exit.
        if (-not $process.HasExited) {
            # The main window may not exist yet right after start; ask again
            # until it does.
            $closeBy = (Get-Date).AddSeconds(15)
            while (-not $process.HasExited -and (Get-Date) -lt $closeBy) {
                $process.Refresh()
                if ($process.CloseMainWindow()) { $closeAccepted = $true }
                $null = $process.WaitForExit(1000)
            }
            if (-not $process.WaitForExit(0)) {
                $killed = $true
                Stop-Process -Id $process.Id -Force
                $process.WaitForExit(5000) | Out-Null
                Remove-Item -LiteralPath (Join-Path $root "profile\running") -Force -ErrorAction SilentlyContinue
            }
        }
        # Bridges this run's foobar2000 started, and no others: new since the
        # start, children of that foobar2000, run from its test copy.
        $bridgeExe = Join-Path $target "librespot-bridge.exe"
        Get-CimInstance Win32_Process -Filter "Name = 'librespot-bridge.exe'" |
            Where-Object {
                $_.ProcessId -notin $before -and $_.ParentProcessId -eq $process.Id -and
                $_.ExecutablePath -and [string]::Equals($_.ExecutablePath, $bridgeExe, [StringComparison]::OrdinalIgnoreCase)
            } |
            ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
        Start-Sleep -Milliseconds 500
        Remove-Item -LiteralPath $isolated -Recurse -Force -ErrorAction SilentlyContinue
    }

    if ($process.HasExited) { $exitCode = $process.ExitCode }
    if ($loaded -and $stayedUp -and -not $killed -and $closeAccepted -and $exitCode -eq 0) {
        return [pscustomobject]@{ Arch = $arch; Pass = $true; Detail = "loaded $dll $version, closed normally" }
    }
    # ExitCode is an Int32: X8 prints a crash code such as -1073741819 as
    # 0xC0000005.
    $code = if ($null -eq $exitCode) { "unknown" } else { "0x{0:X8}" -f [int]$exitCode }
    $why = if ($loaded -and -not $stayedUp) { "foobar2000 exited right after loading it (exit code $code)" }
           elseif ($loaded -and $killed) { "loaded, but foobar2000 did not close and was killed" }
           elseif ($loaded -and -not $closeAccepted) { "loaded, but foobar2000 took no close request (exit code $code)" }
           elseif ($loaded) { "loaded, but foobar2000 closed with exit code $code" }
           elseif ($exited) { "foobar2000 exited" }
           else { "not loaded after $TimeoutSec s" }
    return [pscustomobject]@{ Arch = $arch; Pass = $false; Detail = "$dll $version $why" }
}

Write-Host "Package: $Package"
$results = foreach ($arch in "x86", "x64") { Test-Load $arch }
foreach ($r in $results) {
    $status = if ($r.Pass) { "PASS" } else { "FAIL" }
    Write-Host ("{0}  foobar2000 {1}: {2}" -f $status, $r.Arch, $r.Detail)
}
if ($results | Where-Object { -not $_.Pass }) { exit 1 }
Write-Host "Loads in 32-bit and 64-bit foobar2000"
