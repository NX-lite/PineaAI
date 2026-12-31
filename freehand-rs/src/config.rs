use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::env;
use std::fs;
use std::path::{Path, PathBuf};

pub const DEFAULT_MAX_TURNS: usize = 0; // 0 = unlimited turns until end_turn or cancel
pub const DEFAULT_MAX_TOKENS: u32 = 8192;
pub const DEFAULT_STREAM_IDLE_TIMEOUT_MS: u64 = 30_000;
pub const DEFAULT_RETRIES: usize = 4;
pub const MIN_HOOK_TIMEOUT_S: f64 = 1.0;
pub const MAX_HOOK_TIMEOUT_S: f64 = 120.0;
pub const DEFAULT_HOOK_TIMEOUT_S: f64 = 15.0;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub enum ProviderKind {
    OpenAiChat,
    OpenAiResponses,
    Anthropic,
    Copilot,
}

impl Default for ProviderKind {
    fn default() -> Self {
        Self::OpenAiChat
    }
}

impl ProviderKind {
    pub fn parse(raw: &str) -> Result<Self, String> {
        let norm = raw.trim().to_ascii_lowercase();
        match norm.as_str() {
            "" | "openai-chat" | "openai_chat" | "openai" => Ok(Self::OpenAiChat),
            "openai-responses" | "openai_responses" | "codex" => Ok(Self::OpenAiResponses),
            "anthropic" | "claude" => Ok(Self::Anthropic),
            "copilot" | "github_copilot" | "github-copilot" => Ok(Self::Copilot),
            other => Err(format!("unsupported provider: {other}")),
        }
    }

    pub fn as_str(&self) -> &'static str {
        match self {
            Self::OpenAiChat => "openai-chat",
            Self::OpenAiResponses => "openai-responses",
            Self::Anthropic => "anthropic",
            Self::Copilot => "copilot",
        }
    }
}

#[derive(Debug, Clone, PartialEq)]
pub struct HookSpec {
    pub command: String,
    pub timeout_s: f64,
}

impl HookSpec {
    pub fn clamped_timeout(&self) -> f64 {
        self.timeout_s.clamp(MIN_HOOK_TIMEOUT_S, MAX_HOOK_TIMEOUT_S)
    }
}

#[derive(Debug, Clone, Default, PartialEq)]
pub struct HooksConfig {
    pub pre_bash: Vec<HookSpec>,
    pub post_bash: Vec<HookSpec>,
    pub on_session_start: Vec<HookSpec>,
}

#[derive(Debug, Clone)]
pub struct FreehandConfig {
    pub provider: ProviderKind,
    pub model: String,
    pub api_base: String,
    pub api_key_env: String,
    pub api_key: String,
    pub max_turns: usize,
    pub max_tokens: u32,
    pub reasoning_effort: Option<String>,
    pub stream_idle_timeout_ms: u64,
    pub request_max_retries: usize,
    pub stream_max_retries: usize,
    pub hooks: HooksConfig,
}

impl Default for FreehandConfig {
    fn default() -> Self {
        Self {
            provider: ProviderKind::OpenAiChat,
            model: String::new(),
            api_base: String::new(),
            api_key_env: String::new(),
            api_key: String::new(),
            max_turns: DEFAULT_MAX_TURNS,
            max_tokens: DEFAULT_MAX_TOKENS,
            reasoning_effort: None,
            stream_idle_timeout_ms: DEFAULT_STREAM_IDLE_TIMEOUT_MS,
            request_max_retries: DEFAULT_RETRIES,
            stream_max_retries: DEFAULT_RETRIES,
            hooks: HooksConfig::default(),
        }
    }
}

impl FreehandConfig {
    pub fn resolve_api_key(&self) -> Option<String> {
        if !self.api_key_env.trim().is_empty() {
            if let Ok(val) = env::var(self.api_key_env.trim()) {
                let trimmed = val.trim().to_string();
                if !trimmed.is_empty() {
                    return Some(trimmed);
                }
            }
        }
        if !self.api_key.trim().is_empty() {
            return Some(self.api_key.trim().to_string());
        }
        for fallback in [
            "PINEA_FREEHAND_API_KEY",
            "OPENAI_API_KEY",
            "ANTHROPIC_API_KEY",
        ] {
            if let Ok(val) = env::var(fallback) {
                let trimmed = val.trim().to_string();
                if !trimmed.is_empty() {
                    return Some(trimmed);
                }
            }
        }
        None
    }

    pub fn effective_api_base(&self) -> String {
        let base = self.api_base.trim().trim_end_matches('/');
        if !base.is_empty() {
            return base.to_string();
        }
        match self.provider {
            ProviderKind::Anthropic => "https://api.anthropic.com".to_string(),
            ProviderKind::Copilot => "https://models.github.ai/inference".to_string(),
            ProviderKind::OpenAiChat | ProviderKind::OpenAiResponses => {
                "https://api.openai.com/v1".to_string()
            }
        }
    }
}

pub fn resolve_freehand_home() -> PathBuf {
    if let Ok(val) = env::var("FREEHAND_HOME") {
        let trimmed = val.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed);
        }
    }
    if let Ok(home) = env::var("HOME") {
        let trimmed = home.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed).join(".freehand");
        }
    }
    PathBuf::from("/tmp/.freehand")
}

pub fn resolve_config_path(fh_home: &Path) -> PathBuf {
    if let Ok(val) = env::var("FREEHAND_CONFIG") {
        let trimmed = val.trim();
        if !trimmed.is_empty() {
            return PathBuf::from(trimmed);
        }
    }
    fh_home.join("config.json")
}

fn parse_hook_list(val: Option<&serde_json::Value>) -> Result<Vec<HookSpec>, String> {
    let Some(v) = val else {
        return Ok(Vec::new());
    };
    let arr = v
        .as_array()
        .ok_or_else(|| "hooks entry must be an array".to_string())?;
    let mut out = Vec::with_capacity(arr.len());
    for item in arr {
        if let Some(cmd) = item.as_str() {
            let trimmed = cmd.trim();
            if !trimmed.is_empty() {
                out.push(HookSpec {
                    command: trimmed.to_string(),
                    timeout_s: DEFAULT_HOOK_TIMEOUT_S,
                });
            }
        } else if let Some(obj) = item.as_object() {
            let cmd = obj
                .get("command")
                .or_else(|| obj.get("cmd"))
                .and_then(|c| c.as_str())
                .unwrap_or("")
                .trim()
                .to_string();
            if cmd.is_empty() {
                continue;
            }
            let timeout_s = obj
                .get("timeout_s")
                .and_then(|t| t.as_f64())
                .unwrap_or(DEFAULT_HOOK_TIMEOUT_S)
                .clamp(MIN_HOOK_TIMEOUT_S, MAX_HOOK_TIMEOUT_S);
            out.push(HookSpec {
                command: cmd,
                timeout_s,
            });
        }
    }
    Ok(out)
}

pub fn parse_config_json(raw: &str) -> Result<FreehandConfig, String> {
    let val: serde_json::Value =
        serde_json::from_str(raw).map_err(|e| format!("invalid config JSON: {e}"))?;
    let obj = val
        .as_object()
        .ok_or_else(|| "config root must be a JSON object".to_string())?;

    let mut cfg = FreehandConfig::default();
    if let Some(p) = obj.get("provider").and_then(|v| v.as_str()) {
        cfg.provider = ProviderKind::parse(p)?;
    } else if let Ok(env_p) = env::var("PINEA_FREEHAND_PROVIDER") {
        if !env_p.trim().is_empty() {
            cfg.provider = ProviderKind::parse(&env_p)?;
        }
    }

    if let Some(m) = obj.get("model").and_then(|v| v.as_str()) {
        cfg.model = m.trim().to_string();
    }
    if let Some(b) = obj.get("api_base").and_then(|v| v.as_str()) {
        cfg.api_base = b.trim().to_string();
    }
    if let Some(k_env) = obj.get("api_key_env").and_then(|v| v.as_str()) {
        cfg.api_key_env = k_env.trim().to_string();
    }
    if let Some(k) = obj.get("api_key").and_then(|v| v.as_str()) {
        cfg.api_key = k.trim().to_string();
    }
    if let Some(mt) = obj.get("max_turns").and_then(|v| v.as_u64()) {
        cfg.max_turns = mt as usize;
    }
    if let Some(mtok) = obj.get("max_tokens").and_then(|v| v.as_u64()) {
        if mtok > 0 {
            cfg.max_tokens = mtok as u32;
        }
    }
    if let Some(re) = obj.get("reasoning_effort").and_then(|v| v.as_str()) {
        let trimmed = re.trim();
        if !trimmed.is_empty() {
            cfg.reasoning_effort = Some(trimmed.to_string());
        }
    }
    if let Some(idle) = obj.get("stream_idle_timeout_ms").and_then(|v| v.as_u64()) {
        if idle > 0 {
            cfg.stream_idle_timeout_ms = idle;
        }
    }
    if let Some(rr) = obj.get("request_max_retries").and_then(|v| v.as_u64()) {
        cfg.request_max_retries = rr as usize;
    }
    if let Some(sr) = obj.get("stream_max_retries").and_then(|v| v.as_u64()) {
        cfg.stream_max_retries = sr as usize;
    }

    if let Some(hooks_obj) = obj.get("hooks").and_then(|v| v.as_object()) {
        cfg.hooks.pre_bash = parse_hook_list(hooks_obj.get("pre_bash"))?;
        cfg.hooks.post_bash = parse_hook_list(hooks_obj.get("post_bash"))?;
        cfg.hooks.on_session_start = parse_hook_list(hooks_obj.get("on_session_start"))?;
    }

    Ok(cfg)
}

pub fn load_config(fh_home: &Path) -> Result<FreehandConfig, String> {
    let path = resolve_config_path(fh_home);
    if !path.is_file() {
        let mut cfg = FreehandConfig::default();
        if let Ok(env_p) = env::var("PINEA_FREEHAND_PROVIDER") {
            if !env_p.trim().is_empty() {
                cfg.provider = ProviderKind::parse(&env_p)?;
            }
        }
        return Ok(cfg);
    }
    let raw = fs::read_to_string(&path)
        .map_err(|e| format!("failed to read {}: {e}", path.display()))?;
    parse_config_json(&raw)
}

pub fn parse_extra_headers_from_env() -> Result<HashMap<String, String>, String> {
    let Ok(raw) = env::var("PINEA_FREEHAND_EXTRA_HEADERS") else {
        return Ok(HashMap::new());
    };
    parse_extra_headers_json(&raw)
}

pub fn parse_extra_headers_json(raw: &str) -> Result<HashMap<String, String>, String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Ok(HashMap::new());
    }
    let val: serde_json::Value = serde_json::from_str(trimmed)
        .map_err(|e| format!("invalid PINEA_FREEHAND_EXTRA_HEADERS JSON: {e}"))?;
    let obj = val
        .as_object()
        .ok_or_else(|| "PINEA_FREEHAND_EXTRA_HEADERS must be a JSON object".to_string())?;
    let mut out = HashMap::new();
    for (k, v) in obj {
        let key = k.trim();
        if key.is_empty() || key.eq_ignore_ascii_case("host") {
            continue;
        }
        let val_str = match v {
            serde_json::Value::String(s) => s.clone(),
            serde_json::Value::Number(n) => n.to_string(),
            serde_json::Value::Bool(b) => b.to_string(),
            _ => continue,
        };
        out.insert(key.to_string(), val_str);
    }
    Ok(out)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SkillInfo {
    pub name: String,
    pub description: String,
    pub path: PathBuf,
    pub content: String,
}

fn parse_frontmatter(text: &str) -> (String, String, String) {
    let normalized = text.replace("\r\n", "\n");
    if let Some(rest) = normalized.strip_prefix("---\n") {
        if let Some(end_idx) = rest.find("\n---") {
            let fm = &rest[..end_idx];
            let body = rest[end_idx + 4..].trim().to_string();
            let mut name = String::new();
            let mut desc = String::new();
            for line in fm.lines() {
                if let Some((k, v)) = line.split_once(':') {
                    let ks = k.trim().to_ascii_lowercase();
                    let vs = v.trim().trim_matches('"').trim_matches('\'').to_string();
                    if ks == "name" && !vs.is_empty() {
                        name = vs;
                    } else if ks == "description" && !vs.is_empty() {
                        desc = vs;
                    }
                }
            }
            return (name, desc, body);
        }
    }
    (String::new(), String::new(), normalized.trim().to_string())
}

pub fn discover_skills(fh_home: &Path) -> Vec<SkillInfo> {
    let skills_dir = fh_home.join("skills");
    let Ok(entries) = fs::read_dir(&skills_dir) else {
        return Vec::new();
    };
    let mut dirs: Vec<PathBuf> = entries
        .filter_map(|e| e.ok().map(|de| de.path()))
        .filter(|p| {
            fs::symlink_metadata(p)
                .map(|m| m.is_dir() && !m.file_type().is_symlink())
                .unwrap_or(false)
        })
        .collect();
    dirs.sort();

    let mut skills = Vec::new();
    for dir in dirs {
        let md_path = dir.join("SKILL.md");
        let Ok(meta) = fs::symlink_metadata(&md_path) else {
            continue;
        };
        if !meta.is_file() || meta.file_type().is_symlink() {
            continue;
        }
        let Ok(raw) = fs::read_to_string(&md_path) else {
            continue;
        };
        let (fm_name, fm_desc, body) = parse_frontmatter(&raw);
        let dir_name = dir
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("skill")
            .to_string();
        let name = if fm_name.is_empty() { dir_name } else { fm_name };
        let desc = if fm_desc.is_empty() {
            body.lines()
                .map(|l| l.trim().trim_start_matches('#').trim())
                .find(|l| !l.is_empty())
                .unwrap_or("")
                .to_string()
        } else {
            fm_desc
        };
        skills.push(SkillInfo {
            name,
            description: desc,
            path: md_path,
            content: body,
        });
    }
    skills
}

fn xml_escape_attr(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('"', "&quot;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
}

pub fn format_skills_index(skills: &[SkillInfo]) -> String {
    if skills.is_empty() {
        return String::new();
    }
    let mut out = String::from(
        "<skills_index>\nAvailable skills (call `use_skill` with `{\"name\": \"<skill_name>\"}` to load full instructions before using a skill, or `list_skills` to list them):\n",
    );
    for s in skills {
        let desc_line = s
            .description
            .replace(['\r', '\n'], " ")
            .split_whitespace()
            .collect::<Vec<_>>()
            .join(" ");
        if desc_line.is_empty() {
            out.push_str(&format!("- {}\n", s.name));
        } else {
            out.push_str(&format!("- {}: {}\n", s.name, desc_line));
        }
    }
    out.push_str("</skills_index>");
    out
}

pub fn format_skills_xml(skills: &[SkillInfo]) -> String {
    if skills.is_empty() {
        return String::new();
    }
    let mut out = String::from("<skills>\n");
    for s in skills {
        out.push_str(&format!(
            "<skill name=\"{}\" description=\"{}\" path=\"{}\">\n",
            xml_escape_attr(&s.name),
            xml_escape_attr(&s.description),
            xml_escape_attr(&s.path.display().to_string()),
        ));
        if !s.content.is_empty() {
            out.push_str(&s.content);
            out.push('\n');
        }
        out.push_str("</skill>\n");
    }
    out.push_str("</skills>");
    out
}
