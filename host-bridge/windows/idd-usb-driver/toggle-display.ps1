[CmdletBinding()]
param(
    [ValidateSet("Status", "Clone", "Extend", "Internal")]
    [string]$Mode = "Status",
    [string]$BoardUrl = ""
)

$ErrorActionPreference = "Stop"

Add-Type -AssemblyName System.Windows.Forms

Add-Type -TypeDefinition @"
using System;
using System.Runtime.InteropServices;

public static class PineaDisplayTopology {
    public const uint SDC_TOPOLOGY_INTERNAL = 0x00000001;
    public const uint SDC_TOPOLOGY_CLONE    = 0x00000002;
    public const uint SDC_TOPOLOGY_EXTEND   = 0x00000004;
    public const uint SDC_APPLY             = 0x00000080;

    [DllImport("user32.dll")]
    public static extern int SetDisplayConfig(
        uint numPathArrayElements,
        IntPtr pathArray,
        uint numModeInfoArrayElements,
        IntPtr modeInfoArray,
        uint flags
    );
}
"@

function Get-ScreenReport {
    param(
        [string]$ActionMode = "Status",
        [int]$ApiResult = 0,
        [string]$Method = "query",
        [object]$ViewportSync = $null
    )
    $screens = @([System.Windows.Forms.Screen]::AllScreens)
    $screenList = @(
        foreach ($s in $screens) {
            [ordered]@{
                device_name = $s.DeviceName
                primary     = [bool]$s.Primary
                x           = $s.Bounds.X
                y           = $s.Bounds.Y
                width       = $s.Bounds.Width
                height      = $s.Bounds.Height
            }
        }
    )
    $iddDev = Get-PnpDevice -PresentOnly -ErrorAction SilentlyContinue |
        Where-Object { $_.InstanceId -match 'VID_1D50&PID_614D&MI_03' } |
        Select-Object -First 1
    $monDev = Get-PnpDevice -PresentOnly -ErrorAction SilentlyContinue |
        Where-Object { $_.InstanceId -match 'DISPLAY\\PNA0001' } |
        Select-Object -First 1

    return [ordered]@{
        ok                  = ($ApiResult -eq 0)
        mode                = $ActionMode
        method              = $Method
        set_display_rc      = $ApiResult
        screen_count        = $screenList.Count
        screens             = $screenList
        idd_adapter_status  = if ($iddDev) { [string]$iddDev.Status } else { "missing" }
        idd_monitor_status  = if ($monDev) { [string]$monDev.Status } else { "missing" }
        viewport_sync       = $ViewportSync
    }
}

function Sync-BoardViewport {
    param(
        [string]$ActionMode,
        [string]$BaseUrl
    )
    if ([string]::IsNullOrWhiteSpace($BaseUrl)) {
        return $null
    }
    $trimmedUrl = $BaseUrl.Trim().TrimEnd('/')
    $endpoint = "$trimmedUrl/api/v1/hid/viewport"

    if ($ActionMode -eq "Clone") {
        $payload = [ordered]@{
            reset        = $true
            pointer_mode = "touchpad"
        }
        $json = $payload | ConvertTo-Json -Compress
        try {
            $resp = Invoke-RestMethod -Uri $endpoint -Method Post -ContentType "application/json" -Body $json -TimeoutSec 4
            return [ordered]@{
                ok       = $true
                action   = "reset"
                endpoint = $endpoint
                payload  = $payload
                response = $resp
            }
        } catch {
            return [ordered]@{
                ok       = $false
                action   = "reset"
                endpoint = $endpoint
                payload  = $payload
                error    = $_.Exception.Message
            }
        }
    }

    if ($ActionMode -eq "Extend") {
        $screens = @([System.Windows.Forms.Screen]::AllScreens)
        $ext = $screens | Where-Object { -not $_.Primary } | Select-Object -First 1
        if (-not $ext) {
            return [ordered]@{
                ok     = $false
                action = "extend_viewport"
                error  = "No non-primary monitor found in AllScreens"
            }
        }

        $minX = ($screens | ForEach-Object { $_.Bounds.X } | Measure-Object -Minimum).Minimum
        $minY = ($screens | ForEach-Object { $_.Bounds.Y } | Measure-Object -Minimum).Minimum
        $maxX = ($screens | ForEach-Object { $_.Bounds.Right } | Measure-Object -Maximum).Maximum
        $maxY = ($screens | ForEach-Object { $_.Bounds.Bottom } | Measure-Object -Maximum).Maximum
        $totalW = [double]($maxX - $minX)
        $totalH = [double]($maxY - $minY)
        if ($totalW -le 0 -or $totalH -le 0) {
            return [ordered]@{
                ok     = $false
                action = "extend_viewport"
                error  = "Invalid virtual desktop dimensions ($totalW x $totalH)"
            }
        }

        $payload = [ordered]@{
            x            = [Math]::Round((($ext.Bounds.X - $minX) / $totalW), 6)
            y            = [Math]::Round((($ext.Bounds.Y - $minY) / $totalH), 6)
            w            = [Math]::Round(($ext.Bounds.Width / $totalW), 6)
            h            = [Math]::Round(($ext.Bounds.Height / $totalH), 6)
            monitor_name = [string]$ext.DeviceName
        }
        $json = $payload | ConvertTo-Json -Compress
        try {
            $resp = Invoke-RestMethod -Uri $endpoint -Method Post -ContentType "application/json" -Body $json -TimeoutSec 4
            return [ordered]@{
                ok              = $true
                action          = "extend_viewport"
                endpoint        = $endpoint
                virtual_bounds  = [ordered]@{ min_x = $minX; min_y = $minY; width = $totalW; height = $totalH }
                payload         = $payload
                response        = $resp
            }
        } catch {
            return [ordered]@{
                ok              = $false
                action          = "extend_viewport"
                endpoint        = $endpoint
                virtual_bounds  = [ordered]@{ min_x = $minX; min_y = $minY; width = $totalW; height = $totalH }
                payload         = $payload
                error           = $_.Exception.Message
            }
        }
    }

    return $null
}

if ($Mode -eq "Status") {
    Get-ScreenReport -ActionMode "Status" -ApiResult 0 -Method "query" | ConvertTo-Json -Depth 5
    exit 0
}

$flags = switch ($Mode) {
    "Clone"    { [PineaDisplayTopology]::SDC_TOPOLOGY_CLONE -bor [PineaDisplayTopology]::SDC_APPLY }
    "Extend"   { [PineaDisplayTopology]::SDC_TOPOLOGY_EXTEND -bor [PineaDisplayTopology]::SDC_APPLY }
    "Internal" { [PineaDisplayTopology]::SDC_TOPOLOGY_INTERNAL -bor [PineaDisplayTopology]::SDC_APPLY }
}

$rc = [PineaDisplayTopology]::SetDisplayConfig(0, [IntPtr]::Zero, 0, [IntPtr]::Zero, $flags)
$usedMethod = "SetDisplayConfig"

if ($rc -ne 0) {
    $dispSwitch = Join-Path $env:WINDIR "System32\DisplaySwitch.exe"
    if (Test-Path -LiteralPath $dispSwitch -PathType Leaf) {
        $arg = switch ($Mode) {
            "Clone"    { "/clone" }
            "Extend"   { "/extend" }
            "Internal" { "/internal" }
        }
        $proc = Start-Process -FilePath $dispSwitch -ArgumentList $arg -Wait -PassThru -WindowStyle Hidden
        $rc = $proc.ExitCode
        $usedMethod = "DisplaySwitch.exe $arg"
    }
}

Start-Sleep -Milliseconds 1200
$viewportSync = if ($rc -eq 0) { Sync-BoardViewport -ActionMode $Mode -BaseUrl $BoardUrl } else { $null }
$report = Get-ScreenReport -ActionMode $Mode -ApiResult $rc -Method $usedMethod -ViewportSync $viewportSync
$report | ConvertTo-Json -Depth 6
if ($rc -ne 0) {
    exit 1
}
