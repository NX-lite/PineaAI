use base64::engine::general_purpose::STANDARD as B64;
use base64::Engine;
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use std::collections::HashMap;
use std::env;
use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader};
use tokio::net::{UnixListener, UnixStream};
use tokio::sync::{Mutex, RwLock};
use tokio::task::JoinHandle;

const MAX_MCP_HTTP_TIMEOUT_SECS: u64 = 60;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct McpServerConfig {
    pub name: String,
    pub url: String,
    #[serde(default)]
    pub headers: Vec<(String, String)>,
}

impl McpServerConfig {
    pub fn from_acp_value(val: &Value) -> Result<Self, String> {
        let obj = val
            .as_object()
            .ok_or_else(|| "mcpServer entry must be an object".to_string())?;
        let name = obj
            .get("name")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .trim()
            .to_string();
        let url = obj
            .get("url")
            .and_then(|v| v.as_str())
            .unwrap_or("")
            .trim()
            .to_string();
        if name.is_empty() || url.is_empty() {
            return Err("mcpServer entry requires name and url".to_string());
        }

        let mut headers = Vec::new();
        if let Some(hdrs_arr) = obj.get("headers").and_then(|v| v.as_array()) {
            for item in hdrs_arr {
                if let Some(hobj) = item.as_object() {
                    let k = hobj
                        .get("name")
                        .and_then(|v| v.as_str())
                        .unwrap_or("")
                        .trim();
                    let v = hobj
                        .get("value")
                        .and_then(|v| v.as_str())
                        .unwrap_or("");
                    if !k.is_empty() {
                        headers.push((k.to_string(), v.to_string()));
                    }
                }
            }
        } else if let Some(hdrs_map) = obj.get("headers").and_then(|v| v.as_object()) {
            for (k, v) in hdrs_map {
                let key = k.trim();
                if !key.is_empty() {
                    if let Some(vs) = v.as_str() {
                        headers.push((key.to_string(), vs.to_string()));
                    }
                }
            }
        }

        Ok(Self { name, url, headers })
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct CapturedImage {
    pub tool_name: String,
    pub path: PathBuf,
    pub mime_type: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct McpToolDef {
    pub name: String,
    #[serde(default)]
    pub description: String,
    #[serde(default, rename = "inputSchema")]
    pub input_schema: Value,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DiscoveredMcpTool {
    pub server: String,
    pub def: McpToolDef,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct McpCallContent {
    #[serde(rename = "type")]
    pub kind: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub text: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none", rename = "mimeType")]
    pub mime_type: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub data: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub saved_path: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct McpCallOutput {
    pub is_error: bool,
    pub content: Vec<McpCallContent>,
}

pub struct McpHttpClient {
    cfg: McpServerConfig,
    http: reqwest::Client,
    session_id: Mutex<Option<String>>,
    initialized: Mutex<bool>,
    init_lock: Mutex<()>,
    next_id: AtomicU64,
}

impl McpHttpClient {
    pub fn new(cfg: McpServerConfig) -> Result<Self, String> {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(MAX_MCP_HTTP_TIMEOUT_SECS))
            .build()
            .map_err(|e| format!("failed to build MCP HTTP client: {e}"))?;
        Ok(Self {
            cfg,
            http,
            session_id: Mutex::new(None),
            initialized: Mutex::new(false),
            init_lock: Mutex::new(()),
            next_id: AtomicU64::new(1),
        })
    }

    pub async fn current_session_id(&self) -> Option<String> {
        self.session_id.lock().await.clone()
    }

    fn build_headers(&self, sid: Option<&str>) -> Result<HeaderMap, String> {
        let mut map = HeaderMap::new();
        map.insert(
            HeaderName::from_static("content-type"),
            HeaderValue::from_static("application/json"),
        );
        map.insert(
            HeaderName::from_static("accept"),
            HeaderValue::from_static("application/json, text/event-stream"),
        );
        for (k, v) in &self.cfg.headers {
            let Ok(name) = HeaderName::from_bytes(k.as_bytes()) else {
                continue;
            };
            let Ok(val) = HeaderValue::from_str(v) else {
                continue;
            };
            map.insert(name, val);
        }
        if let Some(s) = sid {
            if !s.is_empty() {
                if let Ok(val) = HeaderValue::from_str(s) {
                    map.insert(HeaderName::from_static("mcp-session-id"), val);
                }
            }
        }
        Ok(map)
    }

    async fn post_rpc(
        &self,
        method: &str,
        params: Value,
        is_notification: bool,
    ) -> Result<(u16, Option<Value>), (u16, String)> {
        let mut body = json!({
            "jsonrpc": "2.0",
            "method": method,
            "params": params,
        });
        if !is_notification {
            let id = self.next_id.fetch_add(1, Ordering::Relaxed);
            body["id"] = json!(id);
        }

        let sid = self.session_id.lock().await.clone();
        let headers = self
            .build_headers(sid.as_deref())
            .map_err(|e| (0u16, e))?;

        let resp = self
            .http
            .post(&self.cfg.url)
            .headers(headers)
            .json(&body)
            .send()
            .await
            .map_err(|e| (0u16, format!("HTTP request failed: {e}")))?;

        let status = resp.status().as_u16();
        if let Some(new_sid) = resp
            .headers()
            .get("mcp-session-id")
            .and_then(|v| v.to_str().ok())
        {
            let trimmed = new_sid.trim();
            if !trimmed.is_empty() {
                *self.session_id.lock().await = Some(trimmed.to_string());
            }
        }
        let ct = resp
            .headers()
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("")
            .to_ascii_lowercase();

        let text = resp
            .text()
            .await
            .map_err(|e| (status, format!("failed reading response body: {e}")))?;

        if is_notification || status == 202 || status == 204 {
            return Ok((status, None));
        }
        if !(200..300).contains(&status) {
            return Err((
                status,
                format!("mcp server {} status {status}: {}", self.cfg.name, text.trim()),
            ));
        }

        let doc = if ct.contains("text/event-stream") {
            extract_sse_json(&text).map_err(|e| (status, e))?
        } else if text.trim().is_empty() {
            json!({})
        } else {
            serde_json::from_str(&text)
                .map_err(|e| (status, format!("invalid MCP JSON response: {e}")))?
        };

        if let Some(err) = doc.get("error").and_then(|e| e.as_object()) {
            let code = err.get("code").map(|c| c.to_string()).unwrap_or_default();
            let msg = err
                .get("message")
                .and_then(|m| m.as_str())
                .unwrap_or("unknown MCP error");
            return Err((status, format!("mcp error {code}: {msg}")));
        }
        Ok((status, Some(doc)))
    }

    pub async fn ensure_initialized(&self, force: bool) -> Result<(), String> {
        let _guard = self.init_lock.lock().await;
        if !force && *self.initialized.lock().await {
            return Ok(());
        }
        if force {
            *self.session_id.lock().await = None;
            *self.initialized.lock().await = false;
        }
        self.post_rpc(
            "initialize",
            json!({
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": { "name": "pinea-freehand", "version": env!("CARGO_PKG_VERSION") }
            }),
            false,
        )
        .await
        .map_err(|(_, msg)| msg)?;

        let _ = self
            .post_rpc("notifications/initialized", json!({}), true)
            .await;
        *self.initialized.lock().await = true;
        Ok(())
    }

    async fn call_with_recovery(
        &self,
        method: &str,
        params: Value,
        allow_retry: bool,
    ) -> Result<Value, String> {
        self.ensure_initialized(false).await?;
        match self.post_rpc(method, params.clone(), false).await {
            Ok((_, doc)) => Ok(doc.unwrap_or_else(|| json!({}))),
            Err((status, msg)) => {
                let low = msg.to_ascii_lowercase();
                let expired = (status == 400 || status == 404)
                    && (low.contains("session") || low.contains("mcp-session-id") || status == 404);
                if expired && allow_retry {
                    self.ensure_initialized(true).await?;
                    let (_, doc) = self
                        .post_rpc(method, params, false)
                        .await
                        .map_err(|(_, e)| e)?;
                    Ok(doc.unwrap_or_else(|| json!({})))
                } else {
                    Err(msg)
                }
            }
        }
    }

    pub async fn list_tools(&self) -> Result<Vec<McpToolDef>, String> {
        let mut out = Vec::new();
        let mut cursor: Option<String> = None;
        for _ in 0..32 {
            let mut params = serde_json::Map::new();
            if let Some(c) = cursor.take() {
                params.insert("cursor".to_string(), Value::String(c));
            }
            let doc = self
                .call_with_recovery("tools/list", Value::Object(params), true)
                .await?;
            let result = doc.get("result").unwrap_or(&Value::Null);
            if let Some(arr) = result.get("tools").and_then(|t| t.as_array()) {
                for item in arr {
                    if let Ok(td) = serde_json::from_value::<McpToolDef>(item.clone()) {
                        out.push(td);
                    }
                }
            }
            cursor = result
                .get("nextCursor")
                .and_then(|v| v.as_str())
                .map(|s| s.to_string())
                .filter(|s| !s.is_empty());
            if cursor.is_none() {
                break;
            }
        }
        Ok(out)
    }

    pub async fn call_tool(
        &self,
        tool_name: &str,
        arguments: Value,
    ) -> Result<McpCallOutput, String> {
        let doc = self
            .call_with_recovery(
                "tools/call",
                json!({
                    "name": tool_name,
                    "arguments": arguments,
                }),
                true,
            )
            .await?;

        let res = doc.get("result").unwrap_or(&Value::Null);
        let is_error = res.get("isError").and_then(|v| v.as_bool()).unwrap_or(false);
        let mut content = Vec::new();

        if let Some(arr) = res.get("content").and_then(|v| v.as_array()) {
            for item in arr {
                let kind = item
                    .get("type")
                    .and_then(|v| v.as_str())
                    .unwrap_or("text")
                    .to_string();
                let text = item
                    .get("text")
                    .and_then(|v| v.as_str())
                    .map(|s| s.to_string());
                let mime_type = item
                    .get("mimeType")
                    .or_else(|| item.get("mime_type"))
                    .and_then(|v| v.as_str())
                    .map(|s| s.to_string());
                let data = item
                    .get("data")
                    .and_then(|v| v.as_str())
                    .map(|s| s.to_string());
                content.push(McpCallContent {
                    kind,
                    text,
                    mime_type,
                    data,
                    saved_path: None,
                });
            }
        }

        if content.is_empty() && !res.is_null() {
            content.push(McpCallContent {
                kind: "text".to_string(),
                text: Some(serde_json::to_string(res).unwrap_or_default()),
                mime_type: None,
                data: None,
                saved_path: None,
            });
        }

        Ok(McpCallOutput { is_error, content })
    }
}

fn extract_sse_json(text: &str) -> Result<Value, String> {
    let mut last_valid: Option<Value> = None;
    for line in text.lines() {
        let s = line.trim();
        if let Some(payload) = s.strip_prefix("data:") {
            let trimmed = payload.trim();
            if trimmed.is_empty() || trimmed == "[DONE]" {
                continue;
            }
            if let Ok(v) = serde_json::from_str::<Value>(trimmed) {
                last_valid = Some(v);
            }
        }
    }
    last_valid.ok_or_else(|| "empty SSE response from MCP server".to_string())
}

pub fn sanitize_id_for_path(raw: &str) -> String {
    let clean: String = raw
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || c == '-' || c == '_' {
                c
            } else {
                '_'
            }
        })
        .collect();
    let trimmed = clean.trim_matches('_');
    let base = if trimmed.is_empty() { "default" } else { trimmed };
    if base.len() > 48 {
        base[..48].to_string()
    } else {
        base.to_string()
    }
}

fn scan_max_image_seq(dir: &Path) -> u64 {
    let Ok(entries) = fs::read_dir(dir) else {
        return 0;
    };
    let mut max_seq = 0u64;
    for entry in entries.flatten() {
        if let Some(name) = entry.file_name().to_str() {
            if let Some(rest) = name.strip_prefix("image-") {
                if let Some((num_part, _)) = rest.split_once('.') {
                    if let Ok(n) = num_part.parse::<u64>() {
                        max_seq = max_seq.max(n);
                    }
                }
            }
        }
    }
    max_seq
}

fn mime_to_ext(mime: &str) -> &'static str {
    let low = mime.trim().to_ascii_lowercase();
    if low.contains("jpeg") || low.contains("jpg") {
        "jpg"
    } else if low.contains("webp") {
        "webp"
    } else if low.contains("gif") {
        "gif"
    } else {
        "png"
    }
}

pub fn decode_base64_image(raw: &str) -> Result<Vec<u8>, String> {
    let trimmed = raw.trim();
    let payload = if let Some((_, b64)) = trimmed.split_once(";base64,") {
        b64.trim()
    } else {
        trimmed
    };
    B64.decode(payload)
        .map_err(|e| format!("invalid base64 image payload: {e}"))
}

#[derive(Deserialize)]
#[serde(tag = "op", rename_all = "snake_case")]
enum ProxyRequest {
    ListTools {
        server: String,
        #[serde(default)]
        tool: Option<String>,
    },
    CallTool {
        server: String,
        tool: String,
        #[serde(default)]
        arguments: Value,
    },
}

#[derive(Serialize)]
struct ProxyResponse {
    ok: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    tools: Option<Vec<McpToolDef>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    is_error: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    content: Option<Vec<McpCallContent>>,
}

struct ProxyState {
    clients: RwLock<HashMap<String, Arc<McpHttpClient>>>,
    image_dir: PathBuf,
    image_seq: AtomicU64,
    pending_captures: Mutex<Vec<CapturedImage>>,
}

pub struct SessionMcpProxy {
    session_id: String,
    sock_dir: PathBuf,
    sock_path: PathBuf,
    state: Arc<ProxyState>,
    server_task: Mutex<Option<JoinHandle<()>>>,
}

impl SessionMcpProxy {
    pub async fn start(
        session_id: &str,
        cwd: &Path,
        session_dir: &Path,
        servers: Vec<McpServerConfig>,
    ) -> Result<Arc<Self>, String> {
        let safe_id = sanitize_id_for_path(session_id);
        let sock_dir = PathBuf::from(format!("/tmp/freehand-acp-{safe_id}"));
        fs::create_dir_all(&sock_dir)
            .map_err(|e| format!("failed to create {}: {e}", sock_dir.display()))?;
        let _ = fs::set_permissions(&sock_dir, fs::Permissions::from_mode(0o700));
        let sock_path = sock_dir.join("mcp.sock");
        if sock_path.exists() {
            let _ = fs::remove_file(&sock_path);
        }

        let image_dir = env::temp_dir().join(format!("freehand-mcp-{safe_id}"));
        fs::create_dir_all(&image_dir)
            .map_err(|e| format!("failed to create {}: {e}", image_dir.display()))?;
        let _ = fs::set_permissions(&image_dir, fs::Permissions::from_mode(0o700));
        let initial_seq = scan_max_image_seq(&image_dir);

        let listener = UnixListener::bind(&sock_path)
            .map_err(|e| format!("failed to bind {}: {e}", sock_path.display()))?;
        let _ = fs::set_permissions(&sock_path, fs::Permissions::from_mode(0o600));

        let mut client_map = HashMap::new();
        let mut server_names = Vec::new();
        for srv in servers {
            server_names.push(srv.name.clone());
            client_map.insert(srv.name.clone(), Arc::new(McpHttpClient::new(srv)?));
        }

        let state = Arc::new(ProxyState {
            clients: RwLock::new(client_map),
            image_dir,
            image_seq: AtomicU64::new(initial_seq),
            pending_captures: Mutex::new(Vec::new()),
        });

        let proxy = Arc::new(Self {
            session_id: session_id.to_string(),
            sock_dir,
            sock_path,
            state: state.clone(),
            server_task: Mutex::new(None),
        });

        proxy.write_state_files(cwd, session_dir, &server_names)?;

        let handle = tokio::spawn(async move {
            loop {
                match listener.accept().await {
                    Ok((stream, _)) => {
                        let st = state.clone();
                        tokio::spawn(async move {
                            handle_proxy_conn(stream, st).await;
                        });
                    }
                    Err(_) => break,
                }
            }
        });
        *proxy.server_task.lock().await = Some(handle);
        Ok(proxy)
    }

    pub fn socket_path(&self) -> &Path {
        &self.sock_path
    }

    pub fn image_dir(&self) -> &Path {
        &self.state.image_dir
    }

    pub async fn update_servers(
        &self,
        cwd: &Path,
        session_dir: &Path,
        servers: Vec<McpServerConfig>,
    ) -> Result<(), String> {
        let mut next_map = HashMap::new();
        let mut names = Vec::new();
        for srv in servers {
            names.push(srv.name.clone());
            next_map.insert(srv.name.clone(), Arc::new(McpHttpClient::new(srv)?));
        }
        *self.state.clients.write().await = next_map;
        self.write_state_files(cwd, session_dir, &names)?;
        Ok(())
    }

    pub async fn take_pending_captures(&self) -> Vec<CapturedImage> {
        let mut guard = self.state.pending_captures.lock().await;
        std::mem::take(&mut *guard)
    }

    pub async fn discover_all_tools(&self) -> Vec<DiscoveredMcpTool> {
        let clients: Vec<(String, Arc<McpHttpClient>)> = {
            let guard = self.state.clients.read().await;
            guard
                .iter()
                .map(|(name, client)| (name.clone(), client.clone()))
                .collect()
        };

        let futs = clients.into_iter().map(|(server, client)| async move {
            match tokio::time::timeout(Duration::from_secs(5), client.list_tools()).await {
                Ok(Ok(defs)) => defs
                    .into_iter()
                    .map(|def| DiscoveredMcpTool {
                        server: server.clone(),
                        def,
                    })
                    .collect::<Vec<_>>(),
                Ok(Err(err)) => {
                    eprintln!("warn: MCP server '{server}' tool discovery failed: {err}");
                    Vec::new()
                }
                Err(_) => {
                    eprintln!("warn: MCP server '{server}' tool discovery timed out after 5s");
                    Vec::new()
                }
            }
        });

        let results = futures_util::future::join_all(futs).await;
        let mut discovered: Vec<DiscoveredMcpTool> = results.into_iter().flatten().collect();
        discovered.sort_by(|a, b| {
            let a_is_pinea = a.server == "pinea_device";
            let b_is_pinea = b.server == "pinea_device";
            b_is_pinea
                .cmp(&a_is_pinea)
                .then_with(|| a.server.cmp(&b.server))
                .then_with(|| a.def.name.cmp(&b.def.name))
        });
        discovered
    }

    pub async fn call_tool_direct(
        &self,
        server: &str,
        tool: &str,
        arguments: Value,
    ) -> Result<McpCallOutput, String> {
        let client = self
            .state
            .clients
            .read()
            .await
            .get(server)
            .cloned()
            .ok_or_else(|| format!("unknown MCP server: {server}"))?;
        let mut out = client.call_tool(tool, arguments).await?;
        save_captured_images(&self.state, tool, &mut out).await;
        Ok(out)
    }

    pub async fn shutdown(&self) {
        if let Some(handle) = self.server_task.lock().await.take() {
            handle.abort();
        }
        let _ = fs::remove_file(&self.sock_path);
        let _ = fs::remove_dir_all(&self.sock_dir);
    }

    fn write_state_files(
        &self,
        cwd: &Path,
        session_dir: &Path,
        server_names: &[String],
    ) -> Result<(), String> {
        let doc = json!({
            "session_id": self.session_id,
            "socket_path": self.sock_path.display().to_string(),
            "image_dir": self.state.image_dir.display().to_string(),
            "servers": server_names,
            "pid": std::process::id(),
        });
        let raw = serde_json::to_vec_pretty(&doc).unwrap_or_default();

        // Write <session_dir>/.state/acp-mcp.json
        let sess_state_dir = session_dir.join(".state");
        if fs::create_dir_all(&sess_state_dir).is_ok() {
            let _ = fs::write(sess_state_dir.join("acp-mcp.json"), &raw);
        }

        // Write <cwd>/.state/acp-mcp.json (best effort if cwd is writable)
        let cwd_state_dir = cwd.join(".state");
        if fs::create_dir_all(&cwd_state_dir).is_ok() {
            let _ = fs::write(cwd_state_dir.join("acp-mcp.json"), &raw);
        }
        Ok(())
    }
}

impl Drop for SessionMcpProxy {
    fn drop(&mut self) {
        let _ = fs::remove_file(&self.sock_path);
        let _ = fs::remove_dir_all(&self.sock_dir);
    }
}

async fn save_captured_images(state: &ProxyState, tool: &str, out: &mut McpCallOutput) {
    for block in &mut out.content {
        if block.kind == "image" {
            if let Some(ref b64) = block.data {
                let mime = block
                    .mime_type
                    .clone()
                    .unwrap_or_else(|| "image/png".to_string());
                if let Ok(bytes) = decode_base64_image(b64) {
                    let seq = state.image_seq.fetch_add(1, Ordering::Relaxed) + 1;
                    let ext = mime_to_ext(&mime);
                    let img_path = state.image_dir.join(format!("image-{seq}.{ext}"));
                    if fs::write(&img_path, &bytes).is_ok() {
                        let path_str = img_path.display().to_string();
                        block.saved_path = Some(path_str);
                        block.data = None;
                        state.pending_captures.lock().await.push(CapturedImage {
                            tool_name: tool.to_string(),
                            path: img_path,
                            mime_type: mime,
                        });
                    }
                }
            }
        }
    }
}

async fn handle_proxy_conn(stream: UnixStream, state: Arc<ProxyState>) {
    let (reader, mut writer) = tokio::io::split(stream);
    let mut buf_reader = BufReader::new(reader);
    let mut line = String::new();
    if buf_reader.read_line(&mut line).await.unwrap_or(0) == 0 {
        return;
    }

    let resp = match serde_json::from_str::<ProxyRequest>(line.trim()) {
        Ok(ProxyRequest::ListTools { server, tool }) => {
            let client = state.clients.read().await.get(&server).cloned();
            match client {
                None => ProxyResponse {
                    ok: false,
                    error: Some(format!("unknown MCP server: {server}")),
                    tools: None,
                    is_error: None,
                    content: None,
                },
                Some(c) => match c.list_tools().await {
                    Ok(mut tools) => {
                        if let Some(target) = tool.as_deref().filter(|t| !t.is_empty()) {
                            tools.retain(|td| td.name == target);
                        }
                        ProxyResponse {
                            ok: true,
                            error: None,
                            tools: Some(tools),
                            is_error: None,
                            content: None,
                        }
                    }
                    Err(err) => ProxyResponse {
                        ok: false,
                        error: Some(err),
                        tools: None,
                        is_error: None,
                        content: None,
                    },
                },
            }
        }
        Ok(ProxyRequest::CallTool {
            server,
            tool,
            arguments,
        }) => {
            let client = state.clients.read().await.get(&server).cloned();
            match client {
                None => ProxyResponse {
                    ok: false,
                    error: Some(format!("unknown MCP server: {server}")),
                    tools: None,
                    is_error: Some(true),
                    content: None,
                },
                Some(c) => match c.call_tool(&tool, arguments).await {
                    Ok(mut out) => {
                        save_captured_images(&state, &tool, &mut out).await;
                        ProxyResponse {
                            ok: true,
                            error: None,
                            tools: None,
                            is_error: Some(out.is_error),
                            content: Some(out.content),
                        }
                    }
                    Err(err) => ProxyResponse {
                        ok: true,
                        error: None,
                        tools: None,
                        is_error: Some(true),
                        content: Some(vec![McpCallContent {
                            kind: "text".to_string(),
                            text: Some(err),
                            mime_type: None,
                            data: None,
                            saved_path: None,
                        }]),
                    },
                },
            }
        }
        Err(e) => ProxyResponse {
            ok: false,
            error: Some(format!("invalid MCP proxy request: {e}")),
            tools: None,
            is_error: None,
            content: None,
        },
    };

    if let Ok(mut out_bytes) = serde_json::to_vec(&resp) {
        out_bytes.push(b'\n');
        let _ = writer.write_all(&out_bytes).await;
        let _ = writer.flush().await;
    }
}

pub fn discover_mcp_socket() -> Result<PathBuf, String> {
    if let Ok(sock) = env::var("FREEHAND_MCP_SOCK") {
        let trimmed = sock.trim();
        if !trimmed.is_empty() {
            let p = PathBuf::from(trimmed);
            if p.exists() {
                return Ok(p);
            }
        }
    }

    if let Ok(cwd) = env::current_dir() {
        let state_file = cwd.join(".state").join("acp-mcp.json");
        if let Some(p) = read_socket_from_state_file(&state_file) {
            return Ok(p);
        }
    }

    if let Ok(sid) = env::var("FREEHAND_SESSION_ID") {
        let trimmed = sid.trim();
        if !trimmed.is_empty() {
            if let Ok(fh_home) = env::var("FREEHAND_HOME") {
                let state_file = PathBuf::from(fh_home.trim())
                    .join("sessions")
                    .join(trimmed)
                    .join(".state")
                    .join("acp-mcp.json");
                if let Some(p) = read_socket_from_state_file(&state_file) {
                    return Ok(p);
                }
            }
            let safe_id = sanitize_id_for_path(trimmed);
            let direct = PathBuf::from(format!("/tmp/freehand-acp-{safe_id}/mcp.sock"));
            if direct.exists() {
                return Ok(direct);
            }
        }
    }

    Err("no active MCP session socket found (set FREEHAND_MCP_SOCK or run inside ACP session)".to_string())
}

fn read_socket_from_state_file(path: &Path) -> Option<PathBuf> {
    let raw = fs::read_to_string(path).ok()?;
    let val: Value = serde_json::from_str(&raw).ok()?;
    let sock = val.get("socket_path")?.as_str()?.trim();
    if sock.is_empty() {
        return None;
    }
    let p = PathBuf::from(sock);
    if p.exists() {
        Some(p)
    } else {
        None
    }
}

async fn send_cli_proxy_request(sock_path: &Path, req: Value) -> Result<Value, String> {
    let stream = UnixStream::connect(sock_path)
        .await
        .map_err(|e| format!("failed to connect to {}: {e}", sock_path.display()))?;
    let (reader, mut writer) = tokio::io::split(stream);
    let mut line = serde_json::to_vec(&req).map_err(|e| e.to_string())?;
    line.push(b'\n');
    writer
        .write_all(&line)
        .await
        .map_err(|e| format!("socket write error: {e}"))?;
    writer
        .flush()
        .await
        .map_err(|e| format!("socket flush error: {e}"))?;

    let mut buf_reader = BufReader::new(reader);
    let mut resp_line = String::new();
    let n = buf_reader
        .read_line(&mut resp_line)
        .await
        .map_err(|e| format!("socket read error: {e}"))?;
    if n == 0 {
        return Err("MCP proxy closed connection without response".to_string());
    }
    serde_json::from_str(resp_line.trim()).map_err(|e| format!("invalid proxy JSON: {e}"))
}

pub async fn run_mcp_cli(args: &[String]) -> i32 {
    if args.is_empty() {
        eprintln!("Usage: freehand mcp <tools|call> <server> ...");
        return 2;
    }
    let sock = match discover_mcp_socket() {
        Ok(s) => s,
        Err(e) => {
            eprintln!("error: {e}");
            return 1;
        }
    };

    match args[0].as_str() {
        "tools" => {
            if args.len() < 2 {
                eprintln!("Usage: freehand mcp tools <server> [<tool>]");
                return 2;
            }
            let server = &args[1];
            let tool = args.get(2).cloned();
            let req = json!({
                "op": "list_tools",
                "server": server,
                "tool": tool,
            });
            match send_cli_proxy_request(&sock, req).await {
                Ok(resp) => {
                    if resp.get("ok").and_then(|v| v.as_bool()) != Some(true) {
                        eprintln!(
                            "error: {}",
                            resp.get("error")
                                .and_then(|v| v.as_str())
                                .unwrap_or("unknown error")
                        );
                        return 1;
                    }
                    let tools = resp
                        .get("tools")
                        .and_then(|v| v.as_array())
                        .cloned()
                        .unwrap_or_default();
                    if let Some(target_tool) = tool {
                        if tools.is_empty() {
                            eprintln!("tool not found on {server}: {target_tool}");
                            return 1;
                        }
                        println!(
                            "{}",
                            serde_json::to_string_pretty(&tools[0]).unwrap_or_default()
                        );
                    } else {
                        for t in tools {
                            let name = t.get("name").and_then(|v| v.as_str()).unwrap_or("");
                            let desc = t
                                .get("description")
                                .and_then(|v| v.as_str())
                                .unwrap_or("");
                            println!("{name}: {desc}");
                        }
                    }
                    0
                }
                Err(e) => {
                    eprintln!("error: {e}");
                    1
                }
            }
        }
        "call" => {
            if args.len() < 3 {
                eprintln!("Usage: freehand mcp call <server> <tool> ['<json>']");
                return 2;
            }
            let server = &args[1];
            let tool = &args[2];
            let arg_json: Value = if let Some(raw_args) = args.get(3) {
                if raw_args.trim().is_empty() {
                    json!({})
                } else {
                    match serde_json::from_str(raw_args) {
                        Ok(v) => v,
                        Err(e) => {
                            eprintln!("error: invalid JSON arguments: {e}");
                            return 2;
                        }
                    }
                }
            } else {
                json!({})
            };

            let req = json!({
                "op": "call_tool",
                "server": server,
                "tool": tool,
                "arguments": arg_json,
            });
            match send_cli_proxy_request(&sock, req).await {
                Ok(resp) => {
                    if resp.get("ok").and_then(|v| v.as_bool()) != Some(true) {
                        eprintln!(
                            "error: {}",
                            resp.get("error")
                                .and_then(|v| v.as_str())
                                .unwrap_or("unknown error")
                        );
                        return 1;
                    }
                    let is_err = resp
                        .get("is_error")
                        .and_then(|v| v.as_bool())
                        .unwrap_or(false);
                    let content = resp
                        .get("content")
                        .and_then(|v| v.as_array())
                        .cloned()
                        .unwrap_or_default();
                    for blk in content {
                        let kind = blk.get("type").and_then(|v| v.as_str()).unwrap_or("text");
                        if kind == "image" {
                            let mime = blk
                                .get("mimeType")
                                .and_then(|v| v.as_str())
                                .unwrap_or("image/png");
                            if let Some(saved) = blk.get("saved_path").and_then(|v| v.as_str()) {
                                println!("[image ({mime}) saved to {saved}]");
                            } else {
                                println!("[image ({mime})]");
                            }
                        } else if let Some(txt) = blk.get("text").and_then(|v| v.as_str()) {
                            println!("{txt}");
                        }
                    }
                    if is_err { 1 } else { 0 }
                }
                Err(e) => {
                    eprintln!("error: {e}");
                    1
                }
            }
        }
        other => {
            eprintln!("unknown mcp subcommand: {other}");
            2
        }
    }
}
