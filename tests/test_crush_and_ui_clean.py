"""Unit tests for stateless /mcp endpoint, OpenBMB VoxCPM2 auto-config, and clean tool UI filtering."""

from __future__ import annotations

import base64
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import httpx
from fastapi.testclient import TestClient
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import auto_configure_openbmb_tts, load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.ui.app_ui import sanitize_assistant_text  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


class TestMCPGatewayAndStatus(unittest.TestCase):
    def setUp(self) -> None:
        self.cfg = load_config(mock=True)
        self.estop = EStopController(initial_active=False, core_url=self.cfg.core_url)
        self.mock_hid = MockHIDBackend()
        self.hid_mgr = HIDManager(self.cfg.hid, estop=self.estop, backends={"mock": self.mock_hid})
        self.video_mgr = VideoManager(
            self.cfg.video,
            sources={"mock": MockVideoSource(width=640, height=480)},
        )
        self.tts = MockTTS()
        self.voice = VoicePipeline(
            self.cfg.voice,
            estop=self.estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=self.tts,
        )

        def core_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(
                    200,
                    json={
                        "status": "ok",
                        "provider": "openbmb",
                        "model": "MiniCPM-V-4.7-1B",
                        "llm_ready": True,
                        "agent_backend": "crush",
                        "crush_ready": True,
                    },
                )
            if request.url.path == "/estop":
                return httpx.Response(200, json={"ok": True})
            return httpx.Response(404)

        self.app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video_mgr,
            hid_manager=self.hid_mgr,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(core_handler),
        )
        self.client = TestClient(self.app)

    def tearDown(self) -> None:
        self.voice.stop()
        self.hid_mgr.close()
        self.video_mgr.stop()

    def test_status_exposes_agent_backend_and_crush_ready(self) -> None:
        res = self.client.get("/api/v1/status")
        self.assertEqual(res.status_code, 200)
        data = res.json()
        self.assertTrue(data["core_online"])
        self.assertEqual(data["agent_backend"], "crush")
        self.assertTrue(data["crush_ready"])

    def test_mcp_initialize_notifications_and_tools_list(self) -> None:
        init_res = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 1,
                "method": "initialize",
                "params": {"protocolVersion": "2024-11-05"},
            },
        )
        self.assertEqual(init_res.status_code, 200)
        init_body = init_res.json()
        self.assertEqual(init_body["id"], 1)
        self.assertEqual(init_body["result"]["protocolVersion"], "2024-11-05")
        self.assertEqual(init_body["result"]["serverInfo"]["name"], "pinea-hw")
        self.assertIn("tools", init_body["result"]["capabilities"])

        notif_res = self.client.post(
            "/mcp",
            json={"jsonrpc": "2.0", "method": "notifications/initialized"},
        )
        self.assertEqual(notif_res.status_code, 202)

        list_res = self.client.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
        )
        self.assertEqual(list_res.status_code, 200)
        tools = list_res.json()["result"]["tools"]
        names = [t["name"] for t in tools]
        self.assertEqual(names, ["capture_screen", "hid_action", "speak", "estop"])

    def test_mcp_tools_call_capture_hid_speak_and_estop_block(self) -> None:
        cap_res = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 10,
                "method": "tools/call",
                "params": {"name": "capture_screen", "arguments": {}},
            },
        )
        self.assertEqual(cap_res.status_code, 200)
        cap_result = cap_res.json()["result"]
        self.assertFalse(cap_result["isError"])
        self.assertEqual(cap_result["content"][0]["type"], "text")
        self.assertEqual(cap_result["content"][0]["text"], "Captured 640x480 from mock")
        img_item = cap_result["content"][1]
        self.assertEqual(img_item["type"], "image")
        self.assertEqual(img_item["mimeType"], "image/jpeg")
        with Image.open(io.BytesIO(base64.b64decode(img_item["data"]))) as im:
            self.assertEqual(im.size, (640, 480))

        self.mock_hid.events.clear()
        hid_res = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 11,
                "method": "tools/call",
                "params": {
                    "name": "hid_action",
                    "arguments": {"action": "click", "x": 400, "y": 300, "button": "left"},
                },
            },
        )
        self.assertEqual(hid_res.status_code, 200)
        self.assertFalse(hid_res.json()["result"]["isError"])
        self.assertEqual(len(self.mock_hid.events), 1)
        self.assertEqual(self.mock_hid.events[0]["action"], "click")

        speak_res = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 12,
                "method": "tools/call",
                "params": {"name": "speak", "arguments": {"text": "你好松果"}},
            },
        )
        self.assertEqual(speak_res.status_code, 200)
        self.assertFalse(speak_res.json()["result"]["isError"])

        estop_on = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 13,
                "method": "tools/call",
                "params": {"name": "estop", "arguments": {"active": True}},
            },
        )
        self.assertEqual(estop_on.status_code, 200)
        self.assertTrue(self.estop.is_active())

        blocked = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 14,
                "method": "tools/call",
                "params": {"name": "hid_action", "arguments": {"action": "click", "x": 100, "y": 100}},
            },
        )
        self.assertEqual(blocked.status_code, 200)
        self.assertTrue(blocked.json()["result"]["isError"])
        self.assertIn("estop_active", blocked.json()["result"]["content"][0]["text"])

        estop_lock = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 15,
                "method": "tools/call",
                "params": {"name": "estop", "arguments": {}},
            },
        )
        self.assertEqual(estop_lock.status_code, 200)
        self.assertTrue(self.estop.is_active())

        estop_clear = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 16,
                "method": "tools/call",
                "params": {"name": "estop", "arguments": {"active": False}},
            },
        )
        self.assertEqual(estop_clear.status_code, 200)
        self.assertFalse(self.estop.is_active())

    def test_mcp_jsonrpc_errors(self) -> None:
        unknown_method = self.client.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 20, "method": "resources/list", "params": {}},
        )
        self.assertEqual(unknown_method.status_code, 200)
        self.assertEqual(unknown_method.json()["error"]["code"], -32601)

        bad_params = self.client.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 21, "method": "tools/call", "params": {"name": "speak", "arguments": {}}},
        )
        self.assertEqual(bad_params.status_code, 200)
        self.assertEqual(bad_params.json()["error"]["code"], -32602)

        unknown_tool = self.client.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 22, "method": "tools/call", "params": {"name": "nonexistent"}},
        )
        self.assertEqual(unknown_tool.status_code, 200)
        self.assertEqual(unknown_tool.json()["error"]["code"], -32602)


class TestOpenBMBVoxCPMAutoConfig(unittest.TestCase):
    def test_picks_openbmb_live_and_skips_map_device_only(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            data_dir = Path(tmp)
            # Only map_device -> must skip.
            (data_dir / "accounts.json").write_text(
                json.dumps(
                    {
                        "active_id": "import_openbmb_device",
                        "accounts": [
                            {
                                "id": "import_openbmb_device",
                                "provider": "openbmb",
                                "auth_mode": "map_device",
                                "api_key": "map-dev-token",
                                "base_url": "https://api.modelbest.cn/v1",
                            }
                        ],
                    }
                ),
                encoding="utf-8",
            )
            cfg_skip = load_config(mock=False)
            cfg_skip.voice.tts_provider = "melotts_npu"
            self.assertFalse(auto_configure_openbmb_tts(cfg_skip, str(data_dir)))
            self.assertEqual(cfg_skip.voice.tts_provider, "melotts_npu")

            # Add openbmb_live -> must pick openbmb_live and configure VoxCPM2.
            (data_dir / "accounts.json").write_text(
                json.dumps(
                    {
                        "active_id": "import_openbmb_device",
                        "accounts": [
                            {
                                "id": "import_openbmb_device",
                                "provider": "openbmb",
                                "auth_mode": "map_device",
                                "api_key": "map-dev-token",
                                "base_url": "https://api.modelbest.cn/v1",
                            },
                            {
                                "id": "openbmb_other",
                                "provider": "openbmb",
                                "auth_mode": "api_key",
                                "api_key": "sk-other",
                                "base_url": "https://custom.modelbest.cn/v1",
                            },
                            {
                                "id": "openbmb_live",
                                "provider": "openbmb",
                                "auth_mode": "api_key",
                                "api_key": "sk-personal-live",
                                "base_url": "",
                            },
                        ],
                    }
                ),
                encoding="utf-8",
            )
            cfg_live = load_config(mock=False)
            cfg_live.voice.tts_provider = "melotts_npu"
            self.assertTrue(auto_configure_openbmb_tts(cfg_live, str(data_dir)))
            self.assertEqual(cfg_live.voice.tts_provider, "openbmb_voxcpm")
            self.assertEqual(cfg_live.voice.tts_api_key, "sk-personal-live")
            self.assertEqual(cfg_live.voice.tts_base_url, "https://api.modelbest.cn/v1")
            self.assertEqual(cfg_live.voice.tts_model, "VoxCPM2")

            # Mock mode must never override mock TTS.
            cfg_mock = load_config(mock=True)
            self.assertFalse(auto_configure_openbmb_tts(cfg_mock, str(data_dir)))
            self.assertEqual(cfg_mock.voice.tts_provider, "mock")

    def test_toggle_voice_engine_selects_openbmb_voxcpm(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            data_dir = Path(tmp)
            (data_dir / "accounts.json").write_text(
                json.dumps(
                    {
                        "active_id": "openbmb_live",
                        "accounts": [
                            {
                                "id": "openbmb_live",
                                "provider": "openbmb",
                                "auth_mode": "api_key",
                                "api_key": "sk-personal-live",
                                "base_url": "https://api.modelbest.cn/v1",
                            }
                        ],
                    }
                ),
                encoding="utf-8",
            )
            cfg = load_config(mock=False)
            cfg.core.data_dir = str(data_dir)
            cfg.voice.asr_provider = "mock"
            cfg.voice.tts_provider = "mock"
            estop = EStopController(initial_active=False)
            video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
            hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
            voice = VoicePipeline(
                cfg.voice,
                llm_config=cfg.llm,
                estop=estop,
                audio_io=MockAudioIO(),
                asr=MockASR(),
                tts=MockTTS(),
            )
            # Simulate NPU provider names so _toggle_voice_engine transitions NPU -> cloud.
            voice._asr.name = "sensevoice_npu"
            voice._tts.name = "melotts_npu"
            ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=False, headless=True)
            try:
                with mock.patch.object(ui, "_run_hw_action", side_effect=lambda _lbl, fn: fn()):
                    ui._toggle_voice_engine()
                self.assertEqual(voice.tts_provider_name, "openbmb_voxcpm")
                self.assertEqual(ui._status_banner, "语音切换为云端 OpenBMB VoxCPM2")
            finally:
                ui.stop()
                voice.stop()
                hid.close()
                video.stop()


class TestSanitizeAndCleanToolUI(unittest.TestCase):
    def test_sanitize_assistant_text_complete_and_streaming(self) -> None:
        raw = "先看一下。<tool_call><function=list_files><parameter=path>/</parameter></function></tool_call>完成。"
        self.assertEqual(sanitize_assistant_text(raw, streaming=False), "先看一下。完成。")
        self.assertEqual(
            sanitize_assistant_text("<think>internal</think>你好<pinea_tool_call>{}</pinea_tool_call>"),
            "你好",
        )
        self.assertEqual(
            sanitize_assistant_text("好的<|tool_call_start|>call:bash{}<|tool_call_end|>结束"),
            "好的结束",
        )
        self.assertEqual(sanitize_assistant_text("结果<tool_call><function=list_files", streaming=True), "结果")
        self.assertEqual(sanitize_assistant_text("结果<function=bash", streaming=True), "结果")
        self.assertEqual(sanitize_assistant_text("结果<parameter=cmd", streaming=True), "结果")
        self.assertEqual(sanitize_assistant_text("结果<th", streaming=True), "结果")
        self.assertEqual(sanitize_assistant_text("3 < 5 成立", streaming=True), "3 < 5 成立")

    def test_dispatch_sse_filters_xml_and_isolates_tool_events(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=True, headless=True)
        fed_deltas: list[str] = []
        try:
            with mock.patch.object(voice, "feed_stream_delta", side_effect=lambda d: fed_deltas.append(d) or []):
                with mock.patch.object(voice, "finish_stream", return_value=[]):
                    chunks = [
                        "你好。",
                        "<tool_call>",
                        "<function=list_files>",
                        "<parameter=path>/</parameter>",
                        "</function>",
                        "</tool_call>",
                        "结果如下。",
                    ]
                    for ch in chunks:
                        ui._dispatch_sse_event("message.delta", json.dumps({"delta": ch}))

                    self.assertNotIn("<tool_call", ui._streaming_text)
                    self.assertNotIn("list_files", ui._streaming_text)
                    joined_tts = "".join(fed_deltas)
                    self.assertEqual(joined_tts, "你好。结果如下。")
                    self.assertNotIn("<", joined_tts)
                    self.assertNotIn("function=", joined_tts)

                    ui._dispatch_sse_event("tool.start", json.dumps({"tool": "capture_screen"}))
                    self.assertEqual(ui._status_banner, "正在查看画面...")
                    ui._dispatch_sse_event("tool.start", json.dumps({"tool": "list_files"}))
                    self.assertEqual(ui._status_banner, "正在查看文件...")
                    ui._dispatch_sse_event("tool.start", json.dumps({"tool": "bash"}))
                    self.assertEqual(ui._status_banner, "正在执行命令...")
                    ui._dispatch_sse_event("tool.start", json.dumps({"tool": "hid_action"}))
                    self.assertEqual(ui._status_banner, "正在操作键鼠...")
                    ui._dispatch_sse_event("tool.end", json.dumps({"tool": "hid_action", "ok": True}))
                    self.assertEqual(ui._status_banner, "操作完成")

                    # No tool messages polluted self.messages.
                    self.assertFalse(any(m.role == "tool" for m in ui.messages))

                    ui._dispatch_sse_event(
                        "message.done",
                        json.dumps(
                            {
                                "text": "你好。<tool_call><function=list_files><parameter=path>/</parameter></function></tool_call>结果如下。"
                            }
                        ),
                    )
                    self.assertEqual(ui._status_banner, "")
                    self.assertEqual(ui.messages[-1].role, "assistant")
                    self.assertEqual(ui.messages[-1].text, "你好。结果如下。")

                    # Pure tool-call message.done must not append empty assistant bubble.
                    count_before = len(ui.messages)
                    ui._dispatch_sse_event(
                        "message.done",
                        json.dumps({"text": "<tool_call><function=bash><parameter=cmd>ls</parameter></function></tool_call>"}),
                    )
                    self.assertEqual(len(ui.messages), count_before)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_index_html_has_backend_pill_and_tool_sanitization(self) -> None:
        html_path = Path(__file__).resolve().parents[1] / "device-app" / "pinea_hw" / "gateway" / "static" / "index.html"
        html = html_path.read_text(encoding="utf-8")
        self.assertIn("badge-backend", html)
        self.assertIn("Crush Go", html)
        self.assertIn("Core Go", html)
        self.assertIn("sanitizeAssistantText", html)
        self.assertIn('createElement("details")', html)
        self.assertIn('createElement("summary")', html)
        self.assertNotIn("调用工具:", html)


if __name__ == "__main__":
    unittest.main()
