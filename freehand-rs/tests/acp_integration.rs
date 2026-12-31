use serde_json::{json, Value};
use std::collections::HashMap;
use std::fs;
use std::path::PathBuf;
use std::process::Stdio;
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::net::TcpListener;
use tokio::process::Command;
use uuid::Uuid;

fn freehand_bin() -> PathBuf {
    PathBuf::from(env!("CARGO_BIN_EXE_freehand"))
}

fn temp_dir(label: &str) -> PathBuf {
    let p = std::env::temp_dir().join(format!("fh_acp_int_{label}_{}", Uuid::new_v4().simple()));
    fs::create_dir_all(&p).unwrap();
    p
}

#[derive(Clone)]
struct CapturedHttpReq {
    path: String,
    headers: HashMap<String, String>,
    body: Value,
}

async fn start_mock_llm_server(
    handler: Arc<dyn Fn(CapturedHttpReq) -> (u16, &'static str, Vec<u8>, u64) + Send + Sync>,
) -> (String, Arc<Mutex<Vec<CapturedHttpReq>>>) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let captured = Arc::new(Mutex::new(Vec::new()));
    let cap_clone = captured.clone();

    tokio::spawn(async move {
        loop {
            let Ok((mut sock, _)) = listener.accept().await else {
                break;
            };
            let h = handler.clone();
            let cap = cap_clone.clone();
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
                let body_json: Value = serde_json::from_slice(body_bytes).unwrap_or(Value::Null);
                let req = CapturedHttpReq {
                    path,
                    headers,
                    body: body_json,
                };
                cap.lock().unwrap().push(req.clone());
                let (status, ct, resp_body, delay_ms) = h(req);
                if delay_ms > 0 {
                    tokio::time::sleep(Duration::from_millis(delay_ms)).await;
                }
                let head = format!(
                    "HTTP/1.1 {status} OK\r\nContent-Type: {ct}\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                    resp_body.len()
                );
                let _ = sock.write_all(head.as_bytes()).await;
                let _ = sock.write_all(&resp_body).await;
                let _ = sock.flush().await;
            });
        }
    });

    (format!("http://127.0.0.1:{}", addr.port()), captured)
}

async fn read_content_length_msg(reader: &mut BufReader<tokio::process::ChildStdout>) -> Value {
    let mut len = 0usize;
    loop {
        let mut line = String::new();
        let n = reader.read_line(&mut line).await.unwrap();
        assert!(n > 0, "unexpected EOF on ACP stdout");
        let t = line.trim();
        if t.is_empty() {
            break;
        }
        if let Some((k, v)) = t.split_once(':') {
            if k.trim().eq_ignore_ascii_case("content-length") {
                len = v.trim().parse().unwrap();
            }
        }
    }
    let mut body = vec![0u8; len];
    reader.read_exact(&mut body).await.unwrap();
    serde_json::from_slice(&body).unwrap()
}

fn encode_cl(v: &Value) -> Vec<u8> {
    let b = serde_json::to_vec(v).unwrap();
    let mut out = format!("Content-Length: {}\r\n\r\n", b.len()).into_bytes();
    out.extend_from_slice(&b);
    out
}

#[tokio::test]
async fn test_acp_ndjson_streaming_tools_transcript_reload_and_opencode_header() {
    let dir = temp_dir("ndjson");
    let fh_home = dir.join("fh_home");
    let ws = dir.join("ws");
    fs::create_dir_all(fh_home.join("skills").join("demo-skill")).unwrap();
    fs::create_dir_all(&ws).unwrap();
    fs::write(
        fh_home.join("skills").join("demo-skill").join("SKILL.md"),
        "---\nname: demo-skill\ndescription: Demo skill\n---\nAlways echo hello.\n",
    )
    .unwrap();

    let turn_counter = Arc::new(Mutex::new(0usize));
    let tc = turn_counter.clone();
    let (base_url, captured) = start_mock_llm_server(Arc::new(move |_req| {
        let mut n = tc.lock().unwrap();
        *n += 1;
        if *n == 1 {
            let sse = concat!(
                "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking...\"}}]}\n\n",
                "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo hi_from_bash\\\"}\"}}]}}]}\n\n",
                "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15,\"prompt_tokens_details\":{\"cached_tokens\":4}}}\n\n",
                "data: [DONE]\n\n"
            );
            (200, "text/event-stream", sse.as_bytes().to_vec(), 0)
        } else {
            let sse = concat!(
                "data: {\"choices\":[{\"delta\":{\"content\":\"Final \"}}]}\n\n",
                "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n",
                "data: {\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":4,\"total_tokens\":24}}\n\n",
                "data: [DONE]\n\n"
            );
            (200, "text/event-stream", sse.as_bytes().to_vec(), 0)
        }
    }))
    .await;

    let cfg_path = fh_home.join("config.json");
    fs::write(
        &cfg_path,
        serde_json::to_string_pretty(&json!({
            "provider": "openai-chat",
            "model": "gpt-4o",
            "api_base": format!("{base_url}/opencode.ai/v1"),
            "api_key_env": "TEST_API_KEY",
            "max_turns": 5
        }))
        .unwrap(),
    )
    .unwrap();

    let mut child = Command::new(freehand_bin())
        .arg("acp")
        .env("FREEHAND_HOME", &fh_home)
        .env("FREEHAND_CONFIG", &cfg_path)
        .env("TEST_API_KEY", "sk-test-123")
        .env(
            "PINEA_FREEHAND_EXTRA_HEADERS",
            r#"{"X-Pinea-Header":"ok"}"#,
        )
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    // 1. initialize
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    let mut line = String::new();
    stdout.read_line(&mut line).await.unwrap();
    let init_resp: Value = serde_json::from_str(&line).unwrap();
    assert_eq!(
        init_resp["result"]["agentCapabilities"]["promptCapabilities"]["image"],
        true
    );

    // 2. session/new
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":ws}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    line.clear();
    stdout.read_line(&mut line).await.unwrap();
    let new_resp: Value = serde_json::from_str(&line).unwrap();
    let sid = new_resp["result"]["sessionId"].as_str().unwrap().to_string();
    assert!(sid.starts_with("ses_"));
    assert!(ws.join(".state").join("acp-mcp.json").is_file());

    // 3. session/prompt with text + base64 image
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({
                    "jsonrpc":"2.0",
                    "id":3,
                    "method":"session/prompt",
                    "params":{
                        "sessionId": sid,
                        "prompt":[
                            {"type":"text","text":"Describe screen"},
                            {"type":"image","data":"AQID","mimeType":"image/png"}
                        ]
                    }
                })
            )
            .as_bytes(),
        )
        .await
        .unwrap();

    let mut updates = Vec::new();
    let prompt_resp: Value;
    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg.get("id") == Some(&json!(3)) {
            prompt_resp = msg;
            break;
        }
        updates.push(msg);
    }

    assert_eq!(prompt_resp["result"]["stopReason"], "end_turn");
    assert_eq!(prompt_resp["result"]["text"], "Final answer");
    assert_eq!(prompt_resp["result"]["usage"]["turns"], 2);
    assert_eq!(prompt_resp["result"]["usage"]["tool_calls"], 1);
    assert_eq!(prompt_resp["result"]["usage"]["cached_tokens"], 4);

    let update_types: Vec<&str> = updates
        .iter()
        .filter_map(|u| u["params"]["update"]["sessionUpdate"].as_str())
        .collect();
    assert!(update_types.contains(&"agent_thought_chunk"));
    assert!(update_types.contains(&"tool_call"));
    assert!(update_types.contains(&"tool_call_update"));
    assert!(update_types.contains(&"agent_message_chunk"));

    // Verify HTTP headers & skills injection
    let reqs = captured.lock().unwrap().clone();
    assert_eq!(reqs.len(), 2);
    assert_eq!(reqs[0].headers.get("x-opencode-session"), Some(&sid));
    assert_eq!(
        reqs[0].headers.get("x-pinea-header").map(|s| s.as_str()),
        Some("ok")
    );
    let sys = reqs[0].body["messages"][0]["content"].as_str().unwrap();
    assert!(sys.contains("<skills_index>"));
    assert!(sys.contains("demo-skill"));
    assert!(sys.contains("use_skill"));

    // Verify external edit to transcript.json is reloaded on next session/load + session/prompt
    drop(stdin);
    let _ = child.wait().await;

    let tr_path = fh_home.join("sessions").join(&sid).join("transcript.json");
    let mut tr_doc: Value = serde_json::from_str(&fs::read_to_string(&tr_path).unwrap()).unwrap();
    tr_doc["items"]
        .as_array_mut()
        .unwrap()
        .push(json!({"role":"user","content":"EXTERNAL_EDIT_MARKER"}));
    fs::write(&tr_path, serde_json::to_vec_pretty(&tr_doc).unwrap()).unwrap();

    // Test Content-Length framing on session/load
    let mut child2 = Command::new(freehand_bin())
        .arg("acp")
        .env("FREEHAND_HOME", &fh_home)
        .env("FREEHAND_CONFIG", &cfg_path)
        .env("TEST_API_KEY", "sk-test-123")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();
    let mut stdin2 = child2.stdin.take().unwrap();
    let mut stdout2 = BufReader::new(child2.stdout.take().unwrap());

    stdin2
        .write_all(&encode_cl(
            &json!({"jsonrpc":"2.0","id":10,"method":"session/load","params":{"sessionId":sid,"cwd":ws}}),
        ))
        .await
        .unwrap();
    let load_resp = read_content_length_msg(&mut stdout2).await;
    assert_eq!(load_resp["result"]["sessionId"], sid);

    stdin2
        .write_all(&encode_cl(
            &json!({"jsonrpc":"2.0","id":11,"method":"session/prompt","params":{"sessionId":sid,"prompt":[{"type":"text","text":"Next"}]}}),
        ))
        .await
        .unwrap();
    loop {
        let msg = read_content_length_msg(&mut stdout2).await;
        if msg.get("id") == Some(&json!(11)) {
            assert_eq!(msg["result"]["stopReason"], "end_turn");
            break;
        }
    }
    let reqs_after = captured.lock().unwrap().clone();
    let last_msgs_str = serde_json::to_string(&reqs_after.last().unwrap().body["messages"]).unwrap();
    assert!(last_msgs_str.contains("EXTERNAL_EDIT_MARKER"));

    drop(stdin2);
    let _ = child2.wait().await;
    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_acp_session_cancel_kills_bash_process_group() {
    let dir = temp_dir("cancel");
    let fh_home = dir.join("fh_home");
    let ws = dir.join("ws");
    fs::create_dir_all(&fh_home).unwrap();
    fs::create_dir_all(&ws).unwrap();

    let pid_file = dir.join("child.pid");
    let pid_file_str = pid_file.display().to_string();

    let (base_url, _) = start_mock_llm_server(Arc::new(move |_req| {
        let cmd = format!("sleep 30 & echo $! > {pid_file_str}; wait");
        let body = json!({
            "choices": [{
                "delta": {
                    "tool_calls": [{
                        "index": 0,
                        "id": "call_slow",
                        "function": {
                            "name": "bash",
                            "arguments": json!({"command": cmd}).to_string()
                        }
                    }]
                }
            }]
        });
        let sse = format!("data: {body}\n\ndata: [DONE]\n\n");
        (200, "text/event-stream", sse.into_bytes(), 0)
    }))
    .await;

    let cfg_path = fh_home.join("config.json");
    fs::write(
        &cfg_path,
        serde_json::to_string(&json!({
            "provider": "openai-chat",
            "model": "gpt-4o",
            "api_base": base_url,
            "api_key": "sk-1"
        }))
        .unwrap(),
    )
    .unwrap();

    let mut child = Command::new(freehand_bin())
        .arg("acp")
        .env("FREEHAND_HOME", &fh_home)
        .env("FREEHAND_CONFIG", &cfg_path)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":ws}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    let mut line = String::new();
    stdout.read_line(&mut line).await.unwrap();
    let sid = serde_json::from_str::<Value>(&line).unwrap()["result"]["sessionId"]
        .as_str()
        .unwrap()
        .to_string();

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":sid,"prompt":[{"type":"text","text":"sleep"}]}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();

    // Wait for tool_call notification so bash is running
    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg["params"]["update"]["sessionUpdate"] == "tool_call" {
            break;
        }
    }
    tokio::time::sleep(Duration::from_millis(200)).await;

    // Send session/cancel
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":sid}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();

    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg.get("id") == Some(&json!(2)) {
            assert_eq!(msg["result"]["stopReason"], "cancelled");
            break;
        }
    }

    if pid_file.is_file() {
        if let Ok(pid_str) = fs::read_to_string(&pid_file) {
            if let Ok(pid) = pid_str.trim().parse::<i32>() {
                tokio::time::sleep(Duration::from_millis(100)).await;
                let alive = unsafe { libc::kill(pid, 0) == 0 };
                assert!(!alive, "grandchild process {pid} should be killed by killpg");
            }
        }
    }

    drop(stdin);
    let _ = child.wait().await;
    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_acp_cancel_aborts_inflight_http_and_supports_openai_responses_openrouter() {
    let dir = temp_dir("http_cancel");
    let fh_home = dir.join("fh_home");
    let ws = dir.join("ws");
    fs::create_dir_all(&fh_home).unwrap();
    fs::create_dir_all(&ws).unwrap();

    let (base_url, captured) = start_mock_llm_server(Arc::new(move |req| {
        let user_txt = serde_json::to_string(&req.body).unwrap_or_default();
        if user_txt.contains("TRIGGER_SLOW_HTTP") {
            let sse = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"slow\"}\n\n";
            (200, "text/event-stream", sse.as_bytes().to_vec(), 4000)
        } else {
            let sse = concat!(
                "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"plan\"}\n\n",
                "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done_resp\"}\n\n",
                "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":3,\"total_tokens\":15,\"input_tokens_details\":{\"cached_tokens\":6}}}}\n\n"
            );
            (200, "text/event-stream", sse.as_bytes().to_vec(), 0)
        }
    }))
    .await;

    let cfg_path = fh_home.join("config.json");
    fs::write(
        &cfg_path,
        serde_json::to_string(&json!({
            "provider": "openai-responses",
            "model": "gpt-5.2-codex",
            "api_base": format!("{base_url}/openrouter.ai/api/v1"),
            "api_key": "sk-or-1",
            "reasoning_effort": "low"
        }))
        .unwrap(),
    )
    .unwrap();

    let mut child = Command::new(freehand_bin())
        .arg("acp")
        .env("FREEHAND_HOME", &fh_home)
        .env("FREEHAND_CONFIG", &cfg_path)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":ws}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    let mut line = String::new();
    stdout.read_line(&mut line).await.unwrap();
    let sid = serde_json::from_str::<Value>(&line).unwrap()["result"]["sessionId"]
        .as_str()
        .unwrap()
        .to_string();

    // 1. Normal openai-responses turn + openrouter.ai x-session-id check
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":sid,"prompt":[{"type":"text","text":"Fast"}]}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg.get("id") == Some(&json!(2)) {
            assert_eq!(msg["result"]["stopReason"], "end_turn");
            assert_eq!(msg["result"]["text"], "done_resp");
            assert_eq!(msg["result"]["usage"]["cached_tokens"], 6);
            break;
        }
    }
    let reqs = captured.lock().unwrap().clone();
    assert_eq!(reqs[0].path, "/openrouter.ai/api/v1/responses");
    assert_eq!(reqs[0].headers.get("x-session-id"), Some(&sid));

    // 2. Slow HTTP request aborted immediately by session/cancel (< 1s, not 4s)
    let started = std::time::Instant::now();
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":sid,"prompt":[{"type":"text","text":"TRIGGER_SLOW_HTTP"}]}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    tokio::time::sleep(Duration::from_millis(150)).await;
    stdin
        .write_all(
            format!(
                "{}\n",
                json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":sid}})
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg.get("id") == Some(&json!(3)) {
            assert_eq!(msg["result"]["stopReason"], "cancelled");
            break;
        }
    }
    assert!(started.elapsed() < Duration::from_secs(2));

    drop(stdin);
    let _ = child.wait().await;
    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_acp_native_mcp_and_skill_tool_updates_and_dispatch() {
    let dir = temp_dir("native_tools");
    let fh_home = dir.join("fh_home");
    let ws = dir.join("ws");
    fs::create_dir_all(fh_home.join("skills").join("Kvm-Guide")).unwrap();
    fs::create_dir_all(&ws).unwrap();
    fs::write(
        fh_home.join("skills").join("Kvm-Guide").join("SKILL.md"),
        "---\nname: Kvm-Guide\ndescription: Native KVM steps\n---\nUse capture_screen first.\n",
    )
    .unwrap();

    let png_b64 = base64::Engine::encode(
        &base64::engine::general_purpose::STANDARD,
        b"\x89PNG\r\n\x1a\nNATIVE",
    );
    let turn_counter = Arc::new(Mutex::new(0usize));
    let tc = turn_counter.clone();
    let (base_url, captured) = start_mock_llm_server(Arc::new(move |req| {
        if req.path == "/mcp" {
            let method = req.body["method"].as_str().unwrap_or("");
            let id = req.body["id"].clone();
            let resp_body = match method {
                "initialize" => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": { "protocolVersion": "2024-11-05", "capabilities": {} }
                }),
                "notifications/initialized" => return (202, "application/json", Vec::new(), 0),
                "tools/list" => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {
                        "tools": [{
                            "name": "capture_screen",
                            "description": "Capture screen",
                            "inputSchema": {"type": "object", "properties": {}}
                        }]
                    }
                }),
                "tools/call" => json!({
                    "jsonrpc": "2.0",
                    "id": id,
                    "result": {
                        "isError": false,
                        "content": [
                            {"type": "text", "text": "ok_native"},
                            {"type": "image", "mimeType": "image/png", "data": png_b64}
                        ]
                    }
                }),
                _ => json!({}),
            };
            return (
                200,
                "application/json",
                serde_json::to_vec(&resp_body).unwrap(),
                0,
            );
        }

        let mut n = tc.lock().unwrap();
        *n += 1;
        if *n == 1 {
            let sse = concat!(
                "data: {\"choices\":[{\"delta\":{\"tool_calls\":[",
                "{\"index\":0,\"id\":\"c_list\",\"function\":{\"name\":\"list_skills\",\"arguments\":\"{}\"}},",
                "{\"index\":1,\"id\":\"c_use\",\"function\":{\"name\":\"use_skill\",\"arguments\":\"{\\\"name\\\":\\\"kvm-guide\\\"}\"}},",
                "{\"index\":2,\"id\":\"c_miss\",\"function\":{\"name\":\"use_skill\",\"arguments\":\"{\\\"name\\\":\\\"missing-skill\\\"}\"}},",
                "{\"index\":3,\"id\":\"c_unk\",\"function\":{\"name\":\"nonexistent_tool\",\"arguments\":\"{}\"}},",
                "{\"index\":4,\"id\":\"c_cap\",\"function\":{\"name\":\"capture_screen\",\"arguments\":\"{}\"}}",
                "]}}]}\n\n",
                "data: [DONE]\n\n"
            );
            (200, "text/event-stream", sse.as_bytes().to_vec(), 0)
        } else {
            let sse = "data: {\"choices\":[{\"delta\":{\"content\":\"All native tools worked\"}}]}\n\ndata: [DONE]\n\n";
            (200, "text/event-stream", sse.as_bytes().to_vec(), 0)
        }
    }))
    .await;

    let cfg_path = fh_home.join("config.json");
    fs::write(
        &cfg_path,
        serde_json::to_string(&json!({
            "provider": "openai-chat",
            "model": "gpt-4o",
            "api_base": base_url,
            "api_key": "sk-test"
        }))
        .unwrap(),
    )
    .unwrap();

    let mut child = Command::new(freehand_bin())
        .arg("acp")
        .env("FREEHAND_HOME", &fh_home)
        .env("FREEHAND_CONFIG", &cfg_path)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .unwrap();

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "session/new",
                    "params": {
                        "cwd": ws,
                        "mcpServers": [{
                            "name": "pinea_device",
                            "url": format!("{base_url}/mcp")
                        }]
                    }
                })
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    let mut line = String::new();
    stdout.read_line(&mut line).await.unwrap();
    let sid = serde_json::from_str::<Value>(&line).unwrap()["result"]["sessionId"]
        .as_str()
        .unwrap()
        .to_string();

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({
                    "jsonrpc": "2.0",
                    "id": 2,
                    "method": "session/prompt",
                    "params": {
                        "sessionId": sid,
                        "prompt": [{"type": "text", "text": "Go"}]
                    }
                })
            )
            .as_bytes(),
        )
        .await
        .unwrap();

    let mut tool_calls = Vec::new();
    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg.get("id") == Some(&json!(2)) {
            assert_eq!(msg["result"]["text"], "All native tools worked");
            break;
        }
        if msg["params"]["update"]["sessionUpdate"] == "tool_call" {
            tool_calls.push(msg["params"]["update"].clone());
        }
    }

    assert_eq!(tool_calls.len(), 5);
    assert_eq!(tool_calls[0]["title"], "list_skills");
    assert_eq!(tool_calls[0]["kind"], "skill");
    assert_eq!(tool_calls[1]["title"], "use_skill");
    assert_eq!(tool_calls[1]["kind"], "skill");
    assert_eq!(tool_calls[1]["rawInput"], json!({"name": "kvm-guide"}));
    assert_eq!(tool_calls[2]["title"], "use_skill");
    assert_eq!(tool_calls[3]["title"], "nonexistent_tool");
    assert_eq!(tool_calls[3]["kind"], "other");
    assert_eq!(tool_calls[4]["title"], "capture_screen");
    assert_eq!(tool_calls[4]["kind"], "mcp");

    let reqs = captured.lock().unwrap().clone();
    let llm_reqs: Vec<_> = reqs.iter().filter(|r| r.path == "/chat/completions").collect();
    assert_eq!(llm_reqs.len(), 2);
    let sent_tool_names: Vec<&str> = llm_reqs[0].body["tools"]
        .as_array()
        .unwrap()
        .iter()
        .filter_map(|t| t["function"]["name"].as_str())
        .collect();
    assert!(sent_tool_names.contains(&"bash"));
    assert!(sent_tool_names.contains(&"list_skills"));
    assert!(sent_tool_names.contains(&"use_skill"));
    assert!(sent_tool_names.contains(&"capture_screen"));

    let second_msgs = llm_reqs[1].body["messages"].as_array().unwrap();
    let all_msgs_str = serde_json::to_string(second_msgs).unwrap();
    assert!(all_msgs_str.contains("Native KVM steps"));
    assert!(all_msgs_str.contains("Use capture_screen first."));
    assert!(all_msgs_str.contains("unknown skill 'missing-skill'. Valid skills: Kvm-Guide"));
    assert!(all_msgs_str.contains("unknown tool 'nonexistent_tool'. Valid registered tools:"));
    assert!(all_msgs_str.contains("ok_native"));
    assert!(all_msgs_str.contains("[Attached latest screen capture from capture_screen]"));

    drop(stdin);
    let _ = child.wait().await;
    let _ = fs::remove_dir_all(&dir);
}

#[tokio::test]
async fn test_acp_unlimited_max_turns_runs_past_15_turns() {
    let dir = temp_dir("unlimited_turns");
    let fh_home = dir.join("fh");
    let ws = dir.join("ws");
    fs::create_dir_all(&fh_home).unwrap();
    fs::create_dir_all(&ws).unwrap();

    let turn_counter = Arc::new(Mutex::new(0usize));
    let tc_clone = turn_counter.clone();
    let (base_url, _captured) = start_mock_llm_server(Arc::new(move |req| {
        if req.path == "/chat/completions" {
            let mut n = tc_clone.lock().unwrap();
            *n += 1;
            let cur = *n;
            if cur <= 18 {
                let body = format!(
                    "data: {}\n\ndata: [DONE]\n\n",
                    json!({
                        "choices": [{
                            "delta": {
                                "tool_calls": [{
                                    "index": 0,
                                    "id": format!("call_u_{cur}"),
                                    "function": {"name": "list_skills", "arguments": "{}"}
                                }]
                            },
                            "finish_reason": "tool_calls"
                        }]
                    })
                );
                return (200, "text/event-stream", body.into_bytes(), 0);
            }
            let body = format!(
                "data: {}\n\ndata: [DONE]\n\n",
                json!({
                    "choices": [{
                        "delta": {"content": "Exceeded 15 turns cleanly"},
                        "finish_reason": "stop"
                    }]
                })
            );
            return (200, "text/event-stream", body.into_bytes(), 0);
        }
        (404, "application/json", b"{}".to_vec(), 0)
    }))
    .await;

    let cfg_path = dir.join("config.json");
    fs::write(
        &cfg_path,
        serde_json::to_vec_pretty(&json!({
            "provider": "openai-chat",
            "model": "gpt-4o",
            "api_base": base_url,
            "api_key": "sk-unlimited",
            "max_turns": 0
        }))
        .unwrap(),
    )
    .unwrap();

    let mut child = Command::new(freehand_bin())
        .arg("acp")
        .env("FREEHAND_HOME", &fh_home)
        .env("FREEHAND_CONFIG", &cfg_path)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();

    let mut stdin = child.stdin.take().unwrap();
    let mut stdout = BufReader::new(child.stdout.take().unwrap());

    stdin
        .write_all(b"{\"jsonrpc\":\"2.0\",\"id\":0,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":\"t\"}}}\n")
        .await
        .unwrap();
    let mut line = String::new();
    stdout.read_line(&mut line).await.unwrap();

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "session/new",
                    "params": {"cwd": ws}
                })
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    line.clear();
    stdout.read_line(&mut line).await.unwrap();
    let sid = serde_json::from_str::<Value>(&line).unwrap()["result"]["sessionId"]
        .as_str()
        .unwrap()
        .to_string();

    stdin
        .write_all(
            format!(
                "{}\n",
                json!({
                    "jsonrpc": "2.0",
                    "id": 2,
                    "method": "session/prompt",
                    "params": {
                        "sessionId": sid,
                        "prompt": [{"type": "text", "text": "Run 18 steps"}]
                    }
                })
            )
            .as_bytes(),
        )
        .await
        .unwrap();

    loop {
        line.clear();
        stdout.read_line(&mut line).await.unwrap();
        let msg: Value = serde_json::from_str(&line).unwrap();
        if msg.get("id") == Some(&json!(2)) {
            assert_eq!(msg["result"]["stopReason"], "end_turn");
            assert_eq!(msg["result"]["text"], "Exceeded 15 turns cleanly");
            assert_eq!(msg["result"]["usage"]["turns"], 19);
            assert_eq!(msg["result"]["usage"]["tool_calls"], 18);
            break;
        }
    }

    drop(stdin);
    let _ = child.wait().await;
    let _ = fs::remove_dir_all(&dir);
}
