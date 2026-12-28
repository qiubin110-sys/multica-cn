param([string]$Scenario, [string]$From = "90.0.0", [string]$To = "90.0.1")
$ErrorActionPreference = "Stop"
Add-Type -AssemblyName System.Windows.Forms, System.Drawing
$inst = "$env:LOCALAPPDATA\Programs\@multicadesktop"; $exe = "$inst\Multica.exe"
$pending = "$env:LOCALAPPDATA\@multicadesktop-updater\pending"
$feed = "$env:RUNNER_TEMP\feed"; New-Item -ItemType Directory -Force $feed, shots | Out-Null
$shots = (Resolve-Path shots).Path
$events = "$env:RUNNER_TEMP\events.log"; Set-Content $events ""
$t0 = Get-Date
function Say($m) { Write-Host ("{0,7:n1}s  {1}" -f ((Get-Date) - $t0).TotalSeconds, $m) }
function DiskVersion { if (Test-Path $exe) { (Get-Item $exe).VersionInfo.ProductVersion } else { "MISSING" } }
function Shot($n) {
  try {
    $b = [Windows.Forms.SystemInformation]::VirtualScreen
    $bmp = New-Object Drawing.Bitmap $b.Width, $b.Height
    $g = [Drawing.Graphics]::FromImage($bmp); $g.CopyFromScreen($b.Location, [Drawing.Point]::Empty, $b.Size)
    $bmp.Save("$shots\$Scenario-$n.png"); $g.Dispose(); $bmp.Dispose()
  } catch { Say "screenshot $n failed: $_" }
}
function Installers { Get-Process -ErrorAction SilentlyContinue | ? { $_.ProcessName -like "multica-desktop-*" -or $_.ProcessName -eq "old-uninstaller" } }
function Launch { $p = Start-Process $exe -PassThru; $null = $p.Handle; $p }
function CloseApp { Get-Process Multica -ErrorAction SilentlyContinue | ? { $_.MainWindowHandle -ne 0 } | % { $null = $_.CloseMainWindow() } }

$old = (Get-ChildItem "built\win-$From" -Recurse -Filter *.exe | ? Name -notlike "*uninstall*")[0]
$new = (Get-ChildItem "built\win-$To" -Recurse -Filter *.exe | ? Name -notlike "*uninstall*")[0]
Copy-Item $new.FullName $feed
Copy-Item (Get-ChildItem "built\win-$To" -Recurse -Filter latest.yml)[0].FullName "$feed\latest.yml"
New-Item -ItemType Directory -Force "$HOME\.multica" | Out-Null
Set-Content "$HOME\.multica\desktop_prefs.json" '{"autoStart":false,"autoStop":false,"confirmQuitWhenIdle":false}'
Start-Process $old.FullName "/S" -Wait
Say "installed $(DiskVersion); update is $($new.Name)"
Set-Content "$inst\resources\app-update.yml" "provider: generic`nurl: http://127.0.0.1:8765`nupdaterCacheDirName: '@multicadesktop-updater'"
$srv = Start-Process python "-m http.server 8765 --bind 127.0.0.1 -d `"$feed`"" -PassThru -WindowStyle Hidden
$watch = Start-ThreadJob -ArgumentList $events, $t0 -ScriptBlock {
  param($events, $t0); $seen = @{}
  while ($true) {
    $now = @{}
    foreach ($p in Get-Process -ErrorAction SilentlyContinue) {
      if ($p.ProcessName -match '^(multica|old-uninstaller|elevate)') { $now[$p.Id] = "$($p.ProcessName) window=$($p.MainWindowHandle -ne 0) title='$($p.MainWindowTitle)'" }
    }
    $s = "{0,7:n1}s" -f ((Get-Date) - $t0).TotalSeconds
    foreach ($k in $now.Keys) { if ($seen[$k] -ne $now[$k]) { Add-Content $events "$s  + pid $k $($now[$k])" } }
    foreach ($k in $seen.Keys) { if (-not $now.ContainsKey($k)) { Add-Content $events "$s  - pid $k $($seen[$k])" } }
    $seen = $now; Start-Sleep -Milliseconds 250
  }
}
try {
  if ($Scenario -eq "force-run") {
    # What Restart now passes: the installer must still reopen the app.
    Start-Process $new.FullName "--updated --force-run" -Wait
    Start-Sleep 8; Shot "after"
    Say "Restart now flags: version=$(DiskVersion) app running=$([bool](Get-Process Multica -ErrorAction SilentlyContinue | ? Path -eq $exe))"
    return
  }
  $app = Launch
  $limit = (Get-Date).AddSeconds(120)
  while (-not (Test-Path "$pending\update-info.json") -and (Get-Date) -lt $limit) { Start-Sleep 1 }
  Say "staged=$(Test-Path "$pending\update-info.json")"
  Start-Sleep 4; Shot "0-app"
  if ($Scenario -eq "locked-relaunch") { $lock = [IO.File]::Open("$inst\resources\app.asar", "Open", "Read", "Read"); Say "holding app.asar open" }
  CloseApp
  $done = $app.WaitForExit(30000)
  Say "closed window, app exited=$done"
  if (-not $done) { Shot "stuck" }
  if ($Scenario -eq "quit") {
    $limit = (Get-Date).AddSeconds(120); $n = 0
    Start-Sleep 1
    while ((Installers) -and (Get-Date) -lt $limit) { if ($n -lt 4) { Shot "1-installing-$n" }; $n++; Start-Sleep 2 }
    Say "installer finished=$(-not (Installers)) version=$(DiskVersion)"
    Start-Sleep 15; Shot "2-after"
    Say "app reopened by itself=$([bool](Get-Process Multica -ErrorAction SilentlyContinue | ? Path -eq $exe))"
    $app = Launch; Say "opened again: exited within 45s=$($app.WaitForExit(45000)) version=$(DiskVersion)"
  } else {
    for ($i = 1; $i -le 3; $i++) {
      Start-Sleep 3
      $w = 0; while (-not (Test-Path $exe) -and $w -lt 60) { Start-Sleep 1; $w++ }
      Shot "launch-$i-before"
      $v = DiskVersion; $busy = [bool](Installers); $vis = [bool](Installers | ? { $_.MainWindowHandle -ne 0 })
      try { $app = Launch } catch { Say "launch $i failed: $_"; continue }
      $s = Get-Date; $done = $app.WaitForExit(40000)
      Say ("launch {0}: version={1} installerRunning={2} installerWindow={3} exited={4} after {5:n1}s" -f $i, $v, $busy, $vis, $done, ((Get-Date) - $s).TotalSeconds)
      Shot "launch-$i-after"
      if (-not $done) { break }
    }
  }
} finally {
  Stop-Job $watch
  Write-Host "---- process timeline ----"
  Get-Content $events | Write-Host
  Stop-Process -Id $srv.Id -Force -ErrorAction SilentlyContinue
}
