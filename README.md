# PineaAI 双模 AI 语音助手与原生 USB AI KVM 终端

PineaAI 面向 Sipeed MaixCAM2 硬件平台构建。设备通过 Python 硬件网关控制原生 USB 屏幕读取与虚拟显示输出、USB HID 键鼠注入、语音交互与 640x480 触摸屏界面，同时向受信任局域网内的控制电脑提供标准 HTTP 接口与 MCP 服务。

**核心架构约束（V2）：**
- **严禁任何相机拍屏方案**：KVM 屏幕采集全面移除 `builtin_cam`（机身摄像头）及相机九点透视标定/遮挡检测路径，仅使用原生 USB 读屏、虚拟显示器、受支持的 UVC HDMI 采集或有线 USB ADB。
- **被控机与松果之间零网络传输**：禁用 `ncm.usb1` / RNDIS USB 虚拟网卡及 TCP `8081` (`PNVD`) / HTTP `/api/v1/video/push` 推流，所有被控端画面与键鼠均经由纯物理 USB（Display + HID / 有线 ADB）传输。
- **双部署架构区分**：目标架构 B 仅打包 `device-app` 与 `pinea-gud`（移除 `pinea-core` 与 Crush 推理进程）；旧架构 A（`core-go/cmd/pinea-core`）仅保留作对照与兼容迁移。

## 目录结构

| 路径 | 职责 |
| :--- | :--- |
| `core-go/cmd/pinea-gud/` 与 `core-go/internal/gud/` | ARM64 无 CGO 的 FunctionFS USB 显示接收服务（`pinea-gud`，支持 Linux DRM GUD 与 `PNIB` Bulk IDD，仅监听回环 `127.0.0.1:4097`） |
| `core-go/cmd/pinea-core/` 与 `core-go/internal/` | 旧架构 A Go Agent 守护进程（`:4096`）与 BlueZ BLE-HID / 工具注册表（V2 架构 B 仅作历史对照） |
| `device-app/` | 设备端 Python 运行时，包含原生视频读取（`gud` / wired `adb` / 可选 `uvc`）、HID 后端（`usb_gadget` / `bt_hid` / `hurra_uart` / wired `adb`）、语音链路、硬件输入锁定与即时松键、`:8080` FastAPI 网关与 640x480 触摸界面 |
| `freehand-rs/` | 面向 `447 MiB RAM, 0 Swap` 极限内存自研的轻量 Rust 板载总指挥运行时（`pinea-freehand-rs`，支持 ACP stdio 协议、会话级 Streamable HTTP MCP 代理、单重型进程互斥调度与生命周期钩子） |
| `host-bridge/windows/idd-usb-driver/` | Windows 原生 UMDF 2.0 `IddCx` + WDF USB Bulk OUT 虚拟显示驱动工程（`PNIB` 协议，状态：**原型 / 待构建与板测**） |
| `host-bridge/macos/usb-display-driver/` | macOS 原生 Apple DriverKit / `USBDriverKit` USB 虚拟显示驱动骨架（`PNIB` 协议，状态：**原型 / 待构建与板测**） |
| `host-bridge/src/pinea_host/` | 运行在独立控制电脑的 `pinea-host` 客户端、MCP stdio 适配器与视觉操作循环（旧网络推流 `display_sender.py` 与 `plan_bridge.py` 仅作历史迁移对照） |
| `docs/` | [README.md](docs/README.md) 资料索引、[pinea-cam-v2.md](docs/pinea-cam-v2.md) V2 方案、[usb-display-guide.md](docs/usb-display-guide.md) 原生 USB 显示指南与 [plan-setup-guide.md](docs/plan-setup-guide.md) 旧订阅接入参考 |
| `configs/` | `pinea-agent.example.yaml` 配置文件示例与 `opencode.mcp.example.json` 示例 |
| `tests/` 与 `host-bridge/tests/` | 设备端网关、协议、安全、无相机 KVM 与控制端 MCP/客户端单元测试 |
| `Makefile` | 架构 B 构建/部署（`build-b-arm64`、`deploy-b`）、旧架构构建、测试与本地模拟命令入口 |

## 硬件平台与四平台原生 USB 接线（无相机 · 零网络）

目标设备为 MaixCAM2，采用 AX630C 芯片、Ubuntu 22.04 aarch64 系统与 Linux 4.19.125 内核，可用系统内存约 447 MiB，无 Swap 分区，另有 512 MiB CMM 供媒体与 NPU 使用。

虽然 4.19.125 内核未内置内核态 `CONFIG_DRM_GUD` Gadget，但 MaixCAM2 的 DWC3 USB 2.0 控制器可通过用户态 **FunctionFS (`ffs.gud`)** + **ConfigFS (`hid.GS0/1/2`)** 组合模拟纯 USB Display + HID 复合设备（`VID=0x1D50, PID=0x614D`），仅占用 **3 IN / 4 OUT** 端点（完全在 DWC3 7 IN / 7 OUT 上限内，**零 `ncm.usb1`**）。

| 被控平台 | 原生视频采集与虚拟显示路径 | 键鼠输入后端 | 当前实现状态 | 禁止事项 |
| :--- | :--- | :--- | :--- | :--- |
| **Windows** | 原生 UMDF 2.0 `IddCx` + USB Bulk OUT (`host-bridge/windows/idd-usb-driver/`) -> `pinea-gud` (`PNIB`) | 标准复合 USB HID (`hid.GS0/1/2`) | **原型 / 待构建与板测** | 零虚拟网卡、零 TCP `8081`/HTTP 推流、零相机 |
| **Linux** | 主机原生内核 `DRM GUD` -> `pinea-gud` FunctionFS (`gud`) | 标准复合 USB HID (`hid.GS0/1/2`) | **可构建 / 待板测** | 零 `ncm.usb1`、零相机 |
| **macOS** | 原生 Apple DriverKit / `USBDriverKit` (`host-bridge/macos/usb-display-driver/`) -> `pinea-gud` (`PNIB`) | 标准复合 USB HID (`hid.GS0/1/2`) | **原型 / 待构建与板测** | 零机身相机拍屏、零九点标定、零网络推流 |
| **Android** | 原生有线 USB ADB 读屏 (`adb_screen.py`，绑定同一有线序列号与 `display_id`) | AOAv2 HID（待板测）或受限有线 ADB 输入（严格按键语义） | **原型实现 / 待板测** | 零相机、零无线/TCP ADB、禁止非左键/松键误 `tap` |
| **物理采集（可选通用）** | UVC HDMI 采集卡 `/dev/video*` | USB HID `usb_gadget` / BlueZ BLE-HID `bt_hid` / 串口 `hurra_uart` | 依赖外接 UVC 硬件 | 严禁使用 `builtin_cam` 替代 KVM 屏幕采集 |

### 语音与存储说明

板载双麦克风紧邻 1W 扬声器，语音模块默认采用半双工回声门控，在播放完毕并等待 250 毫秒尾音消散后再恢复录音。语音识别与合成支持 OpenAI 兼容接口、OpenBMB 接口以及板载 NPU 模型 SenseVoice 与 MeloTTS。

## OpenBMB / MiniCPM 模型深度分工与 MAP 配置

PineaAI 在本地与外部协同闭环中深度接入 **OpenBMB / MiniCPM 系列模型**，承担屏幕感知、视觉定位规划与自然语言语音回执三大核心任务：

| 模型序列 | 部署与接入方式 | 在闭环中承担的实质角色 |
| :--- | :--- | :--- |
| **OpenBMB MiniCPM-V 多模态视觉系列** | 通过 OpenBMB MAP 平台 OpenAI 兼容接口（或本地/上位机代理）接入 | 承担 `1280×720` 虚拟扩展副屏画面理解、UI 控件锁框定位（GUI Grounding）、多步键鼠动作规划，以及每次 USB HID 输入后的 `After-Frame` 新帧回读视觉核验（决定继续执行、重试或安全中止） |
| **OpenBMB VoxCPM 语音系列**（协同板载 SenseVoice / MeloTTS） | 通过 OpenBMB MAP 接口接入，配合板载 `250 ms` 半双工回声门控与 `1W` 扬声器 | 承担自然语言语音指令交互与任务执行完成、端点自检通过等关键节点的结构化语音回执播报 |

### MAP 平台零密钥泄漏配置示例

在本地或控制端环境变量注入 `${MODELBEST_API_KEY}` 后，参考如下配置接入 OpenBMB MAP（**严禁将真实 API Key 或设备绑定凭证写入代码库或配置文件**）：

```yaml
llm:
  provider: "openbmb"
  base_url: "https://api.modelbest.cn/v1"
  api_key: "${MODELBEST_API_KEY}"
  model: "MiniCPM-V-4.7"

voice:
  asr_provider: "sensevoice_npu"
  tts_provider: "openbmb_voxcpm"
  tts_base_url: "https://api.modelbest.cn/v1"
  tts_api_key: "${MODELBEST_API_KEY}"
  echo_tail_ms: 250
```

## 真机实测性能基线与安全边界（Sipeed MaixCAM2）

在 **AX630C（Ubuntu 22.04 aarch64，Linux 4.19.125）** 硬件平台上的实测基线如下：

- **极限内存稳态**：系统总可用内存 **`447.0 MiB`（`0 Swap`）**；通过 Rust `pinea-freehand-rs` 单重型进程互斥调度与精简架构 B 打包，双端服务 + `pinea-gud` + `FreeHand` 稳态内存占用约 **`262.6 / 447.0 MiB`**。
- **纯物理 USB 端点预算**：`FunctionFS (ffs.gud)` + `ConfigFS (hid.GS0/1/2)` 共占用 **`3 IN / 4 OUT`**（完全处于 DWC3 控制器 `7 IN / 7 OUT` 上限内，**`0` 虚拟网卡**、被控端零网络传输、全程零相机拍屏）。
- **端到端闭环实测时延**：USB 虚拟副屏采帧约 **`18 ms`** → OpenBMB `MiniCPM-V` 识屏锁框规划约 **`1.38 s`** → 物理 USB HID 键鼠注入约 **`1.6 ms`** → 动作后强制 `After-Frame` 新帧回读核验约 **`19 ms`**。
- **安全护栏与失效门控**：
  - **跨屏越界拦截（`Boundary Guard`）**：严格校验目标坐标处于已授权的虚拟副屏区域，拦截越界或主屏误触请求，保证主屏正常开发工作零抢占。
  - **触屏显式会话审批**：外部控制电脑经局域网接入 `16` 项 MCP 工具时，须经设备端 `640×480` 触屏点击「本轮会话允许」显式授权作用域。
  - **断线与未完成基准门控**：拔线、拓扑切换或尚未收齐完整基准帧（`!BaselineComplete` / `ConnectionEpoch` 变更）时，`/frame.jpg` 立即返回 `HTTP 503` 并锁定自动化 HID 输入，杜绝基于陈旧帧盲点。

## 快速开始

### 本地模拟运行（仅软件开发调试）

```bash
make build-go-local
make run-mock ARGS="--headless"
```

### 运行测试

```bash
make test-go
make test-py
make test-host
make test-all
```

### 编译与部署到备用 MaixCAM2（架构 B 优先）

架构 B 部署仅构建与打包 `device-app` 和 `pinea-gud`（不包含 `pinea-core` 与 Crush），且必须显式指定备用机 `HOST`，全程不会改动 `/boot/configs`：

```bash
make build-b-arm64
PINEA_SSH_PASS="<备用机SSH密码>" HOST="<备用机IP>" make deploy-b
```

或直接调用部署脚本执行架构 B 无界面冒烟检查（不依赖 `:4096/health`）：

```bash
PINEA_SSH_PASS="<备用机SSH密码>" bash device-app/scripts/deploy.sh --arch-b --host "<备用机IP>" --verify-headless
```

> [!NOTE]
> 旧架构 A（含 `pinea-core`）构建与部署目标保留为 `build-all-arm64` 与 `deploy-legacy` / `deploy`，仅用于对照环境，不作为 V2 架构 B 交付产物。

### 启用纯 USB Display + HID Gadget（零网卡）

在备用板启动独立 ConfigFS + FunctionFS USB KVM（仅枚举 `hid.GS0/1/2` + `ffs.gud`，不包含 `ncm.usb1`，并向 `pinea-gud` 传入 `--ffs-dir`）：

```bash
bash device-app/scripts/usb-gud-kvm.sh --dry-run start
sudo bash device-app/scripts/usb-gud-kvm.sh start
```

如需更新 `/boot/configs` 切换默认 USB Profile（修改前自动备份 `/boot/configs.bak`）：

```bash
bash device-app/scripts/switch_usb_profile.sh --dry-run usb-display-hid
sudo bash device-app/scripts/switch_usb_profile.sh usb-display-hid
```

切回 UVC 与 ADB 主机模式：

```bash
sudo bash device-app/scripts/switch_usb_profile.sh host-capture
```

## 控制电脑协同与网页伴侣

### 授权管理端网页伴侣

在受信任管理网浏览器访问 `http://<设备IP>:8080`，即可查看已授权画面、触发硬件输入锁定、配置账号与查看系统诊断（被控机严禁访问管理端网络入口）。

### 接入 `pinea-host`（外部控制模式）

`host-bridge` 仅依赖 Python 3.11 以上标准库，运行在独立控制电脑上。`probe` 默认仅检查 `/api/v1/status` 而**不**自动拉取 `/video/snapshot`（需要抓图时须显式传入 `--snapshot`）；`mcp` 适配器按配对角色过滤工具清单并强制布尔型 `down`：

```bash
PYTHONPATH=host-bridge/src python3 -m pinea_host.cli probe --url http://<设备IP>:8080
PYTHONPATH=host-bridge/src python3 -m pinea_host.cli probe --url http://<设备IP>:8080 --snapshot
PYTHONPATH=host-bridge/src python3 -m pinea_host.cli mcp --url http://<设备IP>:8080
```

> [!WARNING]
> 旧版通过 USB 虚拟网卡（`10.139.38.1` NCM / `10.139.37.1` RNDIS）走 TCP `8081` `PNVD` 或 HTTP `/api/v1/video/push` 的 `pinea-host display`、`make install-macos`（`CGVirtualDisplay`）及 `install-windows.ps1`（`pinea-win-display`）均已从 V2 原生 USB KVM 路径废弃。各平台原生驱动协议与集成细节见 [docs/usb-display-guide.md](docs/usb-display-guide.md)。

OpenCode 客户端可参考 [configs/opencode.mcp.example.json](configs/opencode.mcp.example.json) 配置本地 MCP 工具集。
