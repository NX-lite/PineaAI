use crate::agent::{AgentSession, AgentUpdateSink};
use crate::bash::tokio_util_cancel::CancellationToken;
use crate::config::resolve_freehand_home;
use crate::llm::LlmStreamSink;
use crate::mcp::McpServerConfig;
use serde_json::{json, Value};
use std::collections::HashMap;
use std::path::PathBuf;
use std::sync::Arc;
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader, BufWriter};
use tokio::sync::{mpsc, Mutex};
use uuid::Uuid;

pub const MAX_ACP_FRAME_BYTES: usize = 16 * 1024 * 1024;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FramingMode {
    Ndjson,
    ContentLength,
}

pub fn encode_acp_frame(payload: &Value, mode: FramingMode) -> Result<Vec<u8>, String> {
    let body = serde_json::to_vec(payload).map_err(|e| format!("JSON encode error: {e}"))?;
    if body.len() > MAX_ACP_FRAME_BYTES {
        return Err("outbound ACP frame exceeds limit".to_string());
    }
    match mode {
        FramingMode::Ndjson => {
            let mut out = body;
            out.push(b'\n');
            Ok(out)
        }
        FramingMode::ContentLength => {
            let header = format!("Content-Length: {}\r\n\r\n", body.len());
            let mut out = Vec::with_capacity(header.len() + body.len());
            out.extend_from_slice(header.as_bytes());
            out.extend_from_slice(&body);
            Ok(out)
        }
    }
}

pub async fn read_acp_frame<R: tokio::io::AsyncBufRead + Unpin>(
    reader: &mut R,
) -> Result<Option<(Value, FramingMode)>, String> {
    let mut content_length: Option<usize> = None;
    loop {
        let mut line_buf = Vec::new();
        let n = reader
            .read_until(b'\n', &mut line_buf)
            .await
            .map_err(|e| format!("ACP stdin read error: {e}"))?;
        if n == 0 {
            return Ok(None);
        }
        if line_buf.len() > MAX_ACP_FRAME_BYTES {
            return Err("ACP header/line exceeds max frame size".to_string());
        }
        let line_str = String::from_utf8_lossy(&line_buf);
        let trimmed = line_str.trim();

        if trimmed.is_empty() {
            if content_length.is_some() {
                break;
            }
            continue;
        }

        if content_length.is_none() && trimmed.starts_with('{') {
            let val: Value = serde_json::from_str(trimmed)
                .map_err(|e| format!("invalid NDJSON ACP frame: {e}"))?;
            return Ok(Some((val, FramingMode::Ndjson)));
        }

        if let Some((k, v)) = trimmed.split_once(':') {
            if k.trim().eq_ignore_ascii_case("content-length") {
                let len: usize = v
                    .trim()
                    .parse()
                    .map_err(|_| "invalid Content-Length header".to_string())?;
                if len > MAX_ACP_FRAME_BYTES {
                    return Err("Content-Length exceeds max ACP frame size".to_string());
                }
                content_length = Some(len);
            }
        }
    }

    let len = content_length.ok_or_else(|| "missing Content-Length".to_string())?;
    let mut body = vec![0u8; len];
    reader
        .read_exact(&mut body)
        .await
        .map_err(|e| format!("unexpected EOF in Content-Length body: {e}"))?;
    let val: Value =
        serde_json::from_slice(&body).map_err(|e| format!("invalid ACP JSON body: {e}"))?;
    Ok(Some((val, FramingMode::ContentLength)))
}

struct AcpSink {
    session_id: String,
    tx: mpsc::UnboundedSender<Value>,
}

impl AcpSink {
    fn emit(&self, update: Value) {
        let _ = self.tx.send(json!({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": self.session_id,
                "update": update,
            }
        }));
    }
}

impl LlmStreamSink for AcpSink {
    fn on_text_delta(&self, delta: &str) {
        self.emit(json!({
            "sessionUpdate": "agent_message_chunk",
            "content": { "type": "text", "text": delta }
        }));
    }

    fn on_reasoning_delta(&self, delta: &str) {
        self.emit(json!({
            "sessionUpdate": "agent_thought_chunk",
            "content": { "type": "text", "text": delta }
        }));
    }
}

impl AgentUpdateSink for AcpSink {
    fn on_tool_call_start(&self, call_id: &str, tool_name: &str, kind: &str, raw_input: &Value) {
        self.emit(json!({
            "sessionUpdate": "tool_call",
            "toolCallId": call_id,
            "title": tool_name,
            "kind": kind,
            "status": "in_progress",
            "rawInput": raw_input
        }));
    }

    fn on_tool_call_end(&self, call_id: &str, exit_code: i32, output: &str, failed: bool) {
        self.emit(json!({
            "sessionUpdate": "tool_call_update",
            "toolCallId": call_id,
            "status": if failed { "failed" } else { "completed" },
            "rawOutput": {
                "exit_code": exit_code,
                "output": output
            }
        }));
    }
}

fn parse_mcp_servers(params: &Value) -> Result<Vec<McpServerConfig>, String> {
    let Some(arr) = params.get("mcpServers").and_then(|v| v.as_array()) else {
        return Ok(Vec::new());
    };
    let mut out = Vec::with_capacity(arr.len());
    for entry in arr {
        out.push(McpServerConfig::from_acp_value(entry)?);
    }
    Ok(out)
}

fn normalize_prompt_content(params: &Value) -> Result<Value, String> {
    let Some(prompt_val) = params.get("prompt") else {
        if let Some(txt) = params.get("text").and_then(|v| v.as_str()) {
            return Ok(Value::String(txt.to_string()));
        }
        return Err("missing prompt field".to_string());
    };

    if let Some(s) = prompt_val.as_str() {
        return Ok(Value::String(s.to_string()));
    }

    let arr = prompt_val
        .as_array()
        .ok_or_else(|| "prompt must be an array of content blocks or string".to_string())?;
    let mut blocks = Vec::new();
    for blk in arr {
        let btype = blk.get("type").and_then(|v| v.as_str()).unwrap_or("text");
        if btype == "image" {
            let mime = blk
                .get("mimeType")
                .or_else(|| blk.get("mime_type"))
                .and_then(|v| v.as_str())
                .unwrap_or("image/png");
            let data = blk
                .get("data")
                .or_else(|| blk.get("data_b64"))
                .and_then(|v| v.as_str())
                .unwrap_or("")
                .trim();
            if data.is_empty() {
                return Err("ACP image block missing base64 data".to_string());
            }
            let data_url = if data.starts_with("data:") {
                data.to_string()
            } else {
                format!("data:{mime};base64,{data}")
            };
            blocks.push(json!({
                "type": "image_url",
                "image_url": { "url": data_url },
                "mimeType": mime,
            }));
        } else {
            let txt = blk.get("text").and_then(|v| v.as_str()).unwrap_or("");
            blocks.push(json!({
                "type": "text",
                "text": txt,
            }));
        }
    }
    Ok(Value::Array(blocks))
}

struct AcpServerState {
    sessions: Mutex<HashMap<String, Arc<Mutex<AgentSession>>>>,
    active_cancels: Mutex<HashMap<String, CancellationToken>>,
}

impl AcpServerState {
    fn new() -> Self {
        Self {
            sessions: Mutex::new(HashMap::new()),
            active_cancels: Mutex::new(HashMap::new()),
        }
    }

    async fn shutdown_all(&self) {
        let cancels: Vec<CancellationToken> = self
            .active_cancels
            .lock()
            .await
            .values()
            .cloned()
            .collect();
        for c in cancels {
            c.cancel();
        }
        let sessions: Vec<Arc<Mutex<AgentSession>>> =
            self.sessions.lock().await.values().cloned().collect();
        for s in sessions {
            let guard = s.lock().await;
            guard.mcp_proxy.shutdown().await;
        }
    }
}

pub async fn run_acp_stdio() -> i32 {
    let stdin = tokio::io::stdin();
    let stdout = tokio::io::stdout();
    let mut reader = BufReader::new(stdin);

    let (tx, mut rx) = mpsc::unbounded_channel::<Value>();
    let framing_mode = Arc::new(Mutex::new(FramingMode::Ndjson));
    let framing_writer = framing_mode.clone();

    let writer_handle = tokio::spawn(async move {
        let mut writer = BufWriter::new(stdout);
        while let Some(msg) = rx.recv().await {
            let mode = *framing_writer.lock().await;
            if let Ok(bytes) = encode_acp_frame(&msg, mode) {
                if writer.write_all(&bytes).await.is_err() {
                    break;
                }
                let _ = writer.flush().await;
            }
        }
    });

    let state = Arc::new(AcpServerState::new());

    loop {
        let frame = match read_acp_frame(&mut reader).await {
            Ok(Some(f)) => f,
            Ok(None) => break,
            Err(err) => {
                let _ = tx.send(json!({
                    "jsonrpc": "2.0",
                    "id": Value::Null,
                    "error": { "code": -32700, "message": err }
                }));
                break;
            }
        };

        let (msg, detected_mode) = frame;
        *framing_mode.lock().await = detected_mode;

        let method = msg
            .get("method")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .to_string();
        let req_id = msg.get("id").cloned();
        let params = msg.get("params").cloned().unwrap_or_else(|| json!({}));

        if method == "session/cancel" {
            let sid = params
                .get("sessionId")
                .and_then(|v| v.as_str())
                .unwrap_or("")
                .to_string();
            let cancels = state.active_cancels.lock().await;
            if sid.is_empty() {
                for c in cancels.values() {
                    c.cancel();
                }
            } else if let Some(c) = cancels.get(&sid) {
                c.cancel();
            }
            if let Some(id) = req_id {
                let _ = tx.send(json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {}
                }));
            }
            continue;
        }

        if method == "session/prompt" {
            let Some(id) = req_id else { continue };
            let st = state.clone();
            let tx_clone = tx.clone();
            tokio::spawn(async move {
                let sid = params
                    .get("sessionId")
                    .and_then(|v| v.as_str())
                    .unwrap_or("")
                    .to_string();
                let sess_opt = st.sessions.lock().await.get(&sid).cloned();
                let Some(sess_arc) = sess_opt else {
                    let _ = tx_clone.send(json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "error": { "code": -32602, "message": format!("unknown sessionId: {sid}") }
                    }));
                    return;
                };
                let user_content = match normalize_prompt_content(&params) {
                    Ok(c) => c,
                    Err(e) => {
                        let _ = tx_clone.send(json!({
                            "jsonrpc": "2.0",
                            "id": id,
                            "error": { "code": -32602, "message": e }
                        }));
                        return;
                    }
                };

                let cancel = CancellationToken::new();
                st.active_cancels
                    .lock()
                    .await
                    .insert(sid.clone(), cancel.clone());
                let sink = AcpSink {
                    session_id: sid.clone(),
                    tx: tx_clone.clone(),
                };

                let res = {
                    let sess = sess_arc.lock().await;
                    sess.run_prompt(user_content, &sink, cancel).await
                };
                st.active_cancels.lock().await.remove(&sid);

                match res {
                    Ok(outcome) => {
                        let _ = tx_clone.send(json!({
                            "jsonrpc": "2.0",
                            "id": id,
                            "result": {
                                "stopReason": outcome.stop_reason,
                                "text": outcome.text,
                                "usage": outcome.usage,
                            }
                        }));
                    }
                    Err(e) => {
                        let _ = tx_clone.send(json!({
                            "jsonrpc": "2.0",
                            "id": id,
                            "error": { "code": -32000, "message": e }
                        }));
                    }
                }
            });
            continue;
        }

        let Some(id) = req_id else {
            continue;
        };

        let resp = match method.as_str() {
            "initialize" => json!({
                "jsonrpc": "2.0",
                "id": id,
                "result": {
                    "protocolVersion": 1,
                    "agentInfo": {
                        "name": "pinea-freehand",
                        "version": env!("CARGO_PKG_VERSION"),
                    },
                    "agentCapabilities": {
                        "loadSession": true,
                        "promptCapabilities": {
                            "image": true
                        },
                        "mcpCapabilities": {
                            "http": true
                        }
                    }
                }
            }),
            "session/new" => match handle_session_new(&state, &params).await {
                Ok(sid) => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": { "sessionId": sid }
                }),
                Err((code, msg)) => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "error": { "code": code, "message": msg }
                }),
            },
            "session/load" => match handle_session_load(&state, &params).await {
                Ok(sid) => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": { "sessionId": sid }
                }),
                Err((code, msg)) => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "error": { "code": code, "message": msg }
                }),
            },
            _ => json!({
                "jsonrpc": "2.0",
                "id": id,
                "error": { "code": -32601, "message": format!("method not found: {method}") }
            }),
        };

        let _ = tx.send(resp);
    }

    state.shutdown_all().await;
    drop(tx);
    let _ = writer_handle.await;
    0
}

fn validate_cwd(params: &Value) -> Result<PathBuf, (i64, String)> {
    let raw = params
        .get("cwd")
        .and_then(|v| v.as_str())
        .map(|s| s.trim())
        .filter(|s| !s.is_empty());
    let path = match raw {
        Some(p) => PathBuf::from(p),
        None => std::env::current_dir().map_err(|e| (-32602, format!("invalid cwd: {e}")))?,
    };
    if !path.is_dir() {
        return Err((
            -32602,
            format!("cwd must be an existing directory: {}", path.display()),
        ));
    }
    Ok(path)
}

async fn handle_session_new(
    state: &AcpServerState,
    params: &Value,
) -> Result<String, (i64, String)> {
    let cwd = validate_cwd(params)?;
    let mcp_servers = parse_mcp_servers(params).map_err(|e| (-32602, e))?;
    let fh_home = resolve_freehand_home();
    let sid = format!("ses_{}", Uuid::new_v4().simple());
    let session = AgentSession::create(sid.clone(), cwd, fh_home, mcp_servers)
        .await
        .map_err(|e| (-32000, e))?;
    state
        .sessions
        .lock()
        .await
        .insert(sid.clone(), Arc::new(Mutex::new(session)));
    Ok(sid)
}

async fn handle_session_load(
    state: &AcpServerState,
    params: &Value,
) -> Result<String, (i64, String)> {
    let sid = params
        .get("sessionId")
        .and_then(|v| v.as_str())
        .unwrap_or("")
        .trim()
        .to_string();
    if sid.is_empty() {
        return Err((-32602, "session/load requires sessionId".to_string()));
    }
    if sid.contains('/') || sid.contains('\\') || sid == "." || sid == ".." {
        return Err((-32602, "invalid sessionId".to_string()));
    }
    let cwd = validate_cwd(params)?;
    let mcp_servers = parse_mcp_servers(params).map_err(|e| (-32602, e))?;

    if let Some(existing) = state.sessions.lock().await.get(&sid).cloned() {
        let mut guard = existing.lock().await;
        guard
            .reload_config_and_mcp(cwd, mcp_servers)
            .await
            .map_err(|e| (-32000, e))?;
        return Ok(sid);
    }

    let fh_home = resolve_freehand_home();
    let session = AgentSession::create(sid.clone(), cwd, fh_home, mcp_servers)
        .await
        .map_err(|e| (-32000, e))?;
    state
        .sessions
        .lock()
        .await
        .insert(sid.clone(), Arc::new(Mutex::new(session)));
    Ok(sid)
}
