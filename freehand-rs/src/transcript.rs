use crate::config::ProviderKind;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use std::collections::{HashMap, HashSet};
use std::fs;
use std::path::{Path, PathBuf};
use uuid::Uuid;

pub const CAPTURE_MARKER_PREFIX: &str = "[Attached latest screen capture from ";
pub const DEFAULT_MAX_PREVIOUS_CAPTURES: usize = 1;

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct TokenUsage {
    pub input_tokens: u64,
    pub output_tokens: u64,
    pub cached_tokens: u64,
    pub cache_creation_tokens: u64,
    pub reasoning_tokens: u64,
    pub total_tokens: u64,
    pub turns: u64,
    pub tool_calls: u64,
}

impl TokenUsage {
    pub fn add_turn(&mut self, turn: &TokenUsage) {
        self.input_tokens = self.input_tokens.saturating_add(turn.input_tokens);
        self.output_tokens = self.output_tokens.saturating_add(turn.output_tokens);
        self.cached_tokens = self.cached_tokens.saturating_add(turn.cached_tokens);
        self.cache_creation_tokens = self
            .cache_creation_tokens
            .saturating_add(turn.cache_creation_tokens);
        self.reasoning_tokens = self.reasoning_tokens.saturating_add(turn.reasoning_tokens);
        self.total_tokens = self.total_tokens.saturating_add(
            if turn.total_tokens > 0 {
                turn.total_tokens
            } else {
                turn.input_tokens.saturating_add(turn.output_tokens)
            },
        );
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TranscriptDoc {
    #[serde(default = "default_version")]
    pub version: u32,
    #[serde(default)]
    pub session_id: String,
    #[serde(default)]
    pub usage: TokenUsage,
    #[serde(default)]
    pub items: Vec<Value>,
}

fn default_version() -> u32 {
    1
}

impl TranscriptDoc {
    pub fn new(session_id: &str) -> Self {
        Self {
            version: 1,
            session_id: session_id.to_string(),
            usage: TokenUsage::default(),
            items: Vec::new(),
        }
    }
}

pub fn sha256_hex(bytes: &[u8]) -> String {
    let mut hasher = Sha256::new();
    hasher.update(bytes);
    hex::encode(hasher.finalize())
}

pub struct TranscriptStore {
    path: PathBuf,
    pub doc: TranscriptDoc,
    last_sha256: String,
}

impl TranscriptStore {
    pub fn open_or_create(session_dir: &Path, session_id: &str) -> Result<Self, String> {
        fs::create_dir_all(session_dir)
            .map_err(|e| format!("failed to create session dir {}: {e}", session_dir.display()))?;
        let path = session_dir.join("transcript.json");
        if path.is_file() {
            let bytes = fs::read(&path)
                .map_err(|e| format!("failed to read {}: {e}", path.display()))?;
            let hash = sha256_hex(&bytes);
            let doc: TranscriptDoc = serde_json::from_slice(&bytes)
                .map_err(|e| format!("invalid {}: {e}", path.display()))?;
            Ok(Self {
                path,
                doc,
                last_sha256: hash,
            })
        } else {
            let mut store = Self {
                path,
                doc: TranscriptDoc::new(session_id),
                last_sha256: String::new(),
            };
            store.save()?;
            Ok(store)
        }
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    pub fn last_sha256(&self) -> &str {
        &self.last_sha256
    }

    pub fn save(&mut self) -> Result<(), String> {
        if let Some(parent) = self.path.parent() {
            fs::create_dir_all(parent)
                .map_err(|e| format!("failed to create parent {}: {e}", parent.display()))?;
        }
        let mut bytes = serde_json::to_vec_pretty(&self.doc)
            .map_err(|e| format!("failed to serialize transcript: {e}"))?;
        bytes.push(b'\n');

        let tmp_name = format!(".transcript.{}.tmp", Uuid::new_v4().simple());
        let tmp_path = self.path.with_file_name(tmp_name);
        fs::write(&tmp_path, &bytes)
            .map_err(|e| format!("failed to write {}: {e}", tmp_path.display()))?;
        fs::rename(&tmp_path, &self.path)
            .map_err(|e| format!("failed to replace {}: {e}", self.path.display()))?;
        self.last_sha256 = sha256_hex(&bytes);
        Ok(())
    }

    pub fn reload_if_externally_modified(&mut self) -> Result<bool, String> {
        if !self.path.is_file() {
            return Ok(false);
        }
        let bytes = fs::read(&self.path)
            .map_err(|e| format!("failed to read {}: {e}", self.path.display()))?;
        let hash = sha256_hex(&bytes);
        if hash == self.last_sha256 {
            return Ok(false);
        }
        let doc: TranscriptDoc = serde_json::from_slice(&bytes)
            .map_err(|e| format!("failed to parse externally edited transcript.json: {e}"))?;
        self.doc = doc;
        self.last_sha256 = hash;
        Ok(true)
    }

    pub fn append_item(&mut self, item: Value) {
        self.doc.items.push(item);
    }

    pub fn append_capture_after_tool_result(
        &mut self,
        tool_name: &str,
        image_path: &Path,
        mime_type: &str,
        provider: ProviderKind,
        max_previous_captures: usize,
    ) -> bool {
        let img_str = image_path.display().to_string();
        if items_contain_image(&self.doc.items, &img_str) {
            return false;
        }
        self.doc.items = prune_old_captures(
            std::mem::take(&mut self.doc.items),
            max_previous_captures,
        );

        let marker = format!("[Attached latest screen capture from {tool_name}]");
        let caption = json!({ "type": "text", "text": marker });
        let img_part = build_transcript_image_part(provider, &img_str, mime_type);

        // Always append a user message AFTER the latest tool result (or append to a trailing
        // non-tool user message if one already exists right after the tool result).
        if let Some(last) = self.doc.items.last_mut() {
            let is_plain_user = last.get("role").and_then(|r| r.as_str()) == Some("user")
                && last.get("tool_call_id").is_none();
            if is_plain_user {
                if let Some(obj) = last.as_object_mut() {
                    let next_content = match obj.get("content") {
                        Some(Value::Array(arr)) => {
                            let mut v = arr.clone();
                            v.push(caption);
                            v.push(img_part);
                            v
                        }
                        Some(Value::String(s)) if !s.is_empty() => {
                            vec![json!({"type": "text", "text": s}), caption, img_part]
                        }
                        _ => vec![caption, img_part],
                    };
                    obj.insert("content".to_string(), Value::Array(next_content));
                    return true;
                }
            }
        }

        self.doc.items.push(json!({
            "role": "user",
            "content": [caption, img_part],
        }));
        true
    }
}

pub fn build_transcript_image_part(provider: ProviderKind, img_path: &str, mime_type: &str) -> Value {
    match provider {
        ProviderKind::OpenAiResponses => json!({
            "type": "input_image",
            "image_url": img_path,
            "mimeType": mime_type,
        }),
        ProviderKind::Anthropic => json!({
            "type": "image",
            "source": { "type": "url", "url": img_path },
            "mimeType": mime_type,
        }),
        ProviderKind::OpenAiChat | ProviderKind::Copilot => json!({
            "type": "image_url",
            "image_url": { "url": img_path },
            "mimeType": mime_type,
        }),
    }
}

fn items_contain_image(items: &[Value], img_path: &str) -> bool {
    for item in items {
        let Some(content) = item.get("content").and_then(|c| c.as_array()) else {
            continue;
        };
        for part in content {
            if part.get("image_url").and_then(|v| v.as_str()) == Some(img_path) {
                return true;
            }
            if part
                .get("image_url")
                .and_then(|v| v.get("url"))
                .and_then(|u| u.as_str())
                == Some(img_path)
            {
                return true;
            }
            if part
                .get("source")
                .and_then(|v| v.get("url"))
                .and_then(|u| u.as_str())
                == Some(img_path)
            {
                return true;
            }
            if part.get("path").and_then(|v| v.as_str()) == Some(img_path) {
                return true;
            }
        }
    }
    false
}

fn is_capture_marker_part(part: &Value) -> bool {
    part.get("type").and_then(|t| t.as_str()) == Some("text")
        && part
            .get("text")
            .and_then(|t| t.as_str())
            .map(|s| s.starts_with(CAPTURE_MARKER_PREFIX) && s.ends_with(']'))
            .unwrap_or(false)
}

fn is_image_part(part: &Value) -> bool {
    matches!(
        part.get("type").and_then(|t| t.as_str()),
        Some("image_url" | "input_image" | "image")
    )
}

pub fn prune_old_captures(items: Vec<Value>, max_previous_captures: usize) -> Vec<Value> {
    let mut pairs: Vec<(usize, usize, usize)> = Vec::new();
    for (item_idx, item) in items.iter().enumerate() {
        if item.get("role").and_then(|r| r.as_str()) != Some("user") {
            continue;
        }
        let Some(content) = item.get("content").and_then(|c| c.as_array()) else {
            continue;
        };
        let mut part_idx = 0;
        while part_idx < content.len() {
            if is_capture_marker_part(&content[part_idx]) {
                let mut end_idx = part_idx + 1;
                if end_idx < content.len() && is_image_part(&content[end_idx]) {
                    end_idx += 1;
                }
                pairs.push((item_idx, part_idx, end_idx));
                part_idx = end_idx;
                continue;
            }
            part_idx += 1;
        }
    }

    if pairs.len() <= max_previous_captures {
        return items;
    }

    let drop_count = pairs.len() - max_previous_captures;
    let mut drop_ranges: HashMap<usize, Vec<(usize, usize)>> = HashMap::new();
    for &(item_idx, start_idx, end_idx) in &pairs[..drop_count] {
        drop_ranges
            .entry(item_idx)
            .or_default()
            .push((start_idx, end_idx));
    }

    let mut cleaned = Vec::with_capacity(items.len());
    for (item_idx, item) in items.into_iter().enumerate() {
        let Some(ranges) = drop_ranges.get(&item_idx) else {
            cleaned.push(item);
            continue;
        };
        let Some(content) = item.get("content").and_then(|c| c.as_array()) else {
            cleaned.push(item);
            continue;
        };
        let mut skip: HashSet<usize> = HashSet::new();
        for &(s, e) in ranges {
            for idx in s..e {
                skip.insert(idx);
            }
        }
        let new_content: Vec<Value> = content
            .iter()
            .enumerate()
            .filter(|(idx, _)| !skip.contains(idx))
            .map(|(_, v)| v.clone())
            .collect();
        if new_content.is_empty() {
            continue;
        }
        let mut updated = item.clone();
        if let Some(obj) = updated.as_object_mut() {
            obj.insert("content".to_string(), Value::Array(new_content));
        }
        cleaned.push(updated);
    }
    cleaned
}

pub fn write_output_log(
    session_dir: &Path,
    turn: usize,
    call_idx: usize,
    command: &str,
    output: &str,
) -> Result<PathBuf, String> {
    let outputs_dir = session_dir.join("log").join("outputs");
    fs::create_dir_all(&outputs_dir)
        .map_err(|e| format!("failed to create {}: {e}", outputs_dir.display()))?;
    let file_path = outputs_dir.join(format!("t{turn}_c{call_idx}.txt"));
    let body = format!("$ {command}\n{output}");
    fs::write(&file_path, body.as_bytes())
        .map_err(|e| format!("failed to write {}: {e}", file_path.display()))?;
    Ok(file_path)
}
