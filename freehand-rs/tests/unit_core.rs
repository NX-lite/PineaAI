use pinea_freehand_rs::acp::{encode_acp_frame, read_acp_frame, FramingMode};
use pinea_freehand_rs::agent::{ToolDispatch, ToolRegistry};
use pinea_freehand_rs::config::{
    discover_skills, format_skills_index, format_skills_xml, parse_config_json,
    parse_extra_headers_json, ProviderKind, SkillInfo,
};
use pinea_freehand_rs::llm::{
    bash_tool_def, build_anthropic_body, build_openai_chat_body, build_openai_responses_body,
    build_provider_headers, format_opencode_session_header, normalize_tool_schema, LlmToolDef,
};
use pinea_freehand_rs::mcp::{DiscoveredMcpTool, McpToolDef};
use pinea_freehand_rs::transcript::{
    prune_old_captures, TranscriptStore, CAPTURE_MARKER_PREFIX,
};
use serde_json::{json, Value};
use std::collections::HashMap;
use std::fs;
use std::io::Cursor;
use uuid::Uuid;

fn temp_dir(label: &str) -> std::path::PathBuf {
    let p = std::env::temp_dir().join(format!("fh_unit_{label}_{}", Uuid::new_v4().simple()));
    fs::create_dir_all(&p).unwrap();
    p
}

#[test]
fn test_config_parsing_and_hook_timeout_clamping() {
    let raw = r#"{
        "provider": "openai-responses",
        "model": "gpt-5.2-codex",
        "api_base": "https://api.openai.com/v1",
        "api_key_env": "PINEA_TEST_KEY",
        "max_turns": 12,
        "hooks": {
            "pre_bash": [{"command": "/bin/true", "timeout_s": 0.2}],
            "post_bash": [{"command": "/bin/echo", "timeout_s": 500.0}],
            "on_session_start": ["/usr/bin/env"]
        }
    }"#;
    let cfg = parse_config_json(raw).unwrap();
    assert_eq!(cfg.provider, ProviderKind::OpenAiResponses);
    assert_eq!(cfg.model, "gpt-5.2-codex");
    assert_eq!(cfg.max_turns, 12);
    assert_eq!(cfg.hooks.pre_bash[0].timeout_s, 1.0);
    assert_eq!(cfg.hooks.post_bash[0].timeout_s, 120.0);
    assert_eq!(cfg.hooks.on_session_start[0].command, "/usr/bin/env");
    assert_eq!(cfg.hooks.on_session_start[0].timeout_s, 15.0);
}

#[test]
fn test_provider_headers_opencode_openrouter_and_extra_override() {
    let mut cfg = parse_config_json(
        r#"{"provider":"openai-chat","api_base":"https://opencode.ai/zen/v1","api_key":"sk-1"}"#,
    )
    .unwrap();
    let empty_extra = HashMap::new();
    let hdrs = build_provider_headers(&cfg, "abc123", &empty_extra);
    assert!(hdrs
        .iter()
        .any(|(k, v)| k == "x-opencode-session" && v == "ses_abc123"));
    assert_eq!(format_opencode_session_header("ses_xyz"), "ses_xyz");

    // Override x-opencode-session via PINEA_FREEHAND_EXTRA_HEADERS
    let extra = parse_extra_headers_json(
        r#"{"X-OpenCode-Session":"ses_override","X-Custom":"val","Host":"evil.com"}"#,
    )
    .unwrap();
    assert!(!extra.contains_key("Host"));
    let hdrs_override = build_provider_headers(&cfg, "abc123", &extra);
    let oc_vals: Vec<_> = hdrs_override
        .iter()
        .filter(|(k, _)| k.eq_ignore_ascii_case("x-opencode-session"))
        .collect();
    assert_eq!(oc_vals.len(), 1);
    assert_eq!(oc_vals[0].1, "ses_override");
    assert!(hdrs_override
        .iter()
        .any(|(k, v)| k == "X-Custom" && v == "val"));

    // openrouter.ai gets x-session-id
    cfg.api_base = "https://openrouter.ai/api/v1".to_string();
    let or_hdrs = build_provider_headers(&cfg, "ses_or_99", &empty_extra);
    assert!(or_hdrs
        .iter()
        .any(|(k, v)| k == "x-session-id" && v == "ses_or_99"));
}

#[test]
fn test_skills_discovery_and_xml_rendering() {
    let dir = temp_dir("skills");
    let s1 = dir.join("skills").join("pinea-kvm-desktop");
    fs::create_dir_all(&s1).unwrap();
    fs::write(
        s1.join("SKILL.md"),
        "---\nname: pinea-kvm-desktop\ndescription: KVM workflow\n---\n# KVM\nCapture first.\n",
    )
    .unwrap();

    let skills = discover_skills(&dir);
    assert_eq!(skills.len(), 1);
    assert_eq!(skills[0].name, "pinea-kvm-desktop");
    assert_eq!(skills[0].description, "KVM workflow");
    let xml = format_skills_xml(&skills);
    assert!(xml.contains("<skills>"));
    assert!(xml.contains("name=\"pinea-kvm-desktop\""));
    assert!(xml.contains("Capture first."));
    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn test_transcript_sha256_external_edit_reload_and_capture_pruning() {
    let dir = temp_dir("transcript");
    let mut store = TranscriptStore::open_or_create(&dir, "ses_tr1").unwrap();
    store.append_item(json!({"role": "user", "content": "hello"}));
    store.save().unwrap();
    assert!(!store.reload_if_externally_modified().unwrap());

    // Simulate external modification
    let mut raw: Value = serde_json::from_str(&fs::read_to_string(store.path()).unwrap()).unwrap();
    raw["items"]
        .as_array_mut()
        .unwrap()
        .push(json!({"role": "user", "content": "injected externally"}));
    fs::write(store.path(), serde_json::to_vec_pretty(&raw).unwrap()).unwrap();

    assert!(store.reload_if_externally_modified().unwrap());
    assert_eq!(store.doc.items.len(), 2);
    assert_eq!(store.doc.items[1]["content"], "injected externally");

    // Test capture pruning keeps max_previous_captures = 1 before appending next
    let img1 = dir.join("image-1.png");
    let img2 = dir.join("image-2.png");
    let img3 = dir.join("image-3.png");
    fs::write(&img1, b"png1").unwrap();
    fs::write(&img2, b"png2").unwrap();
    fs::write(&img3, b"png3").unwrap();

    for (cid, img) in [("c1", &img1), ("c2", &img2), ("c3", &img3)] {
        store.append_item(json!({
            "role": "tool",
            "tool_call_id": cid,
            "content": "ok"
        }));
        assert!(store.append_capture_after_tool_result(
            "capture_screen",
            img,
            "image/png",
            ProviderKind::OpenAiChat,
            1
        ));
    }

    let serialized = serde_json::to_string(&store.doc.items).unwrap();
    assert!(!serialized.contains("image-1.png"), "oldest capture should be pruned");
    assert!(serialized.contains("image-2.png"));
    assert!(serialized.contains("image-3.png"));
    assert!(serialized.contains(CAPTURE_MARKER_PREFIX));

    // Prune direct test
    let pruned = prune_old_captures(store.doc.items.clone(), 0);
    let pruned_str = serde_json::to_string(&pruned).unwrap();
    assert!(!pruned_str.contains("image-2.png"));
    assert!(!pruned_str.contains("image-3.png"));

    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn test_protocol_bodies_chronological_images_and_anthropic_caching() {
    let dir = temp_dir("proto");
    let img_path = dir.join("cap.png");
    fs::write(&img_path, b"PNGDATA").unwrap();

    let items = vec![
        json!({
            "role": "assistant",
            "content": "",
            "tool_calls": [{
                "id": "call_1",
                "type": "function",
                "function": {"name": "bash", "arguments": "{\"command\":\"freehand mcp call pinea_device capture_screen '{}'\"}"}
            }]
        }),
        json!({
            "role": "tool",
            "tool_call_id": "call_1",
            "content": "[image (image/png) saved to cap.png]"
        }),
        json!({
            "role": "user",
            "content": [
                {"type": "text", "text": "[Attached latest screen capture from capture_screen]"},
                {"type": "image_url", "image_url": {"url": img_path.display().to_string()}, "mimeType": "image/png"}
            ]
        }),
    ];

    let mut cfg = parse_config_json(r#"{"provider":"openai-chat","model":"gpt-4o"}"#).unwrap();
    let chat_body = build_openai_chat_body(&cfg, "ses_1", "sys", &items, &[], true);
    assert_eq!(chat_body["prompt_cache_key"], "ses_1");
    assert_eq!(chat_body["messages"][2]["role"], "tool");
    assert_eq!(chat_body["messages"][3]["role"], "user");
    assert!(chat_body["messages"][3]["content"][1]["image_url"]["url"]
        .as_str()
        .unwrap()
        .starts_with("data:image/png;base64,"));

    cfg.provider = ProviderKind::OpenAiResponses;
    let resp_body = build_openai_responses_body(&cfg, "ses_1", "sys", &items, &[], true);
    assert_eq!(resp_body["input"][1]["type"], "function_call_output");
    assert_eq!(resp_body["input"][2]["role"], "user");
    assert_eq!(resp_body["input"][2]["content"][1]["type"], "input_image");

    cfg.provider = ProviderKind::Anthropic;
    let anth_body = build_anthropic_body(&cfg, "sys", &items, &[]);
    assert_eq!(anth_body["system"][0]["cache_control"]["type"], "ephemeral");
    assert_eq!(anth_body["tools"][0]["cache_control"]["type"], "ephemeral");
    // User message merges tool_result FIRST, then text caption, then image with cache_control
    let user_content = anth_body["messages"][1]["content"].as_array().unwrap();
    assert_eq!(user_content[0]["type"], "tool_result");
    assert_eq!(user_content[1]["type"], "text");
    assert_eq!(user_content[2]["type"], "image");
    assert_eq!(user_content[2]["cache_control"]["type"], "ephemeral");

    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_acp_ndjson_and_content_length_framing() {
    let msg = json!({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}});
    let ndjson_bytes = encode_acp_frame(&msg, FramingMode::Ndjson).unwrap();
    let cl_bytes = encode_acp_frame(&msg, FramingMode::ContentLength).unwrap();

    let mut cur1 = Cursor::new(ndjson_bytes);
    let (v1, m1) = read_acp_frame(&mut cur1).await.unwrap().unwrap();
    assert_eq!(m1, FramingMode::Ndjson);
    assert_eq!(v1["method"], "initialize");

    let mut cur2 = Cursor::new(cl_bytes);
    let (v2, m2) = read_acp_frame(&mut cur2).await.unwrap().unwrap();
    assert_eq!(m2, FramingMode::ContentLength);
    assert_eq!(v2["method"], "initialize");
}

#[test]
fn test_tool_registry_naming_sanitization_dedup_and_skills_index() {
    let mcp_tools = vec![
        DiscoveredMcpTool {
            server: "pinea_device".to_string(),
            def: McpToolDef {
                name: "capture_screen".to_string(),
                description: "Capture KVM".to_string(),
                input_schema: json!({"type": "object"}),
            },
        },
        DiscoveredMcpTool {
            server: "pinea_device".to_string(),
            def: McpToolDef {
                name: "bash".to_string(),
                description: "Collides with builtin bash".to_string(),
                input_schema: json!({}),
            },
        },
        DiscoveredMcpTool {
            server: "my.ext/srv".to_string(),
            def: McpToolDef {
                name: "do:action@1".to_string(),
                description: "Ext tool".to_string(),
                input_schema: json!({"$schema": "http://json-schema.org/draft-07/schema#", "additionalProperties": false}),
            },
        },
        DiscoveredMcpTool {
            server: "my_ext_srv".to_string(),
            def: McpToolDef {
                name: "do_action_1".to_string(),
                description: "Collides after sanitization".to_string(),
                input_schema: json!({"type": "object", "properties": {"x": {"type": "number"}}}),
            },
        },
        DiscoveredMcpTool {
            server: "very_long_server_name_exceeding_limit_aaaa".to_string(),
            def: McpToolDef {
                name: "very_long_tool_name_exceeding_limit_bbbbbbbb".to_string(),
                description: "".to_string(),
                input_schema: Value::Null,
            },
        },
    ];
    let skills = vec![SkillInfo {
        name: "pinea-kvm-desktop".to_string(),
        description: "Control desktop\nvia KVM".to_string(),
        path: std::path::PathBuf::from("/tmp/skills/pinea-kvm-desktop/SKILL.md"),
        content: "Step 1: capture_screen".to_string(),
    }];

    let idx = format_skills_index(&skills);
    assert!(idx.contains("<skills_index>"));
    assert!(idx.contains("- pinea-kvm-desktop: Control desktop via KVM"));
    assert!(idx.contains("use_skill"));

    let reg = ToolRegistry::build(mcp_tools, skills);
    let names = reg.valid_tool_names();
    assert_eq!(names[0], "bash");
    assert_eq!(names[1], "list_skills");
    assert_eq!(names[2], "use_skill");
    assert_eq!(names[3], "capture_screen");
    assert_eq!(names[4], "mcp__pinea_device__bash");
    assert_eq!(names[5], "mcp__my_ext_srv__do_action_1");
    assert_eq!(names[6], "mcp__my_ext_srv__do_action_1_2");
    assert!(names[7].len() <= 64);
    assert!(names[7]
        .chars()
        .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_'));

    assert_eq!(reg.dispatch.get("bash"), Some(&ToolDispatch::Bash));
    assert_eq!(
        reg.dispatch.get("capture_screen"),
        Some(&ToolDispatch::NativeMcp {
            server: "pinea_device".to_string(),
            remote_tool: "capture_screen".to_string(),
        })
    );
    assert_eq!(
        reg.dispatch.get("mcp__pinea_device__bash"),
        Some(&ToolDispatch::NativeMcp {
            server: "pinea_device".to_string(),
            remote_tool: "bash".to_string(),
        })
    );
}

#[test]
fn test_multi_tool_protocol_serialization_and_anthropic_single_cache_breakpoint() {
    let norm = normalize_tool_schema(json!({
        "$schema": "https://json-schema.org/draft/2020-12/schema",
        "additionalProperties": false,
        "type": "string"
    }));
    assert_eq!(norm["type"], "object");
    assert_eq!(norm["properties"], json!({}));
    assert!(norm.get("$schema").is_none());
    assert!(norm.get("additionalProperties").is_none());

    let tools = vec![
        bash_tool_def(),
        LlmToolDef {
            name: "list_skills".to_string(),
            description: "List skills".to_string(),
            parameters: json!({"type": "object", "properties": {}}),
        },
        LlmToolDef {
            name: "capture_screen".to_string(),
            description: "Capture screen".to_string(),
            parameters: json!({"$schema": "x", "type": "object"}),
        },
    ];

    let items = vec![json!({"role": "user", "content": "hi"})];
    let mut cfg = parse_config_json(r#"{"provider":"openai-chat","model":"gpt-4o"}"#).unwrap();

    let chat = build_openai_chat_body(&cfg, "s1", "sys", &items, &tools, true);
    assert_eq!(chat["tools"].as_array().unwrap().len(), 3);
    assert_eq!(chat["tools"][2]["function"]["name"], "capture_screen");
    assert!(chat["tools"][2]["function"]["parameters"].get("$schema").is_none());
    assert_eq!(chat["tools"][2]["function"]["parameters"]["properties"], json!({}));

    cfg.provider = ProviderKind::OpenAiResponses;
    let resp = build_openai_responses_body(&cfg, "s1", "sys", &items, &tools, true);
    assert_eq!(resp["tools"].as_array().unwrap().len(), 3);
    assert_eq!(resp["tools"][2]["name"], "capture_screen");
    assert_eq!(resp["tools"][2]["type"], "function");

    cfg.provider = ProviderKind::Anthropic;
    let anth = build_anthropic_body(&cfg, "sys", &items, &tools);
    let anth_tools = anth["tools"].as_array().unwrap();
    assert_eq!(anth_tools.len(), 3);
    assert!(anth_tools[0].get("cache_control").is_none());
    assert!(anth_tools[1].get("cache_control").is_none());
    assert_eq!(anth_tools[2]["cache_control"]["type"], "ephemeral");
}

#[test]
fn test_max_turns_default_and_zero_unlimited() {
    let def_cfg = parse_config_json(r#"{"provider":"openai-chat","model":"gpt-4o"}"#).unwrap();
    assert_eq!(def_cfg.max_turns, 0);

    let zero_cfg =
        parse_config_json(r#"{"provider":"openai-chat","model":"gpt-4o","max_turns":0}"#).unwrap();
    assert_eq!(zero_cfg.max_turns, 0);

    let finite_cfg =
        parse_config_json(r#"{"provider":"openai-chat","model":"gpt-4o","max_turns":7}"#).unwrap();
    assert_eq!(finite_cfg.max_turns, 7);
}
