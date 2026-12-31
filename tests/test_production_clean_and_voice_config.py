"""Unit tests for production mock-removal, persistent voice.json config, and clean Tab 1/3 UI."""

from __future__ import annotations

import json
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import httpx
from fastapi.testclient import TestClient
from PIL import ImageDraw

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import (  # noqa: E402
    auto_configure_production_voice,
    load_config,
    load_voice_override,
    save_voice_override,
)
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402
from pinea_hw.voice.tts import OpenBMBVoxCPMTTS  # noqa: E402


class TestProductionCleanAndVoiceConfig(unittest.TestCase):
    def test_allow_mock_false_excludes_mock_from_video_and_hid_managers(self) -> None:
        cfg = load_config(mock=False)
        estop = EStopController(initial_active=False)
        vm = VideoManager(cfg.video, allow_mock=False)
        hm = HIDManager(cfg.hid, estop=estop, allow_mock=False)
        try:
            self.assertNotIn("mock", vm.list_sources())
            self.assertNotEqual(vm.current_source(), "mock")
            with self.assertRaises(ValueError):
                vm.set_source("mock")

            self.assertNotIn("mock", hm.list_backends())
            self.assertNotEqual(hm.current_backend(), "mock")
            with self.assertRaises(ValueError):
                hm.set_backend("mock")
        finally:
            hm.close()
            vm.stop()

    def test_save_and_load_voice_override_0600_and_production_recovery(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            data_dir = Path(tmpdir) / "data"
            sv_model = Path(tmpdir) / "sensevoice.mud"
            melo_model = Path(tmpdir) / "melotts.mud"
            sv_model.write_text("stub", encoding="utf-8")
            melo_model.write_text("stub", encoding="utf-8")

            saved_path = save_voice_override(
                str(data_dir),
                {
                    "tts_provider": "openbmb_voxcpm",
                    "tts_api_key": "sk-live-1234567890abcdef",
                    "trigger": "vad",
                },
            )
            self.assertEqual(saved_path, data_dir / "voice.json")
            self.assertEqual(stat.S_IMODE(saved_path.stat().st_mode), 0o600)
            loaded = load_voice_override(str(data_dir))
            self.assertEqual(loaded["tts_provider"], "openbmb_voxcpm")
            self.assertEqual(loaded["trigger"], "vad")

            # Keyless openai ASR + missing TTS key auto-recovers to NPU when models exist.
            data_dir_npu = Path(tmpdir) / "data_npu"
            cfg = load_config(mock=False)
            cfg.llm.api_key = ""
            cfg.voice.asr_provider = "openai"
            cfg.voice.asr_api_key = ""
            cfg.voice.tts_provider = "openai"
            cfg.voice.tts_api_key = ""
            cfg.voice.sensevoice_model = str(sv_model)
            cfg.voice.melotts_model = str(melo_model)

            res = auto_configure_production_voice(cfg, str(data_dir_npu))
            self.assertEqual(res["asr_provider"], "sensevoice_npu")
            self.assertEqual(res["tts_provider"], "melotts_npu")
            self.assertTrue(res["asr_changed"])
            self.assertTrue(res["tts_changed"])

            # Explicit voice.json override is applied and keyless openbmb ASR is recovered.
            save_voice_override(
                str(data_dir_npu),
                {"asr_provider": "openbmb", "tts_provider": "openbmb_voxcpm", "tts_api_key": "sk-live-key9999"},
            )
            cfg2 = load_config(mock=False)
            cfg2.voice.sensevoice_model = str(sv_model)
            cfg2.voice.melotts_model = str(melo_model)
            res2 = auto_configure_production_voice(cfg2, str(data_dir_npu))
            self.assertTrue(res2["override_loaded"])
            self.assertEqual(res2["asr_provider"], "sensevoice_npu")
            self.assertEqual(res2["tts_provider"], "openbmb_voxcpm")
            self.assertEqual(cfg2.voice.tts_voice, "default")
            self.assertEqual(OpenBMBVoxCPMTTS(voice="alloy").voice, "default")

    def test_gateway_voice_config_routes_validation_redaction_and_hot_reload(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            data_dir = Path(tmpdir) / "data"
            data_dir.mkdir(parents=True, exist_ok=True)
            (data_dir / "accounts.json").write_text(
                json.dumps(
                    {
                        "active_id": "openbmb_live",
                        "accounts": [
                            {
                                "id": "openbmb_live",
                                "provider": "openbmb",
                                "auth_mode": "api_key",
                                "api_key": "sk-personal-voxcpm-9876",
                                "base_url": "https://api.modelbest.cn/v1",
                            }
                        ],
                    }
                ),
                encoding="utf-8",
            )
            cfg = load_config(mock=False)
            cfg.core.data_dir = str(data_dir)
            cfg.voice.asr_provider = "sensevoice_npu"
            cfg.voice.tts_provider = "melotts_npu"

            estop = EStopController(initial_active=False)
            vm = VideoManager(cfg.video, sources={"adb": MockVideoSource(width=640, height=480)})
            hm = HIDManager(cfg.hid, estop=estop, backends={"usb_gadget": MockHIDBackend()})
            voice = VoicePipeline(
                cfg.voice,
                llm_config=cfg.llm,
                estop=estop,
                audio_io=MockAudioIO(),
                asr=MockASR(),
                tts=MockTTS(),
            )
            app = create_app(
                config=cfg,
                estop=estop,
                video_manager=vm,
                hid_manager=hm,
                voice_pipeline=voice,
                core_transport=httpx.MockTransport(lambda _r: httpx.Response(200, json={"status": "ok"})),
            )
            try:
                with TestClient(app) as client:
                    r_get = client.get("/api/v1/config/voice")
                    self.assertEqual(r_get.status_code, 200)
                    body_get = r_get.json()
                    self.assertTrue(body_get["ok"])
                    self.assertTrue(body_get["has_openbmb_key"])
                    self.assertFalse(body_get["has_tts_key"])

                    # Reject mock and openbmb ASR in production.
                    r_bad_mock = client.post("/api/v1/config/voice", json={"asr_provider": "mock"})
                    self.assertEqual(r_bad_mock.status_code, 400)
                    r_bad_openbmb = client.post("/api/v1/config/voice", json={"asr_provider": "openbmb"})
                    self.assertEqual(r_bad_openbmb.status_code, 400)

                    # Reuse personal OpenBMB key, persist 0600 voice.json, and hot-reload VoicePipeline.
                    r_use = client.post(
                        "/api/v1/config/voice",
                        json={"use_openbmb_key": True, "trigger": "vad"},
                    )
                    self.assertEqual(r_use.status_code, 200)
                    body_use = r_use.json()
                    self.assertEqual(body_use["tts_provider"], "openbmb_voxcpm")
                    self.assertEqual(body_use["tts_voice"], "default")
                    self.assertTrue(body_use["has_tts_key"])
                    self.assertEqual(body_use["tts_key_hint"], "sk-p...9876")
                    self.assertNotIn("sk-personal-voxcpm-9876", json.dumps(body_use))
                    self.assertEqual(voice.tts_provider_name, "openbmb_voxcpm")
                    self.assertEqual(voice.trigger_mode, "vad")
                    self.assertEqual(stat.S_IMODE((data_dir / "voice.json").stat().st_mode), 0o600)
            finally:
                voice.stop()
                hm.close()
                vm.stop()

    def test_ui_removes_test_click_toggle_mode_mock_and_supports_voice_key_and_3way_cycle(self) -> None:
        with tempfile.TemporaryDirectory() as tmpdir:
            data_dir = Path(tmpdir) / "data"
            data_dir.mkdir(parents=True, exist_ok=True)
            cfg = load_config(mock=False)
            cfg.core.data_dir = str(data_dir)
            cfg.llm.api_key = ""
            cfg.voice.asr_provider = "sensevoice_npu"
            cfg.voice.tts_provider = "melotts_npu"
            cfg.voice.asr_api_key = ""
            cfg.voice.tts_api_key = ""

            estop = EStopController(initial_active=False)
            vm = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
            hm = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
            voice = VoicePipeline(
                cfg.voice,
                llm_config=cfg.llm,
                estop=estop,
                audio_io=MockAudioIO(),
                asr=MockASR(),
                tts=MockTTS(),
            )
            voice._asr.name = "sensevoice_npu"
            voice._tts.name = "melotts_npu"
            ui = PineaUI(config=cfg, estop=estop, video=vm, hid=hm, voice=voice, mock=False, headless=True)
            try:
                def capture_tab(tab_idx: int, subtab: str = "system") -> list[str]:
                    ui.active_tab = tab_idx
                    if tab_idx == 3:
                        ui._tab4_subtab = subtab
                    texts: list[str] = []
                    orig_text = ImageDraw.ImageDraw.text

                    def capture(self_draw, xy, text, *args, **kwargs):
                        texts.append(str(text))
                        return orig_text(self_draw, xy, text, *args, **kwargs)

                    with mock.patch.object(ImageDraw.ImageDraw, "text", capture):
                        img = ui.step()
                        if img is not None:
                            img.close()
                    return texts

                # Tab 1: no test_click button or text.
                tab1_texts = "\n".join(capture_tab(1))
                self.assertNotIn("测试点击中心", tab1_texts)
                self.assertFalse(any(r.label == "test_click" for r in ui._hit_regions))

                # Tab 3 system: no toggle_mode, no "Mock", has voice_key + voice_engine.
                tab3_texts = "\n".join(capture_tab(3, "system"))
                self.assertNotIn("运行模式", tab3_texts)
                self.assertNotIn("Mock", tab3_texts)
                self.assertFalse(any(r.label == "toggle_mode" for r in ui._hit_regions))
                self.assertIn("语音: 全板载 NPU", tab3_texts)
                self.assertIn("设置语音Key (去输入)", tab3_texts)
                self.assertIn("未配置模型账号", tab3_texts)

                # Tap set_voice_key -> TouchKeyboard custom input -> submit sk-live- key.
                vk_hit = next(r for r in ui._hit_regions if r.label == "set_voice_key")
                ui.display.inject_touch(*vk_hit.rect.center, True)
                ui.step().close()
                ui.display.inject_touch(0, 0, False)
                ui.step().close()
                self.assertEqual(ui.active_tab, 2)
                self.assertTrue(ui.touch_keyboard.custom_active)
                self.assertTrue(ui.touch_keyboard.custom_masked)

                with mock.patch.object(ui, "_run_hw_action", side_effect=lambda _lbl, fn: fn()):
                    ui.touch_keyboard.text = "sk-live-touchscreen-9999"
                    ui.touch_keyboard.submit()

                self.assertEqual(ui.active_tab, 3)
                self.assertEqual(ui._tab4_subtab, "system")
                self.assertEqual(cfg.voice.tts_provider, "openbmb_voxcpm")
                self.assertEqual(cfg.voice.tts_voice, "default")
                self.assertEqual(voice.tts_provider_name, "openbmb_voxcpm")
                self.assertEqual(voice.asr_provider_name, "sensevoice_npu")
                self.assertEqual(ui._status_banner, "语音密钥已保存并生效")
                tab3_after = "\n".join(capture_tab(3, "system"))
                self.assertIn("设置语音Key (已配)", tab3_after)
                self.assertIn("语音: 板载ASR + VoxCPM2", tab3_after)

                # Verify 3-way _toggle_voice_engine cycle never sets asr_provider="openbmb".
                cfg.voice.asr_api_key = "sk-openai-asr-1234"
                with mock.patch.object(ui, "_run_hw_action", side_effect=lambda _lbl, fn: fn()):
                    # openbmb_voxcpm -> openai (since asr_api_key exists)
                    ui._toggle_voice_engine()
                    self.assertEqual((voice.asr_provider_name, voice.tts_provider_name), ("openai", "openai"))
                    self.assertEqual(cfg.voice.tts_voice, "alloy")
                    # openai -> full NPU
                    ui._toggle_voice_engine()
                    self.assertEqual((voice.asr_provider_name, voice.tts_provider_name), ("sensevoice_npu", "melotts_npu"))
                    # full NPU -> sensevoice_npu + openbmb_voxcpm (never asr="openbmb")
                    ui._toggle_voice_engine()
                    self.assertEqual((voice.asr_provider_name, voice.tts_provider_name), ("sensevoice_npu", "openbmb_voxcpm"))
                    self.assertEqual(cfg.voice.tts_voice, "default")
            finally:
                ui.stop()
                voice.stop()
                hm.close()
                vm.stop()


if __name__ == "__main__":
    unittest.main()
