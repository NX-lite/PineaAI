"""Unit tests for status/health TTL caching and non-blocking dirty-tile encoding."""

from __future__ import annotations

import io
import sys
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

import httpx
from fastapi.testclient import TestClient
from PIL import Image

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import ADBHIDBackend, BTHIDBackend, HIDManager, MockHIDBackend, USBGadgetBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.video import ADBScreenSource, GUDVideoSource, MockVideoSource, USBDisplaySource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


def _make_solid_jpeg(width: int, height: int, rgb: tuple[int, int, int]) -> bytes:
    img = Image.new("RGB", (width, height), color=rgb)
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=85)
    img.close()
    return buf.getvalue()


class TestPerfAndCache(unittest.TestCase):
    def test_gud_video_source_ttl_cache_connected_and_offline(self) -> None:
        clock = [100.0]

        def fake_monotonic() -> float:
            return clock[0]

        connected_probes = [0]

        def connected_handler(request: httpx.Request) -> httpx.Response:
            connected_probes[0] += 1
            return httpx.Response(200, json={"ok": True, "connected": True, "width": 1280, "height": 720})

        with mock.patch("pinea_hw.video.gud_display.time.monotonic", side_effect=fake_monotonic):
            src = GUDVideoSource(
                base_url="http://127.0.0.1:4097",
                transport=httpx.MockTransport(connected_handler),
            )
            try:
                self.assertAlmostEqual(src._connected_ttl_s, 2.5)
                self.assertAlmostEqual(src._offline_ttl_s, 4.0)

                for _ in range(5):
                    self.assertTrue(src.is_connected())
                    self.assertTrue(src.is_available())
                self.assertEqual(connected_probes[0], 1)

                clock[0] += 2.0
                self.assertTrue(src.is_connected())
                self.assertEqual(connected_probes[0], 1)

                self.assertTrue(src.is_connected(force=True))
                self.assertEqual(connected_probes[0], 2)

                clock[0] += 2.6
                self.assertTrue(src.is_connected())
                self.assertEqual(connected_probes[0], 3)
            finally:
                src.close()

        refused_probes = [0]

        def refused_handler(request: httpx.Request) -> httpx.Response:
            refused_probes[0] += 1
            raise httpx.ConnectError("connection refused", request=request)

        with mock.patch("pinea_hw.video.gud_display.time.monotonic", side_effect=fake_monotonic):
            offline_src = GUDVideoSource(
                base_url="http://127.0.0.1:4097",
                transport=httpx.MockTransport(refused_handler),
            )
            try:
                for _ in range(5):
                    self.assertFalse(offline_src.is_connected())
                    self.assertFalse(offline_src.is_available())
                self.assertEqual(refused_probes[0], 1)

                clock[0] += 3.5
                self.assertFalse(offline_src.is_connected())
                self.assertEqual(refused_probes[0], 1)

                self.assertFalse(offline_src.is_connected(force=True))
                self.assertEqual(refused_probes[0], 2)

                clock[0] += 4.1
                self.assertFalse(offline_src.is_connected())
                self.assertEqual(refused_probes[0], 3)
            finally:
                offline_src.close()

    def test_bt_hid_and_adb_availability_ttl_cache(self) -> None:
        clock = [50.0]

        def fake_monotonic() -> float:
            return clock[0]

        bt_probes = [0]

        def bt_handler(request: httpx.Request) -> httpx.Response:
            bt_probes[0] += 1
            return httpx.Response(200, json={"available": True, "paired": True, "reason": "ok"})

        bt = BTHIDBackend(core_url="http://127.0.0.1:4096")
        try:
            with (
                mock.patch("pinea_hw.hid.bt_hid.time.monotonic", side_effect=fake_monotonic),
                mock.patch.object(bt, "_get_client", return_value=httpx.Client(transport=httpx.MockTransport(bt_handler))),
            ):
                for _ in range(4):
                    self.assertTrue(bt.is_available())
                self.assertTrue(bt.is_paired)
                self.assertEqual(bt_probes[0], 1)

                clock[0] += 2.5
                self.assertTrue(bt.is_available())
                self.assertEqual(bt_probes[0], 1)

                self.assertTrue(bt.is_available(force=True))
                self.assertEqual(bt_probes[0], 2)

                clock[0] += 3.1
                self.assertTrue(bt.is_available())
                self.assertEqual(bt_probes[0], 3)
        finally:
            bt.close()

        adb_hid_calls = [0]

        def fake_adb_run(*_args, **_kwargs):
            adb_hid_calls[0] += 1
            return SimpleNamespace(returncode=0, stdout="device\n", stderr="")

        adb_hid = ADBHIDBackend()
        with (
            mock.patch("pinea_hw.hid.adb_hid.time.monotonic", side_effect=fake_monotonic),
            mock.patch("pinea_hw.hid.adb_hid.shutil.which", return_value="/usr/bin/adb"),
            mock.patch("pinea_hw.hid.adb_hid.subprocess.run", side_effect=fake_adb_run),
        ):
            for _ in range(4):
                self.assertTrue(adb_hid.is_available())
            self.assertEqual(adb_hid_calls[0], 1)

            self.assertTrue(adb_hid.is_available(force=True))
            self.assertEqual(adb_hid_calls[0], 2)

            clock[0] += 3.1
            self.assertTrue(adb_hid.is_available())
            self.assertEqual(adb_hid_calls[0], 3)

        adb_screen_calls = [0]

        def fake_screen_run(*_args, **_kwargs):
            adb_screen_calls[0] += 1
            return SimpleNamespace(returncode=0, stdout="device\n", stderr="")

        adb_screen = ADBScreenSource()
        with (
            mock.patch("pinea_hw.video.adb_screen.time.monotonic", side_effect=fake_monotonic),
            mock.patch("pinea_hw.video.adb_screen.shutil.which", return_value="/usr/bin/adb"),
            mock.patch("pinea_hw.video.adb_screen.subprocess.run", side_effect=fake_screen_run),
        ):
            for _ in range(4):
                self.assertTrue(adb_screen.is_available())
            self.assertEqual(adb_screen_calls[0], 1)

            clock[0] += 3.1
            self.assertTrue(adb_screen.is_available())
            self.assertEqual(adb_screen_calls[0], 2)

    def test_usb_display_dirty_tile_nonblocking_and_stale_generation_guard(self) -> None:
        src = USBDisplaySource(host="127.0.0.1", port=0, timeout_s=5.0, width=320, height=240)
        try:
            seed_jpeg = _make_solid_jpeg(320, 240, (200, 20, 20))
            src.ingest_jpeg(seed_jpeg, width=320, height=240, seq=1)

            tile_jpeg = _make_solid_jpeg(60, 40, (20, 40, 220))
            seq, w, h = src.ingest_dirty_tile(320, 240, 40, 30, 60, 40, tile_jpeg, seq=2)
            self.assertEqual((seq, w, h), (2, 320, 240))

            frame = src.read_frame()
            self.assertTrue(frame.jpeg.startswith(b"\xff\xd8"))
            with Image.open(io.BytesIO(frame.jpeg)) as img:
                self.assertEqual(img.size, (320, 240))
                r_out, _g_out, b_out = img.getpixel((10, 10))
                r_in, _g_in, b_in = img.getpixel((60, 50))
                self.assertGreater(r_out, 150)
                self.assertLess(b_out, 60)
                self.assertGreater(b_in, 150)
                self.assertLess(r_in, 60)

            # Pause full-canvas JPEG encoding inside ingest_dirty_tile to verify non-blocking reads
            # and stale-generation protection when a newer full frame arrives mid-encode.
            encode_started = threading.Event()
            allow_finish = threading.Event()
            orig_save = Image.Image.save
            intercepted = [False]

            def gated_save(img_self, fp, *args, **kwargs):
                if not intercepted[0] and img_self.size == (320, 240):
                    intercepted[0] = True
                    encode_started.set()
                    allow_finish.wait(timeout=3.0)
                return orig_save(img_self, fp, *args, **kwargs)

            errors: list[BaseException] = []

            def run_tile() -> None:
                try:
                    src.ingest_dirty_tile(320, 240, 80, 80, 60, 40, tile_jpeg, seq=3)
                except BaseException as exc:
                    errors.append(exc)

            with mock.patch.object(Image.Image, "save", gated_save):
                worker = threading.Thread(target=run_tile)
                worker.start()
                self.assertTrue(encode_started.wait(timeout=2.0))

                t0 = time.monotonic()
                self.assertTrue(src.is_connected())
                current = src.read_frame()
                elapsed = time.monotonic() - t0
                self.assertLess(elapsed, 0.2)
                self.assertEqual(current.width, 320)

                newer_full_jpeg = _make_solid_jpeg(320, 240, (20, 200, 40))
                src.ingest_jpeg(newer_full_jpeg, width=320, height=240, seq=4)

                allow_finish.set()
                worker.join(timeout=2.0)

            self.assertEqual(errors, [])
            self.assertEqual(src.read_frame().jpeg, newer_full_jpeg)
        finally:
            src.stop()

    def test_gateway_status_caches_core_health_and_avoids_double_gud_probe(self) -> None:
        clock = [200.0]

        def fake_monotonic() -> float:
            return clock[0]

        health_calls = [0]
        gud_calls = [0]

        def core_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/health":
                health_calls[0] += 1
                return httpx.Response(
                    200,
                    json={"status": "ok", "provider": "openai", "model": "gpt-4o-mini", "llm_ready": True},
                )
            return httpx.Response(404)

        def gud_handler(request: httpx.Request) -> httpx.Response:
            gud_calls[0] += 1
            return httpx.Response(200, json={"ok": True, "connected": False})

        cfg = load_config(mock=True)
        cfg.video.usb_display_port = 0
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        gud_src = GUDVideoSource(
            base_url="http://127.0.0.1:4097",
            transport=httpx.MockTransport(gud_handler),
        )
        video_mgr = VideoManager(
            cfg.video,
            sources={"gud": gud_src, "mock": MockVideoSource(width=320, height=240)},
        )
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        # Reset after VideoManager.__init__ initial auto-selection probe.
        gud_calls[0] = 0

        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=video_mgr,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
            core_transport=httpx.MockTransport(core_handler),
        )
        client = TestClient(app)
        try:
            with mock.patch("pinea_hw.gateway.server.time.monotonic", side_effect=fake_monotonic):
                st1 = client.get("/api/v1/status")
                self.assertEqual(st1.status_code, 200)
                self.assertEqual(health_calls[0], 1)
                self.assertEqual(gud_calls[0], 1)

                clock[0] += 0.5
                st2 = client.get("/api/v1/status")
                self.assertEqual(st2.status_code, 200)
                self.assertEqual(health_calls[0], 1)
                self.assertEqual(gud_calls[0], 2)

                clock[0] += 1.6
                st3 = client.get("/api/v1/status")
                self.assertEqual(st3.status_code, 200)
                self.assertEqual(health_calls[0], 2)
        finally:
            voice.stop()
            hid_mgr.close()
            video_mgr.stop()

    def test_usb_gadget_keyboard_report_length_gs2_and_6_to_8_retry(self) -> None:
        writes: list[tuple[str, list[int]]] = []

        class FakeHid8Byte:
            def __init__(self, dev_type: str) -> None:
                self.dev_type = dev_type

            def write(self, data: list[int]) -> None:
                if self.dev_type == "kbd" and len(data) != 8:
                    raise ValueError("data too short, need 8 bytes for keyboard device")
                writes.append((self.dev_type, list(data)))

        fake_mod = SimpleNamespace(
            DeviceType=SimpleNamespace(DEVICE_TOUCHPAD="tp", DEVICE_MOUSE="ms", DEVICE_KEYBOARD="kbd"),
            Hid=FakeHid8Byte,
        )

        # Even when hid.GS0 is 6 (touchpad), open() stays at 8 unless hid.GS2 specifies 6.
        with (
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
                return_value={"hid.GS0": 6, "hid.GS1": 4, "hid.GS2": 8},
            ),
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_protocols",
                return_value={},
            ),
        ):
            usb = USBGadgetBackend(maix_hid_module=fake_mod)
            usb.open()
            self.assertEqual(usb._kbd_report_length, 8)
            usb.release_all()
            self.assertTrue(any(kind == "kbd" and len(rep) == 8 for kind, rep in writes))

        # Force 6-byte initial state and verify 6 -> 8 byte retry recovery without warning logs.
        writes.clear()
        with (
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
                return_value={"hid.GS0": 6, "hid.GS2": 6},
            ),
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_protocols",
                return_value={},
            ),
        ):
            usb2 = USBGadgetBackend(maix_hid_module=fake_mod)
            usb2.open()
            self.assertEqual(usb2._kbd_report_length, 6)
            usb2._write_keyboard(0, [])
            self.assertEqual(usb2._kbd_report_length, 8)
            self.assertEqual(writes, [("kbd", [0] * 8)])

    def test_estop_ui_toggle_nonblocking_with_slow_hid_release(self) -> None:
        release_started = threading.Event()
        release_done = threading.Event()

        class SlowHIDBackend(MockHIDBackend):
            def release_all(self) -> None:
                release_started.set()
                time.sleep(0.25)
                super().release_all()
                release_done.set()

        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        slow_hid = SlowHIDBackend()
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": slow_hid})
        try:
            t0 = time.monotonic()
            active = estop.toggle("ui_top_bar")
            elapsed = time.monotonic() - t0
            self.assertTrue(active)
            self.assertTrue(estop.is_active())
            self.assertLess(elapsed, 0.05)
            self.assertTrue(release_started.wait(timeout=1.0))
            self.assertTrue(release_done.wait(timeout=1.0))
            self.assertTrue(any(ev["action"] == "release_all" for ev in slow_hid.events))
        finally:
            hid_mgr.close()


if __name__ == "__main__":
    unittest.main()
