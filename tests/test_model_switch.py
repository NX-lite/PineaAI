"""Unit tests for 1-click touchscreen model switching, Tab 3 layout, and gateway model proxy."""

from __future__ import annotations

import json
import sys
import time
import unittest
from pathlib import Path
from typing import Any
from unittest import mock

import httpx
from fastapi.testclient import TestClient
from PIL import ImageDraw

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockAudioIO, MockASR, MockTTS, VoicePipeline  # noqa: E402


def _rects_overlap(a, b) -> bool:
    return not (a.x + a.w <= b.x or b.x + b.w <= a.x or a.y + a.h <= b.y or b.y + b.h <= a.y)


class TestTouchscreenModelSwitch(unittest.TestCase):
    def _make_ui(self, handler) -> tuple[PineaUI, VideoManager, HIDManager, VoicePipeline]:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        ui = PineaUI(
            config=cfg,
            estop=estop,
            video=video,
            hid=hid,
            voice=voice,
            core_transport=httpx.MockTransport(handler),
            mock=True,
            headless=True,
        )
        return ui, video, hid, voice

    @staticmethod
    def _tap_region(ui: PineaUI, label: str) -> None:
        region = next(r for r in ui._hit_regions if r.label == label)
        x, y = region.rect.center
        ui.display.inject_touch(x, y, True)
        img1 = ui.step()
        if img1 is not None:
            img1.close()
        ui.display.inject_touch(0, 0, False)
        img2 = ui.step()
        if img2 is not None:
            img2.close()

    @staticmethod
    def _render_and_capture_texts(ui: PineaUI) -> list[str]:
        texts: list[str] = []
        orig_text = ImageDraw.ImageDraw.text

        def capture_text(self_draw, xy, text, *args, **kwargs):
            texts.append(str(text))
            return orig_text(self_draw, xy, text, *args, **kwargs)

        with mock.patch.object(ImageDraw.ImageDraw, "text", capture_text):
            img = ui.step()
            if img is not None:
                img.close()
        return texts

    def test_tab3_switch_model_picker_presets_row_model_and_banner(self) -> None:
        posted_models: list[tuple[str, dict[str, Any]]] = []
        state: dict[str, Any] = {
            "active_id": "openbmb-live",
            "provider": "openbmb",
            "model": "MiniCPM-V-4.7-35B-A3B",
            "accounts": [
                {
                    "id": "openbmb-live",
                    "provider": "openbmb",
                    "name": "OpenBMB MAP Live",
                    "model": "MiniCPM-V-4.7-35B-A3B",
                    "secret_hint": "sk-****8899",
                    "logged_in": True,
                },
                {
                    "id": "codex-1",
                    "provider": "codex",
                    "name": "Codex Main",
                    "model": "gpt-5.2-codex",
                    "secret_hint": "****1122",
                    "logged_in": True,
                },
            ],
            "presets": [
                {
                    "id": "openbmb",
                    "label": "OpenBMB MAP",
                    "models": [
                        "MiniCPM-V-4.7-35B-A3B",
                        "MiniCPM-V-4.7-1B",
                        "MiniCPM-o-5.5",
                        "MiniCPM5-15B-A2.5B",
                        "MiniCPM5-2B",
                        "MiniCPM-OCR-1.0",
                        "MiniCPM-Custom-7",
                    ],
                }
            ],
        }

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(
                    200,
                    json={"status": "ok", "provider": state["provider"], "model": state["model"], "llm_ready": True},
                )
            if request.url.path == "/accounts" and request.method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "active_id": state["active_id"],
                        "accounts": state["accounts"],
                        "presets": state["presets"],
                    },
                )
            if request.url.path == "/auth/status":
                return httpx.Response(200, json={"ok": True, "session": None})
            if request.url.path == "/config/proxy":
                return httpx.Response(200, json={"ok": True, "proxy_url": ""})
            if request.url.path == "/accounts/openbmb-live/model" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                posted_models.append((request.url.path, body))
                next_model = body["model"]
                state["model"] = next_model
                state["accounts"][0]["model"] = next_model
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "active_id": state["active_id"],
                        "account": state["accounts"][0],
                        "status": {"provider": "openbmb", "model": next_model, "ready": True},
                    },
                )
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            ui.step()
            self._tap_region(ui, "tab:3")
            deadline = time.monotonic() + 2.0
            while not ui._accounts_list and time.monotonic() < deadline:
                time.sleep(0.02)

            self.assertIn("openbmb", ui._account_presets)
            texts = "\n".join(self._render_and_capture_texts(ui))
            # Row displays model prominently even when secret_hint is set.
            self.assertIn("当前 | OpenBMB MAP Live | MiniCPM-V-4.7-35B-A3B", texts)
            self.assertIn("切模型", texts)

            switch_region = next(r for r in ui._hit_regions if r.label == "switch_model")
            self.assertEqual((switch_region.rect.x, switch_region.rect.y, switch_region.rect.w, switch_region.rect.h), (538, 97, 84, 32))

            # Open model picker modal.
            self._tap_region(ui, "switch_model")
            self.assertTrue(ui._model_picker_open)
            modal_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("选择模型 (openbmb)", modal_texts)
            self.assertIn("MiniCPM-o-5.5", modal_texts)
            self.assertIn("自定义输入", modal_texts)
            self.assertIn("关闭", modal_texts)

            # Highest tap priority: underlying tabs/account buttons are excluded while modal is open.
            labels = {r.label for r in ui._hit_regions}
            self.assertNotIn("tab:0", labels)
            self.assertNotIn("estop_toggle", labels)
            self.assertNotIn("activate:codex-1", labels)
            self.assertIn("pick_model:MiniCPM-o-5.5", labels)
            self.assertIn("model_picker_next", labels)

            # Verify no button rect overlaps another inside the modal.
            rects = [r.rect for r in ui._hit_regions]
            for i in range(len(rects)):
                for j in range(i + 1, len(rects)):
                    self.assertFalse(_rects_overlap(rects[i], rects[j]))

            # Pagination shows the 7th model on page 2, then returns to page 1.
            self._tap_region(ui, "model_picker_next")
            page2_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("2/2", page2_texts)
            self.assertIn("MiniCPM-Custom-7", page2_texts)
            self._tap_region(ui, "model_picker_prev")
            self._render_and_capture_texts(ui)

            # Tap MiniCPM-o-5.5 -> POSTs /accounts/openbmb-live/model and closes picker.
            self._tap_region(ui, "pick_model:MiniCPM-o-5.5")
            self.assertFalse(ui._model_picker_open)
            deadline = time.monotonic() + 2.0
            while not posted_models and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(posted_models[-1], ("/accounts/openbmb-live/model", {"model": "MiniCPM-o-5.5"}))

            deadline = time.monotonic() + 2.0
            while ui._core_model != "MiniCPM-o-5.5" and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(ui._core_model, "MiniCPM-o-5.5")

            # Verify _status_banner renders cleanly on Tab 3 accounts view without overlapping buttons.
            after_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("模型已切换: MiniCPM-o-5.5", after_texts)
            self.assertIn("当前 | OpenBMB MAP Live | MiniCPM-o-5.5", after_texts)

            # Verify custom model input flow via TouchKeyboard.
            self._tap_region(ui, "switch_model")
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "model_picker_custom")
            self.assertEqual(ui.active_tab, 2)
            self.assertTrue(ui.touch_keyboard.custom_active)
            ui.touch_keyboard.text = "MiniCPM5-2B"
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "custom_submit")
            self.assertEqual(ui.active_tab, 3)
            self.assertEqual(ui._tab4_subtab, "accounts")
            deadline = time.monotonic() + 2.0
            while len(posted_models) < 2 and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(posted_models[-1], ("/accounts/openbmb-live/model", {"model": "MiniCPM5-2B"}))

            # SSE provider.updated updates state under lock and formats banner with model name.
            ui._dispatch_sse_event(
                "provider.updated",
                '{"provider":"openbmb","model":"MiniCPM-V-4.7-1B","ready":true}',
            )
            self.assertEqual(ui._core_provider, "openbmb")
            self.assertEqual(ui._core_model, "MiniCPM-V-4.7-1B")
            self.assertTrue(ui._core_llm_ready)
            self.assertIn("MiniCPM-V-4.7-1B", ui._status_banner)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_no_active_account_falls_back_to_config_provider(self) -> None:
        posted_provider: list[dict[str, Any]] = []

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "openbmb", "model": "MiniCPM-V-4.7-1B", "llm_ready": True})
            if request.url.path == "/accounts":
                return httpx.Response(200, json={"ok": True, "active_id": "", "accounts": []})
            if request.url.path == "/auth/status":
                return httpx.Response(200, json={"ok": True, "session": None})
            if request.url.path == "/config/proxy":
                return httpx.Response(200, json={"ok": True, "proxy_url": ""})
            if request.url.path == "/config/provider" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                posted_provider.append(body)
                return httpx.Response(200, json={"provider": "openbmb", "model": body["model"], "ready": True})
            return httpx.Response(404)

        ui, video, hid, voice = self._make_ui(handler)
        try:
            ui._core_provider = "openbmb"
            ui._core_model = "MiniCPM-V-4.7-1B"
            ui.active_tab = 3
            ui._tab4_subtab = "accounts"
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "switch_model")
            self._render_and_capture_texts(ui)
            self._tap_region(ui, "pick_model:MiniCPM-o-5.5")
            deadline = time.monotonic() + 2.0
            while not posted_provider and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(posted_provider[-1], {"provider": "openbmb", "model": "MiniCPM-o-5.5"})
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()


class TestGatewayAccountModelProxyAndCacheInvalidation(unittest.TestCase):
    def setUp(self) -> None:
        self.core_requests: list[tuple[str, str, bytes]] = []
        self.state: dict[str, Any] = {
            "active_id": "acc-1",
            "provider": "openbmb",
            "model": "MiniCPM-V-4.7-1B",
            "accounts": {
                "acc-1": {
                    "id": "acc-1",
                    "provider": "openbmb",
                    "name": "OpenBMB MAP",
                    "model": "MiniCPM-V-4.7-1B",
                    "secret_hint": "sk-****1111",
                    "active": True,
                },
                "acc-2": {
                    "id": "acc-2",
                    "provider": "codex",
                    "name": "Codex",
                    "model": "gpt-5.2-codex",
                    "secret_hint": "sk-****2222",
                    "active": False,
                },
            },
        }

        def core_handler(request: httpx.Request) -> httpx.Response:
            self.core_requests.append((request.method, request.url.path, request.content))
            path = request.url.path
            method = request.method
            if path == "/health":
                return httpx.Response(
                    200,
                    json={
                        "status": "ok",
                        "provider": self.state["provider"],
                        "model": self.state["model"],
                        "llm_ready": True,
                    },
                )
            if path.startswith("/accounts/") and path.endswith("/model") and method in ("POST", "PATCH"):
                acc_id = path.split("/")[2]
                body = json.loads(request.content.decode("utf-8"))
                acc = self.state["accounts"][acc_id]
                acc["model"] = body["model"]
                if acc_id == self.state["active_id"]:
                    self.state["model"] = body["model"]
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "active_id": self.state["active_id"],
                        "account": acc,
                        "status": {"provider": self.state["provider"], "model": self.state["model"], "ready": True},
                    },
                )
            if path.startswith("/accounts/") and path.endswith("/activate") and method == "POST":
                acc_id = path.split("/")[2]
                self.state["active_id"] = acc_id
                acc = self.state["accounts"][acc_id]
                self.state["provider"] = acc["provider"]
                self.state["model"] = acc["model"]
                return httpx.Response(200, json={"ok": True, "active_id": acc_id, "account": acc})
            return httpx.Response(404)

        self.cfg = load_config(mock=True)
        self.estop = EStopController(initial_active=False, core_url=self.cfg.core_url)
        self.hid_mgr = HIDManager(self.cfg.hid, estop=self.estop, backends={"mock": MockHIDBackend()})
        self.video_mgr = VideoManager(self.cfg.video, sources={"mock": MockVideoSource(width=640, height=480)})
        self.voice = VoicePipeline(
            self.cfg.voice,
            estop=self.estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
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

    def test_post_and_patch_account_model_proxy_and_health_cache_invalidation(self) -> None:
        # Warm health cache with initial model.
        st1 = self.client.get("/api/v1/status")
        self.assertEqual(st1.status_code, 200)
        self.assertEqual(st1.json()["llm_model"], "MiniCPM-V-4.7-1B")

        # POST /api/v1/accounts/{id}/model invalidates health cache immediately.
        res_post = self.client.post("/api/v1/accounts/acc-1/model", json={"model": "MiniCPM-o-5.5"})
        self.assertEqual(res_post.status_code, 200)
        self.assertEqual(res_post.json()["account"]["model"], "MiniCPM-o-5.5")
        st2 = self.client.get("/api/v1/status")
        self.assertEqual(st2.status_code, 200)
        self.assertEqual(st2.json()["llm_model"], "MiniCPM-o-5.5")

        # PATCH /api/v1/accounts/{id}/model invalidates health cache immediately.
        res_patch = self.client.patch("/api/v1/accounts/acc-1/model", json={"model": "MiniCPM5-15B-A2.5B"})
        self.assertEqual(res_patch.status_code, 200)
        self.assertEqual(res_patch.json()["account"]["model"], "MiniCPM5-15B-A2.5B")
        st3 = self.client.get("/api/v1/status")
        self.assertEqual(st3.status_code, 200)
        self.assertEqual(st3.json()["llm_model"], "MiniCPM5-15B-A2.5B")

        # POST /api/v1/accounts/{id}/activate invalidates health cache immediately.
        res_act = self.client.post("/api/v1/accounts/acc-2/activate", json={})
        self.assertEqual(res_act.status_code, 200)
        st4 = self.client.get("/api/v1/status")
        self.assertEqual(st4.status_code, 200)
        self.assertEqual(st4.json()["llm_provider"], "codex")
        self.assertEqual(st4.json()["llm_model"], "gpt-5.2-codex")

        # Path traversal / invalid account IDs are blocked with 400 before hitting core.
        self.core_requests.clear()
        for bad_id in ("%2e%2e", "bad$id", "a" * 65):
            r_bad_post = self.client.post(f"/api/v1/accounts/{bad_id}/model", json={"model": "MiniCPM-o-5.5"})
            r_bad_patch = self.client.patch(f"/api/v1/accounts/{bad_id}/model", json={"model": "MiniCPM-o-5.5"})
            self.assertEqual(r_bad_post.status_code, 400)
            self.assertEqual(r_bad_patch.status_code, 400)
        self.assertEqual(self.core_requests, [])

    def test_web_companion_includes_model_switch_and_sync_fixes(self) -> None:
        html = self.client.get("/").text
        self.assertIn("MiniCPM-o-5.5", html)
        self.assertIn("/api/v1/accounts/${encodeURIComponent(accountId)}/model", html)
        self.assertIn("setSelectValueEnsuringOption(el.protocolSelect, syncProtocol)", html)
        self.assertIn("setSelectValueEnsuringOption(el.authModeSelect, syncAuthMode)", html)
        self.assertIn("const apiKeyVal = el.providerApiKey.value.trim();", html)
        self.assertIn("const provider = el.providerSelect.value;", html)


if __name__ == "__main__":
    unittest.main()
