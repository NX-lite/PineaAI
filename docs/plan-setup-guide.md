# PineaCAM 本机多账号与订阅接入指南

PineaCAM 支持在 MaixCAM2 设备端直接管理多品牌订阅账号、本地 CLI 路由、API 密钥与出站代理，无需在电脑端启动桥接进程。设备本地配置与凭证由 `core-go` 守护进程统一维护，Web 伴侣 `/#auth` 页面与设备触摸屏界面共用同一套状态机。

## 硬件与单进程约束

MaixCAM2 采用 AX630C 芯片、Ubuntu 22.04 aarch64 系统与 Linux 4.19.125 内核，可用系统内存为 447 MiB，无 Swap 分区。`device-app` 与 `pinea-core` 常驻约 130 至 170 MiB，留给单次 CLI 推理或登录流程的峰值内存预算为 150 MiB。

为避免并发子进程耗尽内存，设备端对外部 CLI 执行单进程互斥调度，同一时刻只运行一个推理或登录子进程。设备端支持通过环境变量 `PINEA_BACKEND=auto|crush|builtin` 选择代理执行后端：安装有 `/root/.pinea/bin/crush` 且处于 `auto` 或 `crush` 模式时，优先调用 `charmbracelet/crush` `v1.1.0` ARM64 原生二进制执行多轮工具循环与文件读写，否则回退至内置 Go 推理循环 `builtin`。对 `NousResearch/hermes-agent` 而言，设备端默认采用 `local_single_turn` 本机单轮模式；需要多轮长会话或定时后台任务时，可切换至 `remote_gateway` 远程网关模式。

### Crush 后端与内存控制

`charmbracelet/crush` `v1.1.0` 为静态 Go 二进制，部署于 `/root/.pinea/bin/crush`，单次非交互推理约占 42 至 65 MiB 内存，适配 447 MiB 无 Swap 硬件环境：

1. 启动 Crush 子进程时，守护进程注入 `GOMEMLIMIT=48MiB`，限制 Go 运行时堆内存增长。
2. Crush 通过本地 OpenAI 兼容代理端点 `:4096/v1` 与 `pinea-core` 通信，自动复用设备当前激活账号的认证签名、OAuth 令牌与出站代理配置。
3. Crush 通过 MCP 端点 `:8080/mcp` 挂载设备硬件工具，在单次任务中完成相机拍照、屏幕显示、语音播报与系统状态读取。
4. 语音输出采用 `VoxCPM2` 云端 TTS 合成并流式下发音频分片，设备端免于加载本地神经网络语音模型权重，将常驻与峰值内存留给推理调度与相机采集。

## 代理与网络连通性预检

当设备处于受限网络环境时，先在 Web 伴侣 `http://<设备IP>:8080/#auth` 的 **`本机出站代理与连通性预检`** 卡片配置出站代理。

1. 填写 HTTP 或 SOCKS5 代理地址，例如 `http://127.0.0.1:7890`。
2. 在绕过地址栏保留内网段，例如 `localhost,127.0.0.1,10.0.0.0/8`。
3. 勾选 **`启用代理转发`** 并点击 **`保存代理配置`**，系统写入 `/config/proxy` 并同步应用到登录与探测请求。
4. 点击 **`检测连通性`** 调用 `GET /api/v1/auth/network-check`，查看各上游服务的状态、耗时与异常说明。

设备端脚本安装阶段也可通过 `--proxy <URL>` 参数直接走同一代理拉取二进制与 Python 依赖。

## 支持的品牌与接入模式

Web 伴侣 `/#auth` 与触摸屏账号面板提供 OpenBMB MAP、9 个主流编码品牌与官方白名单 `NousResearch/hermes-agent` 共 11 个入口。

| 品牌标识 | 显示名称 | 认证与路由方式 | 默认协议与端点说明 |
| :--- | :--- | :--- | :--- |
| `openbmb` | OpenBMB MAP | 设备绑定 `map_device`（RFC 9421 ECDSA P-256 签名）或个人 `api_key` | `openai_chat`，默认 `https://api.modelbest.cn/v1`，模型 `MiniCPM-V-4.7-1B` |
| `codex` | Codex 路由 | OAuth 登录或 Bearer 令牌，本机 `codex` CLI | `openai_responses`，默认 `https://api.openai.com/v1`，模型 `gpt-5.3-codex` |
| `opencode` | OpenCode Go/Zen | API Key，支持 `Go` 与 `Zen` 一键切换 | `openai_chat`，`https://opencode.ai/go/v1` 或 `https://opencode.ai/zen/v1` |
| `antigravity` | Antigravity | OAuth 登录与原生接口 | `gemini_native`，默认 `https://generativelanguage.googleapis.com/v1beta` |
| `claude_code` | Claude Code 路由 | `x-api-key` 或 `Bearer` 请求头，支持 Sonnet / Opus / Haiku 别名映射 | `anthropic`，默认 `https://api.anthropic.com` |
| `github_copilot` | GitHub Copilot | GitHub Device Flow 设备码授权 | `openai_chat`，默认 `https://api.githubcopilot.com` |
| `workbuddy` | WorkBuddy | 腾讯云本机授权或 Bearer 令牌 | `openai_chat`，默认 `https://api.workbuddy.tencent.com/v1` |
| `codebuddy` | CodeBuddy CLI | 腾讯云本机授权或 Bearer 令牌 | `openai_chat`，默认 `https://api.codebuddy.tencent.com/v1` |
| `zcode` | ZCode CN/Intl | 智谱 GLM API Key，支持国内站 `cn` 与国际站 `intl` 切换 | `openai_chat`，支持 CN 与 Intl 对应端点 |
| `qoder` | Qoder PAT/BYOK | 个人访问令牌 `pat` 或自定义 BYOK 端点 | `openai_chat`，默认 `https://api.qoder.com/v1` |
| `hermes` | Hermes Agent | 官方白名单 `NousResearch/hermes-agent`，默认 `google-ai-ultra` | `cli` 本机单轮或 `openai_chat` 远程网关 |

### OpenBMB MAP 平台接入说明

OpenBMB MAP (`openbmb`) 排在品牌列表首位，支持两种接入模式与多模态语音能力：

1. **设备绑定免密钥模式 (`map_device`)**：
   - 状态目录位于 `/root/.config/modelbest`（可通过环境变量 `MAP_STATE_DIR` 覆盖），保存 P-256 设备私钥 `device_p256.pem` 与绑定凭证 `binding.json`（均为 `0600` 权限）。
   - 在 `https://platform.modelbest.cn` 生成 MaixCAM 设备绑定二维码后，在 Web 伴侣选中 **`OpenBMB MAP`**，切换至 **`设备绑定 免密钥 (map_device)`**，粘贴二维码 JSON 并点击 **`提交绑定二维码 JSON`**（或通过接口 `POST /api/v1/auth/map-binding/claim` 提交）。
   - `pinea-core` 按 RFC 9421 (`ecdsa-p256-sha256`, 标签 `maix`) 对请求进行签名，先向平台提交认领获取 6 位配对码，在网页确认配对码后轮询换取设备密钥，依次校验 `GET /v1/models` 与 `POST /ack`，随后自动导入并激活 `import_openbmb_device`。
   - 后续 `POST /v1/chat/completions` 对话请求同样附带 RFC 9421 `Signature-Input`、`Content-Digest` 与 `Signature` 请求头，并禁用 HTTP 重定向以防止设备密钥泄露。
   - 若固件已先完成绑定，点击 **`刷新绑定状态`** 或 **`导入本机设备绑定`** 即可直接导入已有 `binding.json`。
2. **个人 API Key 模式 (`api_key`)**：
   - 在编辑器填写从 `platform.modelbest.cn` 获取的个人 API Key 并保存，或通过环境变量 `MODELBEST_API_KEY` 注入后执行 `POST /api/v1/accounts/import` 导入。
3. **MiniCPM 模型与 VoxCPM2 语音合成**：
   - 预设模型包含 `MiniCPM-V-4.7-1B`（默认，支持图像与工具调用）、`MiniCPM-V-4.7-35B-A3B`、`MiniCPM5-2B`、`MiniCPM5-15B-A2.5B` 与 `MiniCPM-OCR-1.0`。
   - 语音合成支持 `tts_provider: "openbmb_voxcpm"`，调用 `/v1/audio/speech`（默认模型 `VoxCPM2`）解析 SSE 音频分片并拼接为标准 24 kHz RIFF WAV 播放。

### Hermes Agent 与 Google AI Ultra 说明

1. 子后端选择器默认使用 `google-ai-ultra`，也支持切换为 `openai-codex`。
2. Google AI Ultra OAuth 凭证有效期约为 7 天，到期前需在设备端重新发起登录续签。
3. OAuth 凭证采用本机 DPoP 设备绑定，不能从其他电脑或设备直接复制共享。
4. 通过 `scripts/install_device_hermes.sh` 安装时，脚本会自动设置 `UV_CONCURRENT_DOWNLOADS=2`、`UV_CONCURRENT_INSTALLS=1`、`UV_CONCURRENT_BUILDS=1`，并仅安装核心包而不安装浏览器与桌面操控扩展，避免安装阶段内存溢出。

## 设备端 CLI 安装与内存基准

在开发机执行以下命令，通过 `PINEA_HOST` 与环境变量 `PINEA_SSH_PASS` 远程部署并探测设备端运行环境。若本机已配置 SSH 免密登录，可省略 `PINEA_SSH_PASS`。

```bash
# 安装官方 Hermes Agent 到 /root/.pinea/hermes 并启用 google 插件
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" make install-hermes

# 附带代理安装
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" PROXY=http://127.0.0.1:7890 make install-hermes

# 运行 20ms /proc 内存采样基准，校验峰值 RssAnon 与 VmHWM 是否低于 150 MiB
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" make bench-hermes

# 安装并校验静态链接的 codex-aarch64-unknown-linux-musl
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" make install-codex

# 安装并校验 charmbracelet/crush v1.1.0 ARM64 二进制到 /root/.pinea/bin/crush
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" make install-crush

# 探测设备内核、glibc、剩余内存及已安装的 /root/.pinea/bin 工具
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" make probe-clis
```

如需单独探测 `cli_linux_arm64.tar.gz` 或 `@qoder-ai/qodercli-linux-arm64` 在 Linux 4.19 与 447 MiB 内存环境下的动态库及内存兼容性，可直接运行：

```bash
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" bash scripts/install_device_clis.sh --agy
PINEA_HOST=192.0.2.10 PINEA_SSH_PASS="<设备SSH密码>" bash scripts/install_device_clis.sh --qoder
```

所有脚本也支持直接在 MaixCAM2 终端追加 `--local` 运行，并可通过 `--tarball <本地压缩包路径>` 使用离线安装包。

## Web 伴侣 `/#auth` 与触摸屏协同登录流程

### Web 伴侣操作步骤

1. 在设备屏幕设置页扫描二维码，或在局域网浏览器打开 `http://<设备IP>:8080/#auth`。
2. 在品牌网格中选中目标卡片，按需切换子选项如 `OpenCode Go/Zen`、`ZCode CN/Intl`、`Claude Header` 模式或 `Hermes` 子后端与执行模式。
3. 点击 **`发起登录 / 授权`** 触发 `POST /api/v1/auth/start`，实时认证会话框会显示会话状态、倒计时、大字号设备码 `user_code`、官方授权链接以及安全跳转短链 `/auth/go/{session_id}`。
4. 在手机或电脑浏览器完成官方页面授权后，若流程需要回填验证码、回调 URL、PAT 或 API Key，将其填入输入框并点击 **`提交验证`** (`POST /api/v1/auth/code`)；如需中断流程，点击 **`取消`** (`POST /api/v1/auth/cancel`)。
5. 若使用直连路由或自定义端点，在 **`路由与 API 编辑器`** 选定协议与鉴权方式并点击 **`保存到账号列表`** 或 **`保存并切换`**。

### 设备触摸屏 QR 与 TouchKeyboard 操作

在无外接电脑浏览器的场景下，设备 640x480 触摸屏同样支持完成登录与切换：

1. 在设置页扫描左侧二维码可用手机直接打开 Web 伴侣完成 OAuth 页面授权。
2. 账号切换子页支持直接触发授权会话，展示设备授权码与短链二维码，并可调起 `TouchKeyboard` 在屏幕输入验证码、API Key 或 PAT 提交验证。
3. 点击已保存账号条目即可切换当前激活账号，无需重启 `pinea-core` 或 `device-app`。

## 多账号管理与接口索引

Web 伴侣与触摸屏共用以下设备端网关接口，所有路径参数 `account_id` 与 `session_id` 仅允许字母、数字、点、下划线和连字符：

| 接口路径 | 用途 |
| :--- | :--- |
| `GET /api/v1/accounts` / `POST /api/v1/accounts` | 读取已保存账号列表、保存或更新账号配置 |
| `POST /api/v1/accounts/{account_id}/activate` | 激活指定账号为当前模型路由 |
| `DELETE /api/v1/accounts/{account_id}` | 删除已保存账号 |
| `POST /api/v1/accounts/import` | 扫描并导入设备本机已有 CLI 凭证与配置 |
| `POST /api/v1/auth/start` / `GET /api/v1/auth/status` | 启动认证会话与查询当前会话状态 |
| `POST /api/v1/auth/code` / `POST /api/v1/auth/cancel` | 提交验证码、回调或令牌，以及取消活动会话 |
| `POST /api/v1/auth/logout` | 注销当前会话凭证 |
| `GET /api/v1/config/proxy` / `POST /api/v1/config/proxy` | 读取与保存设备出站代理配置 |
| `GET /api/v1/auth/network-check` | 执行出站代理与上游服务连通性检测 |
| `GET /api/v1/auth/map-binding` | 查询 `/root/.config/modelbest` 设备绑定状态与 OTA 版本（密钥脱敏） |
| `POST /api/v1/auth/map-binding/claim` | 提交 MAP 绑定二维码 JSON 并启动签名轮询激活流程 |
| `GET /auth/go/{session_id}` | 校验活动会话与 HTTPS 授权地址后执行 302 跳转 |
