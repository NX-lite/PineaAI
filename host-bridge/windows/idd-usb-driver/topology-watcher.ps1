[CmdletBinding()]
param(
    [string]$IpcPath = "C:\ProgramData\PineaUsbIdd.topology",
    [string]$StatePath = (Join-Path $env:LOCALAPPDATA "PineaUsbIdd\topology.state"),
    [string]$LogPath = (Join-Path $env:LOCALAPPDATA "PineaUsbIdd\topology-watcher.log"),
    [int]$PollMs = 200,
    [switch]$Once,
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"

Add-Type -TypeDefinition @"
using System;
using System.Collections.Generic;
using System.Runtime.InteropServices;

public static class PineaTopologyWatcherNative {
    public const uint SDC_TOPOLOGY_INTERNAL = 0x00000001;
    public const uint SDC_TOPOLOGY_CLONE    = 0x00000002;
    public const uint SDC_TOPOLOGY_EXTEND   = 0x00000004;
    public const uint SDC_APPLY             = 0x00000080;

    public const int ENUM_CURRENT_SETTINGS = -1;
    public const uint CDS_UPDATEREGISTRY   = 0x00000001;
    public const int DISP_CHANGE_SUCCESSFUL = 0;

    public const uint DM_PELSWIDTH        = 0x00080000;
    public const uint DM_PELSHEIGHT       = 0x00100000;
    public const uint DM_DISPLAYFREQUENCY = 0x00400000;
    public const uint MONITORINFOF_PRIMARY = 0x00000001;

    [StructLayout(LayoutKind.Sequential)]
    public struct RECT {
        public int Left;
        public int Top;
        public int Right;
        public int Bottom;
    }

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    public struct MONITORINFOEXW {
        public uint cbSize;
        public RECT rcMonitor;
        public RECT rcWork;
        public uint dwFlags;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 32)]
        public string szDevice;
    }

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    public struct DEVMODEW {
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 32)]
        public string dmDeviceName;
        public ushort dmSpecVersion;
        public ushort dmDriverVersion;
        public ushort dmSize;
        public ushort dmDriverExtra;
        public uint dmFields;
        public int dmPositionX;
        public int dmPositionY;
        public uint dmDisplayOrientation;
        public uint dmDisplayFixedOutput;
        public short dmColor;
        public short dmDuplex;
        public short dmYResolution;
        public short dmTTOption;
        public short dmCollate;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 32)]
        public string dmFormName;
        public ushort dmLogPixels;
        public uint dmBitsPerPel;
        public uint dmPelsWidth;
        public uint dmPelsHeight;
        public uint dmDisplayFlags;
        public uint dmDisplayFrequency;
        public uint dmICMMethod;
        public uint dmICMIntent;
        public uint dmMediaType;
        public uint dmDitherType;
        public uint dmReserved1;
        public uint dmReserved2;
        public uint dmPanningWidth;
        public uint dmPanningHeight;
    }

    public delegate bool MonitorEnumProc(IntPtr hMonitor, IntPtr hdcMonitor, ref RECT lprcMonitor, IntPtr dwData);

    [DllImport("user32.dll")]
    public static extern int SetDisplayConfig(
        uint numPathArrayElements,
        IntPtr pathArray,
        uint numModeInfoArrayElements,
        IntPtr modeInfoArray,
        uint flags
    );

    [DllImport("user32.dll")]
    public static extern bool EnumDisplayMonitors(
        IntPtr hdc,
        IntPtr lprcClip,
        MonitorEnumProc lpfnEnum,
        IntPtr dwData
    );

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    public static extern bool GetMonitorInfoW(IntPtr hMonitor, ref MONITORINFOEXW lpmi);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    public static extern bool EnumDisplaySettingsW(string lpszDeviceName, int iModeNum, ref DEVMODEW lpDevMode);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    public static extern int ChangeDisplaySettingsExW(
        string lpszDeviceName,
        ref DEVMODEW lpDevMode,
        IntPtr hwnd,
        uint dwflags,
        IntPtr lParam
    );

    public static string FindNonPrimaryDeviceName() {
        string found = null;
        MonitorEnumProc cb = (IntPtr hMon, IntPtr hdc, ref RECT rc, IntPtr data) => {
            var mi = new MONITORINFOEXW();
            mi.cbSize = (uint)Marshal.SizeOf(typeof(MONITORINFOEXW));
            if (GetMonitorInfoW(hMon, ref mi)) {
                if ((mi.dwFlags & MONITORINFOF_PRIMARY) == 0 && !string.IsNullOrEmpty(mi.szDevice)) {
                    found = mi.szDevice;
                    return false;
                }
            }
            return true;
        };
        EnumDisplayMonitors(IntPtr.Zero, IntPtr.Zero, cb, IntPtr.Zero);
        return found;
    }

    public static int ApplyDeviceModeIfDifferent(string deviceName, uint width, uint height, uint refreshHz, out string detail) {
        detail = "unchanged";
        if (string.IsNullOrEmpty(deviceName) || width == 0 || height == 0 || refreshHz == 0) {
            detail = "skipped";
            return 0;
        }
        var dm = new DEVMODEW();
        dm.dmSize = (ushort)Marshal.SizeOf(typeof(DEVMODEW));
        if (!EnumDisplaySettingsW(deviceName, ENUM_CURRENT_SETTINGS, ref dm)) {
            detail = "EnumDisplaySettingsW_failed";
            return -1;
        }
        if (dm.dmPelsWidth == width && dm.dmPelsHeight == height && dm.dmDisplayFrequency == refreshHz) {
            detail = "already_matched";
            return 0;
        }
        dm.dmPelsWidth = width;
        dm.dmPelsHeight = height;
        dm.dmDisplayFrequency = refreshHz;
        dm.dmFields = DM_PELSWIDTH | DM_PELSHEIGHT | DM_DISPLAYFREQUENCY;
        int rc = ChangeDisplaySettingsExW(deviceName, ref dm, IntPtr.Zero, CDS_UPDATEREGISTRY, IntPtr.Zero);
        detail = string.Format("changed_{0}x{1}@{2}Hz_rc={3}", width, height, refreshHz, rc);
        return rc;
    }
}
"@

function Write-WatcherLog {
    param([string]$Message)
    try {
        $dir = Split-Path -Parent $LogPath
        if ($dir -and -not (Test-Path -LiteralPath $dir -PathType Container)) {
            New-Item -ItemType Directory -Path $dir -Force | Out-Null
        }
        $ts = (Get-Date).ToString("yyyy-MM-dd HH:mm:ss.fff")
        Add-Content -LiteralPath $LogPath -Value "[$ts] $Message" -Encoding UTF8
    } catch {
    }
}

function Read-LastAppliedKey {
    if (-not (Test-Path -LiteralPath $StatePath -PathType Leaf)) {
        return ""
    }
    try {
        return (Get-Content -LiteralPath $StatePath -TotalCount 1 -ErrorAction SilentlyContinue | Out-String).Trim()
    } catch {
        return ""
    }
}

function Save-LastAppliedKey {
    param([string]$Key)
    $dir = Split-Path -Parent $StatePath
    if ($dir -and -not (Test-Path -LiteralPath $dir -PathType Container)) {
        New-Item -ItemType Directory -Path $dir -Force | Out-Null
    }
    $tmp = "$StatePath.tmp"
    Set-Content -LiteralPath $tmp -Value $Key -Encoding ASCII -NoNewline
    Move-Item -LiteralPath $tmp -Destination $StatePath -Force
}

function Parse-IpcCommand {
    param([string]$RawLine)
    $line = ($RawLine | Out-String).Trim()
    if ([string]::IsNullOrWhiteSpace($line)) {
        return $null
    }
    $parts = $line.Split(':')
    if ($parts.Count -ne 6) {
        return $null
    }
    [uint32]$epoch = 0
    [uint32]$seq = 0
    [uint32]$w = 0
    [uint32]$h = 0
    [uint32]$hz = 0
    if (-not [uint32]::TryParse($parts[0], [ref]$epoch)) { return $null }
    if (-not [uint32]::TryParse($parts[1], [ref]$seq)) { return $null }
    $topo = $parts[2].Trim().ToLowerInvariant()
    if ($topo -notin @("clone", "extend", "internal")) { return $null }
    if (-not [uint32]::TryParse($parts[3], [ref]$w)) { return $null }
    if (-not [uint32]::TryParse($parts[4], [ref]$h)) { return $null }
    if (-not [uint32]::TryParse($parts[5], [ref]$hz)) { return $null }

    return [ordered]@{
        key      = "${epoch}:${seq}"
        epoch    = $epoch
        seq      = $seq
        topology = $topo
        width    = $w
        height   = $h
        hz       = $hz
        raw      = $line
    }
}

function Invoke-TopologyCommand {
    param([hashtable]$Cmd)
    $topo = $Cmd.topology
    if ($DryRun) {
        $msg = "dry-run apply key=$($Cmd.key) topo=$topo mode=$($Cmd.width)x$($Cmd.height)@$($Cmd.hz)Hz"
        Write-WatcherLog $msg
        Save-LastAppliedKey -Key $Cmd.key
        return [ordered]@{ ok = $true; dry_run = $true; command = $Cmd; message = $msg }
    }

    $flags = switch ($topo) {
        "clone"    { [PineaTopologyWatcherNative]::SDC_TOPOLOGY_CLONE -bor [PineaTopologyWatcherNative]::SDC_APPLY }
        "extend"   { [PineaTopologyWatcherNative]::SDC_TOPOLOGY_EXTEND -bor [PineaTopologyWatcherNative]::SDC_APPLY }
        "internal" { [PineaTopologyWatcherNative]::SDC_TOPOLOGY_INTERNAL -bor [PineaTopologyWatcherNative]::SDC_APPLY }
    }

    $rc = -1
    $method = "SetDisplayConfig"
    for ($attempt = 1; $attempt -le 5; $attempt++) {
        $rc = [PineaTopologyWatcherNative]::SetDisplayConfig(0, [IntPtr]::Zero, 0, [IntPtr]::Zero, $flags)
        if ($rc -eq 0) {
            break
        }
        Start-Sleep -Milliseconds 300
    }

    if ($rc -ne 0) {
        $dispSwitch = Join-Path $env:WINDIR "System32\DisplaySwitch.exe"
        if (Test-Path -LiteralPath $dispSwitch -PathType Leaf) {
            $arg = switch ($topo) {
                "clone"    { "/clone" }
                "extend"   { "/extend" }
                "internal" { "/internal" }
            }
            $proc = Start-Process -FilePath $dispSwitch -ArgumentList $arg -Wait -PassThru -WindowStyle Hidden
            $rc = $proc.ExitCode
            $method = "DisplaySwitch.exe $arg"
        }
    }

    $modeDetail = "n/a"
    if ($rc -eq 0 -and $topo -eq "extend" -and $Cmd.width -gt 0 -and $Cmd.height -gt 0 -and $Cmd.hz -gt 0) {
        Start-Sleep -Milliseconds 350
        $extDev = [PineaTopologyWatcherNative]::FindNonPrimaryDeviceName()
        if ($extDev) {
            $modeRc = [PineaTopologyWatcherNative]::ApplyDeviceModeIfDifferent(
                $extDev,
                $Cmd.width,
                $Cmd.height,
                $Cmd.hz,
                [ref]$modeDetail
            )
            $modeDetail = "${extDev}:${modeDetail} (rc=${modeRc})"
        } else {
            $modeDetail = "no_non_primary_device"
        }
    }

    if ($rc -eq 0) {
        Save-LastAppliedKey -Key $Cmd.key
    }
    Write-WatcherLog "apply key=$($Cmd.key) topo=$topo method=$method rc=$rc extend_mode=$modeDetail"
    return [ordered]@{
        ok          = ($rc -eq 0)
        method      = $method
        rc          = $rc
        extend_mode = $modeDetail
        command     = $Cmd
    }
}

$lastKey = Read-LastAppliedKey
Write-WatcherLog "started pid=$PID ipc=$IpcPath state=$StatePath last_key='$lastKey' once=$([bool]$Once) dry_run=$([bool]$DryRun)"

do {
    if (Test-Path -LiteralPath $IpcPath -PathType Leaf) {
        try {
            $raw = Get-Content -LiteralPath $IpcPath -Raw -ErrorAction Stop
            $cmd = Parse-IpcCommand -RawLine $raw
            if ($cmd -and $cmd.key -ne $lastKey) {
                $res = Invoke-TopologyCommand -Cmd $cmd
                if ($res.ok) {
                    $lastKey = $cmd.key
                }
                if ($Once) {
                    $res | ConvertTo-Json -Depth 4
                }
            } elseif ($Once) {
                [ordered]@{
                    ok       = $true
                    skipped  = $true
                    reason   = if ($cmd) { "already_applied" } else { "invalid_or_empty_ipc" }
                    last_key = $lastKey
                } | ConvertTo-Json -Depth 4
            }
        } catch {
            Write-WatcherLog "poll error: $($_.Exception.Message)"
            if ($Once) {
                throw
            }
        }
    } elseif ($Once) {
        [ordered]@{
            ok       = $true
            skipped  = $true
            reason   = "ipc_missing"
            ipc_path = $IpcPath
        } | ConvertTo-Json -Depth 4
    }

    if (-not $Once) {
        Start-Sleep -Milliseconds ([Math]::Max(50, $PollMs))
    }
} while (-not $Once)
