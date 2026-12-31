# 松果 CAM V2 计划与资料索引

评审从 [V2 完整实施方案](./pinea-cam-v2.md) 开始。四个平台的硬件兼容性与 447 MiB 设备的内存收益仍待真机板测验证。

本索引所有路径均相对于当前仓库根目录，与实际工作区目录对齐。

> [!IMPORTANT]
> **V2 架构铁律（无相机 · 零网络 KVM）**：
> 1. **不使用任何相机方案**：KVM 屏幕采集全面禁用机身摄像头（`builtin_cam`），已删除 macOS 机身相机拍实体主屏临时方案、九点相机标定与透视/遮挡检测章节。
> 2. **被控机与松果之间零网络**：禁用 `ncm.usb1` / RNDIS、TCP `8081` (`PNVD`) 与 HTTP `/api/v1/video/push`，四平台均走原生 USB 读屏/虚拟显示 + USB HID（或 Android 有线 USB ADB + AOAv2/受限 ADB 输入）。

## V2 实现审查与验证

下列审查与验证文档保存在 `docs/` 目录。当前软件静态/单测审查已完成，整机板测、实机四平台枚举和回滚演练仍待完成。

| 文档 | 主要内容 |
| --- | --- |
| [实现修改报告](./pinea-cam-v2-implementation-review.md) | 架构差距、E1–E3 工程规范、S01–S11 规格项、四平台原生 USB 实现状态（`原型 / 可构建 / 待板测`）与修改顺序 |
| [验证计划](./pinea-cam-v2-verification-plan.md) | A01–A14 放行条件、447 MiB 采样与长稳、真实委派、四平台无相机原生 USB 验收与回滚 |
| [隔离复测证据](./pinea-cam-v2-review-evidence.md) | 历史基线复测时的测试计数、C1–C11 观察输出和复现脚本（仅作历史问题对照） |

## 本地文档

| 路径 | 用途 | 适用范围 |
| --- | --- | --- |
| [docs/README.md](./README.md) | 计划索引、工程入口与四平台实现状态 | 本页 |
| [docs/pinea-cam-v2.md](./pinea-cam-v2.md) | 双模式 AI KVM 的架构、无相机原生 USB 方案、实施顺序、验收标准和回滚 | V2 评审依据 |
| [docs/usb-display-guide.md](./usb-display-guide.md) | 四平台原生 USB 显示驱动、FunctionFS `pinea-gud`、`PNIB` 协议与无网卡配置 | V2 原生 USB 显示指南 |
| [README.md](../README.md) | 项目目录、硬件预算、架构 B 构建部署、USB Gadget 与主机接入 | 工程总览 |
| [docs/pinea-cam-v2.html](./pinea-cam-v2.html) | 早期评审 HTML 快照（含历史交互模拟，部分表述以 [pinea-cam-v2.md](./pinea-cam-v2.md) 为准） | 历史交互版 |
| [docs/plan-setup-guide.md](./plan-setup-guide.md) | 多账号、订阅、代理、设备 CLI、Crush 和登录 | 旧架构 A 接入参考 |

## 四平台原生 USB 实现状态（E3）

| 平台 | 原生方案与仓库落点 | 实现状态 |
| --- | --- | --- |
| **Windows** | UMDF 2.0 `IddCx` + USB Bulk OUT（[host-bridge/windows/idd-usb-driver/](../host-bridge/windows/idd-usb-driver/)）-> `pinea-gud` (`PNIB`) + USB HID | **原型 / 待构建与板测** |
| **Linux** | 主机内核 `DRM GUD` -> `pinea-gud` FunctionFS + USB HID（[device-app/scripts/usb-gud-kvm.sh](../device-app/scripts/usb-gud-kvm.sh)，零 `ncm.usb1`） | **可构建 / 待板测** |
| **macOS** | Apple DriverKit / `USBDriverKit` 虚拟显示驱动（[host-bridge/macos/usb-display-driver/](../host-bridge/macos/usb-display-driver/)）-> `pinea-gud` (`PNIB`) + USB HID | **原型 / 待构建与板测** |
| **Android** | 有线 USB ADB 读屏 + AOAv2 HID / 受限有线 ADB 输入（同序列号绑定，零无线 ADB，严格按键语义） | **原型实现 / 待板测** |

## V2 章节直达（[pinea-cam-v2.md](./pinea-cam-v2.md)）

| 章节 | 主要内容 |
| --- | --- |
| 01　目标与范围 | 严禁相机 KVM、四平台原生 USB、架构 B 边界、Facts 与待验证项 |
| 02　设备架构 | 本机与外部控制、四平台原生 USB 接线、主副屏切换、FreeHand 与 ACP、旧服务迁移 |
| 03　低内存调度 | 447 MiB、零交换空间、进程互斥、预留和回收 |
| 04　账号与审批 | 任务状态、切号限制、批准、拒绝、取消 |
| 05　会话与事件 | 持久化、多图、工具截图和断线恢复 |
| 06　协议适配 | 模型接口、流式响应、错误与重试 |
| 07　执行者 | 七类 CLI、执行资格、控制电脑的职责 |
| 08　工具与硬件 | MCP、常用电脑、设备与控制端工具、HID |
| 09　接口与权限 | 配对、控制申请、配置、网关与访问控制 |
| 10　触屏与 Web | 触屏四页、设置五区、Web 工作区和双端同步 |
| 11　实施顺序 | W0 至 W6、文件与职责、联调依赖 |
| 12　验收矩阵 | A01 至 A14、内存实测、四平台无相机原生 USB 验收和回归 |
| 13　部署与回滚 | 备用设备、隔离、升级、恢复和证据留存 |
| 14　已确认的决策 | 产品决策、待实测参数和完成定义 |

## 现有工程与配置入口（与实际工作区对齐）

| 用途 | 项目内路径 |
| --- | --- |
| 示例配置与设备清单 | [configs/pinea-agent.example.yaml](../configs/pinea-agent.example.yaml) · [configs/opencode.mcp.example.json](../configs/opencode.mcp.example.json) · [device-app/app.yaml](../device-app/app.yaml) |
| 设备启动、配置与网关 | [device-app/main.py](../device-app/main.py) · [device-app/pinea_hw/config.py](../device-app/pinea_hw/config.py) · [device-app/pinea_hw/safety.py](../device-app/pinea_hw/safety.py) · [device-app/pinea_hw/gateway/server.py](../device-app/pinea_hw/gateway/server.py) |
| 触屏与 Web 源码 | [device-app/pinea_hw/ui/app_ui.py](../device-app/pinea_hw/ui/app_ui.py) · [device-app/pinea_hw/gateway/static/index.html](../device-app/pinea_hw/gateway/static/index.html) |
| 视频、键鼠与语音 | [device-app/pinea_hw/video/](../device-app/pinea_hw/video/) · [device-app/pinea_hw/hid/](../device-app/pinea_hw/hid/) · [device-app/pinea_hw/voice/](../device-app/pinea_hw/voice/) |
| FunctionFS USB 显示接收端 | [core-go/cmd/pinea-gud/main.go](../core-go/cmd/pinea-gud/main.go) · [core-go/internal/gud/](../core-go/internal/gud/) · [device-app/pinea_hw/video/gud_display.py](../device-app/pinea_hw/video/gud_display.py) |
| Windows / macOS 原生 USB 驱动 | [host-bridge/windows/idd-usb-driver/](../host-bridge/windows/idd-usb-driver/) · [host-bridge/macos/usb-display-driver/](../host-bridge/macos/usb-display-driver/) |
| 独立控制电脑客户端与 MCP | [host-bridge/src/pinea_host/client.py](../host-bridge/src/pinea_host/client.py) · [host-bridge/src/pinea_host/mcp_server.py](../host-bridge/src/pinea_host/mcp_server.py) · [host-bridge/src/pinea_host/vlm_agent.py](../host-bridge/src/pinea_host/vlm_agent.py) · [host-bridge/src/pinea_host/cli.py](../host-bridge/src/pinea_host/cli.py) |
| 旧架构 A 与废弃网络桥接（仅对照） | [core-go/cmd/pinea-core/main.go](../core-go/cmd/pinea-core/main.go) · [core-go/internal/](../core-go/internal/) · [host-bridge/src/pinea_host/plan_bridge.py](../host-bridge/src/pinea_host/plan_bridge.py) · [host-bridge/src/pinea_host/display_sender.py](../host-bridge/src/pinea_host/display_sender.py) |
| 构建与设备脚本 | [Makefile](../Makefile) · [scripts/](../scripts/) · [device-app/scripts/](../device-app/scripts/) |
| 回归用例 | [tests/](../tests/) · [host-bridge/tests/](../host-bridge/tests/) · [scripts/e2e_touch_driver.py](../scripts/e2e_touch_driver.py) |
