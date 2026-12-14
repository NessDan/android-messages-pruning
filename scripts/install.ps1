param(
    [string]$Version = "",
    [string]$InstallDir = "",
    [switch]$NoDesktop,
    [switch]$NoLaunch
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

$Repo = "NessDan/android-messages-pruning"
$ProgressPreference = "SilentlyContinue"

try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 -bor [Net.SecurityProtocolType]::Tls13
} catch {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
}

function Get-WindowsArch {
    try {
        $arch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
        switch ($arch) {
            "x64"   { return "amd64" }
            "arm64" { return "arm64" }
        }
    } catch {
        # Fallback to environment variables on older PowerShell/.NET builds
    }

    $raw = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    switch ($raw.ToUpperInvariant()) {
        "AMD64" { return "amd64" }
        "ARM64" { return "arm64" }
        default { throw "Unsupported Windows architecture: $raw (msgprune builds for amd64 and arm64)." }
    }
}

function Resolve-ReleaseTag {
    param([string]$Requested)
    if ($Requested) {
        if ($Requested.StartsWith("v")) { return $Requested }
        return "v$Requested"
    }
    $headers = @{ "User-Agent" = "msgprune-installer" }
    $apiUrl = "https://api.github.com/repos/$Repo/releases/latest"
    $release = Invoke-RestMethod -Uri $apiUrl -Headers $headers
    if (-not $release.tag_name) {
        throw "Could not determine the latest msgprune release from $apiUrl."
    }
    return [string]$release.tag_name
}

function Get-ExpectedHash {
    param(
        [string]$SumsPath,
        [string]$AssetName
    )
    foreach ($line in Get-Content -Path $SumsPath) {
        $trimmed = $line.Trim()
        if (-not $trimmed) { continue }
        if ($trimmed -match '^([0-9a-fA-F]{64})\s+\*?(.+)$') {
            $hash = $Matches[1].ToLowerInvariant()
            $file = $Matches[2].Trim()
            if ($file -eq $AssetName) {
                return $hash
            }
        }
    }
    throw "Checksum for $AssetName was not found in SHA256SUMS.txt."
}

function Add-ToUserPath {
    param([string]$Dir)
    $normDir = $Dir.TrimEnd('\')
    $current = [Environment]::GetEnvironmentVariable("Path", "User")
    $entries = @()
    if ($current) {
        $entries = $current.Split(';') | Where-Object { $_ -and $_.Trim() -ne "" }
    }
    $exists = $false
    foreach ($entry in $entries) {
        if ($entry.Trim().TrimEnd('\').Equals($normDir, [System.StringComparison]::OrdinalIgnoreCase)) {
            $exists = $true
            break
        }
    }
    if (-not $exists) {
        $updated = if ($entries.Count -gt 0) { ($entries + $Dir) -join ';' } else { $Dir }
        [Environment]::SetEnvironmentVariable("Path", $updated, "User")
        Write-Host "Added $Dir to your User PATH."
    }
    $sessionEntries = ($env:Path -split ';') | Where-Object { $_ -and $_.Trim() -ne "" }
    $inSession = $false
    foreach ($entry in $sessionEntries) {
        if ($entry.Trim().TrimEnd('\').Equals($normDir, [System.StringComparison]::OrdinalIgnoreCase)) {
            $inSession = $true
            break
        }
    }
    if (-not $inSession) {
        $env:Path = "$Dir;$env:Path"
    }
}

function New-AppShortcut {
    param(
        [string]$ShortcutPath,
        [string]$TargetPath,
        [string]$WorkingDirectory
    )
    $parent = Split-Path -Path $ShortcutPath -Parent
    if ($parent -and -not (Test-Path -LiteralPath $parent)) {
        New-Item -ItemType Directory -Path $parent -Force | Out-Null
    }
    $shell = New-Object -ComObject WScript.Shell
    $shortcut = $shell.CreateShortcut($ShortcutPath)
    $shortcut.TargetPath = $TargetPath
    $shortcut.WorkingDirectory = $WorkingDirectory
    $shortcut.Description = "msgprune - free up space in Google Messages"
    $shortcut.IconLocation = "$TargetPath,0"
    $shortcut.Save()
}

$Arch = Get-WindowsArch
$Tag = Resolve-ReleaseTag -Requested $Version
$AssetName = "msgprune-$Tag-windows-$Arch.zip"
$BaseUrl = "https://github.com/$Repo/releases/download/$Tag"
$AssetUrl = "$BaseUrl/$AssetName"
$SumsUrl = "$BaseUrl/SHA256SUMS.txt"

if (-not $InstallDir) {
    $InstallDir = Join-Path $env:LOCALAPPDATA "Programs\msgprune"
}
$TargetExe = Join-Path $InstallDir "msgprune.exe"

$TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("msgprune-install-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null

try {
    $ZipPath = Join-Path $TempDir $AssetName
    $SumsPath = Join-Path $TempDir "SHA256SUMS.txt"
    $ExtractDir = Join-Path $TempDir "extract"
    $Headers = @{ "User-Agent" = "msgprune-installer" }

    Write-Host "Downloading msgprune $Tag ($Arch)..."
    Invoke-WebRequest -Uri $AssetUrl -OutFile $ZipPath -Headers $Headers -UseBasicParsing
    Invoke-WebRequest -Uri $SumsUrl -OutFile $SumsPath -Headers $Headers -UseBasicParsing

    Write-Host "Verifying SHA-256 checksum..."
    $ExpectedHash = Get-ExpectedHash -SumsPath $SumsPath -AssetName $AssetName
    $ActualHash = (Get-FileHash -Path $ZipPath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($ActualHash -ne $ExpectedHash) {
        throw "SHA-256 mismatch for ${AssetName}: expected $ExpectedHash, got $ActualHash."
    }

    Expand-Archive -Path $ZipPath -DestinationPath $ExtractDir -Force
    $FoundExe = Get-ChildItem -Path $ExtractDir -Filter "msgprune.exe" -Recurse | Select-Object -First 1
    if (-not $FoundExe) {
        throw "msgprune.exe was not found inside $AssetName."
    }

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Copy-Item -Path $FoundExe.FullName -Destination $TargetExe -Force

    Add-ToUserPath -Dir $InstallDir

    $StartMenuPrograms = [Environment]::GetFolderPath("Programs")
    if (-not $StartMenuPrograms) {
        $StartMenuPrograms = Join-Path $env:APPDATA "Microsoft\Windows\Start Menu\Programs"
    }
    $StartMenuLink = Join-Path $StartMenuPrograms "msgprune.lnk"
    New-AppShortcut -ShortcutPath $StartMenuLink -TargetPath $TargetExe -WorkingDirectory $InstallDir
    Write-Host "Created Start Menu shortcut: $StartMenuLink"

    if (-not $NoDesktop) {
        $DesktopDir = [Environment]::GetFolderPath("Desktop")
        if ($DesktopDir -and (Test-Path -LiteralPath $DesktopDir)) {
            $DesktopLink = Join-Path $DesktopDir "msgprune.lnk"
            New-AppShortcut -ShortcutPath $DesktopLink -TargetPath $TargetExe -WorkingDirectory $InstallDir
            Write-Host "Created Desktop shortcut: $DesktopLink"
        }
    }

    Write-Host ""
    Write-Host "Installed msgprune $Tag to $TargetExe"

    if (-not $NoLaunch) {
        Write-Host "Launching msgprune..."
        Start-Process -FilePath $TargetExe -WorkingDirectory $InstallDir
    }
} finally {
    if (Test-Path -LiteralPath $TempDir) {
        Remove-Item -LiteralPath $TempDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
