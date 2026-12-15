param(
    [string]$Version = "",
    [string]$InstallDir = "",
    [switch]$FromSource,
    [switch]$NoDesktop,
    [switch]$NoShortcuts,
    [switch]$NoPath,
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

function Get-GitHubToken {
    if ($env:GH_TOKEN) { return $env:GH_TOKEN }
    if ($env:GITHUB_TOKEN) { return $env:GITHUB_TOKEN }
    return ""
}

function Get-AuthHeaders {
    param([string]$Accept = "")
    $headers = @{ "User-Agent" = "msgprune-installer" }
    $token = Get-GitHubToken
    if ($token) {
        $headers["Authorization"] = "Bearer $token"
    }
    if ($Accept) {
        $headers["Accept"] = $Accept
    }
    return $headers
}

function Normalize-Tag {
    param([string]$Requested)
    if (-not $Requested) { return "" }
    if ($Requested.StartsWith("v")) { return $Requested }
    return "v$Requested"
}

function Find-LocalSourceRoot {
    $candidates = @()
    if ($PSScriptRoot) {
        $parent = Split-Path -Path $PSScriptRoot -Parent
        if ($parent) { $candidates += $parent }
    }
    $cwd = (Get-Location).Path
    if ($cwd) { $candidates += $cwd }

    foreach ($dir in $candidates) {
        $goMod = Join-Path $dir "go.mod"
        $mainGo = Join-Path $dir "cmd\msgprune\main.go"
        if ((Test-Path -LiteralPath $goMod) -and (Test-Path -LiteralPath $mainGo)) {
            try {
                $firstLine = Get-Content -LiteralPath $goMod -TotalCount 1
                if ($firstLine -and $firstLine -match 'android-messages-pruning') {
                    return $dir
                }
            } catch {
                # Ignore unreadable go.mod and continue checking
            }
        }
    }
    return ""
}

function Find-GoExe {
    $cmd = Get-Command go -ErrorAction SilentlyContinue
    if ($cmd -and $cmd.Source) {
        return $cmd.Source
    }

    $candidates = @()
    if ($env:USERPROFILE) {
        $sdkDir = Join-Path $env:USERPROFILE "sdk"
        if (Test-Path -LiteralPath $sdkDir) {
            $sdkMatches = @(Get-ChildItem -LiteralPath $sdkDir -Directory -Filter "go*" -ErrorAction SilentlyContinue | Sort-Object Name -Descending)
            foreach ($d in $sdkMatches) {
                $candidates += (Join-Path $d.FullName "go\bin\go.exe")
                $candidates += (Join-Path $d.FullName "bin\go.exe")
            }
        }
    }
    if ($env:ProgramFiles) {
        $candidates += (Join-Path $env:ProgramFiles "Go\bin\go.exe")
    }
    if ($env:LOCALAPPDATA) {
        $candidates += (Join-Path $env:LOCALAPPDATA "Programs\Go\bin\go.exe")
    }

    foreach ($path in $candidates) {
        if (Test-Path -LiteralPath $path) {
            return $path
        }
    }
    return ""
}

function Get-ExpectedHash {
    param(
        [string]$SumsPath,
        [string]$AssetName
    )
    foreach ($line in Get-Content -LiteralPath $SumsPath) {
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

function Download-ReleaseViaRest {
    param(
        [string]$RequestedVersion,
        [string]$Arch,
        [string]$TempDir
    )
    $headers = Get-AuthHeaders -Accept "application/vnd.github+json"
    $apiUrl = if ($RequestedVersion) {
        $norm = Normalize-Tag -Requested $RequestedVersion
        "https://api.github.com/repos/$Repo/releases/tags/$norm"
    } else {
        "https://api.github.com/repos/$Repo/releases/latest"
    }

    $release = Invoke-RestMethod -Uri $apiUrl -Headers $headers
    if (-not $release -or -not $release.PSObject.Properties["tag_name"] -or -not $release.tag_name) {
        throw "Could not determine the msgprune release tag from $apiUrl."
    }

    $tag = [string]$release.tag_name
    $assetName = "msgprune-$tag-windows-$Arch.zip"
    $zipPath = Join-Path $TempDir $assetName
    $sumsPath = Join-Path $TempDir "SHA256SUMS.txt"
    $baseUrl = "https://github.com/$Repo/releases/download/$tag"

    $token = Get-GitHubToken
    $assetApiUrl = ""
    $sumsApiUrl = ""
    if ($token -and $release.PSObject.Properties["assets"] -and $release.assets) {
        foreach ($a in $release.assets) {
            if ($a.name -eq $assetName) { $assetApiUrl = [string]$a.url }
            if ($a.name -eq "SHA256SUMS.txt") { $sumsApiUrl = [string]$a.url }
        }
    }

    Write-Host "Downloading msgprune $tag ($Arch)..."
    if ($assetApiUrl -and $sumsApiUrl) {
        $dlHeaders = Get-AuthHeaders -Accept "application/octet-stream"
        Invoke-WebRequest -Uri $assetApiUrl -OutFile $zipPath -Headers $dlHeaders -UseBasicParsing
        Invoke-WebRequest -Uri $sumsApiUrl -OutFile $sumsPath -Headers $dlHeaders -UseBasicParsing
    } else {
        $dlHeaders = @{ "User-Agent" = "msgprune-installer" }
        Invoke-WebRequest -Uri "$baseUrl/$assetName" -OutFile $zipPath -Headers $dlHeaders -UseBasicParsing
        Invoke-WebRequest -Uri "$baseUrl/SHA256SUMS.txt" -OutFile $sumsPath -Headers $dlHeaders -UseBasicParsing
    }

    return @{
        Tag       = $tag
        AssetName = $assetName
        ZipPath   = $zipPath
        SumsPath  = $sumsPath
    }
}

function Download-ReleaseViaGhCli {
    param(
        [string]$RequestedVersion,
        [string]$Arch,
        [string]$TempDir
    )
    $ghCmd = Get-Command gh -ErrorAction SilentlyContinue
    if (-not $ghCmd) { return $null }

    $viewArgs = @("release", "view")
    if ($RequestedVersion) {
        $viewArgs += (Normalize-Tag -Requested $RequestedVersion)
    }
    $viewArgs += @("--repo", $Repo, "--json", "tagName", "--jq", ".tagName")

    $tagOut = ""
    try {
        $rawOut = & $ghCmd.Source @viewArgs 2>$null
        if ($LASTEXITCODE -ne 0 -or -not $rawOut) { return $null }
        $tagOut = ([string]($rawOut | Select-Object -First 1)).Trim()
    } catch {
        return $null
    }
    if (-not $tagOut) { return $null }

    $assetName = "msgprune-$tagOut-windows-$Arch.zip"
    Write-Host "Downloading msgprune $tagOut ($Arch) via GitHub CLI..."
    try {
        & $ghCmd.Source release download $tagOut --repo $Repo --dir $TempDir --pattern $assetName --pattern "SHA256SUMS.txt" --clobber 2>$null | Out-Null
        if ($LASTEXITCODE -ne 0) { return $null }
    } catch {
        return $null
    }

    $zipPath = Join-Path $TempDir $assetName
    $sumsPath = Join-Path $TempDir "SHA256SUMS.txt"
    if (-not (Test-Path -LiteralPath $zipPath) -or -not (Test-Path -LiteralPath $sumsPath)) {
        return $null
    }

    return @{
        Tag       = $tagOut
        AssetName = $assetName
        ZipPath   = $zipPath
        SumsPath  = $sumsPath
    }
}

function Build-FromLocalSource {
    param(
        [string]$SourceRoot,
        [string]$GoExe,
        [string]$TempDir
    )
    $builtExe = Join-Path $TempDir "msgprune.exe"
    Write-Host "Building msgprune from local source ($SourceRoot)..."

    $prevCgo = $env:CGO_ENABLED
    $hadCgo = Test-Path Env:CGO_ENABLED
    Push-Location -LiteralPath $SourceRoot
    try {
        $env:CGO_ENABLED = "0"
        & $GoExe build -trimpath -ldflags "-s -w" -o $builtExe ./cmd/msgprune
        if ($LASTEXITCODE -ne 0) {
            throw "go build failed with exit code $LASTEXITCODE."
        }
    } finally {
        Pop-Location
        if ($hadCgo) {
            $env:CGO_ENABLED = $prevCgo
        } else {
            Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
        }
    }

    if (-not (Test-Path -LiteralPath $builtExe) -or (Get-Item -LiteralPath $builtExe).Length -le 0) {
        throw "Local build did not produce a valid msgprune.exe."
    }

    $label = "local source"
    try {
        $verLine = (& $builtExe version 2>$null | Select-Object -First 1)
        if ($verLine) {
            $trimmed = ([string]$verLine).Trim()
            if ($trimmed.StartsWith("msgprune ")) {
                $label = $trimmed.Substring(9).Trim() + " (local build)"
            }
        }
    } catch {
        # Keep default label
    }

    return @{
        ExePath = $builtExe
        Label   = $label
    }
}

function Install-BinaryFile {
    param(
        [string]$SourceExe,
        [string]$TargetExe
    )
    $dir = Split-Path -Path $TargetExe -Parent
    New-Item -ItemType Directory -Path $dir -Force | Out-Null

    try {
        Copy-Item -LiteralPath $SourceExe -Destination $TargetExe -Force
    } catch {
        if (-not (Test-Path -LiteralPath $TargetExe)) {
            throw
        }
        $backupExe = "$TargetExe.old"
        Remove-Item -LiteralPath $backupExe -Force -ErrorAction SilentlyContinue
        Move-Item -LiteralPath $TargetExe -Destination $backupExe -Force
        Copy-Item -LiteralPath $SourceExe -Destination $TargetExe -Force
        Remove-Item -LiteralPath $backupExe -Force -ErrorAction SilentlyContinue
    }
}

function Add-ToUserPath {
    param([string]$Dir)
    $normDir = $Dir.TrimEnd('\')
    $current = [Environment]::GetEnvironmentVariable("Path", "User")
    $entries = @()
    if ($current) {
        $entries = @($current.Split(';') | Where-Object { $_ -and $_.Trim() -ne "" })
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
    $sessionEntries = @(($env:Path -split ';') | Where-Object { $_ -and $_.Trim() -ne "" })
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
if (-not $InstallDir) {
    $InstallDir = Join-Path $env:LOCALAPPDATA "Programs\msgprune"
}
$TargetExe = Join-Path $InstallDir "msgprune.exe"

$TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ("msgprune-install-" + [System.Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null

try {
    $SourceExe = ""
    $InstalledLabel = ""

    if ($FromSource) {
        $SourceRoot = Find-LocalSourceRoot
        if (-not $SourceRoot) {
            throw "Could not find a local msgprune source checkout (go.mod + cmd\msgprune\main.go)."
        }
        $GoExe = Find-GoExe
        if (-not $GoExe) {
            throw "Go is required for -FromSource, but go.exe was not found on PATH."
        }
        $built = Build-FromLocalSource -SourceRoot $SourceRoot -GoExe $GoExe -TempDir $TempDir
        $SourceExe = $built.ExePath
        $InstalledLabel = $built.Label
    } else {
        $releaseDownload = $null
        try {
            $releaseDownload = Download-ReleaseViaRest -RequestedVersion $Version -Arch $Arch -TempDir $TempDir
        } catch {
            $releaseDownload = Download-ReleaseViaGhCli -RequestedVersion $Version -Arch $Arch -TempDir $TempDir
        }

        if ($releaseDownload) {
            Write-Host "Verifying SHA-256 checksum..."
            $ExpectedHash = Get-ExpectedHash -SumsPath $releaseDownload.SumsPath -AssetName $releaseDownload.AssetName
            $ActualHash = (Get-FileHash -LiteralPath $releaseDownload.ZipPath -Algorithm SHA256).Hash.ToLowerInvariant()
            if ($ActualHash -ne $ExpectedHash) {
                throw "SHA-256 mismatch for $($releaseDownload.AssetName): expected $ExpectedHash, got $ActualHash."
            }

            $ExtractDir = Join-Path $TempDir "extract"
            Expand-Archive -LiteralPath $releaseDownload.ZipPath -DestinationPath $ExtractDir -Force
            $FoundExe = Get-ChildItem -LiteralPath $ExtractDir -Filter "msgprune.exe" -Recurse | Select-Object -First 1
            if (-not $FoundExe) {
                throw "msgprune.exe was not found inside $($releaseDownload.AssetName)."
            }
            $SourceExe = $FoundExe.FullName
            $InstalledLabel = $releaseDownload.Tag
        } else {
            $SourceRoot = Find-LocalSourceRoot
            $GoExe = Find-GoExe
            if (-not $Version -and $SourceRoot -and $GoExe) {
                Write-Host "No published GitHub release reachable for $Repo yet - building from local source..."
                $built = Build-FromLocalSource -SourceRoot $SourceRoot -GoExe $GoExe -TempDir $TempDir
                $SourceExe = $built.ExePath
                $InstalledLabel = $built.Label
            } else {
                throw "No published GitHub release was found for $Repo (https://github.com/$Repo/releases). Either no v* release tag has finished building on GitHub yet, or the repository is private (sign in with 'gh auth login' or set GH_TOKEN, or run .\scripts\install.ps1 -FromSource inside a local checkout with Go installed)."
            }
        }
    }

    Install-BinaryFile -SourceExe $SourceExe -TargetExe $TargetExe

    if (-not $NoPath) {
        Add-ToUserPath -Dir $InstallDir
    }

    if (-not $NoShortcuts) {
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
    }

    Write-Host ""
    Write-Host "Installed msgprune $InstalledLabel to $TargetExe"

    if (-not $NoLaunch) {
        Write-Host "Launching msgprune..."
        Start-Process -FilePath $TargetExe -WorkingDirectory $InstallDir
    }
} finally {
    if (Test-Path -LiteralPath $TempDir) {
        Remove-Item -LiteralPath $TempDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
