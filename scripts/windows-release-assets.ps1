#Requires -Version 7.0
<#
.SYNOPSIS
Build and optionally upload the Windows-only assets for a Multica CN release.

.DESCRIPTION
Windows-only release packaging for the CN fork:
  - CLI zip archives for windows/amd64 and windows/arm64, in both the legacy
    (multica_windows_<arch>.zip) and versioned
    (multica-cli-<version>-windows-<arch>.zip) naming schemes.
  - checksums.txt covering the CLI archives, matching upstream's format.
  - Windows Desktop installers (x64 and arm64) plus their .blockmap files and
    electron-updater metadata (latest.yml / latest-arm64.yml).

The Desktop build intentionally overrides electron-builder's publish owner/repo
to the CN repository and builds with --publish never; this script uploads the
resulting files itself when -Upload is passed.
#>
[CmdletBinding()]
param(
    [string]$Tag = '',
    [string]$RepoRoot = '',
    [string]$OutputDir = '',
    [string]$GoExe = '',
    [string]$GitHubRepo = 'qiubin110-sys/multica-cn',
    [switch]$SkipInstall,
    [switch]$SkipCli,
    [switch]$SkipDesktop,
    [switch]$Upload,
    [switch]$AllowCheckout
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
Add-Type -AssemblyName System.IO.Compression.FileSystem

function Remove-Tree([string]$Path) {
    if (-not (Test-Path -LiteralPath $Path)) { return }
    for ($i = 0; $i -lt 8; $i++) {
        try {
            [System.IO.Directory]::Delete($Path, $true)
            return
        } catch {
            Start-Sleep -Milliseconds 400
        }
    }
    Remove-Item -LiteralPath $Path -Recurse -Force -ErrorAction Stop
}

function Resolve-7za {
    $candidates = @()
    try {
        $resolved = & node -e "console.log(require('7zip-bin').path7za)" 2>$null
        if ($LASTEXITCODE -eq 0 -and $resolved) { $candidates += $resolved.Trim() }
    } catch {}
    $pnpmRoot = Join-Path $Repo 'node_modules\.pnpm'
    if (Test-Path -LiteralPath $pnpmRoot) {
        Get-ChildItem -LiteralPath $pnpmRoot -Directory -Filter '7zip-bin@*' -ErrorAction SilentlyContinue |
            Sort-Object Name -Descending |
            ForEach-Object {
                $candidates += (Join-Path $_.FullName 'node_modules\7zip-bin\win\x64\7za.exe')
            }
    }
    foreach ($candidate in $candidates) {
        if ($candidate -and (Test-Path -LiteralPath $candidate)) { return $candidate }
    }
    throw "7za.exe not found under node_modules; cannot bootstrap winCodeSign cache."
}

function Ensure-WinCodeSignCache([string]$GoExe) {
    $cacheBase = if ($env:ELECTRON_BUILDER_CACHE) {
        $env:ELECTRON_BUILDER_CACHE
    } else {
        Join-Path $env:LOCALAPPDATA 'electron-builder\Cache'
    }
    $cacheRoot = Join-Path $cacheBase 'winCodeSign'
    # app-builder's Go downloader caches DownloadWinCodeSign() under
    # <cache>/winCodeSign/winCodeSign-2.6.0 and checks for that directory.
    $finalDir = Join-Path $cacheRoot 'winCodeSign-2.6.0'
    $legacyReady = (Test-Path -LiteralPath (Join-Path $finalDir 'rcedit-x64.exe')) -and
        (Test-Path -LiteralPath (Join-Path $finalDir 'rcedit-ia32.exe'))
    if (-not $legacyReady) {
        Write-Host '[cache] bootstrapping winCodeSign-2.6.0 cache (avoiding darwin symlink extraction failure)'
        New-Item -ItemType Directory -Path $cacheRoot -Force | Out-Null

        $archive = Join-Path $cacheRoot 'winCodeSign-2.6.0.7z'
        if (-not (Test-Path -LiteralPath $archive) -or (Get-Item -LiteralPath $archive).Length -eq 0) {
            $url = 'https://github.com/electron-userland/electron-builder-binaries/releases/download/winCodeSign-2.6.0/winCodeSign-2.6.0.7z'
            $curlArgs = @('--silent', '--show-error', '--fail', '--location', '--retry', '3', '--max-time', '300', '--output', $archive)
            if ($ProxyUrl) { $curlArgs = @('--proxy', $ProxyUrl) + $curlArgs }
            $curlArgs += $url
            & curl.exe @curlArgs
            if ($LASTEXITCODE -ne 0) { throw "Failed to download winCodeSign-2.6.0.7z (curl exit $LASTEXITCODE)" }
        }

        $sevenZip = Resolve-7za
        $tempDir = Join-Path $cacheRoot ("extract-" + [guid]::NewGuid().ToString('N').Substring(0, 8))
        New-Item -ItemType Directory -Path $tempDir -Force | Out-Null
        $extractOutput = & $sevenZip x -y -bd $archive "-o$tempDir" 2>&1
        # 7za exits 2 because the archive contains two darwin symlinks that a
        # non-elevated Windows user cannot create. rcedit and Windows tools are
        # still extracted correctly.
        if (-not (Test-Path -LiteralPath (Join-Path $tempDir 'rcedit-x64.exe'))) {
            throw "winCodeSign extraction failed: $($extractOutput | Out-String)"
        }
        if (Test-Path -LiteralPath $finalDir) { Remove-Tree -Path $finalDir }
        Move-Item -LiteralPath $tempDir -Destination $finalDir
        Write-Host "[cache] winCodeSign-2.6.0 ready at $finalDir"
    }

    # Legacy rcedit 1.x cannot rewrite resources on Electron's Windows ARM64
    # executable, and rcedit 2.0.0's UpdateResource call is flaky on Windows
    # (it intermittently fails with "Unable to commit changes", and can
    # corrupt the target on non-ASCII paths). Install rcedit 2.0.0 as the
    # real binary and build a tiny retry/copy wrapper to use it safely.
    $wrapperSource = Join-Path $Repo 'scripts\rcedit-wrapper\main.go'
    if (-not (Test-Path -LiteralPath $wrapperSource)) {
        throw "rcedit wrapper source not found: $wrapperSource"
    }
    $wrapperHash = (Get-FileHash -LiteralPath $wrapperSource -Algorithm SHA256).Hash.ToLowerInvariant()
    $wrapperMarker = Join-Path $cacheRoot 'rcedit-wrapper.sha256'
    $realX64 = Join-Path $finalDir 'rcedit-real-x64.exe'
    $wrapperExe = Join-Path $finalDir 'rcedit-x64.exe'
    $wrapperOk = (Test-Path -LiteralPath $realX64) -and
        (Test-Path -LiteralPath $wrapperExe) -and
        (Test-Path -LiteralPath $wrapperMarker) -and
        ((Get-Content -LiteralPath $wrapperMarker -Raw).Trim() -eq $wrapperHash)
    if (-not $wrapperOk) {
        Write-Host '[cache] installing rcedit 2.0.0 + retry wrapper for Windows ARM64 resource editing'
        $rceditZip = Join-Path $cacheRoot 'rcedit-windows-2_0_0.zip'
        if (-not (Test-Path -LiteralPath $rceditZip) -or (Get-Item -LiteralPath $rceditZip).Length -eq 0) {
            $url = 'https://github.com/electron-userland/electron-builder-binaries/releases/download/win-codesign@1.1.0/rcedit-windows-2_0_0.zip'
            $curlArgs = @('--silent', '--show-error', '--fail', '--location', '--retry', '3', '--max-time', '300', '--output', $rceditZip)
            if ($ProxyUrl) { $curlArgs = @('--proxy', $ProxyUrl) + $curlArgs }
            $curlArgs += $url
            & curl.exe @curlArgs
            if ($LASTEXITCODE -ne 0) { throw "Failed to download rcedit-windows-2_0_0.zip (curl exit $LASTEXITCODE)" }
        }
        $sevenZip = Resolve-7za
        $rceditTemp = Join-Path $cacheRoot ("rcedit-" + [guid]::NewGuid().ToString('N').Substring(0, 8))
        New-Item -ItemType Directory -Path $rceditTemp -Force | Out-Null
        & $sevenZip x -y -bd $rceditZip "-o$rceditTemp" | Out-Null
        $newX64 = Join-Path $rceditTemp 'rcedit-x64.exe'
        $newX86 = Join-Path $rceditTemp 'rcedit-x86.exe'
        if (-not (Test-Path -LiteralPath $newX64) -or -not (Test-Path -LiteralPath $newX86)) {
            throw "rcedit 2.0.0 archive did not contain rcedit-x64.exe and rcedit-x86.exe"
        }
        Copy-Item -LiteralPath $newX64 -Destination $realX64 -Force
        Copy-Item -LiteralPath $newX86 -Destination (Join-Path $finalDir 'rcedit-ia32.exe') -Force
        Remove-Tree -Path $rceditTemp

        if (-not $GoExe) { throw "Go executable required to build the rcedit wrapper" }
        $buildOut = Join-Path $cacheRoot ("rcedit-wrapper-build-" + [guid]::NewGuid().ToString('N').Substring(0, 8) + ".exe")
        $saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED }
        try {
            $env:GOOS = 'windows'
            $env:GOARCH = 'amd64'
            $env:CGO_ENABLED = '0'
            & $GoExe build -o $buildOut $wrapperSource
            if ($LASTEXITCODE -ne 0) { throw "Failed to build rcedit wrapper (exit $LASTEXITCODE)" }
        } finally {
            $env:GOOS = $saved.GOOS
            $env:GOARCH = $saved.GOARCH
            $env:CGO_ENABLED = $saved.CGO_ENABLED
        }
        Copy-Item -LiteralPath $buildOut -Destination $wrapperExe -Force
        Remove-Item -LiteralPath $buildOut -Force -ErrorAction SilentlyContinue
        Set-Content -LiteralPath $wrapperMarker -Value $wrapperHash -Encoding ascii
        Write-Host '[cache] rcedit 2.0.0 retry wrapper installed in winCodeSign cache'
    }
}

function Write-Step([string]$Message) {
    Write-Host ""
    Write-Host "=== $Message ==="
}

function Test-TcpEndpoint([string]$Url) {
    if (-not $Url) { return $false }
    $client = $null
    try {
        $uri = [System.Uri]$Url
        if (-not $uri.Host -or $uri.Port -le 0) { return $false }
        $client = [System.Net.Sockets.TcpClient]::new()
        $task = $client.ConnectAsync($uri.Host, $uri.Port)
        if ($task.Wait(300) -and $client.Connected) { return $true }
    } catch {
    } finally {
        if ($client) { $client.Dispose() }
    }
    return $false
}

function Get-ConfiguredProxyUrl {
    $cfgPath = $env:MULTICA_VPN_CONFIG
    if (-not $cfgPath) { $cfgPath = Join-Path $env:USERPROFILE '.multica\vpn.json' }
    if (Test-Path -LiteralPath $cfgPath) {
        try {
            $raw = Get-Content -LiteralPath $cfgPath -Raw -Encoding UTF8 | ConvertFrom-Json
            if ($raw.enabled -and $raw.proxy_url) { return ([string]$raw.proxy_url).Trim() }
        } catch {
        }
    }
    return ''
}

$ProxyUrl = ''
if ($env:HTTPS_PROXY) {
    $ProxyUrl = $env:HTTPS_PROXY
} elseif ($env:HTTP_PROXY) {
    $ProxyUrl = $env:HTTP_PROXY
} else {
    $configuredProxy = Get-ConfiguredProxyUrl
    if ($configuredProxy -and (Test-TcpEndpoint $configuredProxy)) {
        $ProxyUrl = $configuredProxy
        $env:HTTPS_PROXY = $ProxyUrl
        $env:HTTP_PROXY = $ProxyUrl
    }
}
if ($ProxyUrl) {
    Write-Host "[env] using proxy: $ProxyUrl"
} else {
    Write-Host "[env] no proxy configured"
}

if (-not $RepoRoot) {
    $RepoRoot = Join-Path $PSScriptRoot '..'
}
$Repo = (Resolve-Path -LiteralPath $RepoRoot).Path
$Repo = [System.IO.Path]::GetFullPath($Repo)
if (-not (Test-Path -LiteralPath (Join-Path $Repo '.git'))) {
    throw "RepoRoot is not a git checkout: $Repo"
}

function Invoke-Git {
    param([Parameter(Mandatory)][string[]]$Arguments)
    $output = & git -C $Repo @Arguments 2>&1
    if ($LASTEXITCODE -ne 0) {
        throw "git $($Arguments -join ' ') failed: $($output | Out-String)"
    }
    return (($output | Out-String).Trim())
}

function Resolve-GoExe {
    param([string]$Requested)
    $candidates = @()
    if ($Requested) { $candidates += $Requested }
    if ($env:GO_EXE) { $candidates += $env:GO_EXE }
    $command = Get-Command go.exe -ErrorAction SilentlyContinue
    if ($command) { $candidates += $command.Source }
    $siblingTools = Join-Path (Split-Path $Repo -Parent) 'tools\go\bin\go.exe'
    $candidates += $siblingTools
    foreach ($candidate in $candidates) {
        if ($candidate -and (Test-Path -LiteralPath $candidate)) {
            return (Resolve-Path -LiteralPath $candidate).Path
        }
    }
    throw "Go executable not found. Install Go or pass -GoExe / set GO_EXE."
}

foreach ($tool in @('node', 'pnpm', 'git')) {
    if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) {
        throw "Required tool not found in PATH: $tool"
    }
}

if (-not $Tag) {
    $latest = & git -C $Repo describe --tags --abbrev=0 --match 'v*-cn.*' 2>$null
    if ($LASTEXITCODE -ne 0 -or -not $latest) {
        throw "No CN release tag matched v*-cn.*; pass -Tag explicitly."
    }
    $Tag = $latest.Trim()
}
if ($Tag -notmatch '^v[0-9]+\.[0-9]+\.[0-9]+-cn\.[0-9]+$') {
    throw "Unsupported CN release tag '$Tag'; expected vX.Y.Z-cn.N."
}
$Version = $Tag.Substring(1)

$tagCommit = & git -C $Repo rev-parse "${Tag}^{commit}" 2>$null
if ($LASTEXITCODE -ne 0) { throw "Tag not found locally: $Tag (run git fetch --tags first)" }

$originalBranch = (& git -C $Repo symbolic-ref --short -q HEAD 2>$null | Out-String).Trim()
$headCommit = Invoke-Git @('rev-parse', 'HEAD')
$needsRestore = $false
if ($headCommit -ne $tagCommit) {
    if (-not $AllowCheckout) {
        throw "HEAD $headCommit does not match tag $Tag ($tagCommit). Checkout the tag first or pass -AllowCheckout."
    }
    $dirty = Invoke-Git @('status', '--porcelain', '--untracked-files=no')
    if ($dirty) { throw "Working tree has tracked changes; refusing to checkout ${Tag}:\n$dirty" }
    if (-not $originalBranch) { throw "Detached HEAD and not at $Tag; checkout a branch first." }
    Write-Host "[git] checkout $Tag (will restore $originalBranch afterwards)"
    Invoke-Git @('checkout', $Tag)
    $needsRestore = $true
}

if (-not $OutputDir) {
    $OutputDir = Join-Path $Repo 'dist\windows-release'
}
if (-not [System.IO.Path]::IsPathRooted($OutputDir)) {
    $OutputDir = Join-Path $Repo $OutputDir
}
$OutputDir = [System.IO.Path]::GetFullPath($OutputDir)
$VersionDir = Join-Path $OutputDir $Tag
$AssetsDir = Join-Path $VersionDir 'assets'
$WorkDir = Join-Path $VersionDir 'work'
if (Test-Path -LiteralPath $VersionDir) {
    Remove-Tree -Path $VersionDir
}
New-Item -ItemType Directory -Path $AssetsDir, $WorkDir -Force | Out-Null

$logPath = Join-Path $VersionDir 'build.log'
Start-Transcript -Path $logPath -Force | Out-Null
try {
    Write-Host "[release] repo=$Repo tag=$Tag version=$Version"
    Write-Host "[release] assets=$AssetsDir"

    $GoExe = Resolve-GoExe -Requested $GoExe
    $goBin = Split-Path -Parent $GoExe
    $env:PATH = "$goBin;$env:PATH"
    $env:GOTOOLCHAIN = if ($env:GOTOOLCHAIN) { $env:GOTOOLCHAIN } else { 'auto' }
    Write-Host "[env] go=$GoExe ($(& $GoExe version))"

    $shortCommit = Invoke-Git @('rev-parse', '--short', 'HEAD')
    $fullCommit = Invoke-Git @('rev-parse', 'HEAD')
    $buildDate = [DateTime]::UtcNow.ToString('yyyy-MM-ddTHH:mm:ssZ')
    $ldflags = "-s -w -X main.version=$Version -X main.commit=$shortCommit -X main.buildCommit=$fullCommit -X main.date=$buildDate"
    Write-Host "[release] commit=$fullCommit buildDate=$buildDate"

    if (-not $SkipCli) {
        Write-Step 'Build Windows CLI archives'
        $serverDir = Join-Path $Repo 'server'
        foreach ($arch in @('amd64', 'arm64')) {
            $buildDir = Join-Path $WorkDir "cli-build-$arch"
            $stageDir = Join-Path $WorkDir "cli-stage-$arch"
            New-Item -ItemType Directory -Path $buildDir, $stageDir -Force | Out-Null
            $outExe = Join-Path $buildDir 'multica.exe'

            $saved = @{
                CGO_ENABLED = $env:CGO_ENABLED
                GOOS        = $env:GOOS
                GOARCH      = $env:GOARCH
            }
            try {
                $env:CGO_ENABLED = '0'
                $env:GOOS = 'windows'
                $env:GOARCH = $arch
                Push-Location $serverDir
                try {
                    Write-Host "[cli] go build windows/$arch"
                    & $GoExe build -ldflags $ldflags -o $outExe ./cmd/multica
                    if ($LASTEXITCODE -ne 0) { throw "go build failed for windows/$arch (exit $LASTEXITCODE)" }
                } finally {
                    Pop-Location
                }
            } finally {
                $env:CGO_ENABLED = $saved.CGO_ENABLED
                $env:GOOS = $saved.GOOS
                $env:GOARCH = $saved.GOARCH
            }

            if (-not (Test-Path -LiteralPath $outExe) -or (Get-Item -LiteralPath $outExe).Length -eq 0) {
                throw "CLI binary missing or empty: $outExe"
            }
            Copy-Item -LiteralPath $outExe -Destination (Join-Path $stageDir 'multica.exe')
            Get-ChildItem -LiteralPath $Repo -File | Where-Object {
                $_.Name -like 'LICENSE*' -or $_.Name -like 'README*' -or $_.Name -eq 'NOTICE'
            } | ForEach-Object {
                Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $stageDir $_.Name)
            }

            $versionedZip = Join-Path $AssetsDir "multica-cli-$Version-windows-$arch.zip"
            $legacyZip = Join-Path $AssetsDir "multica_windows_$arch.zip"
            [System.IO.Compression.ZipFile]::CreateFromDirectory(
                $stageDir,
                $versionedZip,
                [System.IO.Compression.CompressionLevel]::Optimal,
                $false
            )
            Copy-Item -LiteralPath $versionedZip -Destination $legacyZip -Force
            Write-Host "[cli] $versionedZip"
            Write-Host "[cli] $legacyZip"
        }
    }

    if (-not $SkipDesktop) {
        Write-Step 'Build Windows Desktop (x64 + arm64)'
        if (-not $SkipInstall) {
            Push-Location $Repo
            try {
                Write-Host '[pnpm] pnpm install --frozen-lockfile --prefer-offline'
                & pnpm install --frozen-lockfile --prefer-offline
                if ($LASTEXITCODE -ne 0) { throw "pnpm install failed (exit $LASTEXITCODE)" }
            } finally {
                Pop-Location
            }
        } else {
            Write-Host '[pnpm] skipped dependency install (-SkipInstall)'
        }

        Ensure-WinCodeSignCache -GoExe $GoExe

        $savedSign = $env:CSC_IDENTITY_AUTO_DISCOVERY
        $savedEpTime = $env:EP_GH_IGNORE_TIME
        try {
            $env:CSC_IDENTITY_AUTO_DISCOVERY = 'false'
            $env:EP_GH_IGNORE_TIME = 'true'
            $desktopDir = Join-Path $Repo 'apps\desktop'
            Push-Location $desktopDir
            try {
                Write-Host '[desktop] node scripts/package.mjs --win --x64 --arm64 --publish never'
                & node scripts/package.mjs `
                    --win --x64 --arm64 `
                    --publish never `
                    '-c.publish.owner=qiubin110-sys' `
                    '-c.publish.repo=multica-cn'
                if ($LASTEXITCODE -ne 0) { throw "Desktop packaging failed (exit $LASTEXITCODE)" }
            } finally {
                Pop-Location
            }
        } finally {
            $env:CSC_IDENTITY_AUTO_DISCOVERY = $savedSign
            $env:EP_GH_IGNORE_TIME = $savedEpTime
        }

        foreach ($arch in @('x64', 'arm64')) {
            $distDir = Join-Path $Repo "apps\desktop\dist\win-$arch"
            if (-not (Test-Path -LiteralPath $distDir)) {
                throw "Desktop output directory not found: $distDir"
            }
            $files = Get-ChildItem -LiteralPath $distDir -File | Where-Object {
                $_.Name -like '*.exe' -or $_.Name -like '*.exe.blockmap' -or $_.Name -like 'latest*.yml'
            }
            if (-not $files) { throw "No Desktop artifacts found in $distDir" }
            foreach ($file in $files) {
                Copy-Item -LiteralPath $file.FullName -Destination (Join-Path $AssetsDir $file.Name) -Force
                Write-Host "[desktop] $($file.Name)"
            }
        }
    }

    Write-Step 'Generate checksums.txt (CLI archives)'
    $cliArchives = Get-ChildItem -LiteralPath $AssetsDir -File -Filter '*.zip' | Sort-Object Name
    if (-not $cliArchives) { throw "No CLI zip archives found in $AssetsDir" }
    $checksumLines = foreach ($file in $cliArchives) {
        $hash = (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
        "$hash  $($file.Name)"
    }
    $checksumPath = Join-Path $AssetsDir 'checksums.txt'
    [System.IO.File]::WriteAllText(
        $checksumPath,
        (($checksumLines -join "`n") + "`n"),
        [System.Text.UTF8Encoding]::new($false)
    )
    Write-Host "[checksum] $checksumPath"
    $checksumLines | ForEach-Object { Write-Host "  $_" }

    Write-Step 'Validate staged Windows assets'
    $required = @(
        "multica-cli-$Version-windows-amd64.zip",
        "multica-cli-$Version-windows-arm64.zip",
        "multica_windows_amd64.zip",
        "multica_windows_arm64.zip",
        'checksums.txt',
        "multica-desktop-$Version-windows-x64.exe",
        "multica-desktop-$Version-windows-x64.exe.blockmap",
        "multica-desktop-$Version-windows-arm64.exe",
        "multica-desktop-$Version-windows-arm64.exe.blockmap",
        'latest.yml',
        'latest-arm64.yml'
    )
    if ($SkipCli) {
        $required = $required | Where-Object { $_ -notlike 'multica*windows*.zip' -and $_ -ne 'checksums.txt' }
    }
    if ($SkipDesktop) {
        $required = $required | Where-Object { $_ -notlike 'multica-desktop-*' -and $_ -notlike 'latest*.yml' }
    }
    $missing = @($required | Where-Object { -not (Test-Path -LiteralPath (Join-Path $AssetsDir $_)) })
    if ($missing.Count -gt 0) {
        throw "Missing required Windows assets: $($missing -join ', ')"
    }
    $assetFiles = Get-ChildItem -LiteralPath $AssetsDir -File | Sort-Object Name
    foreach ($file in $assetFiles) {
        $sizeMb = [math]::Round($file.Length / 1MB, 2)
        Write-Host ("  {0,-70} {1,10} MB" -f $file.Name, $sizeMb)
    }

    if ($Upload) {
        Write-Step "Upload assets to GitHub Release $Tag"
        if ($env:GITHUB_TOKEN) {
            $token = $env:GITHUB_TOKEN
        } else {
            $credInput = "protocol=https`nhost=github.com`n`n"
            $credOut = $credInput | & git credential fill 2>$null
            $tokenLine = $credOut | Where-Object { $_ -like 'password=*' } | Select-Object -First 1
            if (-not $tokenLine) { throw 'GitHub token not found via GITHUB_TOKEN or git credential fill.' }
            $token = $tokenLine -replace '^password=', ''
        }
        $apiHeaders = @{
            Authorization          = "Bearer $token"
            Accept                 = 'application/vnd.github+json'
            'User-Agent'           = 'doubao-agent'
            'X-GitHub-Api-Version' = '2022-11-28'
        }
        $releaseUri = "https://api.github.com/repos/$GitHubRepo/releases/tags/$Tag"
        try {
            $release = Invoke-RestMethod -Uri $releaseUri -Headers $apiHeaders -Method Get
        } catch {
            throw "GitHub Release $Tag not found in $GitHubRepo; create the release before uploading. $($_.Exception.Message)"
        }
        Write-Host "[upload] release id=$($release.id) url=$($release.html_url)"

        foreach ($file in $assetFiles) {
            $existing = @($release.assets | Where-Object { $_.name -eq $file.Name })
            foreach ($asset in $existing) {
                Write-Host "[upload] replacing existing asset $($asset.name)"
                Invoke-RestMethod -Uri "https://api.github.com/repos/$GitHubRepo/releases/assets/$($asset.id)" -Headers $apiHeaders -Method Delete | Out-Null
            }
            $encodedName = [uri]::EscapeDataString($file.Name)
            $uploadUri = "https://uploads.github.com/repos/$GitHubRepo/releases/$($release.id)/assets?name=$encodedName"
            $curlArgs = @(
                '--silent', '--show-error', '--fail-with-body', '--max-time', '1800',
                '-X', 'POST',
                '-H', "Authorization: Bearer $token",
                '-H', 'Accept: application/vnd.github+json',
                '-H', 'Content-Type: application/octet-stream',
                '--data-binary', "@$($file.FullName)",
                $uploadUri
            )
            if ($ProxyUrl) { $curlArgs = @('--proxy', $ProxyUrl) + $curlArgs }
            $resp = & curl.exe @curlArgs
            if ($LASTEXITCODE -ne 0) {
                throw "Upload failed for $($file.Name) (exit $LASTEXITCODE): $resp"
            }
            Write-Host "[upload] $($file.Name) ($([math]::Round($file.Length / 1MB, 2)) MB)"
        }

        $releaseAfter = Invoke-RestMethod -Uri $releaseUri -Headers $apiHeaders -Method Get
        $names = @($releaseAfter.assets | ForEach-Object { $_.name } | Sort-Object)
        Write-Host "[upload] release now has $($names.Count) assets:"
        $names | ForEach-Object { Write-Host "  $_" }
    }

    Write-Host ''
    Write-Host "[done] $VersionDir"
} finally {
    try { Stop-Transcript | Out-Null } catch {}
    if ($needsRestore -and $originalBranch) {
        Write-Host "[cleanup] restoring branch $originalBranch"
        & git -C $Repo checkout $originalBranch 2>&1 | Out-Null
    }
}