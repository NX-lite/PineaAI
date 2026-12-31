# PineaUsbIdd — Windows 原生 USB Bulk 间接显示器驱动 (UMDF 2.0 + IddCx)

**当前实现状态**：**可构建 / 待签名与板测**（已在本机 VS 2022 BuildTools `v143` + WDK `10.0.22621.0` 完成 `x64\Release\PineaUsbIdd.dll` 编译链接、`Inf2Cat` catalog 生成与 `InfVerif /u` 校验；需管理员 PowerShell 运行 `build-and-sign.ps1 -Sign -InstallDriver` 完成本地测试签名安装，随后上板联调）。

## 1. 架构定位（零虚拟网卡 / 零相机 / 零网络回退）

- **设备端**：MaixCAM2 运行 `usb-gud-kvm.sh` 复合 USB Gadget（`VID_1D50&PID_614D`），仅包含：
  - `MI_00`: `hid.GS0`（键盘，系统自带 `hidusb.sys`）
  - `MI_01`: `hid.GS1`（鼠标，系统自带 `hidusb.sys`）
  - `MI_02`: `hid.GS2`（绝对触摸板，系统自带 `hidusb.sys`）
  - `MI_03`: `ffs.gud`（Vendor Bulk OUT 显示接口，3 IN / 4 OUT，无 `ncm.usb1`）
- **主机端**：`PineaUsbIdd.inf` **仅绑定** `USB\VID_1D50&PID_614D&MI_03`，通过 UMDF 2.0 `IddCx` 创建虚拟显示器（默认 1280x720@60 / 1920x1080@60），并通过 WDF USB (`UmdfDispatcher=WinUsb`) 将 RGB565 脏矩形与完整基线帧按 `PNIB` 二进制协议直接写入 Bulk OUT 端点，由设备端 `pinea-gud` (`--protocol=auto` 或 `--protocol=idd-bulk`) 接收解码。
- **严禁回退**：不包含任何 NCM/RNDIS 虚拟网卡创建逻辑、不走 TCP `8081` 或 HTTP `/video/push`、不使用任何相机方案。

## 2. `PNIB` 线协议摘要

详见 [protocol.h](./protocol.h)，与设备端 `core-go/internal/gud/bulk_idd.go` 逐字节对齐：
- 32 字节小端打包帧头 (`PnibFrameHeader`): `magic=0x42494E50` (`PNIB`)、`version=1`、`flags` (`FULL_BASELINE=0x01`, `LZ4=0x02`, `JPEG=0x04`, `RGB565=0x08`)、`connection_epoch`、`frame_seq`、`x, y, w, h, display_w, display_h, payload_len`。
- EP0 Vendor 控制传输 (`0xC1` IN / `0x41` OUT，Interface 接收端)：`0x70 GET_DESCRIPTOR`、`0x71 SET_MODE`、`0x72 RESYNC`、`0x73 GET_STATUS`。

## 3. 构建、测试签名与安装步骤（需在安装 Visual Studio 2022 + WDK 10 的 Windows 上执行）

### 3.1 一键检查 / 构建 / 测试签名脚本 (`build-and-sign.ps1`)

已提供 [build-and-sign.ps1](./build-and-sign.ps1) 用于只读环境检测及后续在管理员权限下完成工具链安装、构建、测试签名与驱动安装（带 `-DryRun` 与 `TESTSIGNING` 安全门禁）：

```powershell
# 1. 只读检测当前环境（管理员权限、testsigning、VS2022、WDK 10、inf2cat/signtool）
powershell -ExecutionPolicy Bypass -File build-and-sign.ps1 -CheckOnly

# 2. 管理员 PowerShell 安装 VS2022 BuildTools + WDK 10（或先加 -DryRun 预览）
powershell -ExecutionPolicy Bypass -File build-and-sign.ps1 -InstallToolchains

# 3. 构建并生成测试签名包（需要管理员导入 LocalMachine 测试证书）
powershell -ExecutionPolicy Bypass -File build-and-sign.ps1 -Build -Sign

# 4. 在测试机启用 TestSigning 并重启后安装驱动
bcdedit /set testsigning on
# 重启后再运行：
powershell -ExecutionPolicy Bypass -File build-and-sign.ps1 -InstallDriver
```

### 3.2 手动构建 (`可构建` 阶段)

1. 安装 **Visual Studio 2022**（Desktop development with C++）及同版本 **Windows SDK + Windows Driver Kit (WDK 10)**。
2. 打开 **Developer Command Prompt for VS 2022**，在 `host-bridge\windows\idd-usb-driver` 目录执行：

```bat
msbuild PineaUsbIdd.vcxproj /p:Configuration=Release /p:Platform=x64
```

输出产物位于 `x64\Release\PineaUsbIdd.dll` 与 `PineaUsbIdd.inf`。

### 3.2 测试签名与开启 TestSigning

```powershell
# 1. 创建本地测试证书（管理员 PowerShell）
$cert = New-SelfSignedCertificate -Type CodeSigningCert -Subject "CN=PineaCAM Test Driver" -CertStoreLocation Cert:\LocalMachine\My
Export-Certificate -Cert $cert -FilePath PineaTest.cer
Import-Certificate -FilePath PineaTest.cer -CertStoreLocation Cert:\LocalMachine\Root
Import-Certificate -FilePath PineaTest.cer -CertStoreLocation Cert:\LocalMachine\TrustedPublisher

# 2. 生成 Catalog 并签名（使用 WDK inf2cat 与 signtool）
inf2cat /driver:x64\Release /os:10_X64
signtool sign /v /fd SHA256 /sm /s My /n "PineaCAM Test Driver" x64\Release\PineaUsbIdd.dll x64\Release\pineausbidd.cat

# 3. 在目标测试机启用测试模式并重启（一次性）
bcdedit /set testsigning on
```

### 3.3 安装与板测 (`待板测` 阶段)

1. 在设备端运行 `sudo bash device-app/scripts/usb-gud-kvm.sh start` 并用 USB-C 线连接 Windows 主机。
2. 在管理员命令行安装驱动并验证仅匹配 `MI_03`：

```bat
pnputil /add-driver x64\Release\PineaUsbIdd.inf /install
```

3. 验收核对：
   - 设备管理器“显示适配器”出现 `PineaCAM Native USB Display (Bulk IDD)`，“网络适配器”无新增虚拟网卡；
   - `MI_00..MI_02` 保持标准 USB HID 键盘/鼠标/触摸板；
   - 设备端 `pinea-gud /status` 显示 `connected=true`、`protocol=idd-bulk`、`baseline_complete=true`；
   - 插拔 USB-C 线后 `connection_epoch` 递增且重连后立即补发 `FLAG_FULL_BASELINE`。
