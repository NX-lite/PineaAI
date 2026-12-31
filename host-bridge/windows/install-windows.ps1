[CmdletBinding()]
param(
    [string]$ExePath = "",
    [switch]$NoStart
)

$ErrorActionPreference = "Stop"

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
if ([string]::IsNullOrWhiteSpace($ExePath)) {
    $Candidate = Join-Path $RepoRoot "dist\pinea-win-display-amd64.exe"
    if (Test-Path -LiteralPath $Candidate -PathType Leaf) {
        $ExePath = $Candidate
    } else {
        $ExePath = Join-Path $PSScriptRoot "pinea-win-display-amd64.exe"
    }
}

if (-not (Test-Path -LiteralPath $ExePath -PathType Leaf)) {
    throw "pinea-win-display binary not found at '$ExePath'. Build with 'make build-win-display' or pass -ExePath."
}

$TaskName = "PineaCAM-USB-Display"
$InstallDir = Join-Path $env:LOCALAPPDATA "PineaDisplay"
$TargetExe = Join-Path $InstallDir "pinea-win-display.exe"

# Stop existing watcher before overwriting the executable to avoid file-lock errors.
$ExistingTask = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
if ($null -ne $ExistingTask) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
}
Get-Process -Name "pinea-win-display" -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 250

New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
Copy-Item -LiteralPath $ExePath -Destination $TargetExe -Force
Write-Host "Installed binary to: $TargetExe"

# Inspect display adapters for an existing virtual or USB display driver (non-blocking).
$VirtualPattern = "Virtual Display|IddSampleDriver|MttVDD|Indirect Display|SudoVDA|Parsec|Silicon Motion|InstantView|SMI USB|SM768|SM770|DisplayLink"
$DetectedDrivers = @()

try {
    $VideoControllers = Get-CimInstance -ClassName Win32_VideoController -ErrorAction SilentlyContinue
    foreach ($vc in $VideoControllers) {
        $desc = "$($vc.Name) $($vc.VideoProcessor) $($vc.PNPDeviceID)"
        if ($desc -match $VirtualPattern) {
            $DetectedDrivers += $vc.Name
        }
    }
} catch {
}

if (Get-Command Get-PnpDevice -ErrorAction SilentlyContinue) {
    try {
        $PnpDisplays = Get-PnpDevice -Class Display -PresentOnly -ErrorAction SilentlyContinue
        foreach ($dev in $PnpDisplays) {
            $desc = "$($dev.FriendlyName) $($dev.InstanceId)"
            if ($desc -match $VirtualPattern -and ($DetectedDrivers -notcontains $dev.FriendlyName)) {
                $DetectedDrivers += $dev.FriendlyName
            }
        }
    } catch {
    }
}

if ($DetectedDrivers.Count -gt 0) {
    Write-Host "Detected virtual/USB display adapter(s): $($DetectedDrivers -join ', ')"
} else {
    Write-Warning "No Virtual Display Driver or Silicon Motion InstantView adapter detected."
    Write-Host "Install open-source Virtual Display Driver (mikethetech/Virtual-Display-Driver):"
    Write-Host "  https://github.com/mikethetech/Virtual-Display-Driver/releases"
    Write-Host "Or install Silicon Motion InstantView if using an InstantView virtual display."
    Write-Host "Continuing setup: watcher will fall back to a secondary or primary monitor until a virtual display is added."
}

$UserId = if ($env:USERDOMAIN) { "$($env:USERDOMAIN)\$($env:USERNAME)" } else { $env:USERNAME }
$Action = New-ScheduledTaskAction -Execute $TargetExe -Argument "--watch --monitor auto-virtual" -WorkingDirectory $InstallDir
$Trigger = New-ScheduledTaskTrigger -AtLogOn -User $UserId
$Principal = New-ScheduledTaskPrincipal -UserId $UserId -LogonType Interactive -RunLevel Limited
$Settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -RestartCount 3 `
    -RestartInterval (New-TimeSpan -Minutes 1) `
    -Hidden

Register-ScheduledTask `
    -TaskName $TaskName `
    -Action $Action `
    -Trigger $Trigger `
    -Principal $Principal `
    -Settings $Settings `
    -Description "PineaCAM USB-C automatic virtual display watcher" `
    -Force | Out-Null

Write-Host "Registered Scheduled Task '$TaskName' (runs hidden at logon: --watch --monitor auto-virtual)."

if (-not $NoStart) {
    Start-ScheduledTask -TaskName $TaskName
    Write-Host "Started Scheduled Task '$TaskName'."
}
