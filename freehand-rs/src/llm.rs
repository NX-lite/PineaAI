use crate::bash::tokio_util_cancel::CancellationToken;
use crate::config::{parse_extra_headers_from_env, FreehandConfig, ProviderKind};
use crate::transcript::TokenUsage;
use base64::engine::general_purpose::STANDARD as B64;
use base64::Engine;
use futures_util::StreamExt;
use reqwest::header::{HeaderMap, HeaderName, HeaderValue};
use serde_json::{json, Value};
use std::collections::{BTreeMap, HashMap};
use std::fs;
use std::path::Path;
use std::time::Duration;

#[derive(Debug, Clone)]
pub struct LlmToolDef {
    pub name: String,
    pub description: String,
    pub parameters: Value,
}

#[derive(Debug, Clone)]
pub struct ToolCallOutput {
    pub id: String,
    pub name: String,
    pub arguments: String,
}

#[derive(Debug, Clone)]
pub struct LlmTurnResponse {
    pub text: String,
    pub reasoning: String,
    pub tool_calls: Vec<ToolCallOutput>,
    pub usage: TokenUsage,
    pub cancelled: bool,
}

pub trait LlmStreamSink: Send + Sync {
    fn on_text_delta(&self, delta: &str);
    fn on_reasoning_delta(&self, delta: &str);
}

pub struct NoopStreamSink;
impl LlmStreamSink for NoopStreamSink {
    fn on_text_delta(&self, _delta: &str) {}
    fn on_reasoning_delta(&self, _delta: &str) {}
}

pub fn format_opencode_session_header(session_id: &str) -> String {
    let trimmed = session_id.trim();
    let clean: String = trimmed
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || c == '_' || c == '-' {
                c
            } else {
                '_'
            }
        })
        .collect();
    let base = if clean.is_empty() { "default" } else { &clean };
    if base.starts_with("ses_") {
        base.to_string()
    } else {
        format!("ses_{base}")
    }
}

pub fn build_provider_headers(
    cfg: &FreehandConfig,
    session_id: &str,
    extra_headers: &HashMap<String, String>,
) -> Vec<(String, String)> {
    let mut out: Vec<(String, String)> = Vec::new();
    let extra_lower: HashMap<String, String> = extra_headers
        .iter()
        .map(|(k, v)| (k.trim().to_ascii_lowercase(), v.clone()))
        .collect();

    let base_low = cfg.effective_api_base().to_ascii_lowercase();
    let api_key = cfg.resolve_api_key();

    match cfg.provider {
        ProviderKind::Anthropic => {
            if let Some(key) = api_key {
                out.push(("x-api-key".to_string(), key));
            }
            out.push(("anthropic-version".to_string(), "2023-06-01".to_string()));
        }
        ProviderKind::OpenAiChat | ProviderKind::OpenAiResponses | ProviderKind::Copilot => {
            if let Some(key) = api_key {
                out.push(("authorization".to_string(), format!("Bearer {key}")));
            }
        }
    }

    if (base_low.contains("opencode.ai") || cfg.api_base.to_ascii_lowercase().contains("opencode"))
        && !extra_lower.contains_key("x-opencode-session")
    {
        out.push((
            "x-opencode-session".to_string(),
            format_opencode_session_header(session_id),
        ));
    }

    if base_low.contains("openrouter.ai") && !extra_lower.contains_key("x-session-id") {
        out.push(("x-session-id".to_string(), session_id.to_string()));
    }

    // Apply PINEA_FREEHAND_EXTRA_HEADERS (case-insensitive override).
    for (k, v) in extra_headers {
        let k_low = k.trim().to_ascii_lowercase();
        if k_low.is_empty() || k_low == "host" {
            continue;
        }
        out.retain(|(ek, _)| !ek.eq_ignore_ascii_case(&k_low));
        out.push((k.trim().to_string(), v.clone()));
    }

    out
}

fn to_reqwest_headers(pairs: &[(String, String)]) -> HeaderMap {
    let mut map = HeaderMap::new();
    map.insert(
        HeaderName::from_static("content-type"),
        HeaderValue::from_static("application/json"),
    );
    for (k, v) in pairs {
        if let (Ok(name), Ok(val)) = (
            HeaderName::from_bytes(k.as_bytes()),
            HeaderValue::from_str(v),
        ) {
            map.insert(name, val);
        }
    }
    map
}

fn resolve_image_data_url(part: &Value) -> Option<(String, String)> {
    let default_mime = part
        .get("mimeType")
        .or_else(|| part.get("mime_type"))
        .and_then(|v| v.as_str())
        .unwrap_or("image/png")
        .to_string();

    // Extract raw URL or path or base64 data.
    let raw_url = part
        .get("image_url")
        .and_then(|v| v.as_str().or_else(|| v.get("url").and_then(|u| u.as_str())))
        .or_else(|| {
            part.get("source")
                .and_then(|s| s.get("url").and_then(|u| u.as_str()))
        })
        .or_else(|| part.get("path").and_then(|p| p.as_str()));

    if let Some(url) = raw_url {
        if let Some(rest) = url.strip_prefix("data:") {
            if let Some((hdr, b64)) = rest.split_once(";base64,") {
                let mime = if hdr.is_empty() {
                    default_mime
                } else {
                    hdr.to_string()
                };
                return Some((mime, b64.to_string()));
            }
        }
        let path = Path::new(url);
        if path.is_file() {
            if let Ok(bytes) = fs::read(path) {
                let mime = infer_mime_from_path(path, &default_mime);
                return Some((mime, B64.encode(bytes)));
            }
        }
    }

    if let Some(b64) = part
        .get("data")
        .and_then(|v| v.as_str())
        .or_else(|| part.get("source").and_then(|s| s.get("data")).and_then(|d| d.as_str()))
    {
        let mime = part
            .get("source")
            .and_then(|s| s.get("media_type"))
            .and_then(|m| m.as_str())
            .map(|s| s.to_string())
            .unwrap_or(default_mime);
        return Some((mime, b64.to_string()));
    }

    None
}

fn infer_mime_from_path(path: &Path, fallback: &str) -> String {
    match path
        .extension()
        .and_then(|e| e.to_str())
        .unwrap_or("")
        .to_ascii_lowercase()
        .as_str()
    {
        "jpg" | "jpeg" => "image/jpeg".to_string(),
        "webp" => "image/webp".to_string(),
        "gif" => "image/gif".to_string(),
        "png" => "image/png".to_string(),
        _ => fallback.to_string(),
    }
}

fn bash_tool_parameters() -> Value {
    json!({
        "type": "object",
        "properties": {
            "command": {
                "type": "string",
                "description": "Shell command to execute in the workspace directory."
            }
        },
        "required": ["command"]
    })
}

pub fn bash_tool_def() -> LlmToolDef {
    LlmToolDef {
        name: "bash".to_string(),
        description: "Execute a shell command in the current working directory.".to_string(),
        parameters: bash_tool_parameters(),
    }
}

pub fn normalize_tool_schema(schema: Value) -> Value {
    let mut map = match schema {
        Value::Object(m) => m,
        _ => serde_json::Map::new(),
    };
    map.remove("$schema");
    map.remove("$id");
    map.remove("additionalProperties");
    map.insert("type".to_string(), Value::String("object".to_string()));
    let needs_props = !matches!(map.get("properties"), Some(Value::Object(_)));
    if needs_props {
        map.insert("properties".to_string(), json!({}));
    }
    Value::Object(map)
}

fn effective_tool_defs(tools: &[LlmToolDef]) -> Vec<LlmToolDef> {
    if tools.is_empty() {
        vec![bash_tool_def()]
    } else {
        tools.to_vec()
    }
}

pub fn build_openai_chat_body(
    cfg: &FreehandConfig,
    session_id: &str,
    system_prompt: &str,
    items: &[Value],
    tools: &[LlmToolDef],
    include_optional: bool,
) -> Value {
    let mut messages = Vec::new();
    if !system_prompt.is_empty() {
        messages.push(json!({ "role": "system", "content": system_prompt }));
    }

    for item in items {
        let role = item.get("role").and_then(|r| r.as_str()).unwrap_or("user");
        if role == "tool" {
            let call_id = item
                .get("tool_call_id")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let content = extract_plain_text(item.get("content"));
            messages.push(json!({
                "role": "tool",
                "tool_call_id": call_id,
                "content": content,
            }));
            continue;
        }

        let mut msg = serde_json::Map::new();
        msg.insert("role".to_string(), Value::String(role.to_string()));

        if let Some(Value::Array(parts)) = item.get("content") {
            let has_img = parts
                .iter()
                .any(|p| matches!(p.get("type").and_then(|t| t.as_str()), Some("image" | "image_url" | "input_image")));
            if has_img {
                let mut wire_parts = Vec::new();
                for p in parts {
                    let ptype = p.get("type").and_then(|t| t.as_str()).unwrap_or("text");
                    if ptype == "text" || ptype == "input_text" || ptype == "output_text" {
                        let txt = p.get("text").and_then(|v| v.as_str()).unwrap_or("");
                        wire_parts.push(json!({ "type": "text", "text": txt }));
                    } else if let Some((mime, b64)) = resolve_image_data_url(p) {
                        wire_parts.push(json!({
                            "type": "image_url",
                            "image_url": { "url": format!("data:{mime};base64,{b64}") }
                        }));
                    }
                }
                msg.insert("content".to_string(), Value::Array(wire_parts));
            } else {
                msg.insert(
                    "content".to_string(),
                    Value::String(extract_plain_text(item.get("content"))),
                );
            }
        } else {
            msg.insert(
                "content".to_string(),
                Value::String(extract_plain_text(item.get("content"))),
            );
        }

        if role == "assistant" {
            if let Some(tcs) = item.get("tool_calls").and_then(|v| v.as_array()) {
                if !tcs.is_empty() {
                    msg.insert("tool_calls".to_string(), Value::Array(tcs.clone()));
                }
            }
        }

        messages.push(Value::Object(msg));
    }

    let wire_tools: Vec<Value> = effective_tool_defs(tools)
        .into_iter()
        .map(|t| {
            json!({
                "type": "function",
                "function": {
                    "name": t.name,
                    "description": t.description,
                    "parameters": normalize_tool_schema(t.parameters),
                }
            })
        })
        .collect();

    let mut body = json!({
        "model": cfg.model,
        "messages": messages,
        "tools": wire_tools,
        "tool_choice": "auto",
        "stream": true,
    });

    if include_optional {
        body["stream_options"] = json!({ "include_usage": true });
        if !session_id.is_empty() {
            body["prompt_cache_key"] = json!(session_id);
        }
        if let Some(ref effort) = cfg.reasoning_effort {
            body["reasoning_effort"] = json!(effort);
        }
    }

    body
}

pub fn build_openai_responses_body(
    cfg: &FreehandConfig,
    session_id: &str,
    system_prompt: &str,
    items: &[Value],
    tools: &[LlmToolDef],
    include_optional: bool,
) -> Value {
    let mut input = Vec::new();
    for item in items {
        let role = item.get("role").and_then(|r| r.as_str()).unwrap_or("user");
        if role == "tool" {
            let call_id = item
                .get("tool_call_id")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let output = extract_plain_text(item.get("content"));
            input.push(json!({
                "type": "function_call_output",
                "call_id": call_id,
                "output": output,
            }));
            continue;
        }

        if role == "assistant" {
            let text = extract_plain_text(item.get("content"));
            if !text.is_empty() {
                input.push(json!({
                    "role": "assistant",
                    "content": [{ "type": "output_text", "text": text }]
                }));
            }
            if let Some(tcs) = item.get("tool_calls").and_then(|v| v.as_array()) {
                for tc in tcs {
                    let call_id = tc.get("id").and_then(|v| v.as_str()).unwrap_or("");
                    let func = tc.get("function").unwrap_or(&Value::Null);
                    let name = func.get("name").and_then(|v| v.as_str()).unwrap_or("bash");
                    let args = func
                        .get("arguments")
                        .and_then(|v| v.as_str())
                        .unwrap_or("{}");
                    input.push(json!({
                        "type": "function_call",
                        "call_id": call_id,
                        "name": name,
                        "arguments": args,
                    }));
                }
            }
            continue;
        }

        let mut parts = Vec::new();
        if let Some(Value::Array(raw_parts)) = item.get("content") {
            for p in raw_parts {
                let ptype = p.get("type").and_then(|t| t.as_str()).unwrap_or("text");
                if ptype == "text" || ptype == "input_text" {
                    let txt = p.get("text").and_then(|v| v.as_str()).unwrap_or("");
                    parts.push(json!({ "type": "input_text", "text": txt }));
                } else if let Some((mime, b64)) = resolve_image_data_url(p) {
                    parts.push(json!({
                        "type": "input_image",
                        "image_url": format!("data:{mime};base64,{b64}")
                    }));
                }
            }
        } else {
            let txt = extract_plain_text(item.get("content"));
            parts.push(json!({ "type": "input_text", "text": txt }));
        }
        input.push(json!({ "role": "user", "content": parts }));
    }

    let wire_tools: Vec<Value> = effective_tool_defs(tools)
        .into_iter()
        .map(|t| {
            json!({
                "type": "function",
                "name": t.name,
                "description": t.description,
                "parameters": normalize_tool_schema(t.parameters),
            })
        })
        .collect();

    let mut body = json!({
        "model": cfg.model,
        "input": input,
        "tools": wire_tools,
        "stream": true,
    });

    if !system_prompt.is_empty() {
        body["instructions"] = json!(system_prompt);
    }
    if include_optional {
        if !session_id.is_empty() {
            body["prompt_cache_key"] = json!(session_id);
        }
        if let Some(ref effort) = cfg.reasoning_effort {
            body["reasoning"] = json!({ "effort": effort });
        }
    }

    body
}

pub fn build_anthropic_body(
    cfg: &FreehandConfig,
    system_prompt: &str,
    items: &[Value],
    tools: &[LlmToolDef],
) -> Value {
    let mut messages: Vec<Value> = Vec::new();

    let append_to_user = |msgs: &mut Vec<Value>, blocks: Vec<Value>| {
        if let Some(last) = msgs.last_mut() {
            if last.get("role").and_then(|r| r.as_str()) == Some("user") {
                if let Some(arr) = last.get_mut("content").and_then(|c| c.as_array_mut()) {
                    arr.extend(blocks);
                    return;
                }
            }
        }
        msgs.push(json!({ "role": "user", "content": blocks }));
    };

    for item in items {
        let role = item.get("role").and_then(|r| r.as_str()).unwrap_or("user");
        if role == "tool" {
            let call_id = item
                .get("tool_call_id")
                .and_then(|v| v.as_str())
                .unwrap_or("");
            let content = extract_plain_text(item.get("content"));
            append_to_user(
                &mut messages,
                vec![json!({
                    "type": "tool_result",
                    "tool_use_id": call_id,
                    "content": content,
                })],
            );
            continue;
        }

        if role == "assistant" {
            let mut blocks = Vec::new();
            let text = extract_plain_text(item.get("content"));
            if !text.is_empty() {
                blocks.push(json!({ "type": "text", "text": text }));
            }
            if let Some(tcs) = item.get("tool_calls").and_then(|v| v.as_array()) {
                for tc in tcs {
                    let id = tc.get("id").and_then(|v| v.as_str()).unwrap_or("");
                    let func = tc.get("function").unwrap_or(&Value::Null);
                    let name = func.get("name").and_then(|v| v.as_str()).unwrap_or("bash");
                    let args_str = func
                        .get("arguments")
                        .and_then(|v| v.as_str())
                        .unwrap_or("{}");
                    let input: Value = serde_json::from_str(args_str).unwrap_or_else(|_| json!({}));
                    blocks.push(json!({
                        "type": "tool_use",
                        "id": id,
                        "name": name,
                        "input": input,
                    }));
                }
            }
            if !blocks.is_empty() {
                messages.push(json!({ "role": "assistant", "content": blocks }));
            }
            continue;
        }

        let mut blocks = Vec::new();
        if let Some(Value::Array(raw_parts)) = item.get("content") {
            for p in raw_parts {
                let ptype = p.get("type").and_then(|t| t.as_str()).unwrap_or("text");
                if ptype == "text" || ptype == "input_text" {
                    let txt = p.get("text").and_then(|v| v.as_str()).unwrap_or("");
                    if !txt.is_empty() {
                        blocks.push(json!({ "type": "text", "text": txt }));
                    }
                } else if let Some((mime, b64)) = resolve_image_data_url(p) {
                    blocks.push(json!({
                        "type": "image",
                        "source": {
                            "type": "base64",
                            "media_type": mime,
                            "data": b64,
                        }
                    }));
                }
            }
        } else {
            let txt = extract_plain_text(item.get("content"));
            blocks.push(json!({ "type": "text", "text": txt }));
        }
        if !blocks.is_empty() {
            append_to_user(&mut messages, blocks);
        }
    }

    // Prompt caching: mark last user content block with ephemeral cache_control.
    if let Some(last_user) = messages
        .iter_mut()
        .rev()
        .find(|m| m.get("role").and_then(|r| r.as_str()) == Some("user"))
    {
        if let Some(arr) = last_user.get_mut("content").and_then(|c| c.as_array_mut()) {
            if let Some(last_blk) = arr.last_mut().and_then(|b| b.as_object_mut()) {
                last_blk.insert(
                    "cache_control".to_string(),
                    json!({ "type": "ephemeral" }),
                );
            }
        }
    }

    let eff_tools = effective_tool_defs(tools);
    let last_tool_idx = eff_tools.len().saturating_sub(1);
    let wire_tools: Vec<Value> = eff_tools
        .into_iter()
        .enumerate()
        .map(|(idx, t)| {
            let mut obj = json!({
                "name": t.name,
                "description": t.description,
                "input_schema": normalize_tool_schema(t.parameters),
            });
            if idx == last_tool_idx {
                obj["cache_control"] = json!({ "type": "ephemeral" });
            }
            obj
        })
        .collect();

    let mut body = json!({
        "model": cfg.model,
        "max_tokens": cfg.max_tokens,
        "messages": messages,
        "tools": wire_tools,
        "stream": true,
    });

    if !system_prompt.is_empty() {
        body["system"] = json!([{
            "type": "text",
            "text": system_prompt,
            "cache_control": { "type": "ephemeral" }
        }]);
    }
    body
}

fn extract_plain_text(val: Option<&Value>) -> String {
    match val {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Array(arr)) => arr
            .iter()
            .filter_map(|p| {
                let pt = p.get("type").and_then(|t| t.as_str()).unwrap_or("");
                if pt == "text" || pt == "input_text" || pt == "output_text" {
                    p.get("text").and_then(|v| v.as_str()).map(|s| s.to_string())
                } else {
                    None
                }
            })
            .collect::<Vec<_>>()
            .join("\n"),
        Some(other) => other.to_string(),
        None => String::new(),
    }
}

pub struct LlmClient {
    http: reqwest::Client,
}

impl LlmClient {
    pub fn new() -> Result<Self, String> {
        let http = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(15))
            .build()
            .map_err(|e| format!("failed to construct HTTP client: {e}"))?;
        Ok(Self { http })
    }

    pub async fn complete_turn(
        &self,
        cfg: &FreehandConfig,
        session_id: &str,
        system_prompt: &str,
        items: &[Value],
        tools: &[LlmToolDef],
        sink: &dyn LlmStreamSink,
        cancel: CancellationToken,
    ) -> Result<LlmTurnResponse, String> {
        let extra = parse_extra_headers_from_env()?;
        let headers_vec = build_provider_headers(cfg, session_id, &extra);
        let headers = to_reqwest_headers(&headers_vec);
        let endpoint = resolve_endpoint(cfg);

        let mut include_optional = true;
        let max_attempts = cfg.request_max_retries.max(1) + 1;
        let mut last_err = String::new();

        for attempt in 0..max_attempts {
            if cancel.is_cancelled() {
                return Ok(LlmTurnResponse {
                    text: String::new(),
                    reasoning: String::new(),
                    tool_calls: Vec::new(),
                    usage: TokenUsage::default(),
                    cancelled: true,
                });
            }

            let body = match cfg.provider {
                ProviderKind::OpenAiChat | ProviderKind::Copilot => {
                    build_openai_chat_body(cfg, session_id, system_prompt, items, tools, include_optional)
                }
                ProviderKind::OpenAiResponses => build_openai_responses_body(
                    cfg,
                    session_id,
                    system_prompt,
                    items,
                    tools,
                    include_optional,
                ),
                ProviderKind::Anthropic => build_anthropic_body(cfg, system_prompt, items, tools),
            };

            let send_fut = self
                .http
                .post(&endpoint)
                .headers(headers.clone())
                .json(&body)
                .send();

            let resp = tokio::select! {
                res = send_fut => match res {
                    Ok(r) => r,
                    Err(e) => {
                        last_err = format!("HTTP request failed: {e}");
                        if attempt + 1 < max_attempts {
                            tokio::time::sleep(Duration::from_millis(300 * (attempt as u64 + 1))).await;
                            continue;
                        }
                        return Err(last_err);
                    }
                },
                _ = cancel.cancelled() => {
                    return Ok(LlmTurnResponse {
                        text: String::new(),
                        reasoning: String::new(),
                        tool_calls: Vec::new(),
                        usage: TokenUsage::default(),
                        cancelled: true,
                    });
                }
            };

            let status = resp.status().as_u16();
            if status == 400 && include_optional {
                let err_txt = resp.text().await.unwrap_or_default();
                let low = err_txt.to_ascii_lowercase();
                if low.contains("stream_options")
                    || low.contains("prompt_cache_key")
                    || low.contains("reasoning_effort")
                {
                    include_optional = false;
                    last_err = err_txt;
                    continue;
                }
                return Err(format!("upstream status {status}: {err_txt}"));
            }

            if status == 429 || status >= 500 {
                let retry_after_s = resp
                    .headers()
                    .get("retry-after")
                    .and_then(|v| v.to_str().ok())
                    .and_then(|s| s.trim().parse::<u64>().ok())
                    .unwrap_or(1)
                    .min(10);
                let err_txt = resp.text().await.unwrap_or_default();
                last_err = format!("upstream status {status}: {err_txt}");
                if attempt + 1 < max_attempts {
                    tokio::select! {
                        _ = tokio::time::sleep(Duration::from_secs(retry_after_s)) => continue,
                        _ = cancel.cancelled() => {
                            return Ok(LlmTurnResponse {
                                text: String::new(),
                                reasoning: String::new(),
                                tool_calls: Vec::new(),
                                usage: TokenUsage::default(),
                                cancelled: true,
                            });
                        }
                    }
                }
                return Err(last_err);
            }

            if !(200..300).contains(&status) {
                let err_txt = resp.text().await.unwrap_or_default();
                return Err(format!("upstream status {status}: {err_txt}"));
            }

            let ct = resp
                .headers()
                .get("content-type")
                .and_then(|v| v.to_str().ok())
                .unwrap_or("")
                .to_ascii_lowercase();

            if ct.contains("application/json") && !ct.contains("text/event-stream") {
                let json_doc: Value = resp
                    .json()
                    .await
                    .map_err(|e| format!("failed to parse JSON response: {e}"))?;
                return parse_non_streaming_response(cfg.provider, &json_doc, sink);
            }

            return consume_sse_stream(
                cfg.provider,
                resp,
                cfg.stream_idle_timeout_ms,
                sink,
                cancel,
            )
            .await;
        }

        Err(last_err)
    }
}

fn resolve_endpoint(cfg: &FreehandConfig) -> String {
    let base = cfg.effective_api_base();
    match cfg.provider {
        ProviderKind::OpenAiChat | ProviderKind::Copilot => {
            if base.ends_with("/chat/completions") {
                base
            } else {
                format!("{base}/chat/completions")
            }
        }
        ProviderKind::OpenAiResponses => {
            if base.ends_with("/responses") {
                base
            } else {
                format!("{base}/responses")
            }
        }
        ProviderKind::Anthropic => {
            if base.ends_with("/messages") {
                base
            } else if base.ends_with("/v1") {
                format!("{base}/messages")
            } else {
                format!("{base}/v1/messages")
            }
        }
    }
}

async fn consume_sse_stream(
    provider: ProviderKind,
    resp: reqwest::Response,
    idle_timeout_ms: u64,
    sink: &dyn LlmStreamSink,
    cancel: CancellationToken,
) -> Result<LlmTurnResponse, String> {
    let mut stream = resp.bytes_stream();
    let mut buf = String::new();
    let mut acc = StreamAccumulator::new(provider);
    let idle_dur = Duration::from_millis(idle_timeout_ms.max(1000));

    loop {
        let next_chunk = tokio::select! {
            chunk = tokio::time::timeout(idle_dur, stream.next()) => match chunk {
                Ok(c) => c,
                Err(_) => return Err(format!("stream idle timeout after {}ms", idle_timeout_ms)),
            },
            _ = cancel.cancelled() => {
                return Ok(acc.into_response(true));
            }
        };

        let Some(chunk_res) = next_chunk else {
            break;
        };
        let bytes = chunk_res.map_err(|e| format!("SSE read error: {e}"))?;
        let chunk_str = String::from_utf8_lossy(&bytes);
        buf.push_str(&chunk_str);

        while let Some(nl_pos) = buf.find('\n') {
            let line = buf[..nl_pos].trim_end_matches('\r').to_string();
            buf.drain(..=nl_pos);
            acc.feed_sse_line(&line, sink);
        }
    }

    if !buf.trim().is_empty() {
        acc.feed_sse_line(buf.trim(), sink);
    }

    Ok(acc.into_response(false))
}

struct StreamAccumulator {
    provider: ProviderKind,
    text: String,
    reasoning: String,
    usage: TokenUsage,
    // Ordered by index for Chat/Anthropic, or call_id/output_index for Responses
    tool_builders: BTreeMap<usize, ToolCallBuilder>,
    responses_id_to_idx: HashMap<String, usize>,
    next_tool_idx: usize,
}

#[derive(Default)]
struct ToolCallBuilder {
    id: String,
    name: String,
    arguments: String,
}

impl StreamAccumulator {
    fn new(provider: ProviderKind) -> Self {
        Self {
            provider,
            text: String::new(),
            reasoning: String::new(),
            usage: TokenUsage::default(),
            tool_builders: BTreeMap::new(),
            responses_id_to_idx: HashMap::new(),
            next_tool_idx: 0,
        }
    }

    fn feed_sse_line(&mut self, line: &str, sink: &dyn LlmStreamSink) {
        let Some(raw) = line.strip_prefix("data:") else {
            return;
        };
        let trimmed = raw.trim();
        if trimmed.is_empty() || trimmed == "[DONE]" {
            return;
        }
        let Ok(doc) = serde_json::from_str::<Value>(trimmed) else {
            return;
        };

        match self.provider {
            ProviderKind::OpenAiChat | ProviderKind::Copilot => self.feed_openai_chat(&doc, sink),
            ProviderKind::OpenAiResponses => self.feed_openai_responses(&doc, sink),
            ProviderKind::Anthropic => self.feed_anthropic(&doc, sink),
        }
    }

    fn feed_openai_chat(&mut self, doc: &Value, sink: &dyn LlmStreamSink) {
        if let Some(u) = doc.get("usage").and_then(|v| v.as_object()) {
            self.usage.input_tokens = u
                .get("prompt_tokens")
                .and_then(|v| v.as_u64())
                .unwrap_or(self.usage.input_tokens);
            self.usage.output_tokens = u
                .get("completion_tokens")
                .and_then(|v| v.as_u64())
                .unwrap_or(self.usage.output_tokens);
            self.usage.total_tokens = u
                .get("total_tokens")
                .and_then(|v| v.as_u64())
                .unwrap_or(self.usage.input_tokens + self.usage.output_tokens);
            if let Some(cached) = u
                .get("prompt_tokens_details")
                .and_then(|d| d.get("cached_tokens"))
                .and_then(|v| v.as_u64())
            {
                self.usage.cached_tokens = cached;
            }
            if let Some(rt) = u
                .get("completion_tokens_details")
                .and_then(|d| d.get("reasoning_tokens"))
                .and_then(|v| v.as_u64())
            {
                self.usage.reasoning_tokens = rt;
            }
        }

        let Some(choices) = doc.get("choices").and_then(|v| v.as_array()) else {
            return;
        };
        let Some(delta) = choices.first().and_then(|c| c.get("delta")) else {
            return;
        };

        if let Some(r) = delta
            .get("reasoning_content")
            .or_else(|| delta.get("reasoning"))
            .and_then(|v| v.as_str())
        {
            if !r.is_empty() {
                self.reasoning.push_str(r);
                sink.on_reasoning_delta(r);
            }
        }
        if let Some(txt) = delta.get("content").and_then(|v| v.as_str()) {
            if !txt.is_empty() {
                self.text.push_str(txt);
                sink.on_text_delta(txt);
            }
        }
        if let Some(tcs) = delta.get("tool_calls").and_then(|v| v.as_array()) {
            for tc in tcs {
                let idx = tc.get("index").and_then(|v| v.as_u64()).unwrap_or(0) as usize;
                let entry = self.tool_builders.entry(idx).or_default();
                if let Some(id) = tc.get("id").and_then(|v| v.as_str()) {
                    if !id.is_empty() {
                        entry.id = id.to_string();
                    }
                }
                if let Some(func) = tc.get("function") {
                    if let Some(name) = func.get("name").and_then(|v| v.as_str()) {
                        if !name.is_empty() {
                            entry.name = name.to_string();
                        }
                    }
                    if let Some(args) = func.get("arguments").and_then(|v| v.as_str()) {
                        entry.arguments.push_str(args);
                    }
                }
            }
        }
    }

    fn feed_openai_responses(&mut self, doc: &Value, sink: &dyn LlmStreamSink) {
        let ev_type = doc.get("type").and_then(|v| v.as_str()).unwrap_or("");
        match ev_type {
            "response.output_text.delta" => {
                if let Some(d) = doc.get("delta").and_then(|v| v.as_str()) {
                    if !d.is_empty() {
                        self.text.push_str(d);
                        sink.on_text_delta(d);
                    }
                }
            }
            "response.reasoning_summary_text.delta"
            | "response.reasoning_text.delta"
            | "response.reasoning.delta" => {
                if let Some(d) = doc.get("delta").and_then(|v| v.as_str()) {
                    if !d.is_empty() {
                        self.reasoning.push_str(d);
                        sink.on_reasoning_delta(d);
                    }
                }
            }
            "response.output_item.added" => {
                if let Some(item) = doc.get("item") {
                    if item.get("type").and_then(|v| v.as_str()) == Some("function_call") {
                        let out_idx = doc
                            .get("output_index")
                            .and_then(|v| v.as_u64())
                            .map(|v| v as usize)
                            .unwrap_or_else(|| {
                                let i = self.next_tool_idx;
                                self.next_tool_idx += 1;
                                i
                            });
                        let item_id = item
                            .get("id")
                            .and_then(|v| v.as_str())
                            .unwrap_or("")
                            .to_string();
                        let call_id = item
                            .get("call_id")
                            .and_then(|v| v.as_str())
                            .unwrap_or(&item_id)
                            .to_string();
                        let name = item
                            .get("name")
                            .and_then(|v| v.as_str())
                            .unwrap_or("bash")
                            .to_string();
                        let args = item
                            .get("arguments")
                            .and_then(|v| v.as_str())
                            .unwrap_or("")
                            .to_string();
                        if !item_id.is_empty() {
                            self.responses_id_to_idx.insert(item_id, out_idx);
                        }
                        self.tool_builders.insert(
                            out_idx,
                            ToolCallBuilder {
                                id: call_id,
                                name,
                                arguments: args,
                            },
                        );
                    }
                }
            }
            "response.function_call_arguments.delta" => {
                let item_id = doc.get("item_id").and_then(|v| v.as_str()).unwrap_or("");
                let idx = self
                    .responses_id_to_idx
                    .get(item_id)
                    .copied()
                    .or_else(|| doc.get("output_index").and_then(|v| v.as_u64()).map(|v| v as usize))
                    .unwrap_or(0);
                if let Some(d) = doc.get("delta").and_then(|v| v.as_str()) {
                    self.tool_builders
                        .entry(idx)
                        .or_default()
                        .arguments
                        .push_str(d);
                }
            }
            "response.output_item.done" => {
                if let Some(item) = doc.get("item") {
                    if item.get("type").and_then(|v| v.as_str()) == Some("function_call") {
                        let out_idx = doc
                            .get("output_index")
                            .and_then(|v| v.as_u64())
                            .unwrap_or(0) as usize;
                        let entry = self.tool_builders.entry(out_idx).or_default();
                        if let Some(cid) = item.get("call_id").and_then(|v| v.as_str()) {
                            entry.id = cid.to_string();
                        }
                        if let Some(name) = item.get("name").and_then(|v| v.as_str()) {
                            entry.name = name.to_string();
                        }
                        if let Some(args) = item.get("arguments").and_then(|v| v.as_str()) {
                            if !args.is_empty() {
                                entry.arguments = args.to_string();
                            }
                        }
                    }
                }
            }
            "response.completed" => {
                if let Some(u) = doc
                    .get("response")
                    .and_then(|r| r.get("usage"))
                    .and_then(|v| v.as_object())
                {
                    self.usage.input_tokens =
                        u.get("input_tokens").and_then(|v| v.as_u64()).unwrap_or(0);
                    self.usage.output_tokens =
                        u.get("output_tokens").and_then(|v| v.as_u64()).unwrap_or(0);
                    self.usage.total_tokens = u
                        .get("total_tokens")
                        .and_then(|v| v.as_u64())
                        .unwrap_or(self.usage.input_tokens + self.usage.output_tokens);
                    if let Some(cached) = u
                        .get("input_tokens_details")
                        .and_then(|d| d.get("cached_tokens"))
                        .and_then(|v| v.as_u64())
                    {
                        self.usage.cached_tokens = cached;
                    }
                    if let Some(rt) = u
                        .get("output_tokens_details")
                        .and_then(|d| d.get("reasoning_tokens"))
                        .and_then(|v| v.as_u64())
                    {
                        self.usage.reasoning_tokens = rt;
                    }
                }
            }
            _ => {}
        }
    }

    fn feed_anthropic(&mut self, doc: &Value, sink: &dyn LlmStreamSink) {
        let ev_type = doc.get("type").and_then(|v| v.as_str()).unwrap_or("");
        match ev_type {
            "message_start" => {
                if let Some(u) = doc
                    .get("message")
                    .and_then(|m| m.get("usage"))
                    .and_then(|v| v.as_object())
                {
                    self.usage.input_tokens =
                        u.get("input_tokens").and_then(|v| v.as_u64()).unwrap_or(0);
                    self.usage.cached_tokens = u
                        .get("cache_read_input_tokens")
                        .and_then(|v| v.as_u64())
                        .unwrap_or(0);
                    self.usage.cache_creation_tokens = u
                        .get("cache_creation_input_tokens")
                        .and_then(|v| v.as_u64())
                        .unwrap_or(0);
                }
            }
            "content_block_start" => {
                let idx = doc.get("index").and_then(|v| v.as_u64()).unwrap_or(0) as usize;
                if let Some(cb) = doc.get("content_block") {
                    if cb.get("type").and_then(|v| v.as_str()) == Some("tool_use") {
                        let id = cb
                            .get("id")
                            .and_then(|v| v.as_str())
                            .unwrap_or("")
                            .to_string();
                        let name = cb
                            .get("name")
                            .and_then(|v| v.as_str())
                            .unwrap_or("bash")
                            .to_string();
                        self.tool_builders.insert(
                            idx,
                            ToolCallBuilder {
                                id,
                                name,
                                arguments: String::new(),
                            },
                        );
                    }
                }
            }
            "content_block_delta" => {
                let idx = doc.get("index").and_then(|v| v.as_u64()).unwrap_or(0) as usize;
                if let Some(delta) = doc.get("delta") {
                    let dtype = delta.get("type").and_then(|v| v.as_str()).unwrap_or("");
                    match dtype {
                        "text_delta" => {
                            if let Some(t) = delta.get("text").and_then(|v| v.as_str()) {
                                if !t.is_empty() {
                                    self.text.push_str(t);
                                    sink.on_text_delta(t);
                                }
                            }
                        }
                        "thinking_delta" => {
                            if let Some(t) = delta.get("thinking").and_then(|v| v.as_str()) {
                                if !t.is_empty() {
                                    self.reasoning.push_str(t);
                                    sink.on_reasoning_delta(t);
                                }
                            }
                        }
                        "input_json_delta" => {
                            if let Some(part) = delta.get("partial_json").and_then(|v| v.as_str()) {
                                self.tool_builders
                                    .entry(idx)
                                    .or_default()
                                    .arguments
                                    .push_str(part);
                            }
                        }
                        _ => {}
                    }
                }
            }
            "message_delta" => {
                if let Some(u) = doc.get("usage").and_then(|v| v.as_object()) {
                    if let Some(out) = u.get("output_tokens").and_then(|v| v.as_u64()) {
                        self.usage.output_tokens = out;
                    }
                }
                self.usage.total_tokens = self.usage.input_tokens + self.usage.output_tokens;
            }
            _ => {}
        }
    }

    fn into_response(self, cancelled: bool) -> LlmTurnResponse {
        let tool_calls = self
            .tool_builders
            .into_values()
            .filter(|b| !b.name.is_empty() || !b.arguments.is_empty())
            .enumerate()
            .map(|(i, b)| ToolCallOutput {
                id: if b.id.is_empty() {
                    format!("call_{i}")
                } else {
                    b.id
                },
                name: if b.name.is_empty() {
                    "bash".to_string()
                } else {
                    b.name
                },
                arguments: if b.arguments.trim().is_empty() {
                    "{}".to_string()
                } else {
                    b.arguments
                },
            })
            .collect();
        LlmTurnResponse {
            text: self.text,
            reasoning: self.reasoning,
            tool_calls,
            usage: self.usage,
            cancelled,
        }
    }
}

fn parse_non_streaming_response(
    provider: ProviderKind,
    doc: &Value,
    sink: &dyn LlmStreamSink,
) -> Result<LlmTurnResponse, String> {
    let mut text = String::new();
    let mut reasoning = String::new();
    let mut tool_calls = Vec::new();
    let mut usage = TokenUsage::default();

    match provider {
        ProviderKind::OpenAiChat | ProviderKind::Copilot => {
            if let Some(msg) = doc
                .get("choices")
                .and_then(|c| c.as_array())
                .and_then(|a| a.first())
                .and_then(|c| c.get("message"))
            {
                if let Some(t) = msg.get("content").and_then(|v| v.as_str()) {
                    text = t.to_string();
                    if !text.is_empty() {
                        sink.on_text_delta(&text);
                    }
                }
                if let Some(r) = msg
                    .get("reasoning_content")
                    .or_else(|| msg.get("reasoning"))
                    .and_then(|v| v.as_str())
                {
                    reasoning = r.to_string();
                    if !reasoning.is_empty() {
                        sink.on_reasoning_delta(&reasoning);
                    }
                }
                if let Some(tcs) = msg.get("tool_calls").and_then(|v| v.as_array()) {
                    for (i, tc) in tcs.iter().enumerate() {
                        let id = tc
                            .get("id")
                            .and_then(|v| v.as_str())
                            .map(|s| s.to_string())
                            .unwrap_or_else(|| format!("call_{i}"));
                        let func = tc.get("function").unwrap_or(&Value::Null);
                        let name = func
                            .get("name")
                            .and_then(|v| v.as_str())
                            .unwrap_or("bash")
                            .to_string();
                        let args = func
                            .get("arguments")
                            .and_then(|v| v.as_str())
                            .unwrap_or("{}")
                            .to_string();
                        tool_calls.push(ToolCallOutput {
                            id,
                            name,
                            arguments: args,
                        });
                    }
                }
            }
            if let Some(u) = doc.get("usage").and_then(|v| v.as_object()) {
                usage.input_tokens = u.get("prompt_tokens").and_then(|v| v.as_u64()).unwrap_or(0);
                usage.output_tokens =
                    u.get("completion_tokens").and_then(|v| v.as_u64()).unwrap_or(0);
                usage.total_tokens = u
                    .get("total_tokens")
                    .and_then(|v| v.as_u64())
                    .unwrap_or(usage.input_tokens + usage.output_tokens);
            }
        }
        ProviderKind::OpenAiResponses => {
            if let Some(out_arr) = doc.get("output").and_then(|v| v.as_array()) {
                for item in out_arr {
                    match item.get("type").and_then(|v| v.as_str()).unwrap_or("") {
                        "message" => {
                            if let Some(content) = item.get("content").and_then(|v| v.as_array()) {
                                for p in content {
                                    if let Some(t) = p.get("text").and_then(|v| v.as_str()) {
                                        text.push_str(t);
                                    }
                                }
                            }
                        }
                        "function_call" => {
                            let id = item
                                .get("call_id")
                                .and_then(|v| v.as_str())
                                .unwrap_or("call_0")
                                .to_string();
                            let name = item
                                .get("name")
                                .and_then(|v| v.as_str())
                                .unwrap_or("bash")
                                .to_string();
                            let args = item
                                .get("arguments")
                                .and_then(|v| v.as_str())
                                .unwrap_or("{}")
                                .to_string();
                            tool_calls.push(ToolCallOutput {
                                id,
                                name,
                                arguments: args,
                            });
                        }
                        _ => {}
                    }
                }
            }
            if !text.is_empty() {
                sink.on_text_delta(&text);
            }
        }
        ProviderKind::Anthropic => {
            if let Some(content) = doc.get("content").and_then(|v| v.as_array()) {
                for blk in content {
                    match blk.get("type").and_then(|v| v.as_str()).unwrap_or("") {
                        "text" => {
                            if let Some(t) = blk.get("text").and_then(|v| v.as_str()) {
                                text.push_str(t);
                            }
                        }
                        "thinking" => {
                            if let Some(t) = blk.get("thinking").and_then(|v| v.as_str()) {
                                reasoning.push_str(t);
                            }
                        }
                        "tool_use" => {
                            let id = blk
                                .get("id")
                                .and_then(|v| v.as_str())
                                .unwrap_or("toolu_0")
                                .to_string();
                            let name = blk
                                .get("name")
                                .and_then(|v| v.as_str())
                                .unwrap_or("bash")
                                .to_string();
                            let args = serde_json::to_string(
                                blk.get("input").unwrap_or(&json!({})),
                            )
                            .unwrap_or_else(|_| "{}".to_string());
                            tool_calls.push(ToolCallOutput {
                                id,
                                name,
                                arguments: args,
                            });
                        }
                        _ => {}
                    }
                }
            }
            if !reasoning.is_empty() {
                sink.on_reasoning_delta(&reasoning);
            }
            if !text.is_empty() {
                sink.on_text_delta(&text);
            }
        }
    }

    Ok(LlmTurnResponse {
        text,
        reasoning,
        tool_calls,
        usage,
        cancelled: false,
    })
}
