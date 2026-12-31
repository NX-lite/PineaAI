# 原生 USB 读屏与虚拟显示接入指南（无相机 · 零网络）

本文说明 MaixCAM2 与四类被控设备连接时的原生 USB 显示与输入架构。

> [!IMPORTANT]
> **架构硬性约束**：
> - **严禁任何相机方案**：KVM 屏幕采集禁用 `builtin_cam` 摄像头拍屏及九点透视标定。
> - **被控机与松果之间零网络**：禁用 `ncm.usb1` / RNDIS USB 虚拟网卡、TCP `8081` (`PNVD`) 及 HTTP `/api/v1/video/push` 推流，仅通过纯 USB 数据端点传输画面与标准 USB HID 键鼠（Android 走有线 USB ADB + AOAv2 / 受限 ADB 输入）。

## MaixCAM2 硬件与 FunctionFS 端点预算

MaixCAM2 采用 AX630C 芯片、Linux 4.19.125 内核与 USB 2.0 Type-C（DWC3 控制器），硬件端点总预算为 **7 IN / 7 OUT**。由于 4.19.125 内核未内置内核态 `CONFIG_DRM_GUD` Gadget，设备端通过用户态 **FunctionFS (`ffs.gud` + `pinea-gud`)** 与 **ConfigFS HID (`hid.GS0/1/2`)** 组合模拟纯无网卡复合 USB 设备（`VID=0x1D50`, `PID=0x614D`）：

| USB 接口 | 功能 | 端点占用 | 说明 |
| :--- | :--- | :--- | :--- |
| `MI_00` (`hid.GS0`) | Boot 键盘 | 1 IN, 1 OUT | 8 字节标准键盘报告 |
| `MI_01` (`hid.GS1`) | 相对鼠标 | 1 IN, 1 OUT | 4 字节相对位移与按键报告 |
| `MI_02` (`hid.GS2`) | 绝对触控板 | 1 IN, 1 OUT | 6 字节绝对坐标与按键报告 |
| `MI_03` (`ffs.gud`) | 显示数据接收 | 0 IN, 1 OUT | EP0 控制传输 + Bulk OUT EP1 帧数据（`bInterfaceClass=0xFF`） |
| **合计** | **纯 Display + HID** | **3 IN / 4 OUT** | **零 `ncm.usb1`**，完全满足 DWC3 7 IN / 7 OUT 预算 |

## 四平台原生路径与实现状态（E3）

| 平台 | 主机侧方案 | 设备侧接收与输入 | 实现状态 |
| :--- | :--- | :--- | :--- |
| **Windows** | 原生 UMDF 2.0 `IddCx` + WDF USB Bulk OUT（`host-bridge/windows/idd-usb-driver/`），INF 仅绑定 `VID_1D50&PID_614D&MI_03` | `pinea-gud` (`PNIB` Bulk IDD) + 标准 USB HID (`hid.GS0/1/2`) | **原型 / 待构建与板测** |
| **Linux** | 主机内核原生 `DRM GUD` (`CONFIG_DRM_GUD`) | `pinea-gud` FunctionFS (`gud`) + 标准 USB HID (`hid.GS0/1/2`) | **可构建 / 待板测** |
| **macOS** | 原生 Apple DriverKit / `USBDriverKit`（`host-bridge/macos/usb-display-driver/`） | `pinea-gud` (`PNIB` Bulk IDD) + 标准 USB HID (`hid.GS0/1/2`) | **原型 / 待构建与板测** |
| **Android** | 启用有线 USB 调试（严格禁止无线/TCP ADB），同序列号 + `display_id` 绑定 | `adb_screen.py` 有线抓图 + AOAv2 HID / 受限有线 ADB 输入 | **原型实现 / 待板测** |

### 1. Windows：UMDF 2.0 IddCx + USB Bulk OUT

- 驱动工程位于 `host-bridge/windows/idd-usb-driver/`（`protocol.h`、`Driver.h`、`Driver.cpp`、`PineaUsbIdd.inf`、`PineaUsbIdd.vcxproj`、`README.md`）。
- 驱动运行于 Windows UMDF 宿主进程，声明虚拟显示器（1280x720 / 1920x1080 EDID）并从 IddCx 交换链取帧，经 WDF USB Bulk OUT 管道发送 `PNIB` 帧到设备 `MI_03`。
- `PineaUsbIdd.inf` 仅匹配 `USB\VID_1D50&PID_614D&MI_03`，绝不绑定 `MI_00..MI_02` HID 接口，也不枚举任何虚拟网卡。
- 需使用 Windows WDK 构建并完成测试签名/正式驱动签名后在干净 Windows 测试机验收。

### 2. Linux：原生内核 DRM GUD

- 要求被控 Linux 主机内核启用 `CONFIG_DRM_GUD`（Linux 5.13+ 主线自带）。
- 松果端运行 `device-app/scripts/usb-gud-kvm.sh start` 挂载 `/dev/usb-ffs/gud` 并启动 `pinea-gud --ffs-dir /dev/usb-ffs/gud --protocol=auto`。
- `usb-gud-kvm.sh` 严格只创建 `hid.GS0/1/2` 与 `ffs.gud`（总计 3 IN / 4 OUT），严禁挂载 `ncm.usb1`。

### 3. macOS：Apple DriverKit / USBDriverKit 虚拟显示驱动

- 驱动骨架位于 `host-bridge/macos/usb-display-driver/`（`protocol.h`、`PineaUsbDisplayDriver.iig`、`PineaUsbDisplayDriver.cpp`、`Info.plist`、`entitlements.plist`、`README.md`）。
- 使用 `USBDriverKit` (`IOUserUSBHostInterface`) 通过与 Windows 相同的 `PNIB` Bulk OUT 协议向 `MI_03` 传输虚拟显示帧，不依赖相机拍屏、不依赖 `ScreenCaptureKit` / `CGVirtualDisplay` 网络推流、不触发 `ncm.usb1`。
- 构建与系统扩展加载需要 Apple 签发的 DriverKit 权限（包含 `com.apple.developer.driverkit.transport.usb` 等），详见该目录 `README.md`。

### 4. Android：有线 USB ADB + AOAv2 HID / 受限输入

- 松果作为 USB 主机，仅连接同一授权有线序列号与目标 `display_id` 的 Android 设备。
- `video/adb_screen.py` 与 `hid/adb_hid.py` 均强制拒绝含 `:` 或 `_adb-tls-connect` 的无线/TCP 目标。
- `ADBHIDBackend` 严格区分左键点击与按键按住/松开：不支持的按键（如 `right`、`middle`）或单独 `down=False` 抬起操作显式抛出异常拒绝，绝不退化为误 `tap`。AOAv2 HID 需按机型、系统版本与 USB 角色单独板测。

## `PNIB` USB Bulk Display 线协议摘要

`pinea-gud` 在保留原生 GUD 控制/Bulk 接收的同时，支持 `PNIB` v1 线协议（`--protocol=auto|gud|idd-bulk`）：

1. **32 字节打包小端帧头（`PnibFrameHeader`）**：
   - `[0..3]` `magic`: `0x42494E50`（ASCII `'P','N','I','B'` 小端）
   - `[4..5]` `version`: `1`
   - `[6..7]` `flags`: `FLAG_FULL_BASELINE=0x0001`、`FLAG_LZ4=0x0002`、`FLAG_JPEG=0x0004`、`FLAG_RGB565=0x0008`、`FLAG_XRGB8888=0x0010`
   - `[8..11]` `connection_epoch`: 单调连接代次
   - `[12..15]` `frame_seq`: 单调帧序号（`>= 1`）
   - `[16..23]` `x, y, w, h`: 矩形区域像素坐标与宽高
   - `[24..27]` `display_w, display_h`: 虚拟显示器逻辑分辨率（`1..4096`）
   - `[28..31]` `payload_len`: 紧随其后的有效载荷字节数（`1..16777216`）
2. **EP0 厂商控制请求（`0x70..0x73`，与 GUD `0x00..0x64` 无冲突）**：
   - `0x70` `PNIB_REQ_GET_DESCRIPTOR`（IN，32B）
   - `0x71` `PNIB_REQ_SET_MODE`（OUT，12B，重置 `baseline_complete=false` 并递增 `connection_epoch`）
   - `0x72` `PNIB_REQ_RESYNC`（OUT，触发重同步与清缓存）
   - `0x73` `PNIB_REQ_GET_STATUS`（IN，16B）

## 设备端防陈旧帧与断线保护

- `pinea-gud` 仅监听本机回环地址 `127.0.0.1:4097`（板内进程间通信，不向被控机或局域网开放）。
- 每次 USB 连接建立、断开或模式提交都会递增 `connection_epoch`，并将 `baseline_complete` 重置为 `false`；仅当收到覆盖 `(0, 0, width, height)` 的完整基准帧后才置为 `true`。
- 处于断开或 `!baseline_complete` 状态时，`/frame.jpg` 返回 HTTP `503`（`disconnected` / `baseline_incomplete`），网关与 `VideoManager` 立即锁定自动化 HID 输入，绝不复用断开前的陈旧画面。

## 设备端启动与 USB Profile 切换

预览并启动无网卡 GUD/PNIB KVM 模式：

```bash
bash device-app/scripts/usb-gud-kvm.sh --dry-run start
sudo bash device-app/scripts/usb-gud-kvm.sh start
```

切换 `/boot/configs` 配置（`usb-display-hid` / `device-gud-kvm` 不启用 `maix_usb_rndis` 或 `ncm.usb1`）：

```bash
bash device-app/scripts/switch_usb_profile.sh --dry-run usb-display-hid
sudo bash device-app/scripts/switch_usb_profile.sh usb-display-hid
```

## 已废弃的历史方案（严禁在 V2 KVM 启用）

以下路径仅作仓库遗留对照，在 V2 原生 USB KVM 模式下禁止注册、回退或作为验收证据：
- `ncm.usb1` / `RNDIS` USB 虚拟网卡 + TCP `8081` (`PNVD`) / HTTP `:8080/api/v1/video/push`（`display_sender.py`、`pinea-win-display`、`pinea-vdisplay.swift`）。
- 任何相机方案（`builtin_cam` 机身摄像头拍屏、九点标定与透视裁剪）。
