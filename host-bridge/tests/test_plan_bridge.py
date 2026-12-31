"""Unit tests for pinea_host.plan_bridge and `pinea-host plan-bridge` CLI."""

from __future__ import annotations

import base64
import http.client
import io
import json
import os
import signal
import socket
import sys
import tempfile
import threading
import time
import unittest
import urllib.request
from contextlib import redirect_stdout
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any
from unittest import mock

from pinea_host.cli import main as cli_main
from pinea_host.plan_bridge import (
    PlanBridgeError,
    PlanBridgeServer,
    auto_register_with_pinea,
    detect_plans,
    extract_tool_calls,
    register_with_pinea,
    resolve_default_plan,
)

FAKE_JPEG = b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xff\xd9"


def _write_shim(directory: str, name: str, body: str) -> str:
    path = os.path.join(directory, name)
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(f"#!{sys.executable}\n{body}\n")
    os.chmod(path, 0o755)
    return path


def _http_json(
    url: str,
    method: str = "GET",
    payload: dict[str, Any] | None = None,
) -> tuple[int, dict[str, Any]]:
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Accept": "application/json"}
    if data is not None:
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    with urllib.request.urlopen(req, timeout=5.0) as resp:
        return resp.status, json.loads(resp.read().decode("utf-8"))


def _read_sse_events(url: str, payload: dict[str, Any]) -> tuple[int, list[dict[str, Any]], bool]:
    body = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=body,
        headers={"Content-Type": "application/json", "Accept": "text/event-stream"},
        method="POST",
    )
    chunks: list[dict[str, Any]] = []
    saw_done = False
    with urllib.request.urlopen(req, timeout=5.0) as resp:
        status = resp.status
        for raw_line in resp:
            line = raw_line.decode("utf-8").strip()
            if not line.startswith("data:"):
                continue
            data_str = line[5:].strip()
            if data_str == "[DONE]":
                saw_done = True
                break
            chunks.append(json.loads(data_str))
    return status, chunks, saw_done


class _MockOpenCodeState:
    def __init__(self) -> None:
        self.sessions_created: list[dict[str, Any]] = []
        self.messages: list[tuple[str, dict[str, Any]]] = []
        self.reply_text = "OpenCode mock reply"


def _make_opencode_handler(state: _MockOpenCodeState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def _send(self, code: int, body: dict[str, Any]) -> None:
            raw = json.dumps(body).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self) -> None:  # noqa: N802
            if self.path == "/global/health":
                self._send(200, {"healthy": True})
                return
            if self.path == "/session":
                self._send(200, {"sessions": []})
                return
            self._send(404, {"error": "not found"})

        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0") or 0)
            payload = json.loads(self.rfile.read(length).decode("utf-8") or "{}")
            if self.path == "/session":
                state.sessions_created.append(payload)
                self._send(200, {"id": "ses_mock_1"})
                return
            if self.path.startswith("/session/") and self.path.endswith("/message"):
                sid = self.path.split("/")[2]
                state.messages.append((sid, payload))
                self._send(
                    200,
                    {
                        "info": {"id": "msg_1"},
                        "parts": [{"type": "text", "text": state.reply_text}],
                    },
                )
                return
            self._send(404, {"error": "not found"})

    return Handler


class _MockPineaState:
    def __init__(self) -> None:
        self.provider_configs: list[dict[str, Any]] = []


def _make_pinea_handler(state: _MockPineaState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0") or 0)
            payload = json.loads(self.rfile.read(length).decode("utf-8") or "{}")
            if self.path == "/api/v1/config/provider":
                state.provider_configs.append(payload)
                raw = json.dumps({"ok": True, "provider": payload.get("provider")}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)
                return
            self.send_response(404)
            self.end_headers()

    return Handler


class PlanBridgeTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmpdir = tempfile.TemporaryDirectory()
        self.shim_dir = os.path.join(self.tmpdir.name, "bin")
        os.makedirs(self.shim_dir, exist_ok=True)
        self.record_dir = os.path.join(self.tmpdir.name, "records")
        os.makedirs(self.record_dir, exist_ok=True)

        self.opencode_state = _MockOpenCodeState()
        self.opencode_srv = ThreadingHTTPServer(
            ("127.0.0.1", 0), _make_opencode_handler(self.opencode_state)
        )
        self.opencode_thread = threading.Thread(
            target=self.opencode_srv.serve_forever, daemon=True
        )
        self.opencode_thread.start()
        self.opencode_url = f"http://127.0.0.1:{self.opencode_srv.server_address[1]}"

    def tearDown(self) -> None:
        self.opencode_srv.shutdown()
        self.opencode_srv.server_close()
        self.opencode_thread.join(timeout=2.0)
        self.tmpdir.cleanup()

    def _install_standard_shims(self) -> None:
        codex_code = f"""
import json, os, sys
args = sys.argv[1:]
if args == ["--version"]:
    print("codex-cli 0.99.0-test")
    sys.exit(0)
if args == ["login", "status"]:
    print("Logged in using ChatGPT")
    sys.exit(0)
prompt = sys.stdin.read() if "-" in args else ""
img_path = None
img_exists = False
if "-i" in args:
    img_path = args[args.index("-i") + 1]
    img_exists = os.path.exists(img_path)
with open({json.dumps(os.path.join(self.record_dir, "codex.json"))}, "w") as fh:
    json.dump({{"args": args, "prompt": prompt, "img_path": img_path, "img_exists": img_exists}}, fh)
if "TOOL_TEST" in prompt:
    print(json.dumps({{"type": "item.completed", "item": {{"id": "m1", "type": "agent_message", "text": 'Checking screen. <pinea_tool_call>{{"name": "pinea_click", "arguments": {{"x": 420, "y": 310}}}}</pinea_tool_call>'}}}}))
else:
    print(json.dumps({{"type": "item.updated", "item": {{"id": "m1", "type": "agent_message", "text": "Hello "}}}}), flush=True)
    print(json.dumps({{"type": "item.completed", "item": {{"id": "m1", "type": "agent_message", "text": "Hello from Codex"}}}}), flush=True)
"""
        _write_shim(self.shim_dir, "codex", codex_code)

        gemini_code = f"""
import json, sys
args = sys.argv[1:]
if args == ["--version"]:
    print("0.72.0-test")
    sys.exit(0)
with open({json.dumps(os.path.join(self.record_dir, "gemini.json"))}, "w") as fh:
    json.dump({{"args": args}}, fh)
print(json.dumps({{"type": "init", "session_id": "g1"}}), flush=True)
print(json.dumps({{"type": "message", "role": "assistant", "content": "Gemini ", "delta": True}}), flush=True)
print(json.dumps({{"type": "message", "role": "assistant", "content": "reply", "delta": True}}), flush=True)
print(json.dumps({{"type": "result", "status": "success"}}), flush=True)
"""
        _write_shim(self.shim_dir, "gemini", gemini_code)

        claude_code = f"""
import json, sys
args = sys.argv[1:]
if args == ["--version"]:
    print("2.1.0-test (Claude Code)")
    sys.exit(0)
with open({json.dumps(os.path.join(self.record_dir, "claude.json"))}, "w") as fh:
    json.dump({{"args": args}}, fh)
print(json.dumps({{"type": "stream_event", "event": {{"type": "content_block_delta", "delta": {{"type": "text_delta", "text": "Claude "}}}}}}), flush=True)
print(json.dumps({{"type": "stream_event", "event": {{"type": "content_block_delta", "delta": {{"type": "text_delta", "text": "stream"}}}}}}), flush=True)
print(json.dumps({{"type": "result", "result": "Claude stream", "is_error": False}}), flush=True)
"""
        _write_shim(self.shim_dir, "claude", claude_code)

        opencode_code = """
import sys
if sys.argv[1:] == ["--version"]:
    print("opencode v2.4.2-test")
    sys.exit(0)
"""
        _write_shim(self.shim_dir, "opencode", opencode_code)

    def test_detect_plans_with_shims_and_timeouts(self) -> None:
        self._install_standard_shims()
        with mock.patch.dict(os.environ, {"PATH": self.shim_dir}):
            plans = detect_plans(opencode_url=self.opencode_url, timeout=1.0)
            self.assertTrue(plans["chatgpt_plan"].ready)
            self.assertEqual(plans["chatgpt_plan"].version, "codex-cli 0.99.0-test")
            self.assertTrue(plans["gemini_plan"].ready)
            self.assertTrue(plans["claude_plan"].ready)
            self.assertTrue(plans["opencode"].ready)
            self.assertEqual(resolve_default_plan("auto", plans=plans), "chatgpt_plan")

        # Missing binaries when PATH is empty
        with mock.patch.dict(os.environ, {"PATH": os.path.join(self.tmpdir.name, "empty")}):
            missing = detect_plans(opencode_url="http://127.0.0.1:9", timeout=0.3)
            self.assertFalse(missing["chatgpt_plan"].installed)
            self.assertFalse(missing["gemini_plan"].installed)
            self.assertFalse(missing["claude_plan"].installed)
            self.assertFalse(missing["opencode"].ready)

    def test_health_and_models_endpoints(self) -> None:
        self._install_standard_shims()
        with mock.patch.dict(os.environ, {"PATH": self.shim_dir}):
            srv = PlanBridgeServer(
                listen="127.0.0.1",
                port=0,
                default_plan="auto",
                opencode_url=self.opencode_url,
                detect_timeout=1.0,
            )
            port = srv.start()
            try:
                base = f"http://127.0.0.1:{port}"
                status, health = _http_json(f"{base}/health")
                self.assertEqual(status, 200)
                self.assertTrue(health["ok"])
                self.assertIn("chatgpt_plan", health["plans"])
                self.assertIn("gemini_plan", health["plans"])
                self.assertIn("claude_plan", health["plans"])
                self.assertIn("opencode", health["plans"])

                status_m, models = _http_json(f"{base}/v1/models")
                self.assertEqual(status_m, 200)
                self.assertEqual(models["object"], "list")
                ids = [item["id"] for item in models["data"]]
                self.assertEqual(
                    ids,
                    ["chatgpt-plan", "gemini-plan", "claude-plan", "opencode-plan"],
                )
            finally:
                srv.stop()

    def test_streaming_and_non_streaming_all_backends(self) -> None:
        self._install_standard_shims()
        with mock.patch.dict(os.environ, {"PATH": self.shim_dir}):
            srv = PlanBridgeServer(
                listen="127.0.0.1",
                port=0,
                default_plan="chatgpt_plan",
                opencode_url=self.opencode_url,
            )
            port = srv.start()
            try:
                url = f"http://127.0.0.1:{port}/v1/chat/completions"

                # 1. Codex streaming SSE + base64 image extraction
                b64_img = base64.b64encode(FAKE_JPEG).decode("ascii")
                st, chunks, done = _read_sse_events(
                    url,
                    {
                        "model": "chatgpt-plan",
                        "stream": True,
                        "messages": [
                            {
                                "role": "user",
                                "content": [
                                    {"type": "text", "text": "Inspect this"},
                                    {
                                        "type": "image_url",
                                        "image_url": {"url": f"data:image/jpeg;base64,{b64_img}"},
                                    },
                                ],
                            }
                        ],
                    },
                )
                self.assertEqual(st, 200)
                self.assertTrue(done)
                text = "".join(
                    c["choices"][0]["delta"].get("content", "") for c in chunks
                )
                self.assertEqual(text, "Hello from Codex")
                with open(os.path.join(self.record_dir, "codex.json"), encoding="utf-8") as fh:
                    rec = json.load(fh)
                self.assertEqual(
                    rec["args"][0:6],
                    ["exec", "--json", "--sandbox", "read-only", "--ephemeral", "--skip-git-repo-check"],
                )
                self.assertTrue(rec["img_exists"])
                self.assertFalse(os.path.exists(rec["img_path"]))  # cleaned up

                # 2. Gemini streaming SSE
                st_g, chunks_g, done_g = _read_sse_events(
                    url,
                    {
                        "model": "gemini-plan/gemini-2.5-pro",
                        "stream": True,
                        "messages": [{"role": "user", "content": "Hi Gemini"}],
                    },
                )
                self.assertEqual(st_g, 200)
                self.assertTrue(done_g)
                self.assertEqual(
                    "".join(c["choices"][0]["delta"].get("content", "") for c in chunks_g),
                    "Gemini reply",
                )
                with open(os.path.join(self.record_dir, "gemini.json"), encoding="utf-8") as fh:
                    grec = json.load(fh)
                self.assertIn("--approval-mode", grec["args"])
                self.assertIn("plan", grec["args"])
                self.assertIn("-m", grec["args"])
                self.assertIn("gemini-2.5-pro", grec["args"])

                # 3. Claude streaming SSE
                st_c, chunks_c, done_c = _read_sse_events(
                    url,
                    {
                        "model": "claude-plan",
                        "stream": True,
                        "messages": [{"role": "user", "content": "Hi Claude"}],
                    },
                )
                self.assertEqual(st_c, 200)
                self.assertTrue(done_c)
                self.assertEqual(
                    "".join(c["choices"][0]["delta"].get("content", "") for c in chunks_c),
                    "Claude stream",
                )
                with open(os.path.join(self.record_dir, "claude.json"), encoding="utf-8") as fh:
                    crec = json.load(fh)
                self.assertIn("--output-format", crec["args"])
                self.assertIn("stream-json", crec["args"])
                self.assertIn("--tools", crec["args"])
                self.assertIn("", crec["args"])

                # 4. OpenCode non-streaming JSON
                st_o, resp_o = _http_json(
                    url,
                    method="POST",
                    payload={
                        "model": "opencode-plan",
                        "stream": False,
                        "messages": [{"role": "user", "content": "Hi OpenCode"}],
                    },
                )
                self.assertEqual(st_o, 200)
                self.assertEqual(resp_o["choices"][0]["message"]["content"], "OpenCode mock reply")
                self.assertEqual(len(self.opencode_state.sessions_created), 1)
                self.assertEqual(self.opencode_state.messages[0][0], "ses_mock_1")
            finally:
                srv.stop()

    def test_tool_call_extraction_streaming_and_non_streaming(self) -> None:
        self._install_standard_shims()
        tools = [
            {
                "type": "function",
                "function": {
                    "name": "pinea_click",
                    "description": "Click normalized screen coordinates",
                    "parameters": {
                        "type": "object",
                        "properties": {"x": {"type": "integer"}, "y": {"type": "integer"}},
                        "required": ["x", "y"],
                    },
                },
            }
        ]
        cleaned, parsed = extract_tool_calls(
            'Look: <pinea_tool_call>{"name": "pinea_click", "arguments": {"x": 10, "y": 20}}</pinea_tool_call>'
        )
        self.assertEqual(cleaned, "Look:")
        self.assertEqual(len(parsed), 1)
        self.assertEqual(parsed[0]["function"]["name"], "pinea_click")
        self.assertEqual(json.loads(parsed[0]["function"]["arguments"]), {"x": 10, "y": 20})

        with mock.patch.dict(os.environ, {"PATH": self.shim_dir}):
            srv = PlanBridgeServer(listen="127.0.0.1", port=0, default_plan="chatgpt_plan")
            port = srv.start()
            try:
                url = f"http://127.0.0.1:{port}/v1/chat/completions"

                # Non-streaming
                code, body = _http_json(
                    url,
                    method="POST",
                    payload={
                        "model": "chatgpt-plan",
                        "stream": False,
                        "tools": tools,
                        "messages": [{"role": "user", "content": "TOOL_TEST"}],
                    },
                )
                self.assertEqual(code, 200)
                choice = body["choices"][0]
                self.assertEqual(choice["finish_reason"], "tool_calls")
                self.assertEqual(choice["message"]["content"], "Checking screen.")
                self.assertEqual(choice["message"]["tool_calls"][0]["function"]["name"], "pinea_click")
                self.assertEqual(
                    json.loads(choice["message"]["tool_calls"][0]["function"]["arguments"]),
                    {"x": 420, "y": 310},
                )

                # Streaming SSE
                st, chunks, done = _read_sse_events(
                    url,
                    {
                        "model": "chatgpt-plan",
                        "stream": True,
                        "tools": tools,
                        "messages": [{"role": "user", "content": "TOOL_TEST"}],
                    },
                )
                self.assertEqual(st, 200)
                self.assertTrue(done)
                streamed_text = "".join(c["choices"][0]["delta"].get("content", "") for c in chunks)
                streamed_tcs = [
                    tc
                    for c in chunks
                    for tc in (c["choices"][0]["delta"].get("tool_calls") or [])
                ]
                self.assertEqual(streamed_text.strip(), "Checking screen.")
                self.assertEqual(len(streamed_tcs), 1)
                self.assertEqual(streamed_tcs[0]["function"]["name"], "pinea_click")
                self.assertEqual(chunks[-1]["choices"][0]["finish_reason"], "tool_calls")
            finally:
                srv.stop()

    def test_client_disconnect_kills_subprocess_group(self) -> None:
        pid_file = os.path.join(self.tmpdir.name, "slow_codex.pid")
        slow_codex = f"""
import json, os, sys, time
if sys.argv[1:] == ["--version"]:
    print("codex-cli 0.99.0")
    sys.exit(0)
if sys.argv[1:] == ["login", "status"]:
    print("Logged in")
    sys.exit(0)
_ = sys.stdin.read()
with open({json.dumps(pid_file)}, "w") as fh:
    fh.write(str(os.getpid()))
print(json.dumps({{"type": "item.updated", "item": {{"id": "1", "type": "agent_message", "text": "part1"}}}}), flush=True)
time.sleep(30)
"""
        _write_shim(self.shim_dir, "codex", slow_codex)

        with mock.patch.dict(os.environ, {"PATH": self.shim_dir}):
            srv = PlanBridgeServer(listen="127.0.0.1", port=0, default_plan="chatgpt_plan")
            port = srv.start()
            try:
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5.0)
                payload = json.dumps(
                    {
                        "model": "chatgpt-plan",
                        "stream": True,
                        "messages": [{"role": "user", "content": "slow"}],
                    }
                )
                conn.request(
                    "POST",
                    "/v1/chat/completions",
                    body=payload,
                    headers={"Content-Type": "application/json"},
                )
                resp = conn.getresponse()
                self.assertEqual(resp.status, 200)

                deadline = time.monotonic() + 3.0
                while time.monotonic() < deadline and not os.path.exists(pid_file):
                    time.sleep(0.05)
                self.assertTrue(os.path.exists(pid_file))
                with open(pid_file, encoding="utf-8") as fh:
                    child_pid = int(fh.read().strip())

                # Close client response & socket while subprocess is still sleeping
                resp.close()
                conn.close()

                kill_deadline = time.monotonic() + 3.0
                alive = True
                while time.monotonic() < kill_deadline:
                    try:
                        os.kill(child_pid, 0)
                    except OSError:
                        alive = False
                        break
                    time.sleep(0.05)
                self.assertFalse(alive, f"subprocess {child_pid} should have been killed on disconnect")
            finally:
                srv.stop()

    def test_register_with_pinea_and_auto_register(self) -> None:
        pinea_state = _MockPineaState()
        pinea_srv = ThreadingHTTPServer(("127.0.0.1", 0), _make_pinea_handler(pinea_state))
        pinea_thread = threading.Thread(target=pinea_srv.serve_forever, daemon=True)
        pinea_thread.start()
        try:
            pinea_port = pinea_srv.server_address[1]
            device_url = f"http://127.0.0.1:{pinea_port}"
            res = register_with_pinea(device_url, 4099, "chatgpt_plan", "chatgpt-plan")
            self.assertTrue(res["ok"])
            self.assertEqual(res["local_ip"], "127.0.0.1")
            self.assertEqual(res["base_url"], "http://127.0.0.1:4099/v1")
            self.assertEqual(
                pinea_state.provider_configs[-1],
                {
                    "provider": "chatgpt_plan",
                    "base_url": "http://127.0.0.1:4099/v1",
                    "model": "chatgpt-plan",
                },
            )

            with mock.patch(
                "pinea_host.display_sender.discover_host",
                return_value="127.0.0.1",
            ):
                auto_res = auto_register_with_pinea(
                    4099,
                    "gemini_plan",
                    "gemini-plan",
                    http_port=pinea_port,
                )
                self.assertTrue(auto_res["ok"])
                self.assertEqual(pinea_state.provider_configs[-1]["provider"], "gemini_plan")

            with mock.patch("pinea_host.display_sender.discover_host", return_value=None):
                with self.assertRaises(PlanBridgeError):
                    auto_register_with_pinea(4099, "chatgpt_plan", http_port=pinea_port)
        finally:
            pinea_srv.shutdown()
            pinea_srv.server_close()
            pinea_thread.join(timeout=2.0)

    def test_cli_plan_bridge_check_json(self) -> None:
        self._install_standard_shims()
        buf = io.StringIO()
        with mock.patch.dict(os.environ, {"PATH": self.shim_dir}):
            with redirect_stdout(buf):
                rc = cli_main(
                    [
                        "plan-bridge",
                        "--check",
                        "--json",
                        "--opencode-url",
                        self.opencode_url,
                    ]
                )
        self.assertEqual(rc, 0)
        parsed = json.loads(buf.getvalue())
        self.assertTrue(parsed["ok"])
        self.assertEqual(parsed["default_plan"], "chatgpt_plan")
        self.assertTrue(parsed["plans"]["chatgpt_plan"]["ready"])


if __name__ == "__main__":
    unittest.main()
