[CmdletBinding()]
param(
    [string]$TaskName = "PineaUsbTopologyWatcher",
    [switch]$Uninstall,
    [switch]$NoStart
)

$ErrorActionPreference = "Stop"

$WatcherScript = Join-Path $PSScriptRoot "topology-watcher.ps1"
if (-not (Test-Path -LiteralPath $WatcherScript -PathType Leaf)) {
    throw "topology-watcher.ps1 not found at $WatcherScript"
}

if ($Uninstall) {
    $existingProc = Get-CimInstance Win32_Process -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -match 'powershell' -and $_.CommandLine -match 'topology-watcher\.ps1' }
    foreach ($p in $existingProc) {
        Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
    }
    if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) {
        Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
    }
    [ordered]@{
        ok          = $true
        action      = "uninstall"
        task_name   = $TaskName
    } | ConvertTo-Json -Depth 4
    exit 0
}

$psExe = Join-Path $env:WINDIR "System32\WindowsPowerShell\v1.0\powershell.exe"
$argStr = "-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$WatcherScript`""

$action = New-ScheduledTaskAction -Execute $psExe -Argument $argStr -WorkingDirectory $PSScriptRoot
$userId = if ($env:USERDOMAIN) { "$env:USERDOMAIN\$env:USERNAME" } else { $env:USERNAME }
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $userId
$principal = New-ScheduledTaskPrincipal -UserId $userId -LogonType Interactive -RunLevel Limited
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -StartWhenAvailable `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -MultipleInstances IgnoreNew `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1)

$registered = Register-ScheduledTask `
    -TaskName $TaskName `
    -Action $action `
    -Trigger $trigger `
    -Principal $principal `
    -Settings $settings `
    -Description "PineaCAM zero-network USB display topology watcher (Clone/Extend/Internal)" `
    -Force

$startedNow = $false
if (-not $NoStart) {
    $running = Get-CimInstance Win32_Process -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -match 'powershell' -and $_.CommandLine -match 'topology-watcher\.ps1' -and $_.CommandLine -notmatch '-Once' }
    if (-not $running) {
        Start-ScheduledTask -TaskName $TaskName
        Start-Sleep -Milliseconds 600
        $startedNow = $true
    }
}

$taskInfo = Get-ScheduledTask -TaskName $TaskName
$procs = @(
    Get-CimInstance Win32_Process -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -match 'powershell' -and $_.CommandLine -match 'topology-watcher\.ps1' -and $_.CommandLine -notmatch '-Once' } |
        Select-Object ProcessId, Name, CommandLine
)

$okResult = $true
if (-not $NoStart -and $procs.Count -eq 0) {
    $okResult = $false
}

[ordered]@{
    ok               = $okResult
    action           = "install"
    task_name        = $taskInfo.TaskName
    task_state       = [string]$taskInfo.State
    user_id          = $userId
    watcher_script   = $WatcherScript
    started_now      = $startedNow
    running_count    = $procs.Count
    running_pids     = @($procs | ForEach-Object { $_.ProcessId })
} | ConvertTo-Json -Depth 4
if (-not $okResult) {
    exit 1
}
