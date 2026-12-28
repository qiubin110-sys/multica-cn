param([string]$Scenario, [string]$From = "0.10.0", [string]$To = "0.11.1")
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
$inst = "$env:LOCALAPPDATA\Programs\@multicadesktop"
$exe = "$inst\Multica.exe"
$cache = "$env:LOCALAPPDATA\@multicadesktop-updater"
$pending = "$cache\pending"
$feed = "$env:RUNNER_TEMP\feed"; New-Item -ItemType Directory -Force $feed | Out-Null
$events = "$env:RUNNER_TEMP\events.log"; Set-Content $events ""
$t0 = Get-Date
function Say($m) { $l = "{0,7:n1}s  {1}" -f ((Get-Date) - $t0).TotalSeconds, $m; Write-Host $l }
function DiskVersion { if (Test-Path $exe) { (Get-Item $exe).VersionInfo.ProductVersion } else { "MISSING" } }

$rel = "https://github.com/multica-ai/multica/releases/download"
Invoke-WebRequest "$rel/v$From/multica-desktop-$From-windows-x64.exe" -OutFile "$env:RUNNER_TEMP\old.exe"
Invoke-WebRequest "$rel/v$To/multica-desktop-$To-windows-x64.exe" -OutFile "$feed\multica-desktop-$To-windows-x64.exe"
Invoke-WebRequest "$rel/v$To/latest.yml" -OutFile "$feed\latest.yml"
Start-Process "$env:RUNNER_TEMP\old.exe" "/S" -Wait
Say "installed $(DiskVersion); policy process=$(Get-ExecutionPolicy -Scope Process)"
Set-Content "$inst\resources\app-update.yml" "provider: generic`nurl: http://127.0.0.1:8765`nupdaterCacheDirName: '@multicadesktop-updater'"
$srv = Start-Process python "-m http.server 8765 --bind 127.0.0.1 -d `"$feed`"" -PassThru -WindowStyle Hidden

$watch = Start-ThreadJob -ArgumentList $events, $t0 -ScriptBlock {
  param($events, $t0)
  $seen = @{}
  while ($true) {
    $now = @{}
    foreach ($p in Get-Process -ErrorAction SilentlyContinue) {
      if ($p.ProcessName -match '^(multica|old-uninstaller|elevate|powershell|taskkill)') { $now[$p.Id] = "$($p.ProcessName) title='$($p.MainWindowTitle)'" }
    }
    $s = "{0,7:n1}s" -f ((Get-Date) - $t0).TotalSeconds
    foreach ($k in $now.Keys) { if ($seen[$k] -ne $now[$k]) { Add-Content $events "$s  + pid $k $($now[$k])" } }
    foreach ($k in $seen.Keys) { if (-not $now.ContainsKey($k)) { Add-Content $events "$s  - pid $k $($seen[$k])" } }
    $seen = $now
    Start-Sleep -Milliseconds 250
  }
}

function InstallerRunning { [bool](Get-Process -ErrorAction SilentlyContinue | ? { $_.ProcessName -like "multica-desktop-*" -or $_.ProcessName -eq "old-uninstaller" }) }
function Launch { $p = Start-Process $exe -PassThru; $null = $p.Handle; $p }
function CloseApp { Get-Process Multica -ErrorAction SilentlyContinue | ? { $_.MainWindowHandle -ne 0 } | % { $null = $_.CloseMainWindow() } }

try {
  $app = Launch
  Say "launched $From, waiting for staged update"
  $limit = (Get-Date).AddSeconds(150)
  while (-not (Test-Path "$pending\update-info.json") -and (Get-Date) -lt $limit) { Start-Sleep 1 }
  Say "staged=$(Test-Path "$pending\update-info.json") files=$((Get-ChildItem $pending -ErrorAction SilentlyContinue).Name -join ',')"
  Start-Sleep 4

  $lock = $null
  if ($Scenario -like "locked*") {
    # Readable, but not renamable or deletable: what a scanner or backup tool does.
    $lock = [IO.File]::Open("$inst\resources\app.asar", "Open", "Read", "Read")
    Say "holding app.asar open"
  }
  if ($Scenario -eq "locked-idle") {
    CloseApp; $null = $app.WaitForExit(30000)
    $s = Get-Date; Start-Sleep 1
    while ((InstallerRunning) -and ((Get-Date) - $s).TotalSeconds -lt 120) { Start-Sleep -Milliseconds 500 }
    Say ("install with a locked file: still running={0} after {1:n1}s version={2}" -f (InstallerRunning), ((Get-Date) - $s).TotalSeconds, (DiskVersion))
  } elseif ($Scenario -eq "untouched") {
    Get-Process Multica | Stop-Process -Force
    Start-Sleep 2
    $app = Launch
    Say "relaunched with the update still staged, leaving it untouched"
    $done = $app.WaitForExit(120000)
    Say "exited on its own=$done version=$(DiskVersion)"
  } else {
    CloseApp
    $done = $app.WaitForExit(30000)
    Say "closed window, app exited=$done code=$($app.ExitCode)"
    if ($Scenario -eq "quit") {
      Start-Sleep 1
      $limit = (Get-Date).AddSeconds(150)
      while ((InstallerRunning) -and (Get-Date) -lt $limit) { Start-Sleep -Milliseconds 500 }
      Say "installer finished=$(-not (InstallerRunning)) version=$(DiskVersion)"
      $app = Launch
      $done = $app.WaitForExit(60000)
      Say "after update: exited on its own=$done version=$(DiskVersion) pending=$((Get-ChildItem $pending -ErrorAction SilentlyContinue).Name -join ',')"
    } else {
      for ($i = 1; $i -le 8; $i++) {
        Start-Sleep 3
        $w = 0
        while (-not (Test-Path $exe) -and $w -lt 120) { Start-Sleep 1; $w++ }
        $v = DiskVersion
        $busy = InstallerRunning
        try { $app = Launch } catch { Say "launch $i failed: $_"; continue }
        $s = Get-Date
        $done = $app.WaitForExit(75000)
        Say ("launch {0}: version={1} waited={2}s installerRunning={3} exited={4} after {5:n1}s code={6} versionNow={7} installerNow={8}" -f $i, $v, $w, $busy, $done, ((Get-Date) - $s).TotalSeconds, $app.ExitCode, (DiskVersion), (InstallerRunning))
        if (-not $done) {
          if ($v -like "$To*") { break }
          Say "launch $i survived; pending=$((Get-ChildItem $pending -ErrorAction SilentlyContinue).Name -join ',')"
          CloseApp; $null = $app.WaitForExit(30000)
        }
      }
    }
  }
} finally {
  Stop-Job $watch
  Write-Host "---- process timeline ----"
  Get-Content $events | Write-Host
  Stop-Process -Id $srv.Id -Force -ErrorAction SilentlyContinue
}
