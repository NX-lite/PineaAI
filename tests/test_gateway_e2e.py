"""End-to-end integration tests for the FastAPI hardware gateway and config."""

from __future__ import annotations

import base64
import io
import json
import os
import re
import sys
import threading
import unittest
from pathlib import Path

import httpx
from fastapi.testclient import TestClient
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockAudioIO, MockASR, MockTTS, VoicePipeline  # noqa: E402


class _MockCoreAsyncTransport(httpx.AsyncBaseTransport):
    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        if request.url.path == "/events":
            sse_payload = (
                "event: message.delta\n"
                'data: {"session_id":"sess-1","run_id":"run-1","delta":"你好"}\n\n'
                "event: message.done\n"
                'data: {"session_id":"sess-1","run_id":"run-1","text":"你好世界"}\n\n'
            ).encode("utf-8")
            return httpx.Response(200, content=sse_payload, headers={"Content-Type": "text/event-stream"})
        return httpx.Response(404)


class TestGatewayE2E(unittest.TestCase):
    def setUp(self) -> None:
        self.core_requests: list[tuple[str, str, bytes]] = []
        self.provider_state: dict[str, object] = {
            "provider": "openai",
            "model": "gpt-4o-mini",
            "base_url": "https://api.openai.com/v1",
            "has_api_key": False,
            "api_key_hint": "",
            "ready": False,
            "reason": "missing api_key",
            "presets": {
                "chatgpt_plan": {"base_url": "http://127.0.0.1:4099/v1", "model": "gpt-5.3-codex"},
                "gemini_plan": {"base_url": "http://127.0.0.1:4099/v1", "model": "gemini-2.5-pro"},
            },
            "detected_clis": ["codex", "gemini"],
        }

        def core_handler(request: httpx.Request) -> httpx.Response:
            self.core_requests.append((request.method, request.url.path, request.content))
            if request.url.path == "/health":
                return httpx.Response(
                    200,
                    json={
                        "status": "ok",
                        "provider": self.provider_state["provider"],
                        "model": self.provider_state["model"],
                        "llm_ready": self.provider_state["ready"],
                    },
                )
            if request.url.path == "/config/provider" and request.method == "GET":
                return httpx.Response(200, json=self.provider_state)
            if request.url.path == "/config/provider" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                provider = str(body.get("provider") or self.provider_state["provider"])
                model = str(body.get("model") or self.provider_state["model"])
                base_url = str(body.get("base_url") or self.provider_state["base_url"])
                api_key = str(body.get("api_key") or "")
                is_plan = provider in ("chatgpt_plan", "gemini_plan", "claude_plan", "opencode")
                ready = bool(is_plan or api_key or self.provider_state["has_api_key"])
                self.provider_state.update(
                    {
                        "provider": provider,
                        "model": model,
                        "base_url": base_url,
                        "has_api_key": bool(api_key or self.provider_state["has_api_key"]),
                        "api_key_hint": (f"...{api_key[-4:]}" if len(api_key) >= 4 else self.provider_state["api_key_hint"]),
                        "ready": ready,
                        "reason": "ok" if ready else "missing api_key",
                    }
                )
                return httpx.Response(200, json=self.provider_state)
            if request.url.path == "/sessions" and request.method == "POST":
                return httpx.Response(200, json={"id": "sess-auto-1", "title": "Pinea Web Session"})
            if request.url.path == "/sessions/sess-auto-1/messages" and request.method == "POST":
                return httpx.Response(202, json={"run_id": "run-42", "session_id": "sess-auto-1"})
            if request.url.path == "/estop" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                return httpx.Response(200, json={"ok": True, "estop": body["active"]})
            if request.url.path == "/permissions/perm-9" and request.method == "POST":
                return httpx.Response(200, json={"ok": True})
            return httpx.Response(404)

        self.cfg = load_config(mock=True)
        self.estop = EStopController(initial_active=False, core_url=self.cfg.core_url)
        self.mock_hid = MockHIDBackend()
        self.hid_mgr = HIDManager(
            self.cfg.hid,
            estop=self.estop,
            backends={"mock": self.mock_hid},
        )
        self.video_mgr = VideoManager(
            self.cfg.video,
            sources={"mock": MockVideoSource(width=640, height=480)},
        )
        self.audio_io = MockAudioIO()
        self.tts = MockTTS()
        self.voice = VoicePipeline(
            self.cfg.voice,
            estop=self.estop,
            audio_io=self.audio_io,
            asr=MockASR(),
            tts=self.tts,
        )
        self.app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video_mgr,
            hid_manager=self.hid_mgr,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(core_handler),
            core_async_transport=_MockCoreAsyncTransport(),
        )
        self.client = TestClient(self.app)

    def tearDown(self) -> None:
        self.voice.stop()
        self.hid_mgr.close()
        self.video_mgr.stop()

    def test_config_env_expansion(self) -> None:
        os.environ["PINEA_TEST_KEY"] = "secret-from-env"
        try:
            tmp_yaml = Path("/tmp/pinea_test_cfg.yaml")
            tmp_yaml.write_text(
                "llm:\n  provider: chatgpt_plan\n  api_key: ${PINEA_TEST_KEY}\n  model: ${MISSING_VAR:-qwen-vl}\ncore:\n  listen: 0.0.0.0:4096\n",
                encoding="utf-8",
            )
            cfg = load_config(tmp_yaml)
            self.assertEqual(cfg.llm.provider, "chatgpt_plan")
            self.assertEqual(cfg.llm.api_key, "secret-from-env")
            self.assertEqual(cfg.llm.model, "qwen-vl")
            self.assertEqual(cfg.core_url, "http://127.0.0.1:4096")
            self.assertEqual(load_config(mock=True).llm.provider, "openai")
        finally:
            os.environ.pop("PINEA_TEST_KEY", None)
            Path("/tmp/pinea_test_cfg.yaml").unlink(missing_ok=True)

    def test_index_and_status(self) -> None:
        home = self.client.get("/")
        self.assertEqual(home.status_code, 200)
        self.assertIn("PineaCAM Web Companion", home.text)
        self.assertIn("sameOptions", home.text)
        self.assertIn("scheduleVideoReconnect", home.text)
        self.assertIn("native-usb-banner", home.text)
        self.assertIn("badge-epoch", home.text)
        self.assertIn("badge-baseline", home.text)
        self.assertNotIn("usb-display-banner", home.text)
        self.assertNotIn("pinea-host display --host", home.text)
        self.assertIn("模型 / 订阅 Plan 接入", home.text)
        for preset in ("chatgpt_plan", "gemini_plan", "claude_plan", "opencode", "gemini_api", "openai"):
            self.assertIn(preset, home.text)
        self.assertIn("保存并切换", home.text)
        self.assertIn("/api/v1/config/provider", home.text)
        self.assertIn("provider.updated", home.text)
        self.assertIn("isProviderCardFocused", home.text)

        st = self.client.get("/api/v1/status")
        self.assertEqual(st.status_code, 200)
        data = st.json()
        self.assertTrue(data["ok"])
        self.assertEqual(data["mode"], "chat")
        self.assertFalse(data["estop"])
        self.assertEqual(data["video_source"], "mock")
        self.assertFalse(data["gud_connected"])
        self.assertFalse(data["usb_display_connected"])
        self.assertEqual(data["hid_backend"], "mock")
        self.assertEqual(
            data["hid_viewport"],
            {"x": 0.0, "y": 0.0, "w": 1.0, "h": 1.0, "active": False, "monitor_name": ""},
        )
        self.assertTrue(data["core_online"])
        self.assertEqual(data["llm_provider"], "openai")
        self.assertEqual(data["llm_model"], "gpt-4o-mini")
        self.assertFalse(data["llm_ready"])
        self.assertIn("rss", data["memory_mb"])
        self.assertEqual(data["width"], 640)
        self.assertEqual(data["height"], 480)

    def test_video_snapshot_and_mjpeg_stream(self) -> None:
        snap = self.client.get("/api/v1/video/snapshot")
        self.assertEqual(snap.status_code, 200)
        self.assertEqual(snap.headers["content-type"], "image/jpeg")
        self.assertEqual(snap.headers["X-Frame-Width"], "640")
        self.assertEqual(snap.headers["X-Frame-Height"], "480")
        self.assertEqual(snap.headers["X-Video-Source"], "mock")
        with Image.open(io.BytesIO(snap.content)) as img:
            self.assertEqual(img.size, (640, 480))

        snap_json = self.client.get("/api/v1/video/snapshot?format=json")
        self.assertEqual(snap_json.status_code, 200)
        payload = snap_json.json()
        decoded = base64.b64decode(payload["image_b64"])
        self.assertTrue(decoded.startswith(b"\xff\xd8"))
        self.assertEqual(payload["width"], 640)
        self.assertEqual(payload["height"], 480)
        self.assertEqual(payload["source"], "mock")

        with self.client.stream("GET", "/api/v1/video/stream?fps=10&max_frames=2") as resp:
            self.assertEqual(resp.status_code, 200)
            self.assertIn("multipart/x-mixed-replace", resp.headers["content-type"])
            body = b"".join(resp.iter_bytes())
            self.assertEqual(body.count(b"--frame\r\n"), 2)
            self.assertIn(b"Content-Type: image/jpeg", body)

    def test_hid_actions_and_estop_423(self) -> None:
        actions = [
            {"action": "move_abs", "x": 120, "y": 340},
            {"action": "move_rel", "dx": 10, "dy": -5},
            {"action": "click", "x": 500, "y": 500, "button": "left"},
            {"action": "double_click", "x": 500, "y": 500, "button": "left"},
            {"action": "drag", "x1": 100, "y1": 100, "x2": 300, "y2": 300, "button": "left", "steps": 6},
            {"action": "scroll", "dx": 0, "dy": -3, "x": 500, "y": 500},
            {"action": "type", "text": "hello"},
            {"action": "hotkey", "keys": ["ctrl", "c"]},
            {"action": "release_all"},
        ]
        for body in actions:
            res = self.client.post("/api/v1/hid/action", json=body)
            self.assertEqual(res.status_code, 200, msg=f"Failed action {body}: {res.text}")
            self.assertEqual(res.json(), {"ok": True, "backend": "mock"})

        # Engage E-Stop
        es = self.client.post("/api/v1/estop", json={"active": True, "reason": "ui_abort"})
        self.assertEqual(es.status_code, 200)
        self.assertEqual(es.json(), {"ok": True, "estop": True})
        self.assertTrue(any(path == "/estop" for _m, path, _b in self.core_requests))

        blocked = self.client.post("/api/v1/hid/action", json={"action": "click", "x": 10, "y": 10})
        self.assertEqual(blocked.status_code, 423)
        self.assertEqual(blocked.json(), {"ok": False, "error": "estop_active"})

        # Clear E-Stop and retry
        self.client.post("/api/v1/estop", json={"active": False, "reason": "clear"})
        ok = self.client.post("/api/v1/hid/action", json={"action": "click", "x": 10, "y": 10})
        self.assertEqual(ok.status_code, 200)

    def test_mode_voice_chat_and_sse_proxy(self) -> None:
        mode_res = self.client.post(
            "/api/v1/mode",
            json={"mode": "remote", "video_source": "mock", "hid_backend": "mock"},
        )
        self.assertEqual(mode_res.status_code, 200)
        self.assertEqual(mode_res.json()["mode"], "remote")

        speak_res = self.client.post("/api/v1/voice/speak", json={"text": "测试语音播报。", "interrupt": True})
        self.assertEqual(speak_res.status_code, 200)
        self.assertTrue(speak_res.json()["ok"])

        chat_res = self.client.post(
            "/api/v1/chat/send",
            json={"text": "请帮我检查当前屏幕内容", "session_id": "", "source": "web"},
        )
        self.assertEqual(chat_res.status_code, 200)
        chat_data = chat_res.json()
        self.assertTrue(chat_data["ok"])
        self.assertEqual(chat_data["session_id"], "sess-auto-1")
        self.assertEqual(chat_data["run_id"], "run-42")

        perm_res = self.client.post("/api/v1/permissions/perm-9", json={"approved": True, "reason": "ok"})
        self.assertEqual(perm_res.status_code, 200)

        with self.client.stream("GET", "/api/v1/chat/events") as sse_resp:
            self.assertEqual(sse_resp.status_code, 200)
            body = b"".join(sse_resp.iter_bytes()).decode("utf-8")
            self.assertIn("event: message.delta", body)
            self.assertIn("你好世界", body)

    def test_hid_validation_rejects_nan_inf_oob_and_excess_steps(self) -> None:
        # Raw JSON with NaN / Infinity
        for raw in (
            '{"action":"move_abs","x":NaN,"y":100}',
            '{"action":"move_abs","x":100,"y":Infinity}',
        ):
            res = self.client.post(
                "/api/v1/hid/action",
                content=raw,
                headers={"Content-Type": "application/json"},
            )
            self.assertEqual(res.status_code, 400, msg=raw)

        # Out-of-range coordinates
        for payload in (
            {"action": "move_abs", "x": -1, "y": 500},
            {"action": "move_abs", "x": 500, "y": 1001},
            {"action": "click", "x": 1000.5, "y": 10},
            {"action": "drag", "x1": 0, "y1": 0, "x2": 100, "y2": 100, "steps": 201},
            {"action": "drag", "x1": 0, "y1": 0, "x2": 100, "y2": 100, "steps": 0},
        ):
            res = self.client.post("/api/v1/hid/action", json=payload)
            self.assertEqual(res.status_code, 400, msg=f"Expected 400 for {payload}, got {res.status_code}")

    def test_request_body_size_cap_413(self) -> None:
        oversized = b'{"action":"type","text":"' + (b"a" * (4 * 1024 * 1024 + 64)) + b'"}'
        res = self.client.post(
            "/api/v1/hid/action",
            content=oversized,
            headers={"Content-Type": "application/json"},
        )
        self.assertEqual(res.status_code, 413)
        self.assertEqual(res.json()["error"], "request_body_too_large")

        oversized_chat = b'{"text":"hi","image_b64":"' + (b"A" * (4 * 1024 * 1024 + 64)) + b'"}'
        res_chat = self.client.post(
            "/api/v1/chat/send",
            content=oversized_chat,
            headers={"Content-Type": "application/json"},
        )
        self.assertEqual(res_chat.status_code, 413)

    def test_config_safety_patterns_compile_as_regex(self) -> None:
        cfg = load_config(mock=True)
        for pattern in cfg.safety.blocked_bash_patterns:
            re.compile(pattern)
        self.assertTrue(any(re.search(p, ":(){ :|:& };:") for p in cfg.safety.blocked_bash_patterns))
        self.assertTrue(any(re.search(p, "rm -rf /*") for p in cfg.safety.blocked_bash_patterns))

    def test_concurrent_ensure_session_creates_single_session(self) -> None:
        state = self.app.state.pinea
        results: list[str] = []
        lock = threading.Lock()
        barrier = threading.Barrier(4)

        def worker() -> None:
            barrier.wait()
            sid = state.ensure_session("")
            with lock:
                results.append(sid)

        threads = [threading.Thread(target=worker) for _ in range(4)]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=3.0)

        self.assertEqual(results, ["sess-auto-1"] * 4)
        session_posts = [1 for m, p, _b in self.core_requests if m == "POST" and p == "/sessions"]
        self.assertEqual(len(session_posts), 1)

    def test_hid_viewport_endpoint_and_status(self) -> None:
        set_res = self.client.post(
            "/api/v1/hid/viewport",
            json={"x": 0.5, "y": 0.0, "w": 0.5, "h": 1.0, "monitor_name": "DISPLAY2"},
        )
        self.assertEqual(set_res.status_code, 200)
        expected_vp = {
            "x": 0.5,
            "y": 0.0,
            "w": 0.5,
            "h": 1.0,
            "active": True,
            "monitor_name": "DISPLAY2",
        }
        self.assertEqual(set_res.json(), {"ok": True, "viewport": expected_vp})

        st = self.client.get("/api/v1/status")
        self.assertEqual(st.status_code, 200)
        self.assertEqual(st.json()["hid_viewport"], expected_vp)

        self.mock_hid.events.clear()
        act_res = self.client.post("/api/v1/hid/action", json={"action": "click", "x": 500, "y": 500})
        self.assertEqual(act_res.status_code, 200)
        self.assertAlmostEqual(self.mock_hid.events[0]["x"], 750.0)
        self.assertAlmostEqual(self.mock_hid.events[0]["y"], 500.0)

        reset_res = self.client.post("/api/v1/hid/viewport", json={"reset": True})
        self.assertEqual(reset_res.status_code, 200)
        self.assertEqual(
            reset_res.json(),
            {
                "ok": True,
                "viewport": {"x": 0.0, "y": 0.0, "w": 1.0, "h": 1.0, "active": False, "monitor_name": ""},
            },
        )
        self.assertFalse(self.client.get("/api/v1/status").json()["hid_viewport"]["active"])

        for raw in (
            '{"x":NaN,"y":0,"w":0.5,"h":0.5}',
            '{"x":0,"y":Infinity,"w":0.5,"h":0.5}',
        ):
            bad_raw = self.client.post(
                "/api/v1/hid/viewport",
                content=raw,
                headers={"Content-Type": "application/json"},
            )
            self.assertEqual(bad_raw.status_code, 400, msg=raw)

        for invalid in (
            {"x": 0.0, "y": 0.0, "w": 0.0, "h": 1.0},
            {"x": 0.5, "y": 0.0, "w": 0.51, "h": 1.0},
            {"x": 1.0, "y": 0.0, "w": 0.5, "h": 1.0},
            {"x": 0.0, "y": 0.0, "w": 0.5},
        ):
            bad = self.client.post("/api/v1/hid/viewport", json=invalid)
            self.assertEqual(bad.status_code, 400, msg=f"Expected 400 for {invalid}")

    def test_provider_config_proxy_status_and_offline_503(self) -> None:
        get_res = self.client.get("/api/v1/config/provider")
        self.assertEqual(get_res.status_code, 200)
        self.assertEqual(get_res.json()["provider"], "openai")
        self.assertFalse(get_res.json()["ready"])

        post_res = self.client.post(
            "/api/v1/config/provider",
            json={
                "provider": "chatgpt_plan",
                "model": "gpt-5.3-codex",
                "base_url": "http://192.168.1.50:4099/v1",
                "api_key": "",
            },
        )
        self.assertEqual(post_res.status_code, 200)
        updated = post_res.json()
        self.assertEqual(updated["provider"], "chatgpt_plan")
        self.assertEqual(updated["model"], "gpt-5.3-codex")
        self.assertTrue(updated["ready"])

        st = self.client.get("/api/v1/status")
        self.assertEqual(st.status_code, 200)
        st_data = st.json()
        self.assertEqual(st_data["llm_provider"], "chatgpt_plan")
        self.assertEqual(st_data["llm_model"], "gpt-5.3-codex")
        self.assertTrue(st_data["llm_ready"])

        # Offline core-go returns 503 for provider endpoints and graceful status fallback.
        def offline_handler(request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError("core offline", request=request)

        offline_app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video_mgr,
            hid_manager=self.hid_mgr,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(offline_handler),
        )
        offline_client = TestClient(offline_app)
        self.assertEqual(offline_client.get("/api/v1/config/provider").status_code, 503)
        self.assertEqual(
            offline_client.post("/api/v1/config/provider", json={"provider": "chatgpt_plan"}).status_code,
            503,
        )
        offline_status = offline_client.get("/api/v1/status").json()
        self.assertFalse(offline_status["core_online"])
        self.assertEqual(offline_status["llm_provider"], "openai")
        self.assertFalse(offline_status["llm_ready"])


if __name__ == "__main__":
    unittest.main()
