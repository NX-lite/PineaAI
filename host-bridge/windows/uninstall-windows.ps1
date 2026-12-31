[CmdletBinding()]
param()

$ErrorActionPreference = "Stop"

$TaskName = "PineaCAM-USB-Display"
$InstallDir = Join-Path $env:LOCALAPPDATA "PineaDisplay"

$ExistingTask = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
if ($null -ne $ExistingTask) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
    Write-Host "Unregistered Scheduled Task '$TaskName'."
} else {
    Write-Host "Scheduled Task '$TaskName' not found."
}

Get-Process -Name "pinea-win-display" -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 250

if (Test-Path -LiteralPath $InstallDir) {
    Remove-Item -LiteralPath $InstallDir -Recurse -Force
    Write-Host "Removed directory: $InstallDir"
} else {
    Write-Host "Install directory not found: $InstallDir"
}
