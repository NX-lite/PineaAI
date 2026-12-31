# 松果 CAM V2 目前实现的修改报告

**审查结论 · 暂缓整机发布。** 本报告基于基线 `b7885b2` 的隔离软件复测与代码审查，并已对齐当前 V2 **“严禁任何相机方案、四平台全面采用原生 USB 读屏/虚拟显示 + USB HID、零网络传输”** 的架构决策。在完成架构修复与四平台真机板测前暂缓整机发布。

截至当前，基线复测暴露的 E1–E3 工程约定问题、S01–S11 规格差距以及四平台原生 USB 驱动闭环正按模块推进修复与落地。建议把项目进度登记为 **W0–W5 持续收敛与架构对齐中，W6 尚缺完整板测，A01–A14 尚未完成发布验收**。

[验证计划](./pinea-cam-v2-verification-plan.md) · [复测输出与复现材料](./pinea-cam-v2-review-evidence.md) · [V2 规格](./pinea-cam-v2.md) · [原生 USB 显示指南](./usb-display-guide.md)

## 1　审查对象与四平台实现状态（E3）

本报告及规格文档位于仓库 `docs/` 目录，代码路径均相对当前仓库根目录。基线审查参考 `2c4d9b4..b7885b2` 的变更范围；针对用户“**不使用任何相机方案，仅使用原生 USB 读屏与虚拟显示**”的明确裁决，现行实现范围与四平台状态如下：

| 平台 / 模块 | 原生无相机路径与仓库落点 | 当前状态（E3） | 说明与边界 |
| --- | --- | --- | --- |
| **Windows** | 原生 UMDF 2.0 `IddCx` + WDF USB Bulk OUT 驱动（`host-bridge/windows/idd-usb-driver/`）-> `pinea-gud` (`PNIB`) + USB HID | **原型 / 待构建与板测** | INF 仅匹配 `VID_1D50&PID_614D&MI_03`，不绑定 HID、不建网卡；需 WDK 构建签名后板测 |
| **Linux** | 主机内核 `DRM GUD` -> `pinea-gud` FunctionFS + USB HID（`core-go/cmd/pinea-gud/`、`device-app/scripts/usb-gud-kvm.sh`） | **可构建 / 待板测** | ARM64 二进制可构建，需移除 `ncm.usb1`、对齐 `--ffs-dir` 并补充真机枚举与 epoch/baseline 板测 |
| **macOS** | 原生 Apple DriverKit / `USBDriverKit` 驱动骨架（`host-bridge/macos/usb-display-driver/`）-> `pinea-gud` (`PNIB`) + USB HID | **原型 / 待构建与板测** | 全面取消机身相机拍屏与九点标定；需 Apple DriverKit 授权与 Xcode 构建后板测 |
| **Android** | 原生有线 USB ADB 读屏 + AOAv2 HID / 受限有线 ADB 输入（`video/adb_screen.py`、`hid/adb_hid.py`） | **原型实现 / 待板测** | 需同有线序列号绑定、禁用无线 ADB 并修复 C9 非左键/松键误 `tap` |
| **旧历史基线统计** | 基线 `b7885b2` 4 次提交共改动 51 个文件（+33,094 / -2,585 行） | **历史对照** | 其中旧 Mac 相机临时路径与九点标定相关设计已作废，不再作为交付项 |

`core-go/` 内部已将 `pinea-gud`（原生 USB 显示接收端）与已退出架构 B 推理路径的 `pinea-core` 分开管理。

## 2　哪些结果已有证据

### 本次独立复测

| 对象 | 本次结果 | 能支持的判断 |
| --- | --- | --- |
| 设备 Python 测试 | 初跑 199 通过、1 跳过。临时补足 OpenCV 和 NumPy 后 **200/200**，含 V2 专项 64 项 | 已有测试在 macOS ARM64 通过，二维码软件解码用例确实执行 |
| 主机 Python 测试 | **56/56**，含 V2 专项 9 项 | 已有客户端、模拟服务与适配器测试通过 |
| Go 竞态测试 | 12 个有测试的包通过，3 个入口包无用例 | 旧模块回归有依据。Python 控制面需另验 |
| Web 与常量 | 1 段内联脚本语法通过。13 个非终态、4 个终态、11 个设备工具、16 个控制端工具 | 常量和语法成立。仍需两窗口和按角色的实操 |
| GUD 交叉构建 | ARM64 静态 ELF，5,701,794 字节 | 可以构建。尚缺 USB 枚举、收图、输入与回读 |
| 补充 C1–C11 | 三次输出完全一致，详见[证据页](./pinea-cam-v2-review-evidence.md) | 发现默认依赖注入、生命周期、协议字段和输入语义问题。观察脚本正常退出不表示验收通过 |

### 原记录的适用边界

- **第 1–251 行**记录旧架构、Mac 投屏、Crush 及早期 HID 实测。这里的成功不能抵扣 V2 的 FreeHand 与无网络 USB 验收。
- **第 252–308 行**列出 W0–W5 模块及较早的 195 项设备测试、59 项 V2 子集。第 291 行起的“通过”应保留在具体用例层。Web 脚本的 194,039 是字符数，UTF-8 字节数为 198,007。
- **第 310–341 行**记录 W6。两端各运行 198 项、各通过 197 项，缺项分别是开发机的 cv2 和板端的 Node。两端合并覆盖与单环境零跳过应分列。原文另列的 CLI 12 项包含在当前 200 项内。最后一次提交新增 2 项，当前需要在板上按同一提交重跑。
- **板端记录尚未独立复验。** 原文记录 FreeHand v0.1.6 完成 `initialize` 与 `session/new`，合计约 3.58 秒、RSS 约 51.9 MiB。另记主进程 RSS 124.6 MiB、系统可用 269.1 MiB、观察期间无 OOM。不同时间点的值不可叠加，和旧值 206 MiB 的差额约 63 MiB 仅为快照对比，仍缺同条件满载采样。
- 原文有 OpenBMB 模型列表、连通性和会话操作记录。仅探测到 Codex、Hermes，另五类未安装。9 次触控证明页面导航，`release_all` 和零位移只证明接口响应。原文提到 V1 备份与启动配置摘要，未附完整回滚及再升级演练。

## Standards

以下 3 项按仓库公布的工程约定检查。E1、E3 影响 A13 的候选包和回滚验收，E2 影响 A14 的 USB 隔离验收。前两项涉及沿用的旧脚本，不能全部归因于本轮新增代码。

| 编号 | 约定与证据 | 建议修改及复核 |
| --- | --- | --- |
| E1　发布入口 | [README.md](../README.md) 约定 B 不启动旧核心。[Makefile](../Makefile) 与 [部署脚本](../device-app/scripts/deploy.sh) 需提供架构 B 专用构建/部署入口（`build-b-arm64`、`deploy-b`、`--arch-b`），仅打包 `device-app` + `pinea-gud` 并显式要求目标 `HOST`（旧靶点保留为 `*-legacy`）。[app.yaml](../device-app/app.yaml) 亦需区分 B 清单 | 为 B 生成独立清单、启动参数和冒烟检查，默认排除 `pinea-core`、Crush、`--core-bin` 与 `:4096/health`。禁止静默向默认 IP 部署 |
| E2　GUD 启动 | [USB 指南](./usb-display-guide.md) 要求无 USB 网卡。[usb-gud-kvm.sh](../device-app/scripts/usb-gud-kvm.sh) 须彻底移除 `ncm.usb1`（仅保留 `hid.GS0/1/2` + `ffs.gud` = 3 IN / 4 OUT），并将 `--ffs` 修正为 `--ffs-dir` 以匹配 [pinea-gud/main.go](../core-go/cmd/pinea-gud/main.go)。[switch_usb_profile.sh](../device-app/scripts/switch_usb_profile.sh) 的原生 USB KVM 配置同样禁止启用 RNDIS/NCM | 检查脚本生成配置、`--dry-run` 输出与启动参数一致性，再上板核查实际 USB 枚举与端点占用 |
| E3　交付可追溯性 | [docs/README.md](./README.md) 与 [docs/usb-display-guide.md](./usb-display-guide.md) 须对齐实际工作区路径，并对四平台逐一标明 **原型 / 可构建 / 待板测** 状态 | 统一标注四平台实现状态与驱动路径（`host-bridge/windows/idd-usb-driver/`、`host-bridge/macos/usb-display-driver/`、`core-go/cmd/pinea-gud/`、`adb_screen.py` / `adb_hid.py`），记录源码提交、工具链与产物摘要 |

格式检查另有一处提示。`git diff --check 2c4d9b4..b7885b2` 报告 `device-app/pinea_hw/v2/tools_service.py:1169` 文件末尾多余空行，不影响上述功能判定。

## Spec

以下 11 项对照 [V2 规格第 12 章](./pinea-cam-v2.html#s12)。C 编号对应补充复测。标注“代码核对”的判断没有上板执行。P0 建议先修复再做相关实机操作，P1 应在相应能力启用前闭合。

### S01　P0　内存采样未接上默认控制器 · A01

**C1 复现。** 将系统内存读取函数替换成 47 MiB。独立调度器进入紧急状态并排队。按实际启动方式构造的控制器没有调用读取函数，采样显示 256 MiB，放行了需求 80 MiB 的任务。

[main.py](../device-app/main.py) 第 322 行（基线 `b7885b2`）未传采样器，相关 `controller.py` 固定值覆盖了 `scheduler.py` 的系统读取。恢复真实采样，按阶段和并发组合查档，缺样、过期、缺档时暂停。启动、交接和回收都应留存可用量与预留记录。

### S02　P0　任务拒绝留档，队列晋升后没有启动 · A01、A05

**C3、C4 复现。** 100 MiB 条件下提交被拒绝，返回 503，存档消息仍从 0 增至 1。两个模拟任务结束后，第三个任务已占调度器运行位，控制器仍显示排队，没有执行线程，也未调用指挥模型。

核对 `controller.py:541–550,599–667,818–821` 和 `scheduler.py:573–585,756–813`。把请求去重、占位、切号锁和消息提交作为一次受理操作。由唯一的队列消费者处理晋升、取消、过期及失败回收。拒绝时撤销临时附件和消息。

### S03　P0　取消和探测未覆盖完整的重进程生命周期 · A01、A04

**C8、C10 复现。** 让模拟工作线程延迟退出，控制器已返回取消完成，第二个重型许可可立即取得。FreeHand 持有许可时，模拟探测器仍收到版本和帮助探测。这里测到的是许可时序，实际进程重叠次数须上板记录。

核对基线控制面的执行器生命周期。让登录、探测、推理、汇总共用一个受控入口，确认整棵进程树退出后再释放。超时进入待核对并维持切号锁。

### S04　P0　外控待批时仍能切号 · A02、A11

**C2 复现。** A 账号下，常用电脑申请控制返回 202，待批时可激活 B。对照组先批准再切号会被拦截。这个复现针对外控申请，不能推断所有触屏待批都会失效。

基线 `control.py` 255–320 在批准时才切外部模式，`controller.py:324–333` 仅以当前模式判断占用。应在申请受理时登记账号与授权代次，拒绝、过期或取消核清后才能解锁。单纯的授权预览不占任务锁。

### S05　P0　FreeHand 委派可能被误报为已完成 · A05、A06、A09

**C5 对照。** 两组都用同一控制器、模拟 ACP 对端和模拟 CLI。第二组直接调用真实网关内的 MCP 工具处理函数，省去 HTTP 和认证层。未对真实 FreeHand 或外部模型发请求。

| 首轮如何交回委派 | 账本结果 | 指挥回合 | CLI 执行 | 主任务 / 汇总 |
| --- | --- | ---: | ---: | --- |
| 测试专用的 ACP 返回字段 `delegation` | completed | 2 | 1 | completed / completed |
| MCP 处理函数受理后，ACP 正常返回 `end_turn` | **accepted** | **1** | **0** | **completed / none** |

[网关](../device-app/pinea_hw/gateway/server.py) 写入账本，FreeHand ACP 客户端从当前调用的局部列表取回执，`controller.py` 见不到回执时直接结项。

应把每一轮已确认的回执作为交接依据，按运行、指挥回合和调用 ID 只领取一次。交接前核实允许的绑定，未结回执阻止终态。确认 FreeHand 退出后执行，再恢复原会话汇总。协议对照见 [FreeHand v0.1.6 会话 MCP](https://github.com/microsoft/FreeHand/blob/v0.1.6/docs/acp.md) 和 [ACP 回合结束规则](https://agentclientprotocol.com/protocol/v1/prompt-turn)。标准允许正常结束当前回合，不能要求对端额外返回本地测试字段。

### S06　P1　重启续接、预算和汇总恢复不完整 · A06、A08、A09

**C6 复现及代码核对。** 在相同数据目录新建 ACP 客户端，查不到上一客户端的运行账本。`freehand_acp.py:129–171` 用内存字典维护交接，283 行的指挥费用累计方法未见调用。控制器 1027–1075 为每次 CLI 传入完整时限，缺失费用回填 0，未传 `resume_key` 和委派图片。CLI 请求和结果字段见 `cli_executors.py:499–553,1100–1118,1258–1263`。

持久化受理、结果引用、费用是否已知、剩余预算与原会话绑定。每次派发扣除已用及预留汇总额度。已确认订阅允许用次数和总时间约束，计费不明的执行者不得套用订阅规则。恢复时优先查询结果，绝不因回执丢失重做动作。

### S07　P0　审批资格与汇总权限存在缺口 · A03、A09、A10

**C7 复现及代码核对。** 仅重试汇总传入空许可集，工具枚举仍得到 11 项。此次仅枚举，没有执行设备动作。见 `freehand_acp.py:1643–1650` 和 `gateway/server.py:3733–3738,3797–3800`。

[触屏新增账号](../device-app/pinea_hw/ui/app_ui.py) 把输入密钥的账号标成已登录、审批通过。上述赋值无法证明真实版本的全部原生能力均受审批约束。应将凭据有效、登录状态、审批能力和调度资格分开记录。空许可集必须拒绝所有未授权工具，包含列出及调用两个入口。

### S08　P1　图像与五类协议还需验证真实任务路径 · A07、A08

**C11 复现。** 发送一张合成 PNG，模拟对端声明支持图片。捕获的 ACP 图片块含附件 ID、摘要、尺寸和 `mime_type`，缺少标准的 `data` 和 `mimeType`。对照 [ACP 图片内容块](https://agentclientprotocol.com/protocol/v1/content)、`sessions.py:75–104`、`controller.py:777–784` 与 `freehand_acp.py:1538–1549`。应在权限与大小校验后按协议编码已授权内容，保留原始图文顺序。

**代码核对。** 控制器 497–509 通过协议客户端查模型及测凭据，712–743 可纳入非 CLI 绑定，840–853、991–1048 的委派统一落到 CLI 执行器。需要明确 FreeHand 原生接入、单次 HTTP 请求和 CLI 的路由边界。用五类测试端点逐个证明真实任务到达预期目标，禁止透明改投。

### S09　P0　设备动作没有统一进入帧与回执校验 · A04、A10、A14

**代码核对。** `control.py:442–535` 具有授权、帧和回执校验。REST 与 MCP 经过部分角色及急停检查后，在 `gateway/server.py:3142–3159,3871–3889` 直接调用 HID，未见生产入口调用 `ControlManager.execute_action`。授权辅助判断 3519–3530 也未检查到期时间。

让每个输入入口在实际执行前复核有效期、账号、当前主控、目标屏、帧新鲜度及视口。相同动作只落地一次，必须看到操作后的新帧才确认成功。回读不明时停止后续动作。急停与松键应保留独立可用的停止路径。

### S10　P0　预览撤权、普通配对端可见范围与无相机 KVM 隔离 · A10、A14

**代码核对与修复要求。** 按屏幕角色与具体连接代次授权，预览流须在每帧前核对权限与代次。`host-bridge/src/pinea_host/cli.py` 的 `probe` 默认不应请求 `/video/snapshot`（仅在显式 `--snapshot` 时才抓图）；`host-bridge/src/pinea_host/mcp_server.py` 须按配对角色过滤 `tools/list`（普通配对端仅可见 `pinea_status`）。同时，`video/manager.py`、网关、Web 与触屏 KVM 视图须彻底移除 `builtin_cam` 相机采集选项与网络 `usb_display` 回退。

### S11　P0　四平台原生 USB 读屏/虚拟显示（无相机 · 零网络）与 Android 按键语义 · A04、A12、A14

| 平台 | 已有落点与状态（E3） | 修改与验收边界 |
| --- | --- | --- |
| **Windows** | `host-bridge/windows/idd-usb-driver/`（UMDF 2.0 `IddCx` + USB Bulk OUT `PNIB` 工程，`PineaUsbIdd.inf` 仅匹配 `MI_03`），状态：**原型 / 待构建与板测** | 通过 `pinea-gud` `bulk_idd` 接收并经标准 USB HID 回传；需 WDK 构建签名、核验虚拟副屏扩展/复制、休眠重连与零网卡/零 TCP 推流，严禁复用旧网络发送器或相机 |
| **Linux** | `core-go/cmd/pinea-gud/` + `device-app/scripts/usb-gud-kvm.sh`（原生 DRM GUD + FunctionFS），状态：**可构建 / 待板测** | 落实 E2 零 `ncm.usb1` 与 `--ffs-dir`，在 `framebuffer.go` 与 `gud_display.py` 实装单调 `connection_epoch` + `baseline_complete` 门控（断线/未完整时 `/frame.jpg` 返回 503，绝不返回陈旧帧），实测内核绑定与增量恢复 |
| **macOS** | `host-bridge/macos/usb-display-driver/`（Apple DriverKit / `USBDriverKit` 驱动骨架，`PNIB` 协议），状态：**原型 / 待构建与板测** | **彻底移除机身相机拍实体主屏方案与九点标定/遮挡逻辑**；仅走原生 USB 虚拟显示驱动 -> `pinea-gud` FunctionFS + USB HID，零相机、零网络、零 `CGVirtualDisplay` 网络推流，须实测 DriverKit 签名授权与系统扩展加载 |
| **Android** | `device-app/pinea_hw/video/adb_screen.py` + `device-app/pinea_hw/hid/adb_hid.py`（有线 USB ADB 读屏 + AOAv2 HID / 受限 ADB 输入），状态：**原型实现 / 待板测** | **C9** 修复：`mouse_button(..., down=False)` 与非左键（`right`/`middle`）严禁退化为 `tap`（显式拒绝），`release_all()` 零 `tap`；视频与 HID 共享同一已授权有线序列号与 `display_id`；拒绝含 `:` 或 `_adb-tls-connect` 的无线目标；严禁相机拍屏 |

## 建议修改顺序

1. 先修默认采样、队列、重型进程互斥和待批切号，将 C1–C4、C8、C10 固化为回归断言。同时修正 B 构建和 USB 配置，避免后续测试走到旧链路。
2. 打通真实 MCP 回执、原会话汇总和预算恢复。把审批、图片、七类 CLI 和五类协议接到同一套验收记录。未验真路径保持不可选。
3. 统一输入校验与逐帧撤权，再分平台验证取图、操作和回读。完成双端重连、长稳与恢复演练后，再判定发布。

**汇总。** 工程约定 3 项，规格差距 11 项。最严重的用户可见错误是 S05 的委派未执行却报告完成。447 MiB 设备进入压力测试前首先应修复 S01。
