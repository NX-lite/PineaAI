# PineaUsbDisplayDriver — macOS 原生 USB 虚拟显示器 DriverKit 驱动脚手架

**当前实现状态**：**原型 / 待构建**（已完成 DriverKit `.iig`/`.cpp`、`Info.plist`、`entitlements.plist` 与 `PNIB` 线协议头文件；当前在 Windows 主机编写，尚未在 macOS Xcode 中编译、签名与板测）。

## 1. 架构说明（严格零相机 / 零网络回退）

- **绝对禁止项**：
  - **严禁**任何基于机身相机的屏幕拍摄方案；
  - **严禁**回退到 `ncm.usb1` / RNDIS 虚拟网卡、TCP `8081` (`PNVD`) 或 HTTP `/api/v1/video/push`。
- **原生 USB 链路**：
  1. 主机侧宿主应用通过 `CGVirtualDisplay` 创建无网络虚拟屏并读取脏矩形像素；
  2. 通过 IOKit `IOUserClient` (`PineaUsbDisplayUserClient`) 将 BGRA 帧递交给 DriverKit 系统扩展（`.dext`）；
  3. `PineaUsbDisplayDriver` 仅匹配 MaixCAM2 复合 USB 设备 `VID=0x1D50` (`7504`)、`PID=0x614D` (`24909`) 的 `bInterfaceNumber=3`（`ffs.gud`），绝不抢占 `0..2` 的 HID 键鼠触摸板接口；
  4. 通过 `IOUSBHostInterface::DeviceRequest` 发送 `PNIB_REQ_GET_DESCRIPTOR` / `SET_MODE` / `RESYNC` 控制请求，并将 32 字节 `PNIB` 帧头 + `RGB565` 载荷通过 `IOUSBHostPipe::AsyncIO` 写入 Bulk OUT 端点。

## 2. Apple DriverKit Entitlements 要求（真实限制）

macOS 对系统扩展（System Extension / DriverKit `.dext`）有严格的签名与权限门禁：
1. 必须向 Apple Developer 申请并获批 **`com.apple.developer.driverkit.transport.usb`** 授权（包含 `idVendor = 7504`, `idProduct = 24909`）及 `com.apple.developer.driverkit`、`com.apple.developer.driverkit.userclient-access`。
2. `entitlements.plist` 已声明上述权限，但**没有 Apple 签发的带 DriverKit USB 权限的 Provisioning Profile 时，无法在开启 SIP 的零售 macOS 上直接加载**。
3. 本地开发/板测阶段需要在 macOS 恢复模式关闭 SIP 或按 Apple 官方流程启用 `systemextensionsctl developer on` 并配置对应开发签名证书。

## 3. macOS + Xcode 构建与验证步骤

1. 在 macOS 上使用 **Xcode 15+** 创建/打开 DriverKit Target（`com.apple.product-type.driverkit-driver`）：
   - 将 `protocol.h`、`PineaUsbDisplayDriver.iig`、`PineaUsbDisplayDriver.cpp`、`Info.plist`、`entitlements.plist` 加入 `.dext` Target；
   - 在 Build Settings 链接 `DriverKit.framework` 与 `USBDriverKit.framework`；
   - 将 `.dext` 嵌入宿主 macOS App Bundle 的 `Contents/Library/SystemExtensions/` 目录。
2. 构建（示例命令行）：

```bash
xcodebuild -scheme PineaUsbDisplayDriver -configuration Release -sdk driverkit build
```

3. 开发机激活与板测（`待板测`）：
   - 设备端执行 `sudo bash device-app/scripts/usb-gud-kvm.sh start`；
   - 宿主运行 `systemextensionsctl developer on` 并通过宿主 App 激活 `com.pineacam.driver.PineaUsbDisplayDriver`；
   - 验证 `ioreg -p IOUSB -l` 中接口 `3` 由 `PineaUsbDisplayDriver` 托管，接口 `0..2` 保持系统原生 `IOUSBHIDDriver`；
   - 验证 `pinea-gud /status` 显示 `connected=true`、`protocol=idd-bulk`、`baseline_complete=true`。
