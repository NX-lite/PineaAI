"""Unit tests for non-blocking built-in camera capture, lazy VideoManager lifecycle, and touch release handling."""

from __future__ import annotations

import io
import sys
import threading
import time
import types
import unittest
from pathlib import Path
from unittest import mock

import httpx
import yaml
from PIL import Image, ImageDraw

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

import main as device_main  # noqa: E402
from pinea_hw.config import VideoConfig, load_config  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.ui.theme import SCREEN_H, SCREEN_W, DisplayBackend  # noqa: E402
from pinea_hw.video import GUDVideoSource, MockVideoSource, VideoFrame, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


class _FakeHardwareTouch:
    def __init__(self, events: list[tuple[int, int, int]]) -> None:
        self._events = list(events)

    def read(self) -> tuple[int, int, int]:
        if self._events:
            return self._events.pop(0)
        return (0, 0, 0)


class TestTouchAndUINavigation(unittest.TestCase):
    def test_hardware_touch_release_at_zero_zero_preserves_last_pressed_coords(self) -> None:
        disp = DisplayBackend(mock=True, headless=False)
        disp._touch = _FakeHardwareTouch([(320, 460, 1), (0, 0, 0)])
        try:
            t1 = disp.read_touch()
            self.assertTrue(t1.pressed)
            self.assertTrue(t1.just_pressed)
            self.assertFalse(t1.just_released)
            self.assertEqual((t1.x, t1.y), (320, 460))

            t2 = disp.read_touch()
            self.assertFalse(t2.pressed)
            self.assertFalse(t2.just_pressed)
            self.assertTrue(t2.just_released)
            self.assertEqual((t2.x, t2.y), (320, 460))
        finally:
            disp.close()

    def test_injected_touch_release_at_zero_zero_preserves_last_pressed_coords(self) -> None:
        disp = DisplayBackend(mock=True, headless=True)
        try:
            disp.inject_touch(320, 460, True)
            t1 = disp.read_touch()
            self.assertEqual((t1.x, t1.y, t1.pressed, t1.just_pressed), (320, 460, True, True))

            disp.inject_touch(0, 0, False)
            t2 = disp.read_touch()
            self.assertEqual((t2.x, t2.y, t2.pressed, t2.just_released), (320, 460, False, True))
        finally:
            disp.close()

    def test_tap_all_tabs_estop_and_exit_with_zero_zero_release(self) -> None:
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
        try:
            ui.step()

            def tap(x: int, y: int) -> None:
                ui.display.inject_touch(x, y, True)
                ui.step()
                ui.display.inject_touch(0, 0, False)
                ui.step()

            tab_w = SCREEN_W // 4
            tab_y = SCREEN_H - 20
            for idx in (1, 2, 3, 0):
                tap(idx * tab_w + tab_w // 2, tab_y)
                self.assertEqual(ui.active_tab, idx)

            # Tap top-bar E-Stop button (width 104 at right edge).
            tap(SCREEN_W - 60, 24)
            self.assertTrue(estop.is_active())
            tap(SCREEN_W - 60, 24)
            self.assertFalse(estop.is_active())

            # Switch to Settings tab and tap Exit button.
            tap(3 * tab_w + tab_w // 2, tab_y)
            self.assertEqual(ui.active_tab, 3)
            assert ui._exit_rect is not None
            ex, ey = ui._exit_rect.center
            ui._running = True
            tap(ex, ey)
            self.assertFalse(ui._running)
            self.assertTrue(ui._stop_event.is_set())
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_remote_tab_calls_mark_active_and_missing_key_hints(self) -> None:
        cfg = load_config(mock=False)
        cfg.llm.api_key = ""
        cfg.voice.asr_provider = "openai"
        cfg.voice.tts_provider = "openai"
        cfg.voice.asr_api_key = ""
        cfg.voice.tts_api_key = ""

        estop = EStopController(initial_active=False)
        video = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=640, height=480)})
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(
            cfg.voice,
            llm_config=cfg.llm,
            estop=estop,
            audio_io=MockAudioIO(),
        )
        ui = PineaUI(config=cfg, estop=estop, video=video, hid=hid, voice=voice, mock=False, headless=True)
        try:
            ui.active_tab = 1
            with mock.patch.object(video, "mark_active", wraps=video.mark_active) as mark_spy:
                ui.step()
            self.assertGreaterEqual(mark_spy.call_count, 1)

            # Trigger PTT on Tab 1 with cloud ASR and no API key.
            ui.active_tab = 0
            ui.step()
            assert ui._ptt_rect is not None
            px, py = ui._ptt_rect.center
            ui.display.inject_touch(px, py, True)
            ui.step()
            ui.display.inject_touch(0, 0, False)
            ui.step()
            self.assertIn("设置语音Key", ui._status_banner)

            # Trigger cloud TTS SSE event without API key.
            ui._status_banner = ""
            ui._dispatch_sse_event("message.done", '{"text":"你好"}')
            self.assertIn("设置语音Key", ui._status_banner)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_remote_tab_preview_cache_and_native_usb_waiting_panel(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        gud_state = {"connected": False, "baseline": False, "epoch": 1}
        live_img = Image.new("RGB", (320, 240), color=(30, 140, 220))
        live_buf = io.BytesIO()
        live_img.save(live_buf, format="JPEG")
        live_img.close()
        live_jpeg = live_buf.getvalue()

        def gud_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/status":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "connected": gud_state["connected"],
                        "connection_epoch": gud_state["epoch"],
                        "baseline_complete": gud_state["baseline"],
                        "protocol": "idd-bulk",
                        "width": 320,
                        "height": 240,
                    },
                )
            if request.url.path == "/frame.jpg":
                if not gud_state["connected"] or not gud_state["baseline"]:
                    return httpx.Response(503, json={"ok": False, "error": "baseline_incomplete"})
                return httpx.Response(
                    200,
                    content=live_jpeg,
                    headers={
                        "Content-Type": "image/jpeg",
                        "X-Frame-Width": "320",
                        "X-Frame-Height": "240",
                        "X-Connection-Epoch": str(gud_state["epoch"]),
                    },
                )
            return httpx.Response(404)

        gud_src = GUDVideoSource(
            base_url="http://127.0.0.1:4097",
            transport=httpx.MockTransport(gud_handler),
            connected_ttl_s=0.0,
            offline_ttl_s=0.0,
        )
        static_frame = VideoFrame(
            jpeg=MockVideoSource(width=320, height=240).read_frame().jpeg,
            width=320,
            height=240,
            timestamp=1234.5,
            source="mock",
        )

        class StaticMockSource(MockVideoSource):
            def read_frame(self) -> VideoFrame:
                return static_frame

        vm = VideoManager(
            cfg.video,
            sources={
                "gud": gud_src,
                "mock": StaticMockSource(width=320, height=240),
            },
        )
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        ui = PineaUI(config=cfg, estop=estop, video=vm, hid=hid, voice=voice, mock=True, headless=True)
        try:
            ui.active_tab = 1
            with mock.patch("pinea_hw.ui.app_ui.Image.open", wraps=Image.open) as open_spy:
                img1 = ui.step()
                img1.close()
                img2 = ui.step()
                img2.close()
            self.assertEqual(open_spy.call_count, 1)

            # Switch to disconnected native USB GUD and verify waiting panel text & clean status strip.
            vm.set_source("gud")
            drawn_texts: list[str] = []
            orig_text = ImageDraw.ImageDraw.text

            def capture_text(self_draw, xy, text, *args, **kwargs):
                drawn_texts.append(str(text))
                return orig_text(self_draw, xy, text, *args, **kwargs)

            with mock.patch.object(ImageDraw.ImageDraw, "text", capture_text):
                img_wait = ui.step()
                img_wait.close()

            joined = "\n".join(drawn_texts)
            self.assertIn("等待原生 USB 虚拟屏连接", joined)
            self.assertIn("Windows IDD Bulk | macOS DriverKit | Linux GUD", joined)
            self.assertIn("Android: 有线 USB (ADB 读屏 + 输入)", joined)
            self.assertIn("基线: 未完成", joined)
            self.assertNotIn("make display", joined)

            # Connect GUD with full baseline and verify waiting panel clears and live frame renders.
            gud_state["connected"] = True
            gud_state["baseline"] = True
            vm.get_snapshot(timeout_s=0.5)
            drawn_texts.clear()
            with mock.patch.object(ImageDraw.ImageDraw, "text", capture_text):
                img_live = ui.step()
                img_live.close()
            joined_live = "\n".join(drawn_texts)
            self.assertNotIn("等待原生 USB", joined_live)
            self.assertIn("基线:完整", joined_live)
            self.assertIn("USB屏:连", joined_live)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            vm.stop()

    def test_idle_step_skips_unchanged_renders_and_rerenders_on_state_or_touch(self) -> None:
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
        try:
            with (
                mock.patch.object(ui, "_probe_core_health", return_value=False),
                mock.patch.object(ui.display, "show", wraps=ui.display.show) as show_spy,
            ):
                imgs = [ui.step(force_render=False) for _ in range(5)]
                self.assertIsNotNone(imgs[0])
                assert imgs[0] is not None
                imgs[0].close()
                for skipped in imgs[1:]:
                    self.assertIsNone(skipped)
                self.assertEqual(show_spy.call_count, 1)

                # State change triggers an immediate render on the next step.
                ui._status_banner = "状态更新"
                img_state = ui.step(force_render=False)
                self.assertIsNotNone(img_state)
                assert img_state is not None
                img_state.close()
                self.assertEqual(show_spy.call_count, 2)

                # Unchanged again skips render.
                self.assertIsNone(ui.step(force_render=False))
                self.assertEqual(show_spy.call_count, 2)

                # Touch press and release each trigger immediate renders.
                ui.display.inject_touch(100, 100, True)
                img_press = ui.step(force_render=False)
                self.assertIsNotNone(img_press)
                assert img_press is not None
                img_press.close()
                self.assertEqual(show_spy.call_count, 3)

                ui.display.inject_touch(0, 0, False)
                img_release = ui.step(force_render=False)
                self.assertIsNotNone(img_release)
                assert img_release is not None
                img_release.close()
                self.assertEqual(show_spy.call_count, 4)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_provider_plan_clears_api_key_warning_and_updates_settings_tab(self) -> None:
        cfg = load_config(mock=False)
        cfg.llm.api_key = ""
        cfg.llm.provider = "openai"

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

        health_payload: dict[str, object] = {
            "status": "ok",
            "provider": "chatgpt_plan",
            "model": "gpt-5.3-codex",
            "llm_ready": True,
        }

        def core_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                return httpx.Response(200, json=health_payload)
            return httpx.Response(404)

        ui = PineaUI(
            config=cfg,
            estop=estop,
            video=video,
            hid=hid,
            voice=voice,
            core_transport=httpx.MockTransport(core_handler),
            mock=False,
            headless=True,
        )
        try:
            drawn_texts: list[str] = []
            orig_text = ImageDraw.ImageDraw.text

            def capture_text(self_draw, xy, text, *args, **kwargs):
                drawn_texts.append(str(text))
                return orig_text(self_draw, xy, text, *args, **kwargs)

            with mock.patch.object(ImageDraw.ImageDraw, "text", capture_text):
                # Tab 1: Plan provider with llm_ready=True must NOT show missing API key warning.
                ui.active_tab = 0
                img_tab0 = ui.step()
                assert img_tab0 is not None
                img_tab0.close()
                deadline = time.monotonic() + 1.0
                while (ui._probing_health or ui._core_provider != "chatgpt_plan") and time.monotonic() < deadline:
                    time.sleep(0.01)
                self.assertEqual(ui._core_provider, "chatgpt_plan")
                self.assertNotIn("未配置 API Key", "\n".join(drawn_texts))

                # Tab 4 (账号设置 -> 代理/系统): renders active provider label and no missing API key warning.
                ui.active_tab = 3
                img_sub0 = ui.step()
                assert img_sub0 is not None
                img_sub0.close()
                sys_region = next(r for r in ui._hit_regions if r.label == "subtab:system")
                sx, sy = sys_region.rect.center
                ui.display.inject_touch(sx, sy, True)
                img_press = ui.step()
                assert img_press is not None
                img_press.close()
                drawn_texts.clear()
                ui.display.inject_touch(0, 0, False)
                img_tab3 = ui.step()
                assert img_tab3 is not None
                img_tab3.close()
                tab3_joined = "\n".join(drawn_texts)
                self.assertNotIn("未配置 API Key", tab3_joined)
                self.assertIn("模型: ChatGPT Plan", tab3_joined)

                # Subsequent unchanged step skips render.
                self.assertIsNone(ui.step(force_render=False))

                # SSE provider.updated event triggers immediate re-render with updated provider.
                drawn_texts.clear()
                ui._dispatch_sse_event(
                    "provider.updated",
                    '{"provider":"gemini_plan","model":"gemini-2.5-pro","ready":true}',
                )
                img_hot = ui.step(force_render=False)
                self.assertIsNotNone(img_hot)
                assert img_hot is not None
                img_hot.close()
                self.assertIn("模型: Gemini Plan", "\n".join(drawn_texts))

                # When core reports llm_ready=False and no API key, warning returns.
                health_payload.update({"provider": "openai", "model": "gpt-4o-mini", "llm_ready": False})
                ui._last_core_check = 0.0
                ui._refresh_periodic_metrics()
                deadline = time.monotonic() + 1.0
                while (ui._probing_health or ui._core_llm_ready) and time.monotonic() < deadline:
                    time.sleep(0.01)
                ui._status_banner = ""
                drawn_texts.clear()
                img_warn = ui.step(force_render=False)
                self.assertIsNotNone(img_warn)
                assert img_warn is not None
                img_warn.close()
                self.assertIn("未配置模型账号", "\n".join(drawn_texts))
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()


class TestNativeUSBVideoManagerSafety(unittest.TestCase):
    def test_video_manager_rejects_builtin_cam_and_tracks_source_generation(self) -> None:
        cfg = VideoConfig(preferred_source="auto", usb_display_port=0)
        vm = VideoManager(cfg, allow_mock=False)
        try:
            self.assertNotIn("builtin_cam", vm._sources)
            with self.assertRaises(ValueError):
                vm.set_source("builtin_cam")
        finally:
            vm.stop()

    def test_get_snapshot_waits_for_slow_wakeup_without_concurrent_read_race(self) -> None:
        class SlowWarmupSource:
            name = "adb"

            def __init__(self, warmup_s: float = 0.2) -> None:
                self._warmup_s = warmup_s
                self._opened_at: float | None = None
                self._in_flight = 0
                self._guard = threading.Lock()
                self.max_concurrency = 0
                self.reader_threads: set[str] = set()

            def is_available(self) -> bool:
                return True

            def open(self) -> None:
                self._opened_at = time.monotonic()

            def close(self) -> None:
                self._opened_at = None

            def read_frame(self) -> VideoFrame | None:
                with self._guard:
                    self._in_flight += 1
                    self.max_concurrency = max(self.max_concurrency, self._in_flight)
                    self.reader_threads.add(threading.current_thread().name)
                try:
                    if self._opened_at is None:
                        self._opened_at = time.monotonic()
                    time.sleep(0.01)
                    if (time.monotonic() - self._opened_at) < self._warmup_s:
                        return None
                    return VideoFrame(
                        jpeg=b"\xff\xd8\xff\xd9",
                        width=640,
                        height=480,
                        timestamp=time.time(),
                        source=self.name,
                    )
                finally:
                    with self._guard:
                        self._in_flight -= 1

        src = SlowWarmupSource(warmup_s=0.2)
        cfg = VideoConfig(preferred_source="adb", fps=15, usb_display_port=0)
        vm = VideoManager(cfg, sources={"adb": src}, idle_close_s=0.1)
        vm.start()
        try:
            results: list[VideoFrame] = []
            errors: list[BaseException] = []

            def worker() -> None:
                try:
                    results.append(vm.get_snapshot())
                except BaseException as exc:
                    errors.append(exc)

            threads = [threading.Thread(target=worker), threading.Thread(target=worker)]
            for t in threads:
                t.start()
            for t in threads:
                t.join(timeout=3.0)

            self.assertEqual(errors, [])
            self.assertEqual(len(results), 2)
            self.assertEqual(src.max_concurrency, 1)
            self.assertEqual(src.reader_threads, {"pinea-video"})
        finally:
            vm.stop()

    def test_app_yaml_includes_pinea_gud_and_ui_initializes_before_video_start(self) -> None:
        app_yaml_path = Path(__file__).resolve().parents[1] / "device-app" / "app.yaml"
        manifest = yaml.safe_load(app_yaml_path.read_text(encoding="utf-8"))
        self.assertIn("pinea-gud", manifest["files"])

        events: list[str] = []

        class FakeVideo:
            def __init__(self, *_args, **_kwargs) -> None:
                pass

            def current_source(self) -> str:
                return "mock"

            def start(self) -> None:
                events.append("video.start")

            def stop(self) -> None:
                events.append("video.stop")

        class FakeVoice:
            def __init__(self, *_args, **_kwargs) -> None:
                pass

            def start(self) -> None:
                events.append("voice.start")

            def stop(self) -> None:
                events.append("voice.stop")

        class FakeGateway:
            def __init__(self, *_args, **_kwargs) -> None:
                pass

            def start(self) -> None:
                events.append("gateway.start")

            def stop(self) -> None:
                events.append("gateway.stop")

        class FakeUI:
            def __init__(self, *_args, **_kwargs) -> None:
                events.append("ui.init")

            def run_forever(self, stop_event: threading.Event | None = None) -> None:
                events.append("ui.run_forever")
                if stop_event is not None:
                    stop_event.set()

            def stop(self) -> None:
                events.append("ui.stop")

        class FakeHID:
            def __init__(self, *_args, **_kwargs) -> None:
                pass

            def current_backend(self) -> str:
                return "mock"

            def close(self) -> None:
                pass

        with (
            mock.patch.object(device_main, "resolve_core_binary", return_value=None),
            mock.patch.object(device_main, "VideoManager", FakeVideo),
            mock.patch.object(device_main, "VoicePipeline", FakeVoice),
            mock.patch.object(device_main, "HIDManager", FakeHID),
            mock.patch.object(device_main, "GatewayServer", FakeGateway),
            mock.patch.object(device_main, "PineaUI", FakeUI),
        ):
            rc = device_main._run_main(["--mock"])

        self.assertEqual(rc, 0)
        self.assertLess(events.index("ui.init"), events.index("video.start"))


if __name__ == "__main__":
    unittest.main()
