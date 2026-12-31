use crate::config::{HookSpec, HooksConfig, MAX_HOOK_TIMEOUT_S, MIN_HOOK_TIMEOUT_S};
use serde_json::{json, Value};
use std::env;
use std::path::Path;
use std::process::Stdio;
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::{TcpStream, UnixStream};
use tokio::process::Command;

#[derive(Debug, Clone)]
pub struct SocketBridgeConfig {
    pub sock_path: String,
    pub tcp_addr: String,
    pub token: String,
    pub timeout_s: f64,
}

impl SocketBridgeConfig {
    pub fn from_env() -> Option<Self> {
        let token = env::var("PINEA_HOOK_TOKEN").unwrap_or_default().trim().to_string();
        let sock_path = env::var("PINEA_HOOK_SOCK").unwrap_or_default().trim().to_string();
        let tcp_addr = env::var("PINEA_HOOK_ADDR").unwrap_or_default().trim().to_string();
        if token.is_empty() || (sock_path.is_empty() && tcp_addr.is_empty()) {
            return None;
        }
        let timeout_s = env::var("PINEA_HOOK_TIMEOUT")
            .ok()
            .and_then(|s| s.trim().parse::<f64>().ok())
            .unwrap_or(60.0)
            .clamp(MIN_HOOK_TIMEOUT_S, MAX_HOOK_TIMEOUT_S);
        Some(Self {
            sock_path,
            tcp_addr,
            token,
            timeout_s,
        })
    }
}

#[derive(Debug, Clone)]
pub struct HookRunner {
    hooks: HooksConfig,
    bridge: Option<SocketBridgeConfig>,
}

impl HookRunner {
    pub fn new(hooks: HooksConfig, bridge: Option<SocketBridgeConfig>) -> Self {
        Self { hooks, bridge }
    }

    pub fn from_env_and_hooks(hooks: HooksConfig) -> Self {
        Self::new(hooks, SocketBridgeConfig::from_env())
    }

    pub fn has_socket_fast_path(&self) -> bool {
        self.bridge.is_some()
    }

    pub async fn run_on_session_start(
        &self,
        session_id: &str,
        cwd: &Path,
    ) -> Result<(), String> {
        let payload = json!({
            "event": "on_session_start",
            "session": session_id,
            "cwd": cwd.display().to_string(),
        });
        for spec in &self.hooks.on_session_start {
            run_external_hook(spec, &payload, cwd).await?;
        }
        Ok(())
    }

    pub async fn run_pre_tool(
        &self,
        session_id: &str,
        cwd: &Path,
        tool_kind: &str,
        server: &str,
        tool: &str,
        arguments: &Value,
        command: &str,
    ) -> Result<(), String> {
        if let Some(bridge) = &self.bridge {
            let req = json!({
                "event": "pre_tool",
                "token": bridge.token,
                "session": session_id,
                "cwd": cwd.display().to_string(),
                "tool_kind": tool_kind,
                "server": server,
                "tool": tool,
                "arguments": arguments,
                "command": command,
            });
            let resp = send_bridge_line(bridge, &req, bridge.timeout_s).await?;
            let allowed = resp.get("allow").and_then(|v| v.as_bool()) == Some(true);
            if !allowed {
                let reason = resp
                    .get("reason")
                    .and_then(|v| v.as_str())
                    .unwrap_or("denied");
                let prefix = if tool_kind == "bash" {
                    "bash_denied".to_string()
                } else {
                    format!("{tool_kind}_denied")
                };
                return Err(format!("{prefix}: {reason}"));
            }
        }

        let payload = json!({
            "event": if tool_kind == "bash" { "pre_bash" } else { "pre_tool" },
            "session": session_id,
            "cwd": cwd.display().to_string(),
            "tool_kind": tool_kind,
            "server": server,
            "tool": tool,
            "arguments": arguments,
            "command": command,
        });
        for spec in &self.hooks.pre_bash {
            if self.bridge.is_some() && is_pinea_bridge_wrapper(&spec.command, "pre_bash_hook.py") {
                continue;
            }
            run_external_hook(spec, &payload, cwd).await?;
        }
        Ok(())
    }

    pub async fn run_post_tool(
        &self,
        session_id: &str,
        cwd: &Path,
        tool_kind: &str,
        server: &str,
        tool: &str,
        arguments: &Value,
        command: &str,
        exit_code: i32,
        output_preview: &str,
    ) -> Vec<String> {
        let mut notes = Vec::new();
        let preview: String = output_preview.chars().take(400).collect();
        if let Some(bridge) = &self.bridge {
            let req = json!({
                "event": "post_tool",
                "token": bridge.token,
                "session": session_id,
                "tool_kind": tool_kind,
                "server": server,
                "tool": tool,
                "arguments": arguments,
                "command": command,
                "exit_code": exit_code,
                "output_preview": preview,
            });
            let _ = send_bridge_line(bridge, &req, 0.5).await;
        }

        let payload = json!({
            "event": if tool_kind == "bash" { "post_bash" } else { "post_tool" },
            "session": session_id,
            "cwd": cwd.display().to_string(),
            "tool_kind": tool_kind,
            "server": server,
            "tool": tool,
            "arguments": arguments,
            "command": command,
            "exit_code": exit_code,
            "output_preview": preview,
        });
        for spec in &self.hooks.post_bash {
            if self.bridge.is_some() && is_pinea_bridge_wrapper(&spec.command, "post_bash_hook.py")
            {
                continue;
            }
            if let Err(err) = run_external_hook(spec, &payload, cwd).await {
                notes.push(err);
            }
        }
        notes
    }

    pub async fn run_pre_bash(
        &self,
        session_id: &str,
        cwd: &Path,
        command: &str,
    ) -> Result<(), String> {
        let args = json!({ "command": command });
        self.run_pre_tool(session_id, cwd, "bash", "", "bash", &args, command)
            .await
    }

    pub async fn run_post_bash(
        &self,
        session_id: &str,
        cwd: &Path,
        command: &str,
        exit_code: i32,
        output_preview: &str,
    ) -> Vec<String> {
        let args = json!({ "command": command });
        self.run_post_tool(
            session_id,
            cwd,
            "bash",
            "",
            "bash",
            &args,
            command,
            exit_code,
            output_preview,
        )
        .await
    }
}

fn is_pinea_bridge_wrapper(command: &str, suffix: &str) -> bool {
    let trimmed = command.trim();
    Path::new(trimmed)
        .file_name()
        .and_then(|n| n.to_str())
        .map(|n| n == suffix)
        .unwrap_or(false)
}

async fn send_bridge_line(
    bridge: &SocketBridgeConfig,
    payload: &Value,
    timeout_s: f64,
) -> Result<Value, String> {
    let mut line = serde_json::to_vec(payload)
        .map_err(|e| format!("bash_denied: serialize_error ({e})"))?;
    line.push(b'\n');
    let dur = Duration::from_secs_f64(timeout_s.max(0.1));

    let fut = async {
        if !bridge.sock_path.is_empty() {
            let stream = UnixStream::connect(&bridge.sock_path)
                .await
                .map_err(|e| format!("bash_denied: bridge_connect_error ({e})"))?;
            exchange_line(stream, &line).await
        } else {
            let stream = TcpStream::connect(&bridge.tcp_addr)
                .await
                .map_err(|e| format!("bash_denied: bridge_connect_error ({e})"))?;
            exchange_line(stream, &line).await
        }
    };

    tokio::time::timeout(dur, fut)
        .await
        .map_err(|_| "bash_denied: bridge_timeout".to_string())?
}

async fn exchange_line<S>(stream: S, req_bytes: &[u8]) -> Result<Value, String>
where
    S: tokio::io::AsyncRead + tokio::io::AsyncWrite + Unpin,
{
    let (reader, mut writer) = tokio::io::split(stream);
    writer
        .write_all(req_bytes)
        .await
        .map_err(|e| format!("bash_denied: bridge_write_error ({e})"))?;
    writer
        .flush()
        .await
        .map_err(|e| format!("bash_denied: bridge_flush_error ({e})"))?;

    let mut buf_reader = BufReader::new(reader);
    let mut resp_line = String::new();
    let n = buf_reader
        .read_line(&mut resp_line)
        .await
        .map_err(|e| format!("bash_denied: bridge_read_error ({e})"))?;
    if n == 0 {
        return Err("bash_denied: bridge_disconnected".to_string());
    }
    serde_json::from_str(resp_line.trim())
        .map_err(|e| format!("bash_denied: bridge_invalid_json ({e})"))
}

pub async fn run_external_hook(
    spec: &HookSpec,
    payload: &Value,
    cwd: &Path,
) -> Result<(), String> {
    let stdin_bytes =
        serde_json::to_vec(payload).map_err(|e| format!("hook serialize error: {e}"))?;
    let cmd_str = spec.command.trim();
    let mut cmd = if cmd_str.contains([' ', '\t', ';', '|', '&', '$', '"', '\'']) {
        let mut c = Command::new("/bin/sh");
        c.arg("-c").arg(cmd_str);
        c
    } else {
        Command::new(cmd_str)
    };
    cmd.current_dir(cwd)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);

    #[cfg(unix)]
    unsafe {
        cmd.pre_exec(|| {
            libc::setpgid(0, 0);
            Ok(())
        });
    }

    let mut child = cmd
        .spawn()
        .map_err(|e| format!("hook spawn failed ({cmd_str}): {e}"))?;
    let child_pid = child.id();

    if let Some(mut stdin) = child.stdin.take() {
        let _ = stdin.write_all(&stdin_bytes).await;
        let _ = stdin.shutdown().await;
    }

    let timeout_dur = Duration::from_secs_f64(spec.clamped_timeout());
    let out = match tokio::time::timeout(timeout_dur, child.wait_with_output()).await {
        Ok(res) => res.map_err(|e| format!("hook wait error ({cmd_str}): {e}"))?,
        Err(_) => {
            #[cfg(unix)]
            if let Some(pid) = child_pid {
                unsafe {
                    libc::killpg(pid as libc::pid_t, libc::SIGKILL);
                }
            }
            return Err(format!(
                "hook timed out after {}s ({cmd_str})",
                spec.clamped_timeout()
            ));
        }
    };

    if out.status.success() {
        return Ok(());
    }

    let stderr = String::from_utf8_lossy(&out.stderr).trim().to_string();
    let stdout = String::from_utf8_lossy(&out.stdout).trim().to_string();
    let code = out.status.code().unwrap_or(-1);
    let mut details = Vec::new();
    if !stderr.is_empty() {
        details.push(stderr);
    }
    if !stdout.is_empty() {
        details.push(stdout);
    }
    let detail_str = if details.is_empty() {
        format!("exit code {code}")
    } else {
        details.join("\n")
    };
    Err(detail_str)
}
