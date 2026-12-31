[CmdletBinding()]
param(
    [switch]$CheckOnly,
    [switch]$InstallToolchains,
    [switch]$Build,
    [switch]$Sign,
    [switch]$InstallDriver,
    [switch]$DryRun,
    [ValidateSet("Debug", "Release")]
    [string]$Configuration = "Release",
    [ValidateSet("x64", "ARM64")]
    [string]$Platform = "x64",
    [string]$CertSubject = "CN=PineaCAM Test Driver",
    [string]$WdkWingetId = "Microsoft.WindowsWDK.10.0.22621",
    [string]$VsWingetId = "Microsoft.VisualStudio.2022.BuildTools"
)

$ErrorActionPreference = "Stop"

$DriverDir = $PSScriptRoot
$VcxProj = Join-Path $DriverDir "PineaUsbIdd.vcxproj"
$InfSource = Join-Path $DriverDir "PineaUsbIdd.inf"
$OutDir = Join-Path $DriverDir "$Platform\$Configuration"

function Test-IsAdmin {
    $principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-TestSigningState {
    $regOpts = ""
    try {
        $regOpts = (Get-ItemProperty "HKLM:\SYSTEM\CurrentControlSet\Control" -Name SystemStartOptions -ErrorAction SilentlyContinue).SystemStartOptions
    } catch {
    }
    $regEnabled = ($regOpts -match "(?i)\bTESTSIGNING\b")

    $bcdOutput = ""
    $bcdEnabled = $null
    if (Test-IsAdmin) {
        try {
            $bcdOutput = (& bcdedit /enum "{current}" 2>&1 | Out-String)
            if ($LASTEXITCODE -eq 0) {
                $bcdEnabled = ($bcdOutput -match "(?im)^\s*testsigning\s+Yes\s*$")
            }
        } catch {
        }
    }

    return [ordered]@{
        registry_start_options = $regOpts
        testsigning_active     = [bool]$regEnabled
        bcdedit_testsigning    = $bcdEnabled
    }
}

function Find-VsBuildTools {
    $vswhereCandidates = @(
        "${env:ProgramFiles(x86)}\Microsoft Visual Studio\Installer\vswhere.exe",
        "${env:ProgramFiles}\Microsoft Visual Studio\Installer\vswhere.exe"
    )
    $vswhere = $vswhereCandidates | Where-Object { Test-Path -LiteralPath $_ -PathType Leaf } | Select-Object -First 1
    if (-not $vswhere) { $vswhere = $null }
    $installPath = $null
    if ($vswhere) {
        $installPath = (& $vswhere -latest -products * -requires Microsoft.Component.MSBuild -property installationPath 2>$null | Select-Object -First 1)
    }

    $msbuild = $null
    if ($installPath) {
        $cand = Join-Path $installPath "MSBuild\Current\Bin\MSBuild.exe"
        if (Test-Path -LiteralPath $cand -PathType Leaf) {
            $msbuild = $cand
        }
    }
    if (-not $msbuild) {
        $cmd = Get-Command msbuild.exe -ErrorAction SilentlyContinue
        if ($cmd) { $msbuild = $cmd.Source }
    }

    $vsDevCmd = if ($installPath) { Join-Path $installPath "Common7\Tools\VsDevCmd.bat" } else { $null }
    if ($vsDevCmd -and -not (Test-Path -LiteralPath $vsDevCmd -PathType Leaf)) {
        $vsDevCmd = $null
    }

    return [ordered]@{
        vswhere   = $vswhere
        vs_path   = $installPath
        vsdevcmd  = $vsDevCmd
        msbuild   = $msbuild
    }
}

function Find-WdkToolchain {
    $kitsRoot = "${env:ProgramFiles(x86)}\Windows Kits\10"
    $versions = @()
    $iddcxFound = $false
    $wdkVersion = $null
    $inf2cat = $null
    $signtool = $null

    if (Test-Path -LiteralPath (Join-Path $kitsRoot "Include") -PathType Container) {
        $versions = @(
            Get-ChildItem (Join-Path $kitsRoot "Include") -Directory -ErrorAction SilentlyContinue |
            Sort-Object Name -Descending |
            Select-Object -ExpandProperty Name
        )
        foreach ($ver in $versions) {
            $iddHeader = Join-Path $kitsRoot "Include\$ver\um\iddcx\1.4\IddCx.h"
            $iddLib = Join-Path $kitsRoot "Lib\$ver\um\x64\iddcx\1.4\iddcxstub.lib"
            if ((Test-Path -LiteralPath $iddHeader -PathType Leaf) -and (Test-Path -LiteralPath $iddLib -PathType Leaf)) {
                $iddcxFound = $true
                $wdkVersion = $ver
                break
            }
        }
    }

    if (Test-Path -LiteralPath (Join-Path $kitsRoot "bin") -PathType Container) {
        $inf2cat = Get-ChildItem (Join-Path $kitsRoot "bin") -Filter "Inf2Cat.exe" -Recurse -ErrorAction SilentlyContinue |
            Where-Object { $_.FullName -match "\\x86\\|\\x64\\" } |
            Sort-Object FullName -Descending |
            Select-Object -First 1 -ExpandProperty FullName
        $signtool = Get-ChildItem (Join-Path $kitsRoot "bin") -Filter "signtool.exe" -Recurse -ErrorAction SilentlyContinue |
            Where-Object { $_.FullName -match "\\x64\\" } |
            Sort-Object FullName -Descending |
            Select-Object -First 1 -ExpandProperty FullName
    }

    return [ordered]@{
        kits_root    = $kitsRoot
        kits_present = (Test-Path -LiteralPath $kitsRoot -PathType Container)
        versions     = $versions
        wdk_version  = $wdkVersion
        iddcx_1_4_ok = $iddcxFound
        inf2cat      = $inf2cat
        signtool     = $signtool
    }
}

function Invoke-Step {
    param(
        [string]$Description,
        [string]$CommandDisplay,
        [scriptblock]$Action
    )
    if ($DryRun) {
        Write-Host "[dry-run] $Description"
        Write-Host "          $CommandDisplay"
        return
    }
    Write-Host "[run] $Description"
    & $Action
}

function Get-ReadinessReport {
    $isAdmin = Test-IsAdmin
    $ts = Get-TestSigningState
    $vs = Find-VsBuildTools
    $wdk = Find-WdkToolchain
    $wingetCmd = Get-Command winget.exe -ErrorAction SilentlyContinue
    $pnputilCmd = Get-Command pnputil.exe -ErrorAction SilentlyContinue
    $osArch = (Get-CimInstance Win32_OperatingSystem).OSArchitecture

    $buildReady = [bool]($vs.msbuild -and $wdk.iddcx_1_4_ok)
    $signReady = [bool]($wdk.inf2cat -and $wdk.signtool)
    $installReady = [bool]($isAdmin -and $ts.testsigning_active -and $pnputilCmd)

    return [ordered]@{
        is_admin          = $isAdmin
        os_architecture   = $osArch
        winget            = if ($wingetCmd) { $wingetCmd.Source } else { $null }
        pnputil           = if ($pnputilCmd) { $pnputilCmd.Source } else { $null }
        testsigning       = $ts
        visual_studio     = $vs
        wdk               = $wdk
        build_ready       = $buildReady
        sign_ready        = $signReady
        install_ready     = $installReady
        output_dir        = $OutDir
    }
}

if (-not ($CheckOnly -or $InstallToolchains -or $Build -or $Sign -or $InstallDriver)) {
    $CheckOnly = $true
}

if ($CheckOnly) {
    $report = Get-ReadinessReport
    $report | ConvertTo-Json -Depth 5
}

if ($InstallToolchains) {
    if (-not (Get-Command winget.exe -ErrorAction SilentlyContinue)) {
        throw "winget.exe is not available on this host."
    }
    if (-not $DryRun -and -not (Test-IsAdmin)) {
        throw "Installing VS 2022 BuildTools and WDK 10 requires an elevated Administrator PowerShell (or use -DryRun)."
    }

    $vsOverride = "--wait --quiet --norestart --add Microsoft.VisualStudio.Workload.VCTools --add Microsoft.VisualStudio.Component.VC.Tools.x86.x64 --add Microsoft.VisualStudio.Component.Windows11SDK.22621 --includeRecommended"
    Invoke-Step `
        -Description "Install Visual Studio 2022 Build Tools ($VsWingetId)" `
        -CommandDisplay "winget install --id $VsWingetId --exact --accept-source-agreements --accept-package-agreements --override `"$vsOverride`"" `
        -Action {
            & winget install --id $VsWingetId --exact --accept-source-agreements --accept-package-agreements --override $vsOverride
            if ($LASTEXITCODE -ne 0) { throw "winget VS BuildTools failed with exit code $LASTEXITCODE" }
        }

    Invoke-Step `
        -Description "Install Windows Driver Kit ($WdkWingetId)" `
        -CommandDisplay "winget install --id $WdkWingetId --exact --accept-source-agreements --accept-package-agreements" `
        -Action {
            & winget install --id $WdkWingetId --exact --accept-source-agreements --accept-package-agreements
            if ($LASTEXITCODE -ne 0) { throw "winget WDK install failed with exit code $LASTEXITCODE" }
        }
}

if ($Build) {
    $vs = Find-VsBuildTools
    $wdk = Find-WdkToolchain
    if (-not $DryRun -and (-not $vs.msbuild -or -not $wdk.iddcx_1_4_ok)) {
        throw "Missing MSBuild or WDK 10 IddCx 1.4 headers/libs. Run -CheckOnly or -InstallToolchains first."
    }
    $msbuildBin = if ($vs.msbuild) { $vs.msbuild } else { "msbuild.exe" }
    $wdkVerArg = if ($wdk.wdk_version) { "/p:WindowsTargetPlatformVersion=$($wdk.wdk_version)" } else { "" }
    $buildArgs = "`"$VcxProj`" /p:Configuration=$Configuration /p:Platform=$Platform $wdkVerArg /m"

    Invoke-Step `
        -Description "Build PineaUsbIdd ($Configuration|$Platform)" `
        -CommandDisplay "`"$msbuildBin`" $buildArgs" `
        -Action {
            $msArgs = @($VcxProj, "/p:Configuration=$Configuration", "/p:Platform=$Platform", "/m")
            if ($wdk.wdk_version) {
                $msArgs += "/p:WindowsTargetPlatformVersion=$($wdk.wdk_version)"
            }
            & $msbuildBin @msArgs
            if ($LASTEXITCODE -ne 0) { throw "MSBuild failed with exit code $LASTEXITCODE" }
            $dllPath = Join-Path $OutDir "PineaUsbIdd.dll"
            if (-not (Test-Path -LiteralPath $dllPath -PathType Leaf)) {
                throw "Build finished but $dllPath was not produced."
            }
            Copy-Item -LiteralPath $InfSource -Destination (Join-Path $OutDir "PineaUsbIdd.inf") -Force
        }
}

if ($Sign) {
    $wdk = Find-WdkToolchain
    if (-not $DryRun -and (-not $wdk.inf2cat -or -not $wdk.signtool)) {
        throw "Missing WDK inf2cat.exe or signtool.exe. Run -CheckOnly or -InstallToolchains first."
    }
    if (-not $DryRun -and -not (Test-IsAdmin)) {
        throw "Creating/trusting LocalMachine test-signing certificates requires an elevated Administrator PowerShell (or use -DryRun)."
    }

    $inf2catBin = if ($wdk.inf2cat) { $wdk.inf2cat } else { "inf2cat.exe" }
    $signtoolBin = if ($wdk.signtool) { $wdk.signtool } else { "signtool.exe" }
    $osTarget = if ($Platform -eq "ARM64") { "10_ARM64" } else { "10_X64" }
    $dllPath = Join-Path $OutDir "PineaUsbIdd.dll"
    $catPath = Join-Path $OutDir "PineaUsbIdd.cat"
    $cerPath = Join-Path $OutDir "PineaTest.cer"

    Invoke-Step `
        -Description "Generate driver catalog ($osTarget)" `
        -CommandDisplay "`"$inf2catBin`" /driver:`"$OutDir`" /os:$osTarget" `
        -Action {
            if (-not (Test-Path -LiteralPath (Join-Path $OutDir "PineaUsbIdd.inf") -PathType Leaf)) {
                Copy-Item -LiteralPath $InfSource -Destination (Join-Path $OutDir "PineaUsbIdd.inf") -Force
            }
            & $inf2catBin "/driver:$OutDir" "/os:$osTarget"
            if ($LASTEXITCODE -ne 0) { throw "inf2cat failed with exit code $LASTEXITCODE" }
        }

    Invoke-Step `
        -Description "Create/trust test certificate and sign PineaUsbIdd.dll + PineaUsbIdd.cat" `
        -CommandDisplay "New-SelfSignedCertificate ($CertSubject) + signtool sign /fd SHA256 `"$dllPath`" `"$catPath`"" `
        -Action {
            $cert = Get-ChildItem Cert:\LocalMachine\My |
                Where-Object { $_.Subject -eq $CertSubject -and $_.HasPrivateKey } |
                Sort-Object NotAfter -Descending |
                Select-Object -First 1
            if (-not $cert) {
                $cert = New-SelfSignedCertificate -Type CodeSigningCert -Subject $CertSubject -CertStoreLocation "Cert:\LocalMachine\My"
            }
            Export-Certificate -Cert $cert -FilePath $cerPath -Force | Out-Null
            Import-Certificate -FilePath $cerPath -CertStoreLocation "Cert:\LocalMachine\Root" | Out-Null
            Import-Certificate -FilePath $cerPath -CertStoreLocation "Cert:\LocalMachine\TrustedPublisher" | Out-Null

            & $signtoolBin sign /v /fd SHA256 /sm /s My /sha1 $cert.Thumbprint $dllPath $catPath
            if ($LASTEXITCODE -ne 0) { throw "signtool failed with exit code $LASTEXITCODE" }
        }
}

if ($InstallDriver) {
    $ts = Get-TestSigningState
    if (-not $DryRun) {
        if (-not (Test-IsAdmin)) {
            throw "Installing driver via pnputil requires an elevated Administrator PowerShell (or use -DryRun)."
        }
        if (-not $ts.testsigning_active) {
            throw "Windows TESTSIGNING is disabled. Safety guard refused install. Run as Administrator: 'bcdedit /set testsigning on' and reboot before -InstallDriver."
        }
        $catPath = Join-Path $OutDir "PineaUsbIdd.cat"
        $infOut = Join-Path $OutDir "PineaUsbIdd.inf"
        if (-not (Test-Path -LiteralPath $catPath -PathType Leaf) -or -not (Test-Path -LiteralPath $infOut -PathType Leaf)) {
            throw "Signed driver package not found in $OutDir. Run -Build and -Sign first."
        }
    }

    $infToInstall = Join-Path $OutDir "PineaUsbIdd.inf"
    Invoke-Step `
        -Description "Install PineaUsbIdd driver package (MI_03 only)" `
        -CommandDisplay "pnputil /add-driver `"$infToInstall`" /install" `
        -Action {
            & pnputil.exe /add-driver $infToInstall /install
            if ($LASTEXITCODE -ne 0) { throw "pnputil failed with exit code $LASTEXITCODE" }
        }
}
