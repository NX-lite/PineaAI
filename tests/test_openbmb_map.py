"""Unit tests for OpenBMB MAP VoxCPM2 TTS, gateway map-binding proxies, HTML controls, and Tab 4 brand pagination."""

from __future__ import annotations

import base64
import io
import json
import sys
import time
import unittest
import wave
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
from pinea_hw.ui.app_ui import _AUTH_BRANDS, _BRAND_NAMES, _PROVIDER_LABELS  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, OpenBMBVoxCPMTTS, VoicePipeline, pcm_to_wav, wav_to_pcm  # noqa: E402


def _make_pcm(seed: int, sample_count: int = 80) -> bytes:
    return b"".join(((seed + i) & 0x7FFF).to_bytes(2, "little", signed=True) for i in range(sample_count))


def _assert_no_rect_overlaps(testcase: unittest.TestCase, regions: list[Any], width: int = 640, height: int = 480) -> None:
    for i, r1 in enumerate(regions):
        a = r1.rect
        ax2, ay2 = a.x + a.w, a.y + a.h
        testcase.assertGreater(a.w, 0, msg=f"non-positive width for {r1.label}")
        testcase.assertGreater(a.h, 0, msg=f"non-positive height for {r1.label}")
        testcase.assertGreaterEqual(a.x, 0, msg=f"x < 0 for {r1.label}")
        testcase.assertGreaterEqual(a.y, 0, msg=f"y < 0 for {r1.label}")
        testcase.assertLessEqual(ax2, width, msg=f"x+w > {width} for {r1.label}")
        testcase.assertLessEqual(ay2, height, msg=f"y+h > {height} for {r1.label}")
        for r2 in regions[i + 1 :]:
            b = r2.rect
            bx2, by2 = b.x + b.w, b.y + b.h
            overlaps = a.x < bx2 and ax2 > b.x and a.y < by2 and ay2 > b.y
            testcase.assertFalse(
                overlaps,
                msg=f"hit regions overlap: {r1.label} ({a}) vs {r2.label} ({b})",
            )


class TestOpenBMBVoxCPMTTS(unittest.TestCase):
    def test_defaults_and_url_normalization(self) -> None:
        seen_urls: list[str] = []
        seen_models: list[str] = []
        wav_bytes = pcm_to_wav(_make_pcm(10), sample_rate=24000)

        def handler(request: httpx.Request) -> httpx.Response:
            seen_urls.append(str(request.url))
            payload = json.loads(request.content.decode("utf-8"))
            seen_models.append(payload["model"])
            return httpx.Response(200, content=wav_bytes, headers={"Content-Type": "audio/wav"})

        transport = httpx.MockTransport(handler)
        default_tts = OpenBMBVoxCPMTTS(api_key="k", transport=transport)
        self.assertEqual(default_tts.model, "VoxCPM2")
        self.assertEqual(default_tts.base_url, "https://api.modelbest.cn/v1")
        out_default = default_tts.synthesize("你好")
        self.assertEqual(out_default, wav_bytes)

        root_tts = OpenBMBVoxCPMTTS(base_url="https://api.modelbest.cn", api_key="k", transport=transport)
        out_root = root_tts.synthesize("测试")
        self.assertEqual(out_root, wav_bytes)

        v1_tts = OpenBMBVoxCPMTTS(base_url="https://api.modelbest.cn/v1/", api_key="k", transport=transport)
        out_v1 = v1_tts.synthesize("完成")
        self.assertEqual(out_v1, wav_bytes)

        self.assertEqual(
            seen_urls,
            [
                "https://api.modelbest.cn/v1/audio/speech",
                "https://api.modelbest.cn/v1/audio/speech",
                "https://api.modelbest.cn/v1/audio/speech",
            ],
        )
        self.assertEqual(seen_models, ["VoxCPM2", "VoxCPM2", "VoxCPM2"])

    def test_voxcpm2_sse_multi_chunk_wav_stitching_and_mixed_pcm(self) -> None:
        pcm1 = _make_pcm(100, 120)
        pcm2 = _make_pcm(500, 160)
        wav1 = pcm_to_wav(pcm1, sample_rate=24000, channels=1)
        wav2 = pcm_to_wav(pcm2, sample_rate=24000, channels=1)

        sse_multi_wav = (
            f'data: {json.dumps({"type": "speech.audio.delta", "audio": base64.b64encode(wav1).decode("ascii")})}\n\n'
            f'data: {json.dumps({"type": "speech.audio.delta", "audio": base64.b64encode(wav2).decode("ascii")})}\n\n'
            f'data: {json.dumps({"type": "speech.audio.done"})}\n\n'
        )
        sse_wav_plus_pcm = (
            f'data: {json.dumps({"type": "speech.audio.delta", "audio": base64.b64encode(wav1).decode("ascii")})}\n\n'
            f'data: {json.dumps({"type": "speech.audio.delta", "audio": base64.b64encode(pcm2).decode("ascii")})}\n\n'
            f'data: {json.dumps({"type": "speech.audio.done"})}\n\n'
        )
        responses = [sse_multi_wav, sse_wav_plus_pcm]

        def handler(_request: httpx.Request) -> httpx.Response:
            body = responses.pop(0)
            return httpx.Response(200, text=body, headers={"Content-Type": "text/event-stream"})

        tts = OpenBMBVoxCPMTTS(transport=httpx.MockTransport(handler))
        stitched1 = tts.synthesize("第一段")
        self.assertTrue(stitched1.startswith(b"RIFF"))
        got_pcm1, got_rate1 = wav_to_pcm(stitched1)
        self.assertEqual(got_rate1, 24000)
        self.assertEqual(got_pcm1, pcm1 + pcm2)

        stitched2 = tts.synthesize("第二段")
        self.assertTrue(stitched2.startswith(b"RIFF"))
        with wave.open(io.BytesIO(stitched2), "rb") as wf:
            self.assertEqual(wf.getframerate(), 24000)
            self.assertEqual(wf.getnchannels(), 1)
            self.assertEqual(wf.readframes(wf.getnframes()), pcm1 + pcm2)


class TestGatewayMapBindingAndUI(unittest.TestCase):
    def setUp(self) -> None:
        self.core_requests: list[tuple[str, str, bytes]] = []

        def core_handler(request: httpx.Request) -> httpx.Response:
            self.core_requests.append((request.method, request.url.path, request.content))
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "openbmb", "model": "MiniCPM-V-4.7-1B", "llm_ready": True})
            if request.url.path == "/auth/map-binding" and request.method == "GET":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "bound": True,
                        "account": "pinea-user@modelbest.cn",
                        "ota_version": "2.4.1",
                    },
                )
            if request.url.path == "/auth/map-binding/claim" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "pairing_code": "482910",
                        "ticket": body.get("ticket", ""),
                    },
                )
            return httpx.Response(404, json={"error": "not_found"})

        self.cfg = load_config(mock=True)
        self.estop = EStopController(initial_active=False, core_url=self.cfg.core_url)
        self.hid = HIDManager(self.cfg.hid, estop=self.estop, backends={"mock": MockHIDBackend()})
        self.video = VideoManager(self.cfg.video, sources={"mock": MockVideoSource(width=640, height=480)})
        self.voice = VoicePipeline(self.cfg.voice, estop=self.estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        self.app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video,
            hid_manager=self.hid,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(core_handler),
        )
        self.client = TestClient(self.app)

    def tearDown(self) -> None:
        self.voice.stop()
        self.hid.close()
        self.video.stop()

    def test_map_binding_proxy_routes_and_offline_503(self) -> None:
        r_get = self.client.get("/api/v1/auth/map-binding")
        self.assertEqual(r_get.status_code, 200)
        self.assertTrue(r_get.json()["bound"])
        self.assertEqual(r_get.json()["account"], "pinea-user@modelbest.cn")
        self.assertEqual(r_get.json()["ota_version"], "2.4.1")

        r_claim = self.client.post("/api/v1/auth/map-binding/claim", json={"ticket": "qr-ticket-1"})
        self.assertEqual(r_claim.status_code, 200)
        self.assertEqual(r_claim.json()["pairing_code"], "482910")

        r_bad = self.client.post("/api/v1/auth/map-binding/claim", json=["not-an-object"])
        self.assertEqual(r_bad.status_code, 400)
        self.assertEqual(r_bad.json()["error"], "payload_must_be_object")

        self.assertIn(("GET", "/auth/map-binding"), [(m, p) for m, p, _ in self.core_requests])
        self.assertIn(("POST", "/auth/map-binding/claim"), [(m, p) for m, p, _ in self.core_requests])

        def offline_handler(request: httpx.Request) -> httpx.Response:
            raise httpx.ConnectError("offline", request=request)

        offline_app = create_app(
            config=self.cfg,
            estop=self.estop,
            video_manager=self.video,
            hid_manager=self.hid,
            voice_pipeline=self.voice,
            core_transport=httpx.MockTransport(offline_handler),
        )
        offline_client = TestClient(offline_app)
        self.assertEqual(offline_client.get("/api/v1/auth/map-binding").status_code, 503)
        self.assertEqual(offline_client.post("/api/v1/auth/map-binding/claim", json={"ticket": "x"}).status_code, 503)

    def test_index_html_has_openbmb_map_controls(self) -> None:
        resp = self.client.get("/")
        self.assertEqual(resp.status_code, 200)
        html = resp.text
        for token in (
            "openbmb",
            "OpenBMB MAP",
            "松果CAM",
            '<option value="openbmb">OpenBMB MAP (openbmb)</option>',
            "map_device",
            "MiniCPM-V-4.7-1B",
            "MiniCPM-V-4.7-35B-A3B",
            "MiniCPM5-2B",
            "MiniCPM5-15B-A2.5B",
            "MiniCPM-OCR-1.0",
            "导入本机设备绑定",
            "platform.modelbest.cn",
            "提交绑定二维码 JSON",
            "pairing_code",
            "/api/v1/auth/map-binding",
            "/api/v1/auth/map-binding/claim",
        ):
            self.assertIn(token, html)


class TestTab4OpenBMBPaginationUI(unittest.TestCase):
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

    def test_11_brands_pagination_openbmb_first_and_zero_overlap(self) -> None:
        self.assertEqual(len(_AUTH_BRANDS), 11)
        self.assertEqual(_AUTH_BRANDS[0], ("openbmb", "OpenBMB MAP", "松果CAM"))
        self.assertEqual(_BRAND_NAMES["openbmb"], "OpenBMB MAP")
        self.assertEqual(_PROVIDER_LABELS["openbmb"], "OpenBMB MAP")

        started_providers: list[str] = []

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json={"status": "ok", "provider": "openbmb", "model": "MiniCPM-V-4.7-1B", "llm_ready": True})
            if request.url.path == "/accounts":
                return httpx.Response(200, json={"ok": True, "active_id": "", "accounts": [], "detected_clis": {}})
            if request.url.path == "/auth/status":
                return httpx.Response(200, json={"ok": True, "session": None})
            if request.url.path == "/auth/start" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                started_providers.append(str(body.get("provider") or ""))
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "session": {
                            "id": "sess-map-1",
                            "provider": body.get("provider", "openbmb"),
                            "flow": "device_code",
                            "state": "awaiting_user",
                            "verification_url": "https://platform.modelbest.cn/bind",
                            "user_code": "123456",
                            "remaining_sec": 300,
                        },
                    },
                )
            return httpx.Response(404)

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
        try:
            ui.active_tab = 3
            img = ui.step()
            if img is not None:
                img.close()
            self._tap_region(ui, "subtab:login")

            page1_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertIn("OpenBMB MAP", page1_texts)
            self.assertIn("Codex [路由]", page1_texts)
            self.assertIn("1/2", page1_texts)
            _assert_no_rect_overlaps(self, ui._hit_regions)

            key_page1 = ui._compute_render_key()

            # Tap next page -> shows remaining brands on page 2 without overlap.
            self._tap_region(ui, "brands_next")
            page2_texts = "\n".join(self._render_and_capture_texts(ui))
            self.assertEqual(ui._brand_grid_page, 1)
            self.assertNotEqual(ui._compute_render_key(), key_page1)
            self.assertIn("2/2", page2_texts)
            self.assertIn("ZCode", page2_texts)
            self.assertIn("Qoder", page2_texts)
            self.assertIn("Hermes [Ultra]", page2_texts)
            self.assertNotIn("OpenBMB MAP", page2_texts)
            _assert_no_rect_overlaps(self, ui._hit_regions)

            # Tap prev page -> returns to page 1 and OpenBMB MAP is tappable.
            self._tap_region(ui, "brands_prev")
            self.assertEqual(ui._brand_grid_page, 0)
            self._tap_region(ui, "brand:openbmb")

            deadline = time.monotonic() + 1.5
            while not started_providers and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(started_providers, ["openbmb"])
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()


if __name__ == "__main__":
    unittest.main()
