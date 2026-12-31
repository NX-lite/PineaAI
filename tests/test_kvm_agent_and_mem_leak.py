"""Unit tests for shared HTTP client lifecycle, session permission UI, USB HID pacing, and wait_ms."""

from __future__ import annotations

import json
import sys
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

import httpx
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import HIDConfig, load_config  # noqa: E402
from pinea_hw.gateway import create_app  # noqa: E402
from pinea_hw.hid import HIDManager, MockHIDBackend, USBGadgetBackend  # noqa: E402
from pinea_hw.safety import EStopActiveError, EStopController  # noqa: E402
from pinea_hw.ui import PineaUI  # noqa: E402
from pinea_hw.video import MockVideoSource, VideoManager  # noqa: E402
from pinea_hw.voice import MockASR, MockAudioIO, MockTTS, VoicePipeline  # noqa: E402


class TestSharedHttpClientAndPermissionUI(unittest.TestCase):
    def _make_ui(
        self,
        core_transport: httpx.BaseTransport | None = None,
    ) -> tuple[PineaUI, EStopController, HIDManager, VideoManager, VoicePipeline]:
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
        ui = PineaUI(
            config=cfg,
            estop=estop,
            video=video,
            hid=hid,
            voice=voice,
            core_transport=core_transport,
            mock=True,
            headless=True,
        )
        return ui, estop, hid, video, voice

    def test_get_http_client_shared_across_50_threads_and_closed_on_stop(self) -> None:
        ui, _estop, hid, video, voice = self._make_ui()
        clients: list[httpx.Client] = []
        clients_lock = threading.Lock()
        barrier = threading.Barrier(50)

        def worker() -> None:
            barrier.wait(timeout=5.0)
            c = ui._get_http_client()
            with clients_lock:
                clients.append(c)

        threads = [threading.Thread(target=worker) for _ in range(50)]
        try:
            for t in threads:
                t.start()
            for t in threads:
                t.join(timeout=5.0)

            self.assertEqual(len(clients), 50)
            first = clients[0]
            self.assertTrue(all(c is first for c in clients))
            self.assertFalse(first.is_closed)

            ui.stop()
            self.assertTrue(first.is_closed)
            self.assertIsNone(ui._http_client)
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()

    def test_permission_modal_buttons_and_session_scope_post(self) -> None:
        posted: list[tuple[str, dict[str, object]]] = []
        posted_event = threading.Event()

        def handler(request: httpx.Request) -> httpx.Response:
            body = json.loads(request.content.decode("utf-8"))
            posted.append((request.url.path, body))
            posted_event.set()
            return httpx.Response(200, json={"ok": True})

        ui, _estop, hid, video, voice = self._make_ui(core_transport=httpx.MockTransport(handler))
        try:
            # Trigger permission.asked via SSE dispatch and render modal.
            ui._dispatch_sse_event(
                "permission.asked",
                json.dumps({"id": "perm-session-1", "tool": "bash", "summary": "Run shell command"}),
            )
            ui.render()
            labels = {hr.label: hr for hr in ui._hit_regions}
            self.assertEqual(set(labels.keys()), {"perm_deny", "perm_allow", "perm_allow_session"})
            # Buttons must stay inside the 640x480 screen without overlap.
            rects = [labels["perm_deny"].rect, labels["perm_allow"].rect, labels["perm_allow_session"].rect]
            for r in rects:
                self.assertGreaterEqual(r.x, 0)
                self.assertLessEqual(r.x + r.w, 640)
            self.assertLess(rects[0].x + rects[0].w, rects[1].x)
            self.assertLess(rects[1].x + rects[1].w, rects[2].x)

            # Tap "本次会话允许"
            session_rect = labels["perm_allow_session"].rect
            ui.display.inject_touch(session_rect.x + session_rect.w // 2, session_rect.y + session_rect.h // 2, True)
            ui.step()
            ui.display.inject_touch(0, 0, False)
            ui.step()

            self.assertTrue(posted_event.wait(timeout=2.0))
            self.assertEqual(
                posted[-1],
                ("/permissions/perm-session-1", {"approved": True, "scope": "session", "reason": "touchscreen"}),
            )

            # Tap "允许" (once) omits scope so legacy callers remain compatible.
            posted_event.clear()
            ui._dispatch_sse_event(
                "permission.asked",
                json.dumps({"id": "perm-once-2", "tool": "hid_action", "summary": "Click button"}),
            )
            ui.render()
            allow_rect = {hr.label: hr.rect for hr in ui._hit_regions}["perm_allow"]
            ui.display.inject_touch(allow_rect.x + allow_rect.w // 2, allow_rect.y + allow_rect.h // 2, True)
            ui.step()
            ui.display.inject_touch(0, 0, False)
            ui.step()

            self.assertTrue(posted_event.wait(timeout=2.0))
            self.assertEqual(
                posted[-1],
                ("/permissions/perm-once-2", {"approved": True, "reason": "touchscreen"}),
            )
        finally:
            ui.stop()
            voice.stop()
            hid.close()
            video.stop()


class TestUSBGadgetPacingAndGS0(unittest.TestCase):
    def _make_fake_mod(self, writes: list[tuple[str, list[int]]]) -> SimpleNamespace:
        class FakeHid:
            def __init__(self, dev_type: str) -> None:
                self.dev_type = dev_type

            def write(self, data: list[int]) -> None:
                writes.append((self.dev_type, list(data)))

        return SimpleNamespace(
            DeviceType=SimpleNamespace(DEVICE_TOUCHPAD="tp", DEVICE_MOUSE="ms", DEVICE_KEYBOARD="kbd"),
            Hid=FakeHid,
        )

    def test_open_detects_protocol_and_preserves_legacy_gs2_fallback(self) -> None:
        writes: list[tuple[str, list[int]]] = []
        fake_mod = self._make_fake_mod(writes)

        with (
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
                return_value={"hid.GS0": 6, "hid.GS2": 8},
            ),
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_protocols",
                return_value={"hid.GS0": 1, "hid.GS1": 2, "hid.GS2": 2},
            ),
        ):
            usb = USBGadgetBackend(maix_hid_module=fake_mod, key_hold_s=0.0, inter_key_s=0.0, hotkey_hold_s=0.0)
            usb.open()
            self.assertEqual(usb._kbd_report_length, 6)
            usb.release_all()
            self.assertTrue(any(kind == "kbd" and len(rep) == 6 for kind, rep in writes))

        writes.clear()
        with (
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
                return_value={"hid.GS0": 6, "hid.GS2": 8},
            ),
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_protocols",
                return_value={},
            ),
        ):
            usb_legacy = USBGadgetBackend(maix_hid_module=fake_mod, key_hold_s=0.0, inter_key_s=0.0, hotkey_hold_s=0.0)
            usb_legacy.open()
            self.assertEqual(usb_legacy._kbd_report_length, 8)

        writes.clear()
        with (
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
                return_value={"hid.GS0": 6},
            ),
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_protocols",
                return_value={},
            ),
        ):
            usb_gs0 = USBGadgetBackend(maix_hid_module=fake_mod, key_hold_s=0.0, inter_key_s=0.0, hotkey_hold_s=0.0)
            usb_gs0.open()
            self.assertEqual(usb_gs0._kbd_report_length, 6)

    def test_type_text_and_hotkey_pacing_and_abort(self) -> None:
        writes: list[tuple[str, list[int]]] = []
        fake_mod = self._make_fake_mod(writes)

        with mock.patch(
            "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
            return_value={"hid.GS0": 8},
        ):
            usb = USBGadgetBackend(
                maix_hid_module=fake_mod,
                key_hold_s=0.015,
                inter_key_s=0.01,
                hotkey_hold_s=0.025,
            )
            usb.open()

            t0 = time.monotonic()
            usb.type_text("ab")
            elapsed_type = time.monotonic() - t0
            self.assertGreaterEqual(elapsed_type, 0.04)
            kbd_writes = [rep for kind, rep in writes if kind == "kbd"]
            self.assertEqual(len(kbd_writes), 4)
            self.assertEqual(kbd_writes[1], [0] * 8)
            self.assertEqual(kbd_writes[3], [0] * 8)

            writes.clear()
            t1 = time.monotonic()
            usb.hotkey(["meta", "space"])
            elapsed_hk = time.monotonic() - t1
            self.assertGreaterEqual(elapsed_hk, 0.025)
            self.assertEqual(len(writes), 2)
            self.assertEqual(writes[1], ("kbd", [0] * 8))

            # Pre-set abort_event prevents writes and raises immediately.
            writes.clear()
            aborted = threading.Event()
            aborted.set()
            with self.assertRaises(EStopActiveError):
                usb.type_text("hi", abort_event=aborted)
            with self.assertRaises(EStopActiveError):
                usb.hotkey(["ctrl", "c"], abort_event=aborted)
            self.assertEqual(writes, [])

    def test_write_keyboard_and_type_text_raise_when_all_report_lengths_fail(self) -> None:
        attempts: list[int] = []

        class FailingKbdHid:
            def __init__(self, dev_type: str) -> None:
                self.dev_type = dev_type

            def write(self, data: list[int]) -> None:
                if self.dev_type == "kbd":
                    attempts.append(len(data))
                    raise OSError("usb gadget offline")

        fake_mod = SimpleNamespace(
            DeviceType=SimpleNamespace(DEVICE_TOUCHPAD="tp", DEVICE_MOUSE="ms", DEVICE_KEYBOARD="kbd"),
            Hid=FailingKbdHid,
        )

        with (
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_report_lengths",
                return_value={"hid.GS2": 8},
            ),
            mock.patch(
                "pinea_hw.hid.usb_gadget.probe_usb_gadget_protocols",
                return_value={},
            ),
        ):
            usb = USBGadgetBackend(maix_hid_module=fake_mod, key_hold_s=0.0, inter_key_s=0.0, hotkey_hold_s=0.0)
            usb.open()

            with self.assertRaises(RuntimeError) as ctx:
                usb._write_keyboard(0, [0x04])
            self.assertIn("USB gadget keyboard write failed", str(ctx.exception))
            self.assertEqual(attempts, [8, 6])

            attempts.clear()
            with self.assertRaises(RuntimeError):
                usb.type_text("a")
            self.assertEqual(attempts, [8, 6])

            attempts.clear()
            usb.release_all()
            self.assertEqual(attempts, [8, 6])


class TestHIDManagerAndMCPWaitMs(unittest.TestCase):
    def setUp(self) -> None:
        self.cfg = load_config(mock=True)
        self.estop = EStopController(initial_active=False)
        self.mock_hid = MockHIDBackend()
        self.hid_mgr = HIDManager(
            HIDConfig(preferred_backend="mock", watchdog_ms=0),
            estop=self.estop,
            backends={"mock": self.mock_hid},
        )
        self.video_mgr = VideoManager(
            self.cfg.video,
            sources={"mock": MockVideoSource(width=640, height=480)},
        )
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
        )
        self.client = TestClient(self.app)

    def tearDown(self) -> None:
        self.voice.stop()
        self.hid_mgr.close()
        self.video_mgr.stop()

    def test_hid_manager_wait_ms_validation_and_abort(self) -> None:
        t0 = time.monotonic()
        res = self.hid_mgr.execute({"action": "hotkey", "keys": ["meta", "space"], "wait_ms": 35})
        elapsed = time.monotonic() - t0
        self.assertTrue(res["ok"])
        self.assertGreaterEqual(elapsed, 0.028)

        for bad_wait in (-1, 3001, 4000, True):
            with self.assertRaises(ValueError):
                self.hid_mgr.execute({"action": "click", "x": 100, "y": 100, "wait_ms": bad_wait})

        # Engaging E-Stop while waiting interrupts wait_ms cleanly.
        errors: list[BaseException] = []

        def run_wait() -> None:
            try:
                self.hid_mgr.execute({"action": "click", "x": 200, "y": 200, "wait_ms": 1500})
            except BaseException as exc:
                errors.append(exc)

        t = threading.Thread(target=run_wait)
        t.start()
        time.sleep(0.03)
        self.estop.set_active(True, reason="test_wait_abort")
        t.join(timeout=1.5)
        self.assertFalse(t.is_alive())
        self.assertEqual(len(errors), 1)
        self.assertIsInstance(errors[0], EStopActiveError)

    def test_mcp_hid_action_schema_and_wait_ms_forwarding(self) -> None:
        list_res = self.client.post(
            "/mcp",
            json={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}},
        )
        self.assertEqual(list_res.status_code, 200)
        tools = {t["name"]: t for t in list_res.json()["result"]["tools"]}
        hid_tool = tools["hid_action"]
        self.assertIn("wait_ms", hid_tool["inputSchema"]["properties"])
        self.assertIn("Spotlight", hid_tool["description"])
        self.assertIn("0..1000", hid_tool["description"])

        t0 = time.monotonic()
        ok_res = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 2,
                "method": "tools/call",
                "params": {
                    "name": "hid_action",
                    "arguments": {"action": "hotkey", "keys": ["meta", "space"], "wait_ms": 30},
                },
            },
        )
        self.assertEqual(ok_res.status_code, 200)
        self.assertFalse(ok_res.json()["result"]["isError"])
        self.assertGreaterEqual(time.monotonic() - t0, 0.025)

        for bad_wait in (4000, -1):
            err_res = self.client.post(
                "/mcp",
                json={
                    "jsonrpc": "2.0",
                    "id": 3,
                    "method": "tools/call",
                    "params": {
                        "name": "hid_action",
                        "arguments": {"action": "click", "x": 100, "y": 100, "wait_ms": bad_wait},
                    },
                },
            )
            self.assertEqual(err_res.status_code, 200)
            self.assertEqual(err_res.json()["error"]["code"], -32602)

    def test_hid_type_rejects_non_ascii_text(self) -> None:
        with self.assertRaises(ValueError) as ctx:
            self.hid_mgr.execute({"action": "type", "text": "微信"})
        self.assertIn("ASCII", str(ctx.exception))
        self.assertEqual(self.mock_hid.events, [])

        err_res = self.client.post(
            "/mcp",
            json={
                "jsonrpc": "2.0",
                "id": 4,
                "method": "tools/call",
                "params": {
                    "name": "hid_action",
                    "arguments": {"action": "type", "text": "微信"},
                },
            },
        )
        self.assertEqual(err_res.status_code, 200)
        body = err_res.json()
        self.assertTrue(
            body.get("result", {}).get("isError") is True
            or body.get("error", {}).get("code") == -32602
        )
        self.assertEqual(self.mock_hid.events, [])


if __name__ == "__main__":
    unittest.main()
