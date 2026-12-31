"""Tests for GUD loopback source, PNVD USB display protocol, gateway push, and USB scripts."""

from __future__ import annotations

import io
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from fastapi.testclient import TestClient
from PIL import Image
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import VideoConfig, load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.video import (  # noqa: E402
    GUDVideoSource,
    MockVideoSource,
    USBDisplaySource,
    VideoManager,
)
from pinea_hw.video.usb_display import (  # noqa: E402
    MAX_PAYLOAD_BYTES,
    PNVD_CODEC_DIRTY_TILE,
    PNVD_CODEC_FULL_JPEG,
    PNVD_FLAG_VIRTUAL_DISPLAY,
    pack_pnvd_dirty_tile,
    pack_pnvd_header,
)
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


def _make_solid_jpeg(width: int, height: int, color: tuple[int, int, int]) -> bytes:
    img = Image.new("RGB", (width, height), color=color)
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=92)
    img.close()
    return buf.getvalue()


class _MockGUDState:
    def __init__(self) -> None:
        self.connected = False
        self.width = 320
        self.height = 240
        self.jpeg = _make_solid_jpeg(320, 240, (20, 120, 210))
        self.timestamp = 1700000000.5


def _start_mock_gud_server(gud_state: _MockGUDState) -> tuple[ThreadingHTTPServer, threading.Thread]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args) -> None:  # noqa: A002
            return

        def do_GET(self) -> None:  # noqa: N802
            if self.path == "/status":
                body = json.dumps(
                    {
                        "ok": True,
                        "connected": gud_state.connected,
                        "width": gud_state.width,
                        "height": gud_state.height,
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return

            if self.path == "/frame.jpg":
                if not gud_state.connected:
                    self.send_response(503)
                    self.end_headers()
                    return
                self.send_response(200)
                self.send_header("Content-Type", "image/jpeg")
                self.send_header("Content-Length", str(len(gud_state.jpeg)))
                self.send_header("X-Frame-Width", str(gud_state.width))
                self.send_header("X-Frame-Height", str(gud_state.height))
                self.send_header("X-Frame-Timestamp", f"{gud_state.timestamp:.3f}")
                self.end_headers()
                self.wfile.write(gud_state.jpeg)
                return

            self.send_response(404)
            self.end_headers()

    srv = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    th = threading.Thread(target=srv.serve_forever, daemon=True)
    th.start()
    return srv, th


class TestUSBDisplayProtocols(unittest.TestCase):
    def test_video_config_yaml_parsing(self) -> None:
        with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False, encoding="utf-8") as tf:
            tf.write(
                "video:\n"
                "  preferred_source: usb_display\n"
                "  gud_url: http://127.0.0.1:4197\n"
                "  usb_display_port: 9081\n"
                "  usb_display_timeout_s: 3.5\n"
            )
            cfg_path = tf.name
        try:
            cfg = load_config(cfg_path)
            self.assertEqual(cfg.video.preferred_source, "usb_display")
            self.assertEqual(cfg.video.gud_url, "http://127.0.0.1:4197")
            self.assertEqual(cfg.video.usb_display_port, 9081)
            self.assertAlmostEqual(cfg.video.usb_display_timeout_s, 3.5)
        finally:
            os.unlink(cfg_path)

    def test_pnvd_full_jpeg_dirty_tile_and_timeout(self) -> None:
        src = USBDisplaySource(host="127.0.0.1", port=0, timeout_s=0.3, width=160, height=120)
        src.start()
        try:
            self.assertFalse(src.is_connected())
            base_jpeg = _make_solid_jpeg(160, 120, (10, 20, 200))
            tile_jpeg = _make_solid_jpeg(40, 30, (220, 30, 30))

            with socket.create_connection(("127.0.0.1", src.port), timeout=2.0) as sock:
                hdr1 = pack_pnvd_header(
                    PNVD_CODEC_FULL_JPEG,
                    PNVD_FLAG_VIRTUAL_DISPLAY,
                    160,
                    120,
                    1,
                    len(base_jpeg),
                )
                sock.sendall(hdr1 + base_jpeg)

                deadline = time.monotonic() + 2.0
                while not src.is_connected() and time.monotonic() < deadline:
                    time.sleep(0.02)
                self.assertTrue(src.is_connected())
                self.assertTrue(src.virtual_display)

                frame1 = src.read_frame()
                self.assertEqual((frame1.width, frame1.height), (160, 120))
                self.assertEqual(frame1.source, "usb_display")

                tile_payload = pack_pnvd_dirty_tile(20, 15, 40, 30, tile_jpeg)
                hdr2 = pack_pnvd_header(
                    PNVD_CODEC_DIRTY_TILE,
                    0,
                    160,
                    120,
                    2,
                    len(tile_payload),
                )
                sock.sendall(hdr2 + tile_payload)

                deadline = time.monotonic() + 2.0
                while src.virtual_display and time.monotonic() < deadline:
                    time.sleep(0.02)

            frame2 = src.read_frame()
            self.assertEqual((frame2.width, frame2.height), (160, 120))
            with Image.open(io.BytesIO(frame2.jpeg)) as img:
                r_out, g_out, b_out = img.getpixel((5, 5))
                r_in, g_in, b_in = img.getpixel((40, 30))
                self.assertGreater(b_out, 150)
                self.assertLess(r_out, 60)
                self.assertGreater(r_in, 170)
                self.assertLess(b_in, 80)

            time.sleep(0.35)
            self.assertFalse(src.is_connected())
        finally:
            src.stop()

    def test_pnvd_rejects_invalid_headers_and_oversized_payload(self) -> None:
        src = USBDisplaySource(host="127.0.0.1", port=0, timeout_s=2.0)
        src.start()
        try:
            bad_headers = [
                # Bad magic
                pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 100, 100, 1, 10).replace(b"PNVD", b"XXXX", 1),
                # Bad version
                pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 100, 100, 1, 10, version=2),
                # Oversized (> 4 MiB)
                pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 100, 100, 1, MAX_PAYLOAD_BYTES + 1),
                # Invalid dimensions (0 or > 4096)
                pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 0, 100, 1, 10),
                pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 4097, 100, 1, 10),
            ]
            for bad_hdr in bad_headers:
                with socket.create_connection(("127.0.0.1", src.port), timeout=2.0) as sock:
                    sock.settimeout(1.5)
                    sock.sendall(bad_hdr)
                    # Server must close the connection cleanly without reading payload.
                    closed = sock.recv(16)
                    self.assertEqual(closed, b"")
            self.assertFalse(src.is_connected())
        finally:
            src.stop()

    def test_gud_video_source_mock_http_server(self) -> None:
        gud_state = _MockGUDState()
        srv, _th = _start_mock_gud_server(gud_state)
        port = srv.server_address[1]
        src = GUDVideoSource(base_url=f"http://127.0.0.1:{port}", timeout=0.5)
        try:
            self.assertFalse(src.is_connected())
            self.assertFalse(src.is_available())
            with self.assertRaises(RuntimeError):
                src.read_frame()

            gud_state.connected = True
            self.assertTrue(src.is_connected())
            self.assertTrue(src.is_available())

            frame = src.read_frame()
            self.assertEqual(frame.source, "gud")
            self.assertEqual((frame.width, frame.height), (320, 240))
            self.assertAlmostEqual(frame.timestamp, 1700000000.5, places=2)
            self.assertTrue(frame.jpeg.startswith(b"\xff\xd8"))
            self.assertIsNotNone(src.latest_frame())
        finally:
            src.close()
            srv.shutdown()
            srv.server_close()

    def test_gateway_video_push_and_status(self) -> None:
        cfg = load_config(mock=True)
        cfg.video.native_usb_kvm = False
        cfg.video.usb_display_port = 0
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        usb_src = USBDisplaySource(port=0, timeout_s=5.0, width=320, height=240, keep_listening=True)
        gud_src = GUDVideoSource(base_url="http://127.0.0.1:1")  # unreachable loopback
        video_mgr = VideoManager(
            cfg.video,
            sources={
                "gud": gud_src,
                "usb_display": usb_src,
                "mock": MockVideoSource(width=320, height=240),
            },
        )
        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=video_mgr,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            st0 = client.get("/api/v1/status").json()
            self.assertFalse(st0["gud_connected"])
            self.assertFalse(st0["usb_display_connected"])
            self.assertEqual(st0["video_source"], "mock")

            jpeg = _make_solid_jpeg(400, 300, (30, 180, 90))
            push_res = client.post(
                "/api/v1/video/push",
                content=jpeg,
                headers={
                    "Content-Type": "image/jpeg",
                    "X-Frame-Width": "400",
                    "X-Frame-Height": "300",
                    "X-Display-Virtual": "1",
                },
            )
            self.assertEqual(push_res.status_code, 200)
            push_data = push_res.json()
            self.assertTrue(push_data["ok"])
            self.assertEqual(push_data["seq"], 1)
            self.assertEqual(push_data["width"], 400)
            self.assertEqual(push_data["height"], 300)

            st1 = client.get("/api/v1/status").json()
            self.assertTrue(st1["usb_display_connected"])

            mode_res = client.post("/api/v1/mode", json={"video_source": "usb_display"})
            self.assertEqual(mode_res.status_code, 200)
            self.assertEqual(mode_res.json()["video_source"], "usb_display")

            snap = client.get("/api/v1/video/snapshot")
            self.assertEqual(snap.status_code, 200)
            self.assertEqual(snap.headers["X-Video-Source"], "usb_display")
            self.assertEqual(snap.headers["X-Frame-Width"], "400")
            self.assertEqual(snap.headers["X-Frame-Height"], "300")

            # Reject oversized (> 4 MiB) push with 413
            oversized = b"\xff\xd8" + (b"\x00" * (4 * 1024 * 1024 + 10))
            big_res = client.post(
                "/api/v1/video/push",
                content=oversized,
                headers={"Content-Type": "image/jpeg"},
            )
            self.assertEqual(big_res.status_code, 413)

            # Reject wrong content type with 415
            bad_ct = client.post(
                "/api/v1/video/push",
                content=b"{}",
                headers={"Content-Type": "application/json"},
            )
            self.assertEqual(bad_ct.status_code, 415)
        finally:
            voice.stop()
            hid_mgr.close()
            video_mgr.stop()

    def test_video_manager_source_order_auto_priority_and_switching(self) -> None:
        gud_state = _MockGUDState()
        srv, _th = _start_mock_gud_server(gud_state)
        gud_port = srv.server_address[1]

        # Default VideoManager registers native USB sources in expected order (zero builtin_cam, zero usb_display).
        default_vm = VideoManager(VideoConfig(gud_url="http://127.0.0.1:1", usb_display_port=0))
        try:
            self.assertEqual(
                list(default_vm._sources.keys()),
                ["gud", "adb", "mock"],
            )
        finally:
            default_vm.stop()

        # Ephemeral port for legacy USBDisplaySource when native_usb_kvm=False
        usb_src = USBDisplaySource(host="127.0.0.1", port=0, timeout_s=5.0, keep_listening=True)
        usb_src.start()
        gud_src = GUDVideoSource(base_url=f"http://127.0.0.1:{gud_port}", timeout=0.5)
        vm = VideoManager(
            VideoConfig(preferred_source="auto", native_usb_kvm=False, usb_display_port=usb_src.port),
            sources={
                "gud": gud_src,
                "usb_display": usb_src,
                "mock": MockVideoSource(width=320, height=240),
            },
        )
        try:
            # Neither GUD nor USB-Display is connected yet -> auto selects mock
            self.assertEqual(vm.current_source(), "mock")
            self.assertFalse(vm.is_gud_connected())
            self.assertFalse(vm.is_usb_display_connected())

            # Push a PNVD TCP frame while mock is active
            jpeg = _make_solid_jpeg(320, 240, (90, 90, 200))
            with socket.create_connection(("127.0.0.1", usb_src.port), timeout=2.0) as sock:
                sock.sendall(pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 320, 240, 1, len(jpeg)) + jpeg)
            deadline = time.monotonic() + 2.0
            while not vm.is_usb_display_connected() and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertTrue(vm.is_usb_display_connected())

            # auto now prefers usb_display over mock
            self.assertEqual(vm.current_source(), "usb_display")
            self.assertEqual(vm.set_source("auto"), "usb_display")
            # Switching back to mock keeps usb_display listener alive
            self.assertEqual(vm.set_source("mock"), "mock")
            self.assertTrue(vm.is_usb_display_connected())

            # Once GUD connects, auto prefers gud over usb_display and mock
            gud_state.connected = True
            self.assertTrue(vm.is_gud_connected())
            self.assertEqual(vm.set_source("auto"), "gud")
            self.assertEqual(vm.get_snapshot().source, "gud")
        finally:
            vm.stop()
            srv.shutdown()
            srv.server_close()

    def test_pinea_ui_renders_video_sources_and_gud_usb_status(self) -> None:
        cfg = load_config(mock=True)
        cfg.video.native_usb_kvm = False
        cfg.video.usb_display_port = 0
        estop = EStopController(initial_active=False)
        usb_src = USBDisplaySource(port=0, timeout_s=5.0, width=320, height=240, keep_listening=True)
        vm = VideoManager(
            cfg.video,
            sources={
                "usb_display": usb_src,
                "mock": MockVideoSource(width=320, height=240),
            },
        )
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        ui = PineaUI(config=cfg, estop=estop, video=vm, hid=hid, voice=voice, mock=True, headless=True)
        try:
            ui.active_tab = 1
            img_tab2 = ui.step()
            img_tab2.close()

            ui._cycle_video_source()
            self.assertIn(vm.current_source(), ("usb_display", "mock"))
            ui._select_auto_video_source()

            ui.active_tab = 3
            img_tab4 = ui.step()
            img_tab4.close()
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            vm.stop()

    def test_usb_gud_kvm_and_switch_profile_scripts(self) -> None:
        repo_root = Path(__file__).resolve().parents[1]
        gud_script = repo_root / "device-app" / "scripts" / "usb-gud-kvm.sh"
        switch_script = repo_root / "device-app" / "scripts" / "switch_usb_profile.sh"
        deploy_script = repo_root / "device-app" / "scripts" / "deploy.sh"

        for script in (gud_script, switch_script, deploy_script):
            syn = subprocess.run(["bash", "-n", str(script)], capture_output=True, text=True)
            self.assertEqual(syn.returncode, 0, msg=f"{script}: {syn.stderr}")

        gud_dry = subprocess.run(
            ["bash", str(gud_script), "--dry-run", "start"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(gud_dry.returncode, 0, msg=gud_dry.stderr)
        self.assertIn("0x1d50", gud_dry.stdout)
        self.assertIn("0x614d", gud_dry.stdout)
        self.assertIn("/dev/usb-ffs/gud", gud_dry.stdout)
        self.assertIn("--ffs-dir", gud_dry.stdout)
        self.assertIn("3 IN / 4 OUT", gud_dry.stdout)
        self.assertNotIn("ncm.usb1", gud_dry.stdout)

        with tempfile.NamedTemporaryFile("w", delete=False, encoding="utf-8") as tf:
            tf.write(
                "maix_usb_mode=device\n"
                "maix_usb_ncm=1\n"
                "maix_usb_uvc=1\n"
                "other_setting=keep_me\n"
            )
            cfg_path = tf.name

        try:
            env = dict(os.environ, BOOT_CONFIGS=cfg_path)
            res_gud = subprocess.run(
                ["bash", str(switch_script), "device-gud-kvm", "--dry-run"],
                capture_output=True,
                text=True,
                env=env,
            )
            self.assertEqual(res_gud.returncode, 0, msg=res_gud.stderr)
            self.assertIn("other_setting=keep_me", res_gud.stdout)
            self.assertIn("pinea_usb_profile=device-gud-kvm", res_gud.stdout)
            self.assertIn("pinea_usb_vid=0x1d50", res_gud.stdout)
            self.assertIn("pinea_usb_pid=0x614d", res_gud.stdout)
            self.assertIn("pinea_usb_gud=1", res_gud.stdout)
            self.assertIn("maix_usb_ncm=0", res_gud.stdout)
            self.assertIn("maix_usb_rndis=0", res_gud.stdout)
            self.assertIn(".bak", res_gud.stdout)

            res_disp_hid = subprocess.run(
                ["bash", str(switch_script), "usb-display-hid", "--dry-run"],
                capture_output=True,
                text=True,
                env=env,
            )
            self.assertEqual(res_disp_hid.returncode, 0, msg=res_disp_hid.stderr)
            self.assertIn("pinea_usb_profile=usb-display-hid", res_disp_hid.stdout)
            self.assertIn("maix_usb_ncm=0", res_disp_hid.stdout)
            self.assertIn("maix_usb_rndis=0", res_disp_hid.stdout)
            self.assertIn("pinea_usb_gud=1", res_disp_hid.stdout)

            dep_dry = subprocess.run(
                ["bash", str(deploy_script), "--dry-run", "--arch-b", "--host", "192.0.2.10"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(dep_dry.returncode, 0, msg=dep_dry.stderr)
            self.assertIn("arch_mode=b", dep_dry.stdout)
            self.assertIn("build-b-arm64", dep_dry.stdout)
            self.assertIn("no --core-bin", dep_dry.stdout)

            dep_missing_host = subprocess.run(
                ["bash", str(deploy_script), "--dry-run"],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(dep_missing_host.returncode, 0)

            res_stock = subprocess.run(
                ["bash", str(switch_script), "device-stock", "--dry-run"],
                capture_output=True,
                text=True,
                env=env,
            )
            self.assertEqual(res_stock.returncode, 0, msg=res_stock.stderr)
            self.assertIn("other_setting=keep_me", res_stock.stdout)
            self.assertIn("pinea_usb_profile=device-stock", res_stock.stdout)
            self.assertIn("pinea_usb_vid=0x359f", res_stock.stdout)
            self.assertIn("pinea_usb_pid=0x2200", res_stock.stdout)
            self.assertIn("pinea_usb_gud=0", res_stock.stdout)
            self.assertIn("maix_usb_uvc=1", res_stock.stdout)
        finally:
            os.unlink(cfg_path)

    def test_usb_display_placeholder_cached_timeout_reverts_and_callback_fires(self) -> None:
        received = []
        src = USBDisplaySource(
            host="127.0.0.1",
            port=0,
            timeout_s=0.2,
            width=1280,
            height=720,
            on_frame_cb=received.append,
        )
        src.start()
        try:
            ph1 = src.read_frame()
            self.assertEqual((ph1.width, ph1.height), (640, 360))
            with mock.patch("pinea_hw.video.usb_display.Image.new", side_effect=AssertionError("should not re-encode")):
                ph2 = src.read_frame()
            self.assertIs(ph2, ph1)
            self.assertIs(ph2.jpeg, ph1.jpeg)
            self.assertEqual(ph2.timestamp, ph1.timestamp)

            live_jpeg = _make_solid_jpeg(320, 180, (15, 200, 90))
            src.ingest_jpeg(live_jpeg, width=320, height=180)
            self.assertEqual(len(received), 1)
            self.assertEqual(received[0].jpeg, live_jpeg)
            self.assertTrue(src.is_connected())
            self.assertEqual(src.read_frame().jpeg, live_jpeg)

            time.sleep(0.25)
            self.assertFalse(src.is_connected())
            ph3 = src.read_frame()
            self.assertIs(ph3, ph1)
            self.assertIs(ph3.jpeg, ph1.jpeg)

            # Re-register callback via setter and verify PNVD TCP triggers it.
            tcp_frames = []
            src.set_on_frame_callback(tcp_frames.append)
            with socket.create_connection(("127.0.0.1", src.port), timeout=2.0) as sock:
                sock.sendall(pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 320, 180, 7, len(live_jpeg)) + live_jpeg)
            deadline = time.monotonic() + 2.0
            while not tcp_frames and time.monotonic() < deadline:
                time.sleep(0.01)
            self.assertEqual(len(tcp_frames), 1)
            self.assertEqual(tcp_frames[0].jpeg, live_jpeg)
        finally:
            src.stop()

    def test_video_manager_auto_switches_and_notifies_snapshot_immediately(self) -> None:
        class StandbyStub:
            name = "adb"

            def __init__(self) -> None:
                self.closed = 0

            def is_available(self) -> bool:
                return True

            def open(self) -> None:
                pass

            def close(self) -> None:
                self.closed += 1

            def read_frame(self):
                return None

        standby = StandbyStub()
        usb_src = USBDisplaySource(host="127.0.0.1", port=0, timeout_s=2.0, keep_listening=True)
        usb_src.start()
        vm = VideoManager(
            VideoConfig(preferred_source="auto", native_usb_kvm=False, usb_display_port=usb_src.port),
            sources={
                "usb_display": usb_src,
                "adb": standby,
                "mock": MockVideoSource(width=320, height=240),
            },
        )
        vm.start()
        try:
            self.assertEqual(vm.current_source(), "adb")
            snaps = []
            errors = []

            def wait_snap() -> None:
                try:
                    snaps.append(vm.get_snapshot(timeout_s=2.0))
                except BaseException as exc:
                    errors.append(exc)

            th = threading.Thread(target=wait_snap)
            th.start()
            time.sleep(0.05)

            t0 = time.monotonic()
            live_jpeg = _make_solid_jpeg(320, 180, (210, 80, 40))
            with socket.create_connection(("127.0.0.1", usb_src.port), timeout=2.0) as sock:
                sock.sendall(pack_pnvd_header(PNVD_CODEC_FULL_JPEG, 0, 320, 180, 1, len(live_jpeg)) + live_jpeg)

            th.join(timeout=1.5)
            elapsed = time.monotonic() - t0
            self.assertEqual(errors, [])
            self.assertEqual(len(snaps), 1)
            self.assertEqual(snaps[0].source, "usb_display")
            self.assertEqual(snaps[0].jpeg, live_jpeg)
            self.assertLess(elapsed, 0.5)
            self.assertEqual(vm.current_source(), "usb_display")
            self.assertGreaterEqual(standby.closed, 1)
        finally:
            vm.stop()

    def test_usb_display_disconnect_callback_resets_hid_viewport(self) -> None:
        cfg = load_config(mock=True)
        cfg.video.native_usb_kvm = False
        cfg.video.usb_display_port = 0
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        usb_src = USBDisplaySource(port=0, timeout_s=0.2, width=320, height=240, keep_listening=True)
        video_mgr = VideoManager(
            cfg.video,
            sources={
                "usb_display": usb_src,
                "mock": MockVideoSource(width=320, height=240),
            },
        )
        voice = VoicePipeline(
            cfg.voice,
            estop=estop,
            audio_io=MockAudioIO(),
            asr=MockASR(),
            tts=MockTTS(),
        )
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=video_mgr,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            jpeg = _make_solid_jpeg(320, 240, (40, 120, 200))
            push_res = client.post(
                "/api/v1/video/push",
                content=jpeg,
                headers={"Content-Type": "image/jpeg", "X-Display-Virtual": "1"},
            )
            self.assertEqual(push_res.status_code, 200)

            vp_res = client.post(
                "/api/v1/hid/viewport",
                json={"x": 0.5, "y": 0.0, "w": 0.5, "h": 1.0, "monitor_name": "DISPLAY2"},
            )
            self.assertEqual(vp_res.status_code, 200)
            self.assertTrue(client.get("/api/v1/status").json()["hid_viewport"]["active"])

            # Wait for USB display timeout; status check detects disconnect and resets HID viewport once.
            time.sleep(0.25)
            st = client.get("/api/v1/status").json()
            self.assertFalse(st["usb_display_connected"])
            self.assertEqual(
                st["hid_viewport"],
                {"x": 0.0, "y": 0.0, "w": 1.0, "h": 1.0, "active": False, "monitor_name": ""},
            )

            # Re-setting viewport while still disconnected must not spuriously fire disconnect again.
            hid_mgr.set_viewport(0.25, 0.25, 0.5, 0.5, monitor_name="STILL_OFFLINE")
            self.assertFalse(usb_src.is_connected())
            self.assertTrue(hid_mgr.get_viewport()["active"])

            # Reconnect via frame push, start capture loop, and verify loop auto-resets on disconnect.
            video_mgr.start()
            usb_src.ingest_jpeg(jpeg, width=320, height=240, virtual_display=True)
            self.assertTrue(usb_src.is_connected())
            deadline = time.monotonic() + 1.5
            while hid_mgr.get_viewport()["active"] and time.monotonic() < deadline:
                time.sleep(0.05)
            self.assertFalse(hid_mgr.get_viewport()["active"])
        finally:
            voice.stop()
            hid_mgr.close()
            video_mgr.stop()


if __name__ == "__main__":
    unittest.main()
