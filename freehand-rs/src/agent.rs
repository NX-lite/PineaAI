use crate::bash::{run_bash_command, tokio_util_cancel::CancellationToken};
use crate::config::{
    discover_skills, format_skills_index, load_config, FreehandConfig, SkillInfo,
};
use crate::hooks::HookRunner;
use crate::llm::{
    bash_tool_def, normalize_tool_schema, LlmClient, LlmStreamSink, LlmToolDef,
};
use crate::mcp::{DiscoveredMcpTool, McpCallOutput, McpServerConfig, SessionMcpProxy};
use crate::transcript::{TokenUsage, TranscriptStore, DEFAULT_MAX_PREVIOUS_CAPTURES};
use serde_json::{json, Value};
use std::collections::{HashMap, HashSet};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use tokio::sync::Mutex;

pub trait AgentUpdateSink: LlmStreamSink + Send + Sync {
    fn on_tool_call_start(&self, call_id: &str, tool_name: &str, kind: &str, raw_input: &Value);
    fn on_tool_call_end(&self, call_id: &str, exit_code: i32, output: &str, failed: bool);
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ToolDispatch {
    Bash,
    SkillList,
    SkillUse,
    NativeMcp {
        server: String,
        remote_tool: String,
    },
}

#[derive(Debug, Clone)]
pub struct ToolRegistry {
    pub llm_tools: Vec<LlmToolDef>,
    pub dispatch: HashMap<String, ToolDispatch>,
    pub skills: Vec<SkillInfo>,
}

fn is_valid_tool_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 64
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_')
}

fn sanitize_tool_segment(raw: &str) -> String {
    let out: String = raw
        .chars()
        .map(|c| {
            if c.is_ascii_alphanumeric() || c == '-' || c == '_' {
                c
            } else {
                '_'
            }
        })
        .collect();
    if out.is_empty() {
        "tool".to_string()
    } else {
        out
    }
}

fn fit_tool_name_with_suffix(base: &str, suffix: &str) -> String {
    const MAX_LEN: usize = 64;
    if base.len() + suffix.len() <= MAX_LEN {
        format!("{base}{suffix}")
    } else {
        let keep = MAX_LEN.saturating_sub(suffix.len());
        let prefix: String = base.chars().take(keep).collect();
        format!("{prefix}{suffix}")
    }
}

fn allocate_unique_name(base: &str, used: &mut HashSet<String>) -> String {
    let first = fit_tool_name_with_suffix(base, "");
    if used.insert(first.clone()) {
        return first;
    }
    let mut n = 2usize;
    loop {
        let candidate = fit_tool_name_with_suffix(base, &format!("_{n}"));
        if used.insert(candidate.clone()) {
            return candidate;
        }
        n += 1;
    }
}

impl ToolRegistry {
    pub fn build(mcp_tools: Vec<DiscoveredMcpTool>, skills: Vec<SkillInfo>) -> Self {
        let mut llm_tools = Vec::new();
        let mut dispatch = HashMap::new();
        let mut used_names = HashSet::new();

        // Builtin tools: bash, list_skills, use_skill
        let bash_def = bash_tool_def();
        used_names.insert(bash_def.name.clone());
        dispatch.insert(bash_def.name.clone(), ToolDispatch::Bash);
        llm_tools.push(bash_def);

        let list_skills_def = LlmToolDef {
            name: "list_skills".to_string(),
            description: "List all installed FreeHand skills with their names and short descriptions.".to_string(),
            parameters: json!({
                "type": "object",
                "properties": {}
            }),
        };
        used_names.insert(list_skills_def.name.clone());
        dispatch.insert(list_skills_def.name.clone(), ToolDispatch::SkillList);
        llm_tools.push(list_skills_def);

        let use_skill_def = LlmToolDef {
            name: "use_skill".to_string(),
            description: "Load the full SKILL.md instructions for an installed skill by name.".to_string(),
            parameters: json!({
                "type": "object",
                "properties": {
                    "name": {
                        "type": "string",
                        "description": "Skill name to load"
                    }
                },
                "required": ["name"]
            }),
        };
        used_names.insert(use_skill_def.name.clone());
        dispatch.insert(use_skill_def.name.clone(), ToolDispatch::SkillUse);
        llm_tools.push(use_skill_def);

        for mcp_tool in mcp_tools {
            let registered_name = if mcp_tool.server == "pinea_device"
                && is_valid_tool_name(&mcp_tool.def.name)
                && !used_names.contains(&mcp_tool.def.name)
            {
                used_names.insert(mcp_tool.def.name.clone());
                mcp_tool.def.name.clone()
            } else {
                let s_srv = sanitize_tool_segment(&mcp_tool.server);
                let s_tool = sanitize_tool_segment(&mcp_tool.def.name);
                let base = format!("mcp__{s_srv}__{s_tool}");
                allocate_unique_name(&base, &mut used_names)
            };

            let desc = if mcp_tool.def.description.trim().is_empty() {
                format!("MCP tool {} on server {}", mcp_tool.def.name, mcp_tool.server)
            } else {
                mcp_tool.def.description.clone()
            };

            llm_tools.push(LlmToolDef {
                name: registered_name.clone(),
                description: desc,
                parameters: normalize_tool_schema(mcp_tool.def.input_schema),
            });
            dispatch.insert(
                registered_name,
                ToolDispatch::NativeMcp {
                    server: mcp_tool.server,
                    remote_tool: mcp_tool.def.name,
                },
            );
        }

        Self {
            llm_tools,
            dispatch,
            skills,
        }
    }

    pub fn valid_tool_names(&self) -> Vec<&str> {
        self.llm_tools.iter().map(|t| t.name.as_str()).collect()
    }
}

pub struct TurnOutcome {
    pub stop_reason: String,
    pub text: String,
    pub usage: TokenUsage,
}

pub struct AgentSession {
    pub session_id: String,
    pub cwd: PathBuf,
    pub fh_home: PathBuf,
    pub session_dir: PathBuf,
    pub cfg: FreehandConfig,
    pub system_prompt: String,
    pub tool_registry: ToolRegistry,
    pub transcript: Mutex<TranscriptStore>,
    pub mcp_proxy: Arc<SessionMcpProxy>,
    pub hooks: HookRunner,
    pub llm: LlmClient,
}

impl AgentSession {
    pub async fn create(
        session_id: String,
        cwd: PathBuf,
        fh_home: PathBuf,
        mcp_servers: Vec<McpServerConfig>,
    ) -> Result<Self, String> {
        let cfg = load_config(&fh_home)?;
        let session_dir = fh_home.join("sessions").join(&session_id);
        let transcript = TranscriptStore::open_or_create(&session_dir, &session_id)?;
        let mcp_proxy =
            SessionMcpProxy::start(&session_id, &cwd, &session_dir, mcp_servers).await?;
        let hooks = HookRunner::from_env_and_hooks(cfg.hooks.clone());
        hooks.run_on_session_start(&session_id, &cwd).await?;
        let mcp_tools = mcp_proxy.discover_all_tools().await;
        let skills = discover_skills(&fh_home);
        let tool_registry = ToolRegistry::build(mcp_tools, skills);
        let system_prompt = build_system_prompt_with_tools(&cwd, &tool_registry);
        let llm = LlmClient::new()?;

        Ok(Self {
            session_id,
            cwd,
            fh_home,
            session_dir,
            cfg,
            system_prompt,
            tool_registry,
            transcript: Mutex::new(transcript),
            mcp_proxy,
            hooks,
            llm,
        })
    }

    pub async fn reload_config_and_mcp(
        &mut self,
        cwd: PathBuf,
        mcp_servers: Vec<McpServerConfig>,
    ) -> Result<(), String> {
        self.cwd = cwd;
        self.cfg = load_config(&self.fh_home)?;
        self.hooks = HookRunner::from_env_and_hooks(self.cfg.hooks.clone());
        self.mcp_proxy
            .update_servers(&self.cwd, &self.session_dir, mcp_servers)
            .await?;
        let mcp_tools = self.mcp_proxy.discover_all_tools().await;
        let skills = discover_skills(&self.fh_home);
        self.tool_registry = ToolRegistry::build(mcp_tools, skills);
        self.system_prompt = build_system_prompt_with_tools(&self.cwd, &self.tool_registry);
        Ok(())
    }

    pub async fn run_prompt(
        &self,
        user_content: Value,
        sink: &dyn AgentUpdateSink,
        cancel: CancellationToken,
    ) -> Result<TurnOutcome, String> {
        {
            let mut tr = self.transcript.lock().await;
            let _ = tr.reload_if_externally_modified();
            tr.append_item(json!({
                "role": "user",
                "content": user_content,
            }));
            tr.save()?;
        }

        let mut turn_usage = TokenUsage::default();
        let mut final_text = String::new();
        let max_turns = self.cfg.max_turns; // 0 = unlimited turns until end_turn or cancel
        let mut stop_reason = "end_turn".to_string();

        let mut child_env = HashMap::new();
        child_env.insert(
            "FREEHAND_MCP_SOCK".to_string(),
            self.mcp_proxy.socket_path().display().to_string(),
        );
        child_env.insert("FREEHAND_SESSION_ID".to_string(), self.session_id.clone());
        child_env.insert(
            "FREEHAND_HOME".to_string(),
            self.fh_home.display().to_string(),
        );
        if let Ok(cfg_env) = std::env::var("FREEHAND_CONFIG") {
            if !cfg_env.trim().is_empty() {
                child_env.insert("FREEHAND_CONFIG".to_string(), cfg_env);
            }
        }
        if let Ok(exe) = std::env::current_exe() {
            let bin_dir = self
                .mcp_proxy
                .socket_path()
                .parent()
                .unwrap_or_else(|| Path::new("/tmp"))
                .join("bin");
            let mut extra_paths = Vec::new();
            if std::fs::create_dir_all(&bin_dir).is_ok() {
                let link_path = bin_dir.join("freehand");
                #[cfg(unix)]
                {
                    let _ = std::fs::remove_file(&link_path);
                    if std::os::unix::fs::symlink(&exe, &link_path).is_ok() {
                        extra_paths.push(bin_dir.display().to_string());
                    }
                }
            }
            if let Some(dir) = exe.parent() {
                extra_paths.push(dir.display().to_string());
            }
            if !extra_paths.is_empty() {
                let cur_path = std::env::var("PATH").unwrap_or_default();
                let prefix = extra_paths.join(":");
                let new_path = if cur_path.is_empty() {
                    prefix
                } else {
                    format!("{prefix}:{cur_path}")
                };
                child_env.insert("PATH".to_string(), new_path);
            }
        }

        let mut turn: usize = 0;
        loop {
            turn += 1;
            if cancel.is_cancelled() {
                stop_reason = "cancelled".to_string();
                break;
            }

            let items_snapshot = {
                let mut tr = self.transcript.lock().await;
                let _ = tr.reload_if_externally_modified()?;
                tr.doc.items.clone()
            };

            let resp = self
                .llm
                .complete_turn(
                    &self.cfg,
                    &self.session_id,
                    &self.system_prompt,
                    &items_snapshot,
                    &self.tool_registry.llm_tools,
                    sink,
                    cancel.clone(),
                )
                .await?;

            turn_usage.add_turn(&resp.usage);
            turn_usage.turns += 1;

            if resp.cancelled {
                stop_reason = "cancelled".to_string();
                if !resp.text.is_empty() {
                    final_text = resp.text;
                }
                break;
            }

            if !resp.text.is_empty() {
                final_text = resp.text.clone();
            }

            let wire_tool_calls: Vec<Value> = resp
                .tool_calls
                .iter()
                .map(|tc| {
                    json!({
                        "id": tc.id,
                        "type": "function",
                        "function": {
                            "name": tc.name,
                            "arguments": tc.arguments,
                        }
                    })
                })
                .collect();

            {
                let mut tr = self.transcript.lock().await;
                let mut msg = json!({
                    "role": "assistant",
                    "content": resp.text,
                });
                if !wire_tool_calls.is_empty() {
                    msg["tool_calls"] = Value::Array(wire_tool_calls);
                }
                if !resp.reasoning.is_empty() {
                    msg["reasoning"] = Value::String(resp.reasoning);
                }
                tr.append_item(msg);
                tr.doc.usage.add_turn(&resp.usage);
                tr.doc.usage.turns += 1;
                tr.save()?;
            }

            if resp.tool_calls.is_empty() {
                stop_reason = "end_turn".to_string();
                break;
            }

            for (call_idx, tc) in resp.tool_calls.iter().enumerate() {
                if cancel.is_cancelled() {
                    stop_reason = "cancelled".to_string();
                    break;
                }

                let mut parsed_args: Value =
                    serde_json::from_str(&tc.arguments).unwrap_or_else(|_| json!({}));
                if parsed_args.is_null() {
                    parsed_args = json!({});
                }

                let dispatch = self.tool_registry.dispatch.get(&tc.name).cloned();
                turn_usage.tool_calls += 1;

                let (exit_code, mut tool_output, failed) = match dispatch {
                    Some(ToolDispatch::NativeMcp {
                        server,
                        remote_tool,
                    }) => {
                        let compact_json = serde_json::to_string(&parsed_args)
                            .unwrap_or_else(|_| "{}".to_string());
                        let canonical = format!(
                            "freehand mcp call {} {} '{}'",
                            server, remote_tool, compact_json
                        );
                        sink.on_tool_call_start(&tc.id, &tc.name, "mcp", &parsed_args);

                        match self
                            .hooks
                            .run_pre_tool(
                                &self.session_id,
                                &self.cwd,
                                "mcp",
                                &server,
                                &remote_tool,
                                &parsed_args,
                                &canonical,
                            )
                            .await
                        {
                            Err(denied_msg) => (1, denied_msg, true),
                            Ok(()) => {
                                let (code, mut out, is_err) = match self
                                    .mcp_proxy
                                    .call_tool_direct(&server, &remote_tool, parsed_args.clone())
                                    .await
                                {
                                    Ok(mcp_out) => {
                                        let code = if mcp_out.is_error { 1 } else { 0 };
                                        let text_out = format_mcp_call_output(&mcp_out);
                                        (code, text_out, mcp_out.is_error)
                                    }
                                    Err(err) => (1, err, true),
                                };
                                let preview: String = out.chars().take(400).collect();
                                let post_notes = self
                                    .hooks
                                    .run_post_tool(
                                        &self.session_id,
                                        &self.cwd,
                                        "mcp",
                                        &server,
                                        &remote_tool,
                                        &parsed_args,
                                        &canonical,
                                        code,
                                        &preview,
                                    )
                                    .await;
                                if !post_notes.is_empty() {
                                    if !out.is_empty() && !out.ends_with('\n') {
                                        out.push('\n');
                                    }
                                    out.push_str(&format!(
                                        "[post_tool hook: {}]",
                                        post_notes.join("; ")
                                    ));
                                }
                                (code, out, is_err)
                            }
                        }
                    }
                    Some(ToolDispatch::SkillList) => {
                        let canonical = "list_skills";
                        sink.on_tool_call_start(&tc.id, &tc.name, "skill", &parsed_args);
                        match self
                            .hooks
                            .run_pre_tool(
                                &self.session_id,
                                &self.cwd,
                                "skill",
                                "",
                                "list_skills",
                                &parsed_args,
                                canonical,
                            )
                            .await
                        {
                            Err(denied_msg) => (1, denied_msg, true),
                            Ok(()) => {
                                let mut out = format_skills_list_output(&self.tool_registry.skills);
                                let preview: String = out.chars().take(400).collect();
                                let post_notes = self
                                    .hooks
                                    .run_post_tool(
                                        &self.session_id,
                                        &self.cwd,
                                        "skill",
                                        "",
                                        "list_skills",
                                        &parsed_args,
                                        canonical,
                                        0,
                                        &preview,
                                    )
                                    .await;
                                if !post_notes.is_empty() {
                                    if !out.is_empty() && !out.ends_with('\n') {
                                        out.push('\n');
                                    }
                                    out.push_str(&format!(
                                        "[post_tool hook: {}]",
                                        post_notes.join("; ")
                                    ));
                                }
                                (0, out, false)
                            }
                        }
                    }
                    Some(ToolDispatch::SkillUse) => {
                        let skill_name = parsed_args
                            .get("name")
                            .and_then(|v| v.as_str())
                            .unwrap_or("")
                            .trim()
                            .to_string();
                        let canonical = if skill_name.is_empty() {
                            "use_skill".to_string()
                        } else {
                            format!("use_skill {skill_name}")
                        };
                        sink.on_tool_call_start(&tc.id, &tc.name, "skill", &parsed_args);
                        match self
                            .hooks
                            .run_pre_tool(
                                &self.session_id,
                                &self.cwd,
                                "skill",
                                "",
                                "use_skill",
                                &parsed_args,
                                &canonical,
                            )
                            .await
                        {
                            Err(denied_msg) => (1, denied_msg, true),
                            Ok(()) => {
                                let (code, mut out, is_err) =
                                    resolve_skill_body(&self.tool_registry.skills, &skill_name);
                                let preview: String = out.chars().take(400).collect();
                                let post_notes = self
                                    .hooks
                                    .run_post_tool(
                                        &self.session_id,
                                        &self.cwd,
                                        "skill",
                                        "",
                                        "use_skill",
                                        &parsed_args,
                                        &canonical,
                                        code,
                                        &preview,
                                    )
                                    .await;
                                if !post_notes.is_empty() {
                                    if !out.is_empty() && !out.ends_with('\n') {
                                        out.push('\n');
                                    }
                                    out.push_str(&format!(
                                        "[post_tool hook: {}]",
                                        post_notes.join("; ")
                                    ));
                                }
                                (code, out, is_err)
                            }
                        }
                    }
                    Some(ToolDispatch::Bash) => {
                        let command = parsed_args
                            .get("command")
                            .and_then(|v| v.as_str())
                            .unwrap_or("")
                            .to_string();
                        let timeout_ms =
                            parsed_args.get("timeout_ms").and_then(|v| v.as_u64());

                        sink.on_tool_call_start(
                            &tc.id,
                            "bash",
                            "execute",
                            &json!({ "command": command }),
                        );

                        if command.trim().is_empty() {
                            (1, "Error: bash command cannot be empty".to_string(), true)
                        } else {
                            match self
                                .hooks
                                .run_pre_bash(&self.session_id, &self.cwd, &command)
                                .await
                            {
                                Err(denied_msg) => (1, denied_msg, true),
                                Ok(()) => {
                                    let res = run_bash_command(
                                        &command,
                                        &self.cwd,
                                        &self.session_dir,
                                        turn,
                                        call_idx + 1,
                                        &child_env,
                                        timeout_ms,
                                        cancel.clone(),
                                    )
                                    .await?;

                                    let preview: String = res.output.chars().take(400).collect();
                                    let post_notes = self
                                        .hooks
                                        .run_post_bash(
                                            &self.session_id,
                                            &self.cwd,
                                            &command,
                                            res.exit_code,
                                            &preview,
                                        )
                                        .await;

                                    let mut out = res.output;
                                    if !post_notes.is_empty() {
                                        if !out.is_empty() && !out.ends_with('\n') {
                                            out.push('\n');
                                        }
                                        out.push_str(&format!(
                                            "[post_bash hook: {}]",
                                            post_notes.join("; ")
                                        ));
                                    }
                                    if res.exit_code != 0 {
                                        if !out.is_empty() && !out.ends_with('\n') {
                                            out.push('\n');
                                        }
                                        out.push_str(&format!("[exit code: {}]", res.exit_code));
                                    }
                                    (
                                        res.exit_code,
                                        out,
                                        res.exit_code != 0 || res.cancelled,
                                    )
                                }
                            }
                        }
                    }
                    None => {
                        sink.on_tool_call_start(&tc.id, &tc.name, "other", &parsed_args);
                        let valid = self.tool_registry.valid_tool_names().join(", ");
                        (
                            1,
                            format!(
                                "Error: unknown tool '{}'. Valid registered tools: {valid}",
                                tc.name
                            ),
                            true,
                        )
                    }
                };

                if tool_output.is_empty() {
                    tool_output = "(no output)".to_string();
                }

                // Collect any MCP image blocks saved during this tool call and attach
                // chronologically AFTER tool_result.
                let captures = self.mcp_proxy.take_pending_captures().await;
                {
                    let mut tr = self.transcript.lock().await;
                    let _ = tr.reload_if_externally_modified();
                    tr.append_item(json!({
                        "role": "tool",
                        "tool_call_id": tc.id,
                        "content": tool_output,
                    }));
                    for cap in captures {
                        tr.append_capture_after_tool_result(
                            &cap.tool_name,
                            &cap.path,
                            &cap.mime_type,
                            self.cfg.provider,
                            DEFAULT_MAX_PREVIOUS_CAPTURES,
                        );
                    }
                    tr.doc.usage.tool_calls += 1;
                    tr.save()?;
                }

                sink.on_tool_call_end(&tc.id, exit_code, &tool_output, failed);

                if cancel.is_cancelled() {
                    stop_reason = "cancelled".to_string();
                    break;
                }
            }

            if stop_reason == "cancelled" {
                break;
            }
            if max_turns > 0 && turn >= max_turns {
                stop_reason = "max_turns".to_string();
                break;
            }
        }

        Ok(TurnOutcome {
            stop_reason,
            text: final_text,
            usage: turn_usage,
        })
    }
}

fn format_mcp_call_output(out: &McpCallOutput) -> String {
    let mut lines = Vec::new();
    for blk in &out.content {
        if blk.kind == "image" {
            let mime = blk.mime_type.as_deref().unwrap_or("image/png");
            if let Some(ref saved) = blk.saved_path {
                lines.push(format!("[image ({mime}) saved to {saved}]"));
            } else {
                lines.push(format!("[image ({mime})]"));
            }
        } else if let Some(ref txt) = blk.text {
            lines.push(txt.clone());
        }
    }
    lines.join("\n")
}

fn format_skills_list_output(skills: &[SkillInfo]) -> String {
    if skills.is_empty() {
        return "No skills installed.".to_string();
    }
    skills
        .iter()
        .map(|s| {
            if s.description.trim().is_empty() {
                format!("- {}", s.name)
            } else {
                format!("- {}: {}", s.name, s.description.trim())
            }
        })
        .collect::<Vec<_>>()
        .join("\n")
}

fn resolve_skill_body(skills: &[SkillInfo], requested: &str) -> (i32, String, bool) {
    let trimmed = requested.trim();
    let valid_names: String = if skills.is_empty() {
        "none".to_string()
    } else {
        skills
            .iter()
            .map(|s| s.name.as_str())
            .collect::<Vec<_>>()
            .join(", ")
    };

    if trimmed.is_empty() {
        return (
            1,
            format!("Error: skill 'name' is required. Valid skills: {valid_names}"),
            true,
        );
    }

    let found = skills
        .iter()
        .find(|s| s.name == trimmed)
        .or_else(|| skills.iter().find(|s| s.name.eq_ignore_ascii_case(trimmed)));

    match found {
        Some(skill) => {
            let body = if skill.content.trim().is_empty() {
                format!("(skill '{}' has empty SKILL.md body)", skill.name)
            } else {
                skill.content.clone()
            };
            (
                0,
                format!(
                    "<skill name=\"{}\" path=\"{}\">\n{}\n</skill>",
                    skill.name,
                    skill.path.display(),
                    body
                ),
                false,
            )
        }
        None => (
            1,
            format!("Error: unknown skill '{trimmed}'. Valid skills: {valid_names}"),
            true,
        ),
    }
}

pub fn build_system_prompt_with_tools(cwd: &Path, registry: &ToolRegistry) -> String {
    let mut parts = vec![format!(
        "You are FreeHand, an autonomous agent operating in workspace '{}'.\n\
         Call registered tools directly as native tool calls (including device/MCP tools and `list_skills` / `use_skill`). Use `bash` only for shell commands and filesystem/CLI tasks.",
        cwd.display()
    )];
    let skills_index = format_skills_index(&registry.skills);
    if !skills_index.is_empty() {
        parts.push(skills_index);
    }
    parts.join("\n\n")
}

pub fn build_system_prompt(fh_home: &Path, cwd: &Path) -> String {
    let skills = discover_skills(fh_home);
    let registry = ToolRegistry::build(Vec::new(), skills);
    build_system_prompt_with_tools(cwd, &registry)
}
