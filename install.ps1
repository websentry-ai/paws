<# : install.cmd is this same file: cmd runs the lines below, which hand the file to PowerShell, which skips them.
@echo off
setlocal
if not "%~1"=="" set "PAWS_VERSION=%~1"
set "PAWS_INSTALL_SCRIPT=%~f0"
set "PAWS_INSTALL_EXIT=1"
"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -ExecutionPolicy Bypass -Command "& ([scriptblock]::Create([IO.File]::ReadAllText($env:PAWS_INSTALL_SCRIPT)))"
exit /b %ERRORLEVEL%
#>

# Installs unbound-paws (the paws CLI and its Claude Code and Codex hook) on Windows, as install.sh does on macOS and
# Linux:
#
#   irm https://paws.getunbound.ai/install.ps1 | iex                                                   # PowerShell
#   curl -fsSL https://paws.getunbound.ai/install.cmd -o install.cmd && install.cmd && del install.cmd  # cmd
#
# The site redirects to the copies attached to the latest GitHub release. install.cmd is this file under another name:
# its first lines are a batch script that runs the rest in Windows PowerShell. A given version: `install.cmd 0.5.1`
# in cmd, or $env:PAWS_VERSION = "0.5.1" before the PowerShell line.
#
# It downloads the release zip for this CPU from GitHub, checks it against the release's checksums.txt (and, when
# cosign is installed, that file's Sigstore signature), installs the binary as
# %USERPROFILE%\.local\bin\unbound-paws.exe and, if that folder isn't on your PATH, adds it to your user PATH. It needs
# no admin rights. It never touches Claude Code's settings: run `unbound-paws init` (this repo) or
# `unbound-paws init --global` (every repo) yourself. Run it again to upgrade.
#
# PAWS_VERSION          the version to install (install.cmd's argument wins)
# PAWS_INSTALL_DIR      install somewhere else (PATH is then left to you)
# PAWS_DOWNLOAD_BASE    a mirror holding the same release assets (needs a version)
# PAWS_NO_MODIFY_PATH=1 never edit the user PATH

& {
  $ErrorActionPreference = 'Stop'
  # Windows PowerShell redraws its progress bar for every chunk, which makes a download many times slower.
  $ProgressPreference = 'SilentlyContinue'
  $repo = 'websentry-ai/paws'

  function Fail([string]$msg) { throw $msg }

  # Downloads go to memory, not to a folder: %TEMP% is the user's own, and a file there could change between the check
  # and the install.
  function Get-Bytes([string]$url) {
    $web = New-Object Net.WebClient
    $web.Headers['User-Agent'] = 'unbound-paws-installer'
    try { return , $web.DownloadData($url) } catch { Fail "download failed: $url" } finally { $web.Dispose() }
  }

  # Is $a (x.y.z[-pre]) newer than $b? Semver order, as install.sh: 0.4.0 > 0.4.0-rc.10 > 0.4.0-rc.9.
  function Test-Newer([string]$a, [string]$b) {
    $ca, $ra = $a.Split('-', 2)
    $cb, $rb = $b.Split('-', 2)
    $x = $ca.Split('.'); $y = $cb.Split('.')
    for ($i = 0; $i -lt 3; $i++) {
      if ([long]$x[$i] -ne [long]$y[$i]) { return [long]$x[$i] -gt [long]$y[$i] }
    }
    if ($ra -ceq $rb) { return $false }
    if (-not $ra -or -not $rb) { return -not $ra }
    $p = $ra.Split('.'); $q = $rb.Split('.')
    for ($i = 0; $i -lt [Math]::Min($p.Count, $q.Count); $i++) {
      if ($p[$i] -ceq $q[$i]) { continue }
      $pn = $p[$i] -match '^[0-9]+$'; $qn = $q[$i] -match '^[0-9]+$'
      if ($pn -and $qn) { return [long]$p[$i] -gt [long]$q[$i] }
      if ($pn -ne $qn) { return $qn } # a number ranks below letters (rc.2 < rc.1a)
      return [string]::CompareOrdinal($p[$i], $q[$i]) -gt 0
    }
    return $p.Count -gt $q.Count
  }

  # Writes $bytes to $dest, staged in $dest's own folder. Windows can't replace a running .exe but can rename it: the old
  # one moves aside (a hook mid-run keeps using it), as `unbound-paws init` and the npm package do.
  function Install-Exe([byte[]]$bytes, [string]$dest) {
    $staged = "$dest.$PID.new"
    [IO.File]::WriteAllBytes($staged, $bytes)
    if ([IO.File]::Exists($dest)) {
      try { [IO.File]::Delete("$dest.old") } catch { [IO.File]::Move("$dest.old", "$dest.old.$PID") } # still running
      [IO.File]::Move($dest, "$dest.old")
      try { [IO.File]::Move($staged, $dest) }
      catch { [IO.File]::Move("$dest.old", $dest); [IO.File]::Delete($staged); throw }
      try { [IO.File]::Delete("$dest.old") } catch {} # in use: the next install clears it
    } else {
      [IO.File]::Move($staged, $dest)
    }
  }

  function Get-Version([string]$exe) {
    try { $out = & $exe version 2>$null } catch { return '' }
    return ("$out".Trim() -replace '^paws ', '')
  }

  function Get-NormalPath([string]$p) { [Environment]::ExpandEnvironmentVariables($p).Trim().TrimEnd('\') }

  function Test-InPath([string]$dir, [string]$list) {
    foreach ($p in "$list".Split(';')) { if ($p -and (Get-NormalPath $p) -eq (Get-NormalPath $dir)) { return $true } }
    return $false
  }

  try {
    $version = if ($args.Count -gt 0 -and $args[0]) { [string]$args[0] } else { [string]$env:PAWS_VERSION }
    if ($version -and $version -notmatch '^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$') {
      Fail 'usage: install.ps1 [VERSION]  (e.g. 0.3.1), or set PAWS_VERSION'
    }
    $version = $version -replace '^v', ''

    # The OS's CPU, not this process's: an x64 PowerShell emulated on ARM64 Windows still wants the arm64 build.
    $cpu = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' -ErrorAction SilentlyContinue).PROCESSOR_ARCHITECTURE
    if (-not $cpu) { $cpu = $env:PROCESSOR_ARCHITECTURE }
    switch ($cpu) {
      'AMD64' { $arch = 'amd64' }
      'ARM64' { $arch = 'arm64' }
      default { Fail "no build for CPU $cpu" }
    }
    # Windows PowerShell 5.1 on an older .NET may not offer TLS 1.2, which GitHub requires.
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    if (-not $version) {
      if ($env:PAWS_DOWNLOAD_BASE) { Fail 'PAWS_DOWNLOAD_BASE needs a version (an argument or PAWS_VERSION)' }
      $tag = ''
      try {
        $req = [Net.WebRequest]::Create("https://github.com/$repo/releases/latest")
        $req.Method = 'HEAD'
        $req.UserAgent = 'unbound-paws-installer'
        $resp = $req.GetResponse()
        $tag = $resp.ResponseUri.AbsolutePath.TrimEnd('/')
        $resp.Close()
      } catch {}
      $version = $tag -replace '^.*/v', ''
      if ($version -notmatch '^[0-9]+\.[0-9]+\.[0-9]+') { Fail "couldn't find the latest release (got '$tag')" }
    }
    $base = if ($env:PAWS_DOWNLOAD_BASE) { $env:PAWS_DOWNLOAD_BASE.TrimEnd('/') } else { "https://github.com/$repo/releases/download/v$version" }
    $asset = "paws_${version}_windows_$arch.zip"

    Write-Host "Downloading unbound-paws $version (windows/$arch)..."
    $zipBytes = Get-Bytes "$base/$asset"
    $sumsBytes = Get-Bytes "$base/checksums.txt"

    # The sha256 check below only proves the zip matches checksums.txt from the same place. With cosign installed,
    # also check that checksums.txt was signed by this repo's release workflow on main (docs/releases.md). Releases
    # after 0.5.2 ship the signature, so from GitHub it must be there; a mirror may not carry it.
    # An elevated (administrator) shell runs nothing from a folder the user's own programs can write: not cosign from
    # PATH, and not the binaries below.
    $admin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    if ($admin -and (Get-Command cosign -ErrorAction SilentlyContinue)) {
      Write-Host 'Skipped the Sigstore check in an elevated shell, which must not run cosign from PATH; checking the sha256 only.'
    } elseif (Get-Command cosign -ErrorAction SilentlyContinue) {
      $bundle = 'checksums.txt.sigstore.json'
      $bundleBytes = $null
      try { $bundleBytes = Get-Bytes "$base/$bundle" } catch {}
      if ($bundleBytes) {
        # cosign reads files: the same bytes this script checks below, in a folder of their own.
        $tmp = Join-Path ([IO.Path]::GetTempPath()) ('unbound-paws-' + [Guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $tmp | Out-Null
        try {
          [IO.File]::WriteAllBytes("$tmp\checksums.txt", $sumsBytes)
          [IO.File]::WriteAllBytes("$tmp\$bundle", $bundleBytes)
          $ErrorActionPreference = 'Continue' # cosign writes to stderr; Windows PowerShell would stop on that
          $out = & cosign verify-blob --bundle "$tmp\$bundle" `
            --certificate-identity "https://github.com/$repo/.github/workflows/ci.yml@refs/heads/main" `
            --certificate-oidc-issuer https://token.actions.githubusercontent.com "$tmp\checksums.txt" 2>&1 | Out-String
          $ok = $LASTEXITCODE -eq 0
          $ErrorActionPreference = 'Stop'
        } finally {
          Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
        }
        if (-not $ok) { Fail "checksums.txt failed its Sigstore signature check: $($out.Trim())" }
        Write-Host 'Verified the Sigstore signature on checksums.txt.'
      } elseif (-not $env:PAWS_DOWNLOAD_BASE -and (Test-Newer $version '0.5.2')) {
        Fail "download failed: $base/$bundle (every release after 0.5.2 is signed)"
      } else {
        Write-Host 'No Sigstore signature for this download; checking the sha256 only.'
      }
    }
    $want = ''
    foreach ($line in [Text.Encoding]::UTF8.GetString($sumsBytes).Split("`n")) {
      $f = -split $line
      if ($f.Count -eq 2 -and $f[1] -ceq $asset) { $want = $f[0].ToLowerInvariant() }
    }
    if (-not $want) { Fail "$asset isn't listed in checksums.txt" }
    $sha = [Security.Cryptography.SHA256]::Create()
    $got = ([BitConverter]::ToString($sha.ComputeHash($zipBytes)) -replace '-', '').ToLowerInvariant()
    $sha.Dispose()
    if ($got -ne $want) { Fail "checksum mismatch for ${asset}: want $want, got $got" }

    # paws.exe straight from the checked zip, in memory.
    Add-Type -AssemblyName System.IO.Compression
    $zip = [IO.Compression.ZipArchive]::new([IO.MemoryStream]::new($zipBytes), [IO.Compression.ZipArchiveMode]::Read)
    try {
      $entry = $zip.Entries | Where-Object { $_.FullName -ceq 'paws.exe' } | Select-Object -First 1
      if (-not $entry) { Fail "no paws.exe in $asset" }
      $exe = [IO.MemoryStream]::new()
      $stream = $entry.Open()
      try { $stream.CopyTo($exe) } finally { $stream.Dispose() }
      $exeBytes = $exe.ToArray()
    } finally { $zip.Dispose() }

    $defaultDir = Join-Path $env:USERPROFILE '.local\bin'
    $dir = if ($env:PAWS_INSTALL_DIR) { $env:PAWS_INSTALL_DIR } else { $defaultDir }
    # A relative folder is relative to this PowerShell location; .NET's file calls below would use the process's.
    $dir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($dir)
    New-Item -ItemType Directory -Force -Path $dir | Out-Null
    $target = Join-Path $dir 'unbound-paws.exe'
    Install-Exe $exeBytes $target
    # The version comes from the checked download, not from running the binary: an elevated installer must not run a
    # file the user's own programs can replace.
    Write-Host "Installed paws $version at $target"

    # `unbound-paws init` run before the folder was on PATH copied the binary for the hook; keep that copy current
    # too. As the npm package does: only a newer release (or a copy that no longer runs) replaces it, never an older
    # pinned one, a source build (a version with "dev" in it) is left alone, and so is everything in an elevated
    # shell, which would run a binary the user's own programs can replace. PAWS_HOME counts only when absolute.
    $pawsHome = if ($env:PAWS_HOME -match '^([A-Za-z]:[\\/]|[\\/]{2})') { $env:PAWS_HOME } else { Join-Path $env:USERPROFILE '.paws' }
    $copy = Join-Path $pawsHome 'bin\paws.exe'
    $item = Get-Item -LiteralPath $copy -Force -ErrorAction SilentlyContinue
    if ($item -and -not $item.PSIsContainer -and -not ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
      if ($admin) {
        Write-Host "Left the hook's copy at $copy alone in an elevated shell; run the installer again in a normal one."
      } else {
        $current = Get-Version $copy
        if (-not $current -or ($current -notmatch 'dev' -and (Test-Newer $version $current))) {
          Install-Exe $exeBytes $copy
          Write-Host "Updated the hook's copy at $copy"
        }
      }
    }

    $userEnv = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
    $userPath = [string]$userEnv.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
    # Only the saved user and machine PATH count: a folder that this shell alone put on PATH (a Git Bash rc file) is
    # missing from a new CMD or PowerShell window.
    $machinePath = [string](Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment' -ErrorAction SilentlyContinue).Path
    if (-not (Test-InPath $dir $userPath) -and -not (Test-InPath $dir $machinePath)) {
      if ($dir -eq $defaultDir -and $env:PAWS_NO_MODIFY_PATH -ne '1') {
        $kind = if ($userPath) { $userEnv.GetValueKind('Path') } else { [Microsoft.Win32.RegistryValueKind]::ExpandString }
        $userEnv.SetValue('Path', ($(if ($userPath) { $userPath.TrimEnd(';') + ';' }) + $dir), $kind)
        # Setting a variable through .NET tells Explorer and other programs that the environment changed, so a new
        # terminal sees the new PATH. Writing the registry directly keeps the value's type and any %VARIABLES% in it.
        [Environment]::SetEnvironmentVariable('PAWS_INSTALL_REFRESH', '1', 'User')
        [Environment]::SetEnvironmentVariable('PAWS_INSTALL_REFRESH', $null, 'User')
        if (-not (Test-InPath $dir $env:Path)) { $env:Path = $env:Path.TrimEnd(';') + ';' + $dir }
        Write-Host "Added $dir to your user PATH. Open a new terminal to use unbound-paws."
      } else {
        Write-Host "$dir isn't on your PATH; add it to run unbound-paws by name."
      }
    } elseif (-not (Test-InPath $dir $env:Path)) {
      $env:Path = $env:Path.TrimEnd(';') + ';' + $dir # saved on PATH since this terminal opened
    }
    $userEnv.Close()
    # An earlier unbound-paws on PATH (often npm's) is the one a terminal runs.
    if (Test-InPath $dir $env:Path) {
      foreach ($p in $env:Path.Split(';')) {
        if (-not $p) { continue }
        if (Test-InPath $dir $p) { break }
        $other = Get-ChildItem -LiteralPath (Get-NormalPath $p) -Filter 'unbound-paws.*' -ErrorAction SilentlyContinue |
          Where-Object { $_.Extension -in '.exe', '.cmd', '.bat', '.ps1' } | Select-Object -First 1
        if ($other) {
          Write-Host "Note: $($other.FullName) comes first on your PATH, so unbound-paws runs that copy. Remove it (npm rm -g unbound-paws for npm's), or put $dir before it."
          break
        }
      }
    }

    Write-Host ''
    Write-Host 'Next, turn paws on:'
    Write-Host '  unbound-paws init --global   # every project'
    Write-Host '  unbound-paws init            # just this repo'
  } catch {
    # Write-Host, like every other message here: it reaches the console, and a `*>` redirect, which the host's own
    # error line would skip.
    Write-Host "unbound-paws install: $($_.Exception.Message)" -ForegroundColor Red
    # install.cmd and install.sh run this in a PowerShell of its own, which exits non-zero so `&&` after it stops.
    # Under `irm | iex` it runs in your session, which must stay open.
    if ($env:PAWS_INSTALL_EXIT) { exit 1 }
    return
  }
  if ($env:PAWS_INSTALL_EXIT) { exit 0 }
} @args
