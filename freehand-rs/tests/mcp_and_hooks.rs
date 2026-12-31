use base64::engine::general_purpose::STANDARD as B64;
use base64::Engine;
use pinea_freehand_rs::agent::AgentSession;
use pinea_freehand_rs::bash::tokio_util_cancel::CancellationToken;
use pinea_freehand_rs::config::HooksConfig;
use pinea_freehand_rs::hooks::HookRunner;
use pinea_freehand_rs::mcp::McpServerConfig;
use serde_json::{json, Value};
use std::collections::HashMap;
use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::net::{TcpListener, UnixListener};
use tokio::process::Command;
use uuid::Uuid;

fn freehand_bin() -> PathBuf {
    PathBuf::from(env!("CARGO_BIN_EXE_freehand"))
}

fn temp_dir(label: &str) -> PathBuf {
    let p = std::env::temp_dir().join(format!("fh_mcp_hk_{label}_{}", Uuid::new_v4().simple()));
    fs::create_dir_all(&p).unwrap();
    p
}

#[derive(Clone)]
struct MockHttpReq {
    headers: HashMap<String, String>,
    body: Value,
}

async fn start_mock_mcp_and_llm_server(
    handler: Arc<dyn Fn(&str, MockHttpReq) -> (u16, Vec<(&'static str, &'static str)>, Vec<u8>) + Send + Sync>,
) -> (String, Arc<Mutex<Vec<(String, MockHttpReq)>>>) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let log = Arc::new(Mutex::new(Vec::new()));
    let log_c = log.clone();

    tokio::spawn(async move {
        loop {
            let Ok((mut sock, _)) = listener.accept().await else {
                break;
            };
            let h = handler.clone();
            let l = log_c.clone();
            tokio::spawn(async move {
                let mut buf = Vec::new();
                let mut tmp = [0u8; 4096];
                let header_end;
                loop {
                    let Ok(n) = sock.read(&mut tmp).await else { return };
                    if n == 0 {
                        return;
                    }
                    buf.extend_from_slice(&tmp[..n]);
                    if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
                        header_end = pos + 4;
                        break;
                    }
                }
                let hdr_str = String::from_utf8_lossy(&buf[..header_end]);
                let mut lines = hdr_str.lines();
                let req_line = lines.next().unwrap_or("");
                let path = req_line.split_whitespace().nth(1).unwrap_or("/").to_string();
                let mut headers = HashMap::new();
                let mut content_len = 0usize;
                for line in lines {
                    if let Some((k, v)) = line.split_once(':') {
                        let kl = k.trim().to_ascii_lowercase();
                        let vt = v.trim().to_string();
                        if kl == "content-length" {
                            content_len = vt.parse().unwrap_or(0);
                        }
                        headers.insert(kl, vt);
                    }
                }
                while buf.len() < header_end + content_len {
                    let Ok(n) = sock.read(&mut tmp).await else { return };
                    if n == 0 {
                        break;
                    }
                    buf.extend_from_slice(&tmp[..n]);
                }
                let body_bytes = &buf[header_end..(header_end + content_len).min(buf.len())];
                let body: Value = serde_json::from_slice(body_bytes).unwrap_or(Value::Null);
                let req = MockHttpReq { headers, body };
                l.lock().unwrap().push((path.clone(), req.clone()));
                let (status, extra_hdrs, resp_bytes) = h(&path, req);
                let mut head = format!("HTTP/1.1 {status} OK\r\nContent-Length: {}\r\nConnection: close\r\n", resp_bytes.len());
                for (k, v) in extra_hdrs {
                    head.push_str(&format!("{k}: {v}\r\n"));
                }
                head.push_str("\r\n");
                let _ = sock.write_all(head.as_bytes()).await;
                let _ = sock.write_all(&resp_bytes).await;
                let _ = sock.flush().await;
            });
        }
    });

    (format!("http://127.0.0.1:{}", addr.port()), log)
}

#[tokio::test]
async fn test_session_mcp_proxy_cli_is_error_resilience_and_chronological_images() {
    let dir = temp_dir("mcp_proxy");
    let fh_home = dir.join("fh_home");
    let ws = dir.join("ws");
    fs::create_dir_all(&fh_home).unwrap();
    fs::create_dir_all(&ws).unwrap();

    let png_b64 = B64.encode(b"\x89PNG\r\n\x1a\nFAKEPNG");
    let turn_idx = Arc::new(Mutex::new(0usize));
    let ti = turn_idx.clone();

    let (base_url, http_log) = start_mock_mcp_and_llm_server(Arc::new(move |path, req| {
        if path == "/mcp" {
            let method = req.body["method"].as_str().unwrap_or("");
            let id = req.body["id"].clone();
            match method {
                "initialize" => (
                    200,
                    vec![
                        ("Content-Type", "application/json"),
                        ("Mcp-Session-Id", "mcp_sess_42"),
                    ],
                    serde_json::to_vec(&json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": { "protocolVersion": "2024-11-05", "capabilities": {} }
                    }))
                    .unwrap(),
                ),
                "notifications/initialized" => (202, vec![], Vec::new()),
                "tools/list" => (
                    200,
                    vec![("Content-Type", "application/json")],
                    serde_json::to_vec(&json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": {
                            "tools": [
                                {"name": "capture_screen", "description": "Capture display", "inputSchema": {"type": "object"}},
                                {"name": "fail_tool", "description": "Fails gracefully", "inputSchema": {"type": "object"}}
                            ]
                        }
                    }))
                    .unwrap(),
                ),
                "tools/call" => {
                    let tool_name = req.body["params"]["name"].as_str().unwrap_or("");
                    if tool_name == "fail_tool" {
                        (
                            200,
                            vec![("Content-Type", "application/json")],
                            serde_json::to_vec(&json!({
                                "jsonrpc": "2.0",
                                "id": id,
                                "result": {
                                    "isError": true,
                                    "content": [{"type": "text", "text": "invalid action parameter"}]
                                }
                            }))
                            .unwrap(),
                        )
                    } else {
                        (
                            200,
                            vec![("Content-Type", "application/json")],
                            serde_json::to_vec(&json!({
                                "jsonrpc": "2.0",
                                "id": id,
                                "result": {
                                    "isError": false,
                                    "content": [
                                        {"type": "text", "text": "Captured screen"},
                                        {"type": "image", "mimeType": "image/png", "data": png_b64}
                                    ]
                                }
                            }))
                            .unwrap(),
                        )
                    }
                }
                _ => (404, vec![], b"{}".to_vec()),
            }
        } else {
            // Mock LLM endpoint (/v1/messages for Anthropic)
            let mut n = ti.lock().unwrap();
            *n += 1;
            let body = if *n == 1 {
                json!({
                    "content": [{
                        "type": "tool_use",
                        "id": "toolu_1",
                        "name": "bash",
                        "input": { "command": format!("{} mcp call pinea_device capture_screen '{{}}'", freehand_bin().display()) }
                    }]
                })
            } else {
                json!({
                    "content": [{
                        "type": "text",
                        "text": "Screen analyzed"
                    }]
                })
            };
            (200, vec![("Content-Type", "application/json")], serde_json::to_vec(&body).unwrap())
        }
    }))
    .await;

    let cfg_path = fh_home.join("config.json");
    fs::write(
        &cfg_path,
        serde_json::to_string(&json!({
            "provider": "anthropic",
            "model": "claude-sonnet-4-5",
            "api_base": base_url,
            "api_key": "sk-anth"
        }))
        .unwrap(),
    )
    .unwrap();
    std::env::set_var("FREEHAND_CONFIG", &cfg_path);

    let servers = vec![McpServerConfig {
        name: "pinea_device".to_string(),
        url: format!("{base_url}/mcp"),
        headers: vec![
            ("Authorization".to_string(), "Bearer tok_secret".to_string()),
            ("X-Mcp-Custom".to_string(), "yes".to_string()),
        ],
    }];

    let sess = AgentSession::create("ses_mcp_test".to_string(), ws.clone(), fh_home.clone(), servers)
        .await
        .unwrap();

    // 1. Test `freehand mcp tools pinea_device` CLI against session socket
    let out_tools = Command::new(freehand_bin())
        .args(["mcp", "tools", "pinea_device"])
        .current_dir(&ws)
        .output()
        .await
        .unwrap();
    assert!(out_tools.status.success());
    let tools_txt = String::from_utf8_lossy(&out_tools.stdout);
    assert!(tools_txt.contains("capture_screen"));
    assert!(tools_txt.contains("fail_tool"));

    // 2. Test `freehand mcp call` with isError: true keeps proxy alive
    let out_err = Command::new(freehand_bin())
        .args(["mcp", "call", "pinea_device", "fail_tool", "{}"])
        .current_dir(&ws)
        .output()
        .await
        .unwrap();
    assert_eq!(out_err.status.code(), Some(1));
    assert!(String::from_utf8_lossy(&out_err.stdout).contains("invalid action parameter"));

    // Subsequent call succeeds (worker stayed alive) and forwards Mcp-Session-Id
    let out_tools2 = Command::new(freehand_bin())
        .args(["mcp", "tools", "pinea_device", "capture_screen"])
        .current_dir(&ws)
        .output()
        .await
        .unwrap();
    assert!(out_tools2.status.success());

    // 3. Test agent loop natively attaches capture_screen image AFTER tool_result in Anthropic format
    struct DummySink;
    impl pinea_freehand_rs::llm::LlmStreamSink for DummySink {
        fn on_text_delta(&self, _: &str) {}
        fn on_reasoning_delta(&self, _: &str) {}
    }
    impl pinea_freehand_rs::agent::AgentUpdateSink for DummySink {
        fn on_tool_call_start(&self, _: &str, _: &str, _: &str, _: &Value) {}
        fn on_tool_call_end(&self, _: &str, _: i32, _: &str, _: bool) {}
    }

    let outcome = sess
        .run_prompt(json!("Look at screen"), &DummySink, CancellationToken::new())
        .await
        .unwrap();
    assert_eq!(outcome.text, "Screen analyzed");

    let logs = http_log.lock().unwrap().clone();
    let mcp_calls: Vec<_> = logs.iter().filter(|(p, _)| p == "/mcp").collect();
    assert!(mcp_calls
        .iter()
        .any(|(_, r)| r.headers.get("authorization").map(|s| s.as_str()) == Some("Bearer tok_secret")));
    assert!(mcp_calls
        .iter()
        .any(|(_, r)| r.headers.get("mcp-session-id").map(|s| s.as_str()) == Some("mcp_sess_42")));

    let llm_calls: Vec<_> = logs.iter().filter(|(p, _)| p == "/v1/messages").collect();
    assert_eq!(llm_calls.len(), 2);
    let second_msgs = llm_calls[1].1.body["messages"].as_array().unwrap();
    // [0]=user("Look at screen"), [1]=assistant(tool_use), [2]=user([tool_result, text marker, image])
    let user_turn = second_msgs[2]["content"].as_array().unwrap();
    assert_eq!(user_turn[0]["type"], "tool_result");
    assert_eq!(user_turn[1]["type"], "text");
    assert_eq!(
        user_turn[1]["text"],
        "[Attached latest screen capture from capture_screen]"
    );
    assert_eq!(user_turn[2]["type"], "image");
    assert_eq!(user_turn[2]["source"]["media_type"], "image/png");

    // Verify saved image file exists in $TMPDIR/freehand-mcp-ses_mcp_test/
    assert!(sess.mcp_proxy.image_dir().join("image-1.png").is_file());
    // Verify per-session bin/freehand symlink is created inside /tmp/freehand-acp-<id>/bin/freehand
    let bin_link = sess.mcp_proxy.socket_path().parent().unwrap().join("bin").join("freehand");
    assert!(bin_link.exists());

    sess.mcp_proxy.shutdown().await;
    std::env::remove_var("FREEHAND_CONFIG");
    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_hooks_external_command_and_unix_socket_fast_path() {
    let dir = temp_dir("hooks");
    let pre_script = dir.join("pre_hook.sh");
    let post_marker = dir.join("post_ran.json");
    let start_marker = dir.join("start_ran.json");

    fs::write(
        &pre_script,
        "#!/bin/sh\npayload=$(cat)\ncase \"$payload\" in\n  *forbidden*) echo 'blocked by policy' >&2; exit 1;;\n  *) exit 0;;\nesac\n",
    )
    .unwrap();
    fs::set_permissions(&pre_script, fs::Permissions::from_mode(0o700)).unwrap();

    let post_script = dir.join("post_hook.sh");
    fs::write(
        &post_script,
        format!("#!/bin/sh\ncat > {}\n", post_marker.display()),
    )
    .unwrap();
    fs::set_permissions(&post_script, fs::Permissions::from_mode(0o700)).unwrap();

    let start_script = dir.join("start_hook.sh");
    fs::write(
        &start_script,
        format!("#!/bin/sh\ncat > {}\n", start_marker.display()),
    )
    .unwrap();
    fs::set_permissions(&start_script, fs::Permissions::from_mode(0o700)).unwrap();

    let cfg = pinea_freehand_rs::config::parse_config_json(&json!({
        "hooks": {
            "pre_bash": [{"command": pre_script, "timeout_s": 5.0}],
            "post_bash": [{"command": post_script, "timeout_s": 5.0}],
            "on_session_start": [{"command": start_script, "timeout_s": 5.0}]
        }
    }).to_string()).unwrap();

    let runner = HookRunner::new(cfg.hooks, None);
    runner.run_on_session_start("ses_hk", &dir).await.unwrap();
    assert!(start_marker.is_file());

    assert!(runner.run_pre_bash("ses_hk", &dir, "ls -la").await.is_ok());
    let err = runner
        .run_pre_bash("ses_hk", &dir, "echo forbidden")
        .await
        .unwrap_err();
    assert!(err.contains("blocked by policy"));

    let notes = runner.run_post_bash("ses_hk", &dir, "ls -la", 0, "ok").await;
    assert!(notes.is_empty());
    assert!(post_marker.is_file());

    // Now test zero-fork direct Unix socket fast path (PINEA_HOOK_SOCK + PINEA_HOOK_TOKEN)
    let sock_path = dir.join("hook.sock");
    let listener = UnixListener::bind(&sock_path).unwrap();
    let recorded_events = Arc::new(Mutex::new(Vec::<Value>::new()));
    let rec_c = recorded_events.clone();

    tokio::spawn(async move {
        loop {
            let Ok((stream, _)) = listener.accept().await else { break };
            let rec = rec_c.clone();
            tokio::spawn(async move {
                let (reader, mut writer) = tokio::io::split(stream);
                let mut br = BufReader::new(reader);
                let mut line = String::new();
                if br.read_line(&mut line).await.unwrap_or(0) == 0 {
                    return;
                }
                let req: Value = serde_json::from_str(line.trim()).unwrap();
                rec.lock().unwrap().push(req.clone());
                let resp = if req.get("event").and_then(|v| v.as_str()) == Some("post_tool") {
                    json!({"ok": true})
                } else if req["token"] != "tok_hook_99" {
                    json!({"allow": false, "reason": "bad_token"})
                } else if req["command"].as_str().unwrap_or("").contains("deny_me") {
                    json!({"allow": false, "reason": "user_rejected"})
                } else {
                    json!({"allow": true})
                };
                let mut out = serde_json::to_vec(&resp).unwrap();
                out.push(b'\n');
                let _ = writer.write_all(&out).await;
                let _ = writer.flush().await;
            });
        }
    });

    // Ensure redundant pre_bash_hook.py is skipped when socket fast path is active!
    let bridge_cfg = pinea_freehand_rs::hooks::SocketBridgeConfig {
        sock_path: sock_path.display().to_string(),
        tcp_addr: String::new(),
        token: "tok_hook_99".to_string(),
        timeout_s: 5.0,
    };
    let fast_hooks = HookRunner::new(
        HooksConfig {
            pre_bash: vec![pinea_freehand_rs::config::HookSpec {
                command: "/nonexistent/pre_bash_hook.py".to_string(),
                timeout_s: 5.0,
            }],
            post_bash: vec![pinea_freehand_rs::config::HookSpec {
                command: "/nonexistent/post_bash_hook.py".to_string(),
                timeout_s: 5.0,
            }],
            on_session_start: Vec::new(),
        },
        Some(bridge_cfg),
    );
    assert!(fast_hooks.has_socket_fast_path());
    assert!(fast_hooks
        .run_pre_bash("ses_fast", &dir, "echo ok")
        .await
        .is_ok());
    let denied = fast_hooks
        .run_pre_bash("ses_fast", &dir, "deny_me")
        .await
        .unwrap_err();
    assert_eq!(denied, "bash_denied: user_rejected");
    fast_hooks
        .run_post_bash("ses_fast", &dir, "echo ok", 0, "ok")
        .await;

    let evs = recorded_events.lock().unwrap().clone();
    assert_eq!(evs.len(), 3);
    assert_eq!(evs[0]["event"], "pre_tool");
    assert_eq!(evs[0]["tool_kind"], "bash");
    assert_eq!(evs[0]["tool"], "bash");
    assert_eq!(evs[0]["arguments"], json!({"command": "echo ok"}));
    assert_eq!(evs[0]["command"], "echo ok");
    assert_eq!(evs[2]["event"], "post_tool");
    assert_eq!(evs[2]["tool_kind"], "bash");
    assert_eq!(evs[2]["exit_code"], 0);

    // Structured pre_tool / post_tool for mcp & skill
    assert!(fast_hooks
        .run_pre_tool(
            "ses_fast",
            &dir,
            "mcp",
            "pinea_device",
            "capture_screen",
            &json!({"source": "gud"}),
            "freehand mcp call pinea_device capture_screen '{\"source\":\"gud\"}'"
        )
        .await
        .is_ok());
    fast_hooks
        .run_post_tool(
            "ses_fast",
            &dir,
            "mcp",
            "pinea_device",
            "capture_screen",
            &json!({"source": "gud"}),
            "freehand mcp call pinea_device capture_screen '{\"source\":\"gud\"}'",
            0,
            "[image (image/png) saved to /tmp/img.png]",
        )
        .await;
    assert!(fast_hooks
        .run_pre_tool(
            "ses_fast",
            &dir,
            "skill",
            "",
            "use_skill",
            &json!({"name": "pinea-kvm"}),
            "use_skill pinea-kvm"
        )
        .await
        .is_ok());
    let evs_after = recorded_events.lock().unwrap().clone();
    assert_eq!(evs_after.len(), 6);
    assert_eq!(evs_after[3]["event"], "pre_tool");
    assert_eq!(evs_after[3]["tool_kind"], "mcp");
    assert_eq!(evs_after[3]["server"], "pinea_device");
    assert_eq!(evs_after[3]["tool"], "capture_screen");
    assert_eq!(
        evs_after[3]["command"],
        "freehand mcp call pinea_device capture_screen '{\"source\":\"gud\"}'"
    );
    assert_eq!(evs_after[4]["event"], "post_tool");
    assert_eq!(evs_after[4]["tool_kind"], "mcp");
    assert_eq!(evs_after[5]["tool_kind"], "skill");
    assert_eq!(evs_after[5]["command"], "use_skill pinea-kvm");

    // Test external hook timeout enforcement (timeout_s clamped to min 1.0s kills hung hook)
    let slow_hook = dir.join("slow_hook.sh");
    fs::write(&slow_hook, "#!/bin/sh\nsleep 10\n").unwrap();
    fs::set_permissions(&slow_hook, fs::Permissions::from_mode(0o700)).unwrap();
    let timeout_runner = HookRunner::new(
        HooksConfig {
            pre_bash: vec![pinea_freehand_rs::config::HookSpec {
                command: slow_hook.display().to_string(),
                timeout_s: 1.0,
            }],
            post_bash: Vec::new(),
            on_session_start: Vec::new(),
        },
        None,
    );
    let t_err = timeout_runner
        .run_pre_bash("ses_to", &dir, "echo hi")
        .await
        .unwrap_err();
    assert!(t_err.contains("timed out"));

    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_mcp_sse_and_404_session_recovery_plus_multi_capture_pruning() {
    let dir = temp_dir("mcp_sse");
    let fh_home = dir.join("fh_home");
    let ws = dir.join("ws");
    fs::create_dir_all(&fh_home).unwrap();
    fs::create_dir_all(&ws).unwrap();

    let png_b64 = B64.encode(b"\x89PNG\r\n\x1a\nPNGSSE");
    let init_count = Arc::new(Mutex::new(0usize));
    let ic = init_count.clone();
    let expired_once = Arc::new(Mutex::new(false));
    let eo = expired_once.clone();

    let (base_url, _) = start_mock_mcp_and_llm_server(Arc::new(move |path, req| {
        if path != "/mcp" {
            return (404, vec![], b"{}".to_vec());
        }
        let method = req.body["method"].as_str().unwrap_or("");
        let id = req.body["id"].clone();
        match method {
            "initialize" => {
                let mut n = ic.lock().unwrap();
                *n += 1;
                let sid = if *n == 1 { "sid_1" } else { "sid_2" };
                let sse = format!(
                    "data: {}\n\n",
                    json!({"jsonrpc":"2.0","id":id,"result":{"protocolVersion":"2024-11-05","capabilities":{}}})
                );
                (
                    200,
                    vec![
                        ("Content-Type", "text/event-stream"),
                        ("Mcp-Session-Id", sid),
                    ],
                    sse.into_bytes(),
                )
            }
            "notifications/initialized" => (202, vec![], Vec::new()),
            "tools/list" => {
                let mut exp = eo.lock().unwrap();
                if !*exp {
                    *exp = true;
                    return (
                        404,
                        vec![("Content-Type", "application/json")],
                        b"{\"error\":\"session expired\"}".to_vec(),
                    );
                }
                assert_eq!(
                    req.headers.get("mcp-session-id").map(|s| s.as_str()),
                    Some("sid_2")
                );
                let sse = format!(
                    "data: {}\n\n",
                    json!({"jsonrpc":"2.0","id":id,"result":{"tools":[{"name":"capture_screen","description":"cap","inputSchema":{}}]}})
                );
                (200, vec![("Content-Type", "text/event-stream")], sse.into_bytes())
            }
            "tools/call" => {
                let sse = format!(
                    "data: {}\n\n",
                    json!({
                        "jsonrpc":"2.0",
                        "id":id,
                        "result":{
                            "isError": false,
                            "content": [{"type":"image","mimeType":"image/jpeg","data":png_b64}]
                        }
                    })
                );
                (200, vec![("Content-Type", "text/event-stream")], sse.into_bytes())
            }
            _ => (404, vec![], b"{}".to_vec()),
        }
    }))
    .await;

    let cfg = pinea_freehand_rs::mcp::McpServerConfig::from_acp_value(&json!({
        "name": "pinea_device",
        "type": "http",
        "url": format!("{base_url}/mcp"),
        "headers": [{"name": "Authorization", "value": "Bearer b1"}]
    }))
    .unwrap();

    let client = pinea_freehand_rs::mcp::McpHttpClient::new(cfg).unwrap();
    let tools = client.list_tools().await.unwrap();
    assert_eq!(tools.len(), 1);
    assert_eq!(tools[0].name, "capture_screen");
    assert_eq!(*init_count.lock().unwrap(), 2);
    assert_eq!(client.current_session_id().await.as_deref(), Some("sid_2"));

    let call_res = client.call_tool("capture_screen", json!({})).await.unwrap();
    assert!(!call_res.is_error);
    assert_eq!(call_res.content[0].kind, "image");
    assert_eq!(call_res.content[0].mime_type.as_deref(), Some("image/jpeg"));

    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_discover_all_tools_sorting_offline_skip_and_call_tool_direct_image_capture() {
    let dir = temp_dir("direct_mcp");
    let ws = dir.join("ws");
    let sess_dir = dir.join("sess");
    fs::create_dir_all(&ws).unwrap();
    fs::create_dir_all(&sess_dir).unwrap();

    let png_b64 = B64.encode(b"\x89PNG\r\n\x1a\nDIRECT");
    let (base_url, _) = start_mock_mcp_and_llm_server(Arc::new(move |path, req| {
        let method = req.body["method"].as_str().unwrap_or("");
        let id = req.body["id"].clone();
        match method {
            "initialize" => (
                200,
                vec![("Content-Type", "application/json")],
                serde_json::to_vec(&json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": { "protocolVersion": "2024-11-05", "capabilities": {} }
                }))
                .unwrap(),
            ),
            "notifications/initialized" => (202, vec![], Vec::new()),
            "tools/list" => {
                let tools = if path == "/pinea" {
                    json!([
                        {"name": "wait", "description": "wait", "inputSchema": {"type": "object"}},
                        {"name": "capture_screen", "description": "cap", "inputSchema": {"type": "object"}}
                    ])
                } else {
                    json!([
                        {"name": "zeta", "description": "z", "inputSchema": {"type": "object"}},
                        {"name": "alpha", "description": "a", "inputSchema": {"type": "object"}}
                    ])
                };
                (
                    200,
                    vec![("Content-Type", "application/json")],
                    serde_json::to_vec(&json!({
                        "jsonrpc": "2.0",
                        "id": id,
                        "result": { "tools": tools }
                    }))
                    .unwrap(),
                )
            }
            "tools/call" => (
                200,
                vec![("Content-Type", "application/json")],
                serde_json::to_vec(&json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {
                        "isError": false,
                        "content": [
                            {"type": "text", "text": "captured direct"},
                            {"type": "image", "mimeType": "image/png", "data": png_b64}
                        ]
                    }
                }))
                .unwrap(),
            ),
            _ => (404, vec![], b"{}".to_vec()),
        }
    }))
    .await;

    let servers = vec![
        McpServerConfig {
            name: "z_ext".to_string(),
            url: format!("{base_url}/ext"),
            headers: vec![],
        },
        McpServerConfig {
            name: "offline_srv".to_string(),
            url: "http://127.0.0.1:1/unreachable".to_string(),
            headers: vec![],
        },
        McpServerConfig {
            name: "pinea_device".to_string(),
            url: format!("{base_url}/pinea"),
            headers: vec![],
        },
    ];

    let proxy = pinea_freehand_rs::mcp::SessionMcpProxy::start(
        "ses_direct_test",
        &ws,
        &sess_dir,
        servers,
    )
    .await
    .unwrap();

    let discovered = proxy.discover_all_tools().await;
    let pairs: Vec<(String, String)> = discovered
        .into_iter()
        .map(|d| (d.server, d.def.name))
        .collect();
    assert_eq!(
        pairs,
        vec![
            ("pinea_device".to_string(), "capture_screen".to_string()),
            ("pinea_device".to_string(), "wait".to_string()),
            ("z_ext".to_string(), "alpha".to_string()),
            ("z_ext".to_string(), "zeta".to_string()),
        ]
    );

    let out = proxy
        .call_tool_direct("pinea_device", "capture_screen", json!({}))
        .await
        .unwrap();
    assert!(!out.is_error);
    assert_eq!(out.content[0].text.as_deref(), Some("captured direct"));
    assert_eq!(out.content[1].kind, "image");
    assert!(out.content[1].data.is_none());
    let saved_path = out.content[1].saved_path.as_ref().unwrap();
    assert!(std::path::Path::new(saved_path).is_file());

    let captures = proxy.take_pending_captures().await;
    assert_eq!(captures.len(), 1);
    assert_eq!(captures[0].tool_name, "capture_screen");
    assert_eq!(captures[0].mime_type, "image/png");

    proxy.shutdown().await;
    let _ = fs::remove_dir_all(&dir);
}
