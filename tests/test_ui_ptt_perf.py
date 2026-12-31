"""Unit tests for PTT hold/debounce responsiveness, streaming redraw coalescing, wrap_text, and display copy avoidance."""

from __future__ import annotations

import sys
import time
import types
import unittest
from pathlib import Path
from unittest import mock

from PIL import Image, ImageDraw

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.ui.theme import DisplayBackend, FontCache  # noqa: E402
from pinea_hw.ui.widgets import _wrap_text_cached, measure_text, wrap_text  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


class _ScriptedHardwareTouch:
    def __init__(self) -> None:
        self.current: tuple[int, int, int] = (0, 0, 0)

    def read(self) -> tuple[int, int, int]:
        return self.current


def _reference_char_wrap(draw: ImageDraw.ImageDraw, text: str, font, max_width: int) -> list[str]:
    lines: list[str] = []
    for raw_line in text.splitlines() or [""]:
        if not raw_line:
            lines.append("")
            continue
        cur = ""
        for ch in raw_line:
            cand = cur + ch
            w, _ = measure_text(draw, cand, font)
            if w <= max_width or not cur:
                cur = cand
            else:
                lines.append(cur)
                cur = ch
        if cur:
            lines.append(cur)
    return lines


class TestUIPTTAndPerf(unittest.TestCase):
    def _make_ui(
        self,
        *,
        ptt_release_debounce_s: float | None = None,
        mock_mode: bool = True,
        headless: bool = True,
    ) -> tuple[PineaUI, VideoManager, HIDManager, VoicePipeline]:
        cfg = load_config(mock=mock_mode)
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
        ui = PineaUI(
            config=cfg,
            estop=estop,
            video=video,
            hid=hid,
            voice=voice,
            ptt_release_debounce_s=ptt_release_debounce_s,
            mock=mock_mode,
            headless=headless,
        )
        return ui, video, hid, voice

    def test_ptt_hold_skips_redundant_redraws_across_10_ticks(self) -> None:
        ui, video, hid, voice = self._make_ui(ptt_release_debounce_s=0.15)
        try:
            with (
                mock.patch.object(ui, "_probe_core_health", return_value=False),
                mock.patch.object(ui.display, "show", wraps=ui.display.show) as show_spy,
                mock.patch.object(ui, "render", wraps=ui.render) as render_spy,
            ):
                init_img = ui.step(force_render=False)
                self.assertIsNotNone(init_img)
                assert init_img is not None
                init_img.close()
                assert ui._ptt_rect is not None
                px, py = ui._ptt_rect.center
                self.assertEqual(render_spy.call_count, 1)

                # Initial PTT press renders once.
                ui.display.inject_touch(px, py, True)
                press_img = ui.step(force_render=False)
                self.assertIsNotNone(press_img)
                assert press_img is not None
                press_img.close()
                self.assertTrue(ui._ptt_holding)
                self.assertEqual(render_spy.call_count, 2)
                self.assertEqual(show_spy.call_count, 2)

                # Holding PTT for 10 ticks produces zero redundant redraws.
                for _ in range(10):
                    ui.display.inject_touch(px, py, True)
                    held_img = ui.step(force_render=False)
                    self.assertIsNone(held_img)
                self.assertEqual(render_spy.call_count, 2)
                self.assertEqual(show_spy.call_count, 2)
                self.assertTrue(ui._ptt_holding)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_ptt_release_debounce_absorbs_transient_drop_and_finalizes_after_150ms(self) -> None:
        clock = [100.0]

        def fake_monotonic() -> float:
            return clock[0]

        ui, video, hid, voice = self._make_ui(mock_mode=True, headless=False)
        touch_dev = _ScriptedHardwareTouch()
        ui.display._touch = touch_dev
        try:
            with (
                mock.patch("pinea_hw.ui.app_ui.time.monotonic", side_effect=fake_monotonic),
                mock.patch.object(ui, "_probe_core_health", return_value=False),
                mock.patch.object(voice, "start_ptt", wraps=voice.start_ptt) as start_spy,
                mock.patch.object(voice, "stop_ptt_async", wraps=voice.stop_ptt_async) as stop_spy,
            ):
                img0 = ui.step(force_render=False)
                if img0 is not None:
                    img0.close()
                assert ui._ptt_rect is not None
                px, py = ui._ptt_rect.center

                # Press PTT with hardware touch; default 150ms debounce applies automatically.
                touch_dev.current = (px, py, 1)
                img_press = ui.step(force_render=False)
                if img_press is not None:
                    img_press.close()
                self.assertTrue(ui._ptt_holding)
                self.assertEqual(start_spy.call_count, 1)
                self.assertEqual(stop_spy.call_count, 0)

                # Feed audio chunk to confirm recording buffer is NOT cleared on glitch recovery.
                voice.process_audio_chunk(b"\x10\x00" * 100)

                # Transient pressed=False glitch at +40ms.
                clock[0] += 0.04
                touch_dev.current = (0, 0, 0)
                img_glitch = ui.step(force_render=False)
                if img_glitch is not None:
                    img_glitch.close()
                self.assertTrue(ui._ptt_holding)
                self.assertGreater(ui._ptt_release_pending_ts, 0.0)
                self.assertEqual(stop_spy.call_count, 0)

                # Touch returns pressed=True at +80ms (within 150ms debounce window).
                clock[0] += 0.04
                touch_dev.current = (px, py, 1)
                img_recover = ui.step(force_render=False)
                if img_recover is not None:
                    img_recover.close()
                self.assertTrue(ui._ptt_holding)
                self.assertEqual(ui._ptt_release_pending_ts, 0.0)
                self.assertEqual(stop_spy.call_count, 0)
                self.assertEqual(start_spy.call_count, 1)
                self.assertEqual(len(voice._ptt_buffer), 200)

                # Sustained release: still pending at +100ms, finalized at +160ms (>150ms).
                clock[0] += 0.05
                touch_dev.current = (0, 0, 0)
                img_rel = ui.step(force_render=False)
                if img_rel is not None:
                    img_rel.close()
                self.assertTrue(ui._ptt_holding)
                self.assertEqual(stop_spy.call_count, 0)

                clock[0] += 0.10
                self.assertIsNone(ui.step(force_render=False))
                self.assertTrue(ui._ptt_holding)
                self.assertEqual(stop_spy.call_count, 0)

                clock[0] += 0.06
                img_done = ui.step(force_render=False)
                self.assertIsNotNone(img_done)
                if img_done is not None:
                    img_done.close()
                self.assertFalse(ui._ptt_holding)
                self.assertEqual(ui._ptt_release_pending_ts, 0.0)
                self.assertEqual(stop_spy.call_count, 1)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_streaming_deltas_coalesce_redraws_and_message_done_renders_immediately(self) -> None:
        clock = [200.0]

        def fake_monotonic() -> float:
            return clock[0]

        ui, video, hid, voice = self._make_ui()
        try:
            with (
                mock.patch("pinea_hw.ui.app_ui.time.monotonic", side_effect=fake_monotonic),
                mock.patch.object(ui, "_probe_core_health", return_value=False),
                mock.patch.object(ui, "render", wraps=ui.render) as render_spy,
            ):
                base_img = ui.step(force_render=False)
                self.assertIsNotNone(base_img)
                assert base_img is not None
                base_img.close()
                self.assertEqual(render_spy.call_count, 1)

                # Send 15 rapid message.delta chunks at 20ms intervals (300ms total).
                burst_renders = 0
                for idx in range(15):
                    clock[0] += 0.02
                    ui._dispatch_sse_event("message.delta", f'{{"delta":"token{idx} "}}')
                    img = ui.step(force_render=False)
                    if img is not None:
                        burst_renders += 1
                        img.close()

                self.assertLess(burst_renders, 5)
                self.assertGreaterEqual(burst_renders, 1)

                # Final message.done immediately after last delta renders with 0ms wait.
                clock[0] += 0.001
                ui._dispatch_sse_event("message.done", '{"text":"完整回复"}')
                done_img = ui.step(force_render=False)
                self.assertIsNotNone(done_img)
                assert done_img is not None
                done_img.close()
                self.assertEqual(ui.messages[-1].text, "完整回复")
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_wrap_text_binary_search_exactness_cache_and_mock_fallback(self) -> None:
        _wrap_text_cached.cache_clear()
        fonts = FontCache()
        font = fonts.get(15)
        img = Image.new("RGB", (640, 480), (0, 0, 0))
        draw = ImageDraw.Draw(img)
        try:
            samples = [
                "",
                "Short",
                "Hello world, this is a streaming test for PineaCAM touch UI wrapping.",
                "按住下方圆形按钮开始语音对话，或切换软键盘/扫码输入。",
                "Mixed 中英文混排 text with\nexplicit\n\nnewlines and 1234567890 numbers!",
                "Supercalifragilisticexpialidocious",
            ]
            for width in (378, 180, 48, 4):
                for text in samples:
                    expected = _reference_char_wrap(draw, text, font, width)
                    actual = wrap_text(draw, text, font, width)
                    self.assertEqual(actual, expected, msg=f"width={width}, text={text!r}")

            info_before = _wrap_text_cached.cache_info()
            wrap_text(draw, "Cache hit sample text", font, 200)
            wrap_text(draw, "Cache hit sample text", font, 200)
            info_after = _wrap_text_cached.cache_info()
            self.assertEqual(info_after.hits, info_before.hits + 1)

            # Mutating returned list does not corrupt cached entry.
            first = wrap_text(draw, "Mutate guard sample", font, 120)
            first.append("injected")
            second = wrap_text(draw, "Mutate guard sample", font, 120)
            self.assertNotIn("injected", second)

            # Mocked draw.textbbox bypasses cache cleanly.
            with mock.patch.object(ImageDraw.ImageDraw, "textbbox", return_value=(0, 0, 100, 15)) as bbox_mock:
                out = wrap_text(draw, "ABCD", font, 50)
                self.assertGreaterEqual(bbox_mock.call_count, 1)
                self.assertEqual(out, ["A", "B", "C", "D"])

            # Non-PIL mock font falls back cleanly without raising.
            fake_font = object()
            with mock.patch.object(draw, "textbbox", side_effect=lambda _xy, s, font=None: (0, 0, len(s) * 10, 14)):
                self.assertEqual(wrap_text(draw, "ABCDEFG", fake_font, 30), ["ABC", "DEF", "G"])
        finally:
            img.close()

    def test_display_backend_skips_latest_frame_copy_on_live_maix_hardware(self) -> None:
        shown: list[object] = []

        class FakeMaixDisplay:
            def show(self, m_img) -> None:
                shown.append(m_img)

        fake_maix_image = types.SimpleNamespace(
            Format=types.SimpleNamespace(FMT_RGB888="RGB888"),
            from_bytes=lambda w, h, fmt, raw: ("maix_img", w, h, fmt, len(raw)),
        )

        disp = DisplayBackend(mock=False, headless=True)
        disp.mock = False
        disp.headless = False
        disp._display = FakeMaixDisplay()
        disp._maix_image = fake_maix_image
        canvas = Image.new("RGB", (640, 480), (10, 20, 30))
        try:
            with mock.patch.object(canvas, "copy", wraps=canvas.copy) as copy_spy:
                disp.show(canvas)
            self.assertEqual(copy_spy.call_count, 0)
            self.assertEqual(len(shown), 1)
            self.assertIsNone(disp.latest_frame())

            # In mock mode, latest_frame() still receives a copy.
            disp.mock = True
            disp.headless = True
            with mock.patch.object(canvas, "copy", wraps=canvas.copy) as copy_spy_mock:
                disp.show(canvas)
            self.assertEqual(copy_spy_mock.call_count, 1)
            snap = disp.latest_frame()
            self.assertIsNotNone(snap)
            assert snap is not None
            snap.close()
        finally:
            canvas.close()
            disp.close()

    def test_barge_in_and_estop_fire_on_just_pressed_without_double_firing_on_release(self) -> None:
        ui, video, hid, voice = self._make_ui()
        try:
            with mock.patch.object(voice, "interrupt", wraps=voice.interrupt) as int_spy:
                img0 = ui.step()
                if img0 is not None:
                    img0.close()
                barge_hit = next(r for r in ui._hit_regions if r.label == "barge_in")
                bx, by = barge_hit.rect.center
                ui.display.inject_touch(bx, by, True)
                img_press = ui.step(force_render=False)
                if img_press is not None:
                    img_press.close()
                self.assertEqual(int_spy.call_count, 1)

                ui.display.inject_touch(0, 0, False)
                img_rel = ui.step(force_render=False)
                if img_rel is not None:
                    img_rel.close()
                self.assertEqual(int_spy.call_count, 1)

            estop_hit = next(r for r in ui._hit_regions if r.label == "estop_toggle")
            ex, ey = estop_hit.rect.center
            ui.display.inject_touch(ex, ey, True)
            img_ep = ui.step(force_render=False)
            if img_ep is not None:
                img_ep.close()
            self.assertTrue(ui.estop.is_active())

            ui.display.inject_touch(0, 0, False)
            img_er = ui.step(force_render=False)
            if img_er is not None:
                img_er.close()
            self.assertTrue(ui.estop.is_active())
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_cycle_video_source_is_nonblocking_when_set_source_is_slow(self) -> None:
        ui, video, hid, voice = self._make_ui()
        try:
            ui.active_tab = 1
            img0 = ui.step()
            if img0 is not None:
                img0.close()
            cyc_hit = next(r for r in ui._hit_regions if r.label == "cycle_video")
            cx, cy = cyc_hit.rect.center
            orig_set_source = video.set_source
            done_calls: list[str] = []

            def slow_set_source(name: str) -> str:
                time.sleep(0.6)
                res = orig_set_source(name)
                done_calls.append(res)
                return res

            with mock.patch.object(video, "set_source", side_effect=slow_set_source):
                ui.display.inject_touch(cx, cy, True)
                img_p = ui.step(force_render=False)
                if img_p is not None:
                    img_p.close()

                t0 = time.monotonic()
                ui.display.inject_touch(0, 0, False)
                img_r = ui.step(force_render=False)
                elapsed = time.monotonic() - t0
                if img_r is not None:
                    img_r.close()
                self.assertLess(elapsed, 0.35)

                deadline = time.monotonic() + 1.5
                while not done_calls and time.monotonic() < deadline:
                    time.sleep(0.02)
            self.assertEqual(len(done_calls), 1)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()


if __name__ == "__main__":
    unittest.main()
