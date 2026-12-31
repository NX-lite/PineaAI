"""Regression tests for zero-camera native USB KVM, PNIB parity, E2 scripts, C9 ADB, epoch/baseline gating, and host-bridge S10 hardening."""

from __future__ import annotations

import io
import json
import re
import sys
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

import httpx
from fastapi.testclient import TestClient
from PIL import Image

REPO_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO_ROOT / "device-app"))
sys.path.insert(0, str(REPO_ROOT / "host-bridge" / "src"))

from pinea_hw.config import Config, VideoConfig, load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import ADBHIDBackend, HIDManager, MockHIDBackend  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.video import ADBScreenSource, GUDVideoSource, MockVideoSource, VideoFrame, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


def _make_jpeg(width: int = 320, height: int = 240, color: tuple[int, int, int] = (20, 120, 210)) -> bytes:
    img = Image.new("RGB", (width, height), color=color)
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=85)
    img.close()
    return buf.getvalue()


class TestNoCameraNativeUSBKVM(unittest.TestCase):
    def test_video_manager_excludes_builtin_cam_and_disables_network_push_by_default(self) -> None:
        cfg = VideoConfig()
        self.assertTrue(cfg.native_usb_kvm)

        vm = VideoManager(VideoConfig(gud_url="http://127.0.0.1:1", usb_display_port=0), allow_mock=False)
        try:
            self.assertEqual(list(vm._sources.keys()), ["gud", "adb"])
            self.assertNotIn("builtin_cam", vm._sources)
            self.assertNotIn("usb_display", vm._sources)
            self.assertNotIn("mock", vm._sources)
            with self.assertRaises(ValueError):
                vm.set_source("builtin_cam")
            with self.assertRaises(ValueError):
                vm.set_source("usb_display")
            with self.assertRaises(RuntimeError):
                vm.push_usb_display_frame(_make_jpeg(), width=320, height=240)
        finally:
            vm.stop()

    def test_gateway_rejects_builtin_cam_and_network_video_push_in_native_usb_kvm(self) -> None:
        cfg = load_config(mock=True)
        self.assertTrue(cfg.video.native_usb_kvm)
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        video_mgr = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=video_mgr,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            r_cam = client.post("/api/v1/mode", json={"video_source": "builtin_cam"})
            self.assertEqual(r_cam.status_code, 400)

            r_usb_disp = client.post("/api/v1/mode", json={"video_source": "usb_display"})
            self.assertEqual(r_usb_disp.status_code, 400)

            r_push = client.post(
                "/api/v1/video/push",
                content=_make_jpeg(),
                headers={"Content-Type": "image/jpeg"},
            )
            self.assertEqual(r_push.status_code, 403)
            self.assertEqual(r_push.json()["error"], "network_video_push_disabled_in_native_usb_kvm")
        finally:
            voice.stop()
            hid_mgr.close()
            video_mgr.stop()

    def test_web_ui_and_touch_ui_have_no_camera_kvm_or_make_display_hints(self) -> None:
        index_html = (REPO_ROOT / "device-app" / "pinea_hw" / "gateway" / "static" / "index.html").read_text(
            encoding="utf-8"
        )
        app_ui_py = (REPO_ROOT / "device-app" / "pinea_hw" / "ui" / "app_ui.py").read_text(encoding="utf-8")

        for forbidden in ("usb-display-banner", "pinea-host display", "make display", "九点标定", "9-point"):
            self.assertNotIn(forbidden, index_html)
            self.assertNotIn(forbidden, app_ui_py)

        self.assertIn("native-usb-banner", index_html)
        self.assertIn("badge-epoch", index_html)
        self.assertIn("badge-baseline", index_html)
        self.assertIn("Windows IDD Bulk", app_ui_py)
        self.assertIn("macOS DriverKit", app_ui_py)
        self.assertIn("Linux GUD", app_ui_py)


class TestE1E2ScriptsAndPNIBWireParity(unittest.TestCase):
    def test_usb_gud_kvm_and_switch_profile_e2_compliance(self) -> None:
        gud_sh = (REPO_ROOT / "device-app" / "scripts" / "usb-gud-kvm.sh").read_text(encoding="utf-8")
        switch_sh = (REPO_ROOT / "device-app" / "scripts" / "switch_usb_profile.sh").read_text(encoding="utf-8")
        gud_main = (REPO_ROOT / "core-go" / "cmd" / "pinea-gud" / "main.go").read_text(encoding="utf-8")

        # Zero ncm.usb1 in usb-gud-kvm.sh
        self.assertNotIn("ncm.usb1", gud_sh)
        for fn in ("hid.GS0", "hid.GS1", "hid.GS2", "ffs.gud"):
            self.assertIn(fn, gud_sh)
        self.assertIn("3 IN / 4 OUT", gud_sh)

        # Exact --ffs-dir flag parity with pinea-gud/main.go
        self.assertIn('flag.String("ffs-dir"', gud_main)
        self.assertIn('--ffs-dir "$FFS_DIR"', gud_sh)
        self.assertIn("--ffs-dir $FFS_DIR", gud_sh)
        self.assertIsNone(re.search(r"--ffs\s+\"?\$FFS_DIR", gud_sh))

        # Native USB KVM profiles disable NCM/RNDIS/UVC
        self.assertIn("usb-display-hid", switch_sh)
        self.assertIn("maix_usb_ncm=0", switch_sh)
        self.assertIn("maix_usb_rndis=0", switch_sh)
        self.assertIn("pinea_usb_gud=1", switch_sh)

    def test_e1_arch_b_deploy_and_makefile_separation(self) -> None:
        app_yaml = (REPO_ROOT / "device-app" / "app.yaml").read_text(encoding="utf-8")
        deploy_sh = (REPO_ROOT / "device-app" / "scripts" / "deploy.sh").read_text(encoding="utf-8")
        makefile = (REPO_ROOT / "Makefile").read_text(encoding="utf-8")

        self.assertIn("pinea-gud", app_yaml)
        self.assertNotIn("pinea-core", app_yaml)

        self.assertNotIn("198.51.100.21", deploy_sh)
        self.assertNotIn("198.51.100.21", makefile)
        self.assertIn("--arch-b", deploy_sh)
        self.assertIn("build-b-arm64", makefile)
        self.assertIn("deploy-b", makefile)
        self.assertIn("build-all-arm64-legacy", makefile)
        self.assertIn("deploy-legacy", makefile)

    def test_pnib_wire_protocol_byte_for_byte_parity(self) -> None:
        win_h = (REPO_ROOT / "host-bridge" / "windows" / "idd-usb-driver" / "protocol.h").read_text(encoding="utf-8")
        mac_h = (REPO_ROOT / "host-bridge" / "macos" / "usb-display-driver" / "protocol.h").read_text(encoding="utf-8")
        go_bulk = (REPO_ROOT / "core-go" / "internal" / "gud" / "bulk_idd.go").read_text(encoding="utf-8")
        win_inf = (REPO_ROOT / "host-bridge" / "windows" / "idd-usb-driver" / "PineaUsbIdd.inf").read_text(
            encoding="utf-8"
        )
        mac_plist = (REPO_ROOT / "host-bridge" / "macos" / "usb-display-driver" / "Info.plist").read_text(
            encoding="utf-8"
        )

        # Constants & EP0 control request parity across C headers and Go receiver
        for token in (
            "0x42494E50",
            "0x0001",
            "0x0002",
            "0x0004",
            "0x0008",
            "0x0010",
            "0x70",
            "0x71",
            "0x72",
            "0x73",
        ):
            self.assertIn(token, win_h)
            self.assertIn(token, mac_h)
            self.assertIn(token, go_bulk)

        # C static_assert struct sizes and field offsets match Go PNIBHeaderSize/etc.
        for assertion in (
            "sizeof(PnibFrameHeader) == 32",
            "sizeof(PnibDescriptor) == 32",
            "sizeof(PnibSetModeReq) == 12",
            "sizeof(PnibDeviceStatus) == 16",
            "offsetof(PnibFrameHeader, magic) == 0",
            "offsetof(PnibFrameHeader, version) == 4",
            "offsetof(PnibFrameHeader, flags) == 6",
            "offsetof(PnibFrameHeader, connection_epoch) == 8",
            "offsetof(PnibFrameHeader, frame_seq) == 12",
            "offsetof(PnibFrameHeader, x) == 16",
            "offsetof(PnibFrameHeader, y) == 18",
            "offsetof(PnibFrameHeader, w) == 20",
            "offsetof(PnibFrameHeader, h) == 22",
            "offsetof(PnibFrameHeader, display_w) == 24",
            "offsetof(PnibFrameHeader, display_h) == 26",
            "offsetof(PnibFrameHeader, payload_len) == 28",
        ):
            self.assertIn(assertion, win_h)
            self.assertIn(assertion, mac_h)

        self.assertIn("PNIBHeaderSize             = 32", go_bulk)
        self.assertIn("PNIBDescriptorSize         = 32", go_bulk)
        self.assertIn("PNIBSetModeSize            = 12", go_bulk)
        self.assertIn("PNIBStatusSize             = 16", go_bulk)

        # Driver INF / Info.plist bind ONLY MI_03 (0x1D50:0x614D = 7504:24909)
        self.assertIn(r"USB\VID_1D50&PID_614D&MI_03", win_inf)
        for bad_mi in ("MI_00", "MI_01", "MI_02"):
            self.assertNotIn(rf"VID_1D50&PID_614D&{bad_mi}", win_inf)
        self.assertIn("<integer>7504</integer>", mac_plist)
        self.assertIn("<integer>24909</integer>", mac_plist)
        self.assertIn("<integer>3</integer>", mac_plist)


class TestADBWiredC9AndSharedSerial(unittest.TestCase):
    def test_adb_hid_c9_right_up_unsupported_buttons_and_release_all_zero_taps(self) -> None:
        cmds: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            cmds.append(list(cmd))
            return SimpleNamespace(returncode=0, stdout="", stderr="")

        adb = ADBHIDBackend(serial="USB123456")
        with mock.patch("pinea_hw.hid.adb_hid.subprocess.run", side_effect=fake_run):
            # Unsupported buttons must explicitly fail with 0 taps
            for btn in ("right", "middle"):
                with self.assertRaises(ValueError) as ctx:
                    adb.mouse_button(btn, False, x=500, y=500)
                self.assertEqual(str(ctx.exception), "unsupported_adb_button")
                with self.assertRaises(ValueError):
                    adb.click(500, 500, button=btn)
                with self.assertRaises(ValueError):
                    adb.double_click(500, 500, button=btn)
                with self.assertRaises(ValueError):
                    adb.drag(0, 0, 100, 100, button=btn)

            # Left button up & release_all emit 0 taps; button hold raises NotImplementedError
            adb.mouse_button("left", False, x=250, y=350)
            adb.release_all()
            with self.assertRaises(NotImplementedError):
                adb.mouse_button("left", True, x=250, y=350)
            with self.assertRaises(ValueError):
                adb.mouse_button("left", "false")  # type: ignore[arg-type]
            with self.assertRaises(ValueError):
                adb.mouse_button("left", 0)  # type: ignore[arg-type]

        self.assertEqual(cmds, [])

    def test_adb_rejects_wireless_serials_and_shares_wired_serial_and_display_id(self) -> None:
        for bad_serial in ("192.168.1.55:5555", "adb-serial._adb-tls-connect._tcp"):
            with self.assertRaises(ValueError):
                ADBHIDBackend(serial=bad_serial)
            with self.assertRaises(ValueError):
                ADBScreenSource(serial=bad_serial)

        # adb devices listing with only wireless devices must report unavailable
        wireless_out = "List of devices attached\n192.168.1.55:5555\tdevice\nadb-1._adb-tls-connect._tcp\tdevice\n"
        with (
            mock.patch("pinea_hw.hid.adb_hid.shutil.which", return_value="/usr/bin/adb"),
            mock.patch(
                "pinea_hw.hid.adb_hid.subprocess.run",
                return_value=SimpleNamespace(returncode=0, stdout=wireless_out, stderr=""),
            ),
            mock.patch("pinea_hw.video.adb_screen.shutil.which", return_value="/usr/bin/adb"),
            mock.patch(
                "pinea_hw.video.adb_screen.subprocess.run",
                return_value=SimpleNamespace(returncode=0, stdout=wireless_out, stderr=""),
            ),
        ):
            self.assertFalse(ADBHIDBackend().is_available(force=True))
            self.assertFalse(ADBScreenSource().is_available(force=True))

        # Config.sync_adb_target shares wired serial & display_id across VideoManager and HIDManager
        cfg = Config(adb_serial="R58N12345AB", adb_display_id=2)
        cfg.sync_adb_target()
        vm = VideoManager(cfg.video, allow_mock=False)
        hm = HIDManager(cfg.hid, estop=EStopController(initial_active=False), allow_mock=False)
        try:
            adb_src = vm._sources["adb"]
            adb_hid = hm._backends["adb"]
            self.assertEqual(adb_src.serial, "R58N12345AB")
            self.assertEqual(adb_src.display_id, 2)
            self.assertEqual(adb_hid.serial, "R58N12345AB")
            self.assertEqual(adb_hid.display_id, 2)
            self.assertEqual(adb_src._adb_cmd("get-state"), ["adb", "-s", "R58N12345AB", "get-state"])
        finally:
            hm.close()
            vm.stop()

        conflict_cfg = Config()
        conflict_cfg.video.adb_serial = "SERIAL_A"
        conflict_cfg.hid.adb_serial = "SERIAL_B"
        with self.assertRaises(ValueError):
            conflict_cfg.sync_adb_target()


class TestEpochBaselineGatingAndStrictBoolGateway(unittest.TestCase):
    def test_gud_epoch_baseline_gating_prevents_stale_frames_and_blocks_hid(self) -> None:
        jpeg1 = _make_jpeg(320, 240, (10, 180, 90))
        state = {
            "connected": True,
            "connection_epoch": 1,
            "baseline_complete": False,
            "frame_seq": 0,
            "protocol": "idd-bulk",
            "jpeg": jpeg1,
        }

        def gud_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/status":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "connected": state["connected"],
                        "connection_epoch": state["connection_epoch"],
                        "baseline_complete": state["baseline_complete"],
                        "frame_seq": state["frame_seq"],
                        "protocol": state["protocol"],
                        "width": 320,
                        "height": 240,
                    },
                )
            if request.url.path == "/frame.jpg":
                if not state["connected"]:
                    return httpx.Response(503, json={"ok": False, "error": "disconnected"})
                if not state["baseline_complete"]:
                    return httpx.Response(503, json={"ok": False, "error": "baseline_incomplete"})
                return httpx.Response(
                    200,
                    content=state["jpeg"],
                    headers={
                        "Content-Type": "image/jpeg",
                        "X-Frame-Width": "320",
                        "X-Frame-Height": "240",
                        "X-Connection-Epoch": str(state["connection_epoch"]),
                        "X-Frame-Seq": str(state["frame_seq"]),
                    },
                )
            return httpx.Response(404)

        gud_src = GUDVideoSource(
            base_url="http://127.0.0.1:4097",
            transport=httpx.MockTransport(gud_handler),
            connected_ttl_s=0.0,
            offline_ttl_s=0.0,
        )
        cfg = load_config(mock=False)
        estop = EStopController(initial_active=False)
        mock_hid = MockHIDBackend()
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": mock_hid})
        disconnects = [0]
        vm = VideoManager(
            cfg.video,
            sources={"gud": gud_src},
            on_disconnect_cb=lambda: disconnects.__setitem__(0, disconnects[0] + 1),
            allow_mock=False,
        )
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=vm,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            # Connected but baseline_complete=False -> HID blocked with 409, snapshot 503
            self.assertFalse(vm.is_baseline_complete())
            self.assertIsNone(gud_src.latest_frame())
            blocked_click = client.post("/api/v1/hid/action", json={"action": "click", "x": 500, "y": 500})
            self.assertEqual(blocked_click.status_code, 409)
            self.assertEqual(blocked_click.json()["error"], "video_baseline_incomplete")

            # release_all remains allowed even while baseline_incomplete
            rel = client.post("/api/v1/hid/action", json={"action": "release_all"})
            self.assertEqual(rel.status_code, 200)

            # Freeze preview does NOT fake baseline_complete
            vm.set_frozen(True)
            self.assertFalse(vm.is_baseline_complete())
            vm.set_frozen(False)

            # Complete baseline in epoch 1 -> snapshot and HID work
            state["baseline_complete"] = True
            state["frame_seq"] = 1
            snap = vm.get_snapshot(timeout_s=0.5)
            self.assertEqual(snap.connection_epoch, 1)
            self.assertTrue(snap.baseline_complete)
            ok_click = client.post("/api/v1/hid/action", json={"action": "click", "x": 500, "y": 500})
            self.assertEqual(ok_click.status_code, 200)

            # Disconnect -> 503 clears stale frame, fires disconnect callback, blocks HID
            state["connected"] = False
            state["baseline_complete"] = False
            state["connection_epoch"] = 2
            with self.assertRaises(RuntimeError):
                gud_src.read_frame()
            self.assertIsNone(gud_src.latest_frame())
            self.assertFalse(vm.is_gud_connected())
            self.assertGreaterEqual(disconnects[0], 1)
            with self.assertRaises(TimeoutError):
                vm.get_latest_frame(refresh=False, timeout_s=0.0)
            after_disconn = client.post("/api/v1/hid/action", json={"action": "click", "x": 500, "y": 500})
            self.assertEqual(after_disconn.status_code, 409)

            # Pre-switch / wrong-generation frame is dropped
            stale_gen_frame = VideoFrame(
                jpeg=jpeg1,
                width=320,
                height=240,
                timestamp=1.0,
                source="gud",
                connection_epoch=1,
                baseline_complete=True,
                source_generation=999,
            )
            self.assertFalse(vm._publish_captured_frame("gud", gud_src, vm.source_generation, stale_gen_frame))
        finally:
            voice.stop()
            hid_mgr.close()
            vm.stop()

    def test_gateway_mouse_button_strict_bool_and_estop_omitted_active_lock_only(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        mock_hid = MockHIDBackend()
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": mock_hid})
        vm = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=vm,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            # Strict boolean down required in REST /api/v1/hid/action
            for bad_down in ("false", "true", 0, 1, None):
                payload = {"action": "mouse_button", "button": "left", "x": 100, "y": 200}
                if bad_down is not None:
                    payload["down"] = bad_down
                res = client.post("/api/v1/hid/action", json=payload)
                self.assertEqual(res.status_code, 400, msg=f"Expected 400 for down={bad_down!r}")

            ok_down = client.post(
                "/api/v1/hid/action",
                json={"action": "mouse_button", "button": "left", "down": True, "x": 100, "y": 200},
            )
            self.assertEqual(ok_down.status_code, 200)
            ok_up = client.post(
                "/api/v1/hid/action",
                json={"action": "mouse_button", "button": "left", "down": False, "x": 100, "y": 200},
            )
            self.assertEqual(ok_up.status_code, 200)

            # Strict boolean down required in MCP hid_action
            mcp_bad = client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "tools/call",
                    "params": {
                        "name": "hid_action",
                        "arguments": {"action": "mouse_button", "button": "left", "down": "false"},
                    },
                },
            )
            self.assertEqual(mcp_bad.json()["error"]["code"], -32602)

            # REST /api/v1/estop with omitted active locks and never toggles/clears
            r_lock = client.post("/api/v1/estop", json={})
            self.assertEqual(r_lock.status_code, 200)
            self.assertTrue(r_lock.json()["estop"])
            r_still_locked = client.post("/api/v1/estop", json={"reason": "repeat"})
            self.assertEqual(r_still_locked.status_code, 200)
            self.assertTrue(r_still_locked.json()["estop"])
            self.assertEqual(client.post("/api/v1/estop", json={"active": "false"}).status_code, 422)

            # MCP estop with omitted active keeps E-Stop locked; explicit active=False clears
            mcp_lock = client.post(
                "/mcp",
                json={"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "estop", "arguments": {}}},
            )
            self.assertFalse(mcp_lock.json()["result"]["isError"])
            self.assertTrue(estop.is_active())

            mcp_clear = client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 3,
                    "method": "tools/call",
                    "params": {"name": "estop", "arguments": {"active": False}},
                },
            )
            self.assertFalse(mcp_clear.json()["result"]["isError"])
            self.assertFalse(estop.is_active())
        finally:
            voice.stop()
            hid_mgr.close()
            vm.stop()

    def test_ui_usb_plugin_rising_edge_auto_switches_to_preview_without_hijack(self) -> None:
        from pinea_hw.ui.app_ui import PineaUI, PendingPermission

        class _FakeGUDVideo:
            def __init__(self) -> None:
                self.connected = False
                self.baseline = False
                self.width = 1280
                self.height = 720

            def current_source(self) -> str:
                return "gud"

            def list_sources(self) -> list[str]:
                return ["gud"]

            def is_gud_connected(self) -> bool:
                return self.connected

            def is_baseline_complete(self) -> bool:
                return self.baseline

            def status_metadata(self) -> dict[str, object]:
                return {
                    "active_source": "gud",
                    "gud_connected": self.connected,
                    "baseline_complete": self.baseline,
                    "connection_epoch": 1 if self.connected else 0,
                    "video_protocol": "idd-bulk",
                }

            def get_latest_frame(self, refresh: bool = False, timeout_s: float = 0.0):
                del refresh, timeout_s
                raise TimeoutError("no frame")

        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False)
        video = _FakeGUDVideo()
        hid = HIDManager(cfg.hid, estop=estop, backends={"mock": MockHIDBackend()})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        ui = PineaUI(
            config=cfg,
            estop=estop,
            video=video,  # type: ignore[arg-type]
            hid=hid,
            voice=voice,
            mock=True,
            headless=True,
        )
        try:
            self.assertEqual(ui.active_tab, 0)

            # Disconnected / incomplete baseline stays on Tab 0
            ui.step(force_render=False)
            self.assertEqual(ui.active_tab, 0)
            video.connected = True
            ui.step(force_render=False)
            self.assertEqual(ui.active_tab, 0)

            # Blocking modal suppresses rising-edge switch
            ui._pending_perm = PendingPermission("p1", "hid_action", "click")
            video.baseline = True
            ui.step(force_render=False)
            self.assertEqual(ui.active_tab, 0)
            ui._pending_perm = None

            # Disconnect then clean rising edge auto-switches Tab 0 -> Tab 1
            video.connected = False
            video.baseline = False
            ui.step(force_render=False)
            video.connected = True
            video.baseline = True
            ui.step(force_render=False)
            self.assertEqual(ui.active_tab, 1)

            # Manual switch back to Tab 0 or Tab 2 while still connected (True -> True) is never hijacked
            ui.active_tab = 0
            ui.step(force_render=False)
            self.assertEqual(ui.active_tab, 0)
            ui.active_tab = 2
            ui.step(force_render=False)
            self.assertEqual(ui.active_tab, 2)
        finally:
            voice.stop()
            hid.close()

    def test_usb_display_config_topology_sync_gateway_and_touch_ui(self) -> None:
        from types import SimpleNamespace
        from pinea_hw.hid.usb_gadget import USBGadgetBackend
        from pinea_hw.ui.app_ui import PineaUI

        dc_state = {
            "width": 1920,
            "height": 1080,
            "refresh_hz": 60,
            "topology": "clone",
            "stream_max_width": 1280,
            "stream_max_height": 720,
            "max_refresh_hz": 60,
            "config_seq": 1,
        }
        calls: list[tuple[str, str, dict[str, object]]] = []

        def gud_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/status":
                return httpx.Response(
                    200,
                    json={
                        "ok": True,
                        "connected": True,
                        "connection_epoch": 2,
                        "baseline_complete": True,
                        "frame_seq": 5,
                        "protocol": "idd-bulk",
                        "desired_topology": dc_state["topology"],
                        "config_seq": dc_state["config_seq"],
                        "display_config": dict(dc_state),
                    },
                )
            if request.url.path == "/display-config" and request.method == "GET":
                calls.append(("GET", "/display-config", {}))
                return httpx.Response(200, json=dict(dc_state))
            if request.url.path == "/display-config" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                calls.append(("POST", "/display-config", body))
                for k in ("width", "height", "refresh_hz", "topology", "stream_max_width", "stream_max_height", "max_refresh_hz"):
                    if k in body and body[k] is not None:
                        dc_state[k] = body[k]
                dc_state["config_seq"] = (int(dc_state["config_seq"]) % 255) + 1
                return httpx.Response(200, json=dict(dc_state))
            if request.url.path == "/topology" and request.method == "POST":
                body = json.loads(request.content.decode("utf-8"))
                calls.append(("POST", "/topology", body))
                dc_state["topology"] = body["topology"]
                dc_state["config_seq"] = (int(dc_state["config_seq"]) % 255) + 1
                return httpx.Response(200, json=dict(dc_state))
            return httpx.Response(404)

        writes: list[tuple[str, list[int]]] = []

        class _FakeHid:
            def __init__(self, dev_type: str) -> None:
                self.dev_type = dev_type

            def write(self, data: list[int]) -> None:
                writes.append((self.dev_type, list(data)))

            def close(self) -> None:
                return None

        fake_mod = SimpleNamespace(
            DeviceType=SimpleNamespace(
                DEVICE_TOUCHPAD="tp",
                DEVICE_MOUSE="ms",
                DEVICE_KEYBOARD="kbd",
            ),
            Hid=_FakeHid,
        )
        usb_backend = USBGadgetBackend(maix_hid_module=fake_mod, rel_step_delay_s=0.0)
        usb_backend.open()

        gud_src = GUDVideoSource(
            base_url="http://127.0.0.1:4097",
            transport=httpx.MockTransport(gud_handler),
            connected_ttl_s=0.0,
            offline_ttl_s=0.0,
        )
        cfg = load_config(mock=False)
        estop = EStopController(initial_active=False)
        vm = VideoManager(cfg.video, sources={"gud": gud_src}, allow_mock=False)
        hm = HIDManager(cfg.hid, estop=estop, backends={"usb_gadget": usb_backend})
        if hasattr(hm, "bind_video_manager"):
            hm.bind_video_manager(vm)
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=vm,
            hid_manager=hm,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            g = client.get("/api/v1/video/display-config")
            self.assertEqual(g.status_code, 200)
            self.assertEqual(g.json()["topology"], "clone")
            self.assertEqual(g.json()["pointer_mode"]["mode"], "touchpad")

            # Switch to extend via /api/v1/video/topology -> calls GUD /topology and sets hybrid_ext
            p_ext = client.post("/api/v1/video/topology", json={"topology": "extend"})
            self.assertEqual(p_ext.status_code, 200)
            self.assertEqual(p_ext.json()["topology"], "extend")
            self.assertEqual(p_ext.json()["pointer_mode"]["mode"], "hybrid_ext")
            self.assertFalse(hm.get_viewport()["active"])
            self.assertTrue(any(path == "/topology" and body.get("topology") == "extend" for _m, path, body in calls))

            # Verify hybrid_ext move/click emits primary-edge touchpad anchor + relative mouse steps
            writes.clear()
            usb_backend.click(x=500.0, y=500.0, button="left")
            tp_writes = [pkt for dev, pkt in writes if dev == "tp"]
            ms_writes = [pkt for dev, pkt in writes if dev == "ms"]
            self.assertEqual(len(tp_writes), 1)
            # x_u16 at 1000.0 == 0x7FFF (0xFF, 0x7F)
            self.assertEqual((tp_writes[0][1], tp_writes[0][2]), (0xFF, 0x7F))
            self.assertTrue(any(pkt[1] > 0 for pkt in ms_writes), msg=f"expected +dx mouse writes, got {ms_writes}")

            # Update resolution/Hz via /api/v1/video/display-config + verify validation
            bad = client.post("/api/v1/video/display-config", json={"width": True})
            self.assertEqual(bad.status_code, 400)
            bad_hz = client.post("/api/v1/video/display-config", json={"refresh_hz": 5})
            self.assertEqual(bad_hz.status_code, 400)

            p_res = client.post("/api/v1/video/display-config", json={"width": 1280, "height": 720, "refresh_hz": 30})
            self.assertEqual(p_res.status_code, 200)
            self.assertEqual(p_res.json()["display_config"]["width"], 1280)
            self.assertEqual(p_res.json()["display_config"]["refresh_hz"], 30)

            # Switch back to clone -> resets viewport & switches pointer_mode back to touchpad
            p_clone = client.post("/api/v1/video/display-config", json={"topology": "clone"})
            self.assertEqual(p_clone.status_code, 200)
            self.assertEqual(p_clone.json()["pointer_mode"]["mode"], "touchpad")
            st = client.get("/api/v1/status")
            self.assertEqual(st.status_code, 200)
            self.assertEqual(st.json()["desired_topology"], "clone")
            self.assertEqual(st.json()["pointer_mode"]["mode"], "touchpad")

            # Verify Tab 1 UI topology toggle + preset cycle helpers & >=40x40 hit targets
            ui = PineaUI(
                config=cfg,
                estop=estop,
                video=vm,
                hid=hm,
                voice=voice,
                mock=True,
                headless=True,
            )
            ui.active_tab = 1
            ui.step(force_render=True)
            topo_hits = [h for h in ui._hit_regions if h.label in ("toggle_usb_topology", "cycle_display_preset")]
            self.assertEqual(len(topo_hits), 2)
            for h in topo_hits:
                self.assertGreaterEqual(h.rect.w, 40)
                self.assertGreaterEqual(h.rect.h, 40)

            ui._toggle_usb_topology()
            deadline = time.monotonic() + 2.0
            while time.monotonic() < deadline and vm.desired_topology != "extend":
                time.sleep(0.02)
            self.assertEqual(vm.desired_topology, "extend")
            self.assertEqual(hm.get_pointer_mode()["mode"], "hybrid_ext")

            ui._cycle_display_preset()
            deadline = time.monotonic() + 2.0
            while time.monotonic() < deadline and vm.get_display_config().get("refresh_hz") != 60:
                time.sleep(0.02)
            self.assertEqual(vm.get_display_config()["refresh_hz"], 60)
        finally:
            voice.stop()
            hm.close()
            vm.stop()

    def test_mcp_hid_type_non_ascii_returns_tool_is_error_not_rpc_disconnect(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        mock_hid = MockHIDBackend()
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": mock_hid})
        vm = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=vm,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            err_res = client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 99,
                    "method": "tools/call",
                    "params": {
                        "name": "hid_action",
                        "arguments": {"action": "type", "text": "微信"},
                    },
                },
            )
            self.assertEqual(err_res.status_code, 200)
            body = err_res.json()
            self.assertNotIn("error", body)
            self.assertTrue(body.get("result", {}).get("isError") is True)
            self.assertIn("ASCII", body["result"]["content"][0]["text"])
            self.assertEqual(mock_hid.events, [])
        finally:
            voice.stop()
            hid_mgr.close()
            vm.stop()

    def test_hid_sequence_batch_and_mcp_actions_forwarding(self) -> None:
        cfg = load_config(mock=True)
        estop = EStopController(initial_active=False, core_url=cfg.core_url)
        mock_hid = MockHIDBackend()
        hid_mgr = HIDManager(cfg.hid, estop=estop, backends={"mock": mock_hid})
        vm = VideoManager(cfg.video, sources={"mock": MockVideoSource(width=320, height=240)})
        voice = VoicePipeline(cfg.voice, estop=estop, audio_io=MockAudioIO(), asr=MockASR(), tts=MockTTS())
        app = create_app(
            config=cfg,
            estop=estop,
            video_manager=vm,
            hid_manager=hid_mgr,
            voice_pipeline=voice,
        )
        client = TestClient(app)
        try:
            res = client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 100,
                    "method": "tools/call",
                    "params": {
                        "name": "hid_action",
                        "arguments": {
                            "action": "sequence",
                            "actions": [
                                {"action": "click", "x": 120, "y": 240},
                                {"action": "wait", "ms": 10},
                                {"action": "type", "text": "abc"},
                            ],
                        },
                    },
                },
            )
            self.assertEqual(res.status_code, 200)
            self.assertFalse(res.json()["result"]["isError"])
            self.assertEqual([e["action"] for e in mock_hid.events], ["click", "type"])
        finally:
            voice.stop()
            hid_mgr.close()
            vm.stop()


if __name__ == "__main__":
    unittest.main()
