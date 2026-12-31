"""Tests for HID coordinate mapping, UART/USB protocols, and safety watchdog."""

from __future__ import annotations

import struct
import sys
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import HIDConfig  # noqa: E402
from pinea_hw.hid import (  # noqa: E402
    ADBHIDBackend,
    BTHIDBackend,
    BinaryV1Protocol,
    CH9329Protocol,
    HIDManager,
    HurraUartBackend,
    KMBoxBProtocol,
    MakcuProtocol,
    MockHIDBackend,
    USBGadgetBackend,
    norm_to_abs_u16,
    norm_to_ch9329_u16,
)
from pinea_hw.hid.base import clamp  # noqa: E402
from pinea_hw.hid.usb_gadget import build_keyboard_report, build_touchpad_report  # noqa: E402
from pinea_hw.safety import EStopActiveError, EStopController  # noqa: E402


class FakeSerialTransport:
    def __init__(self, responses: list[bytes] | None = None) -> None:
        self.opened = False
        self.written: list[bytes] = []
        self._responses = list(responses or [])

    def open(self) -> None:
        self.opened = True

    def close(self) -> None:
        self.opened = False

    def write(self, data: bytes) -> int:
        self.written.append(data)
        return len(data)

    def read(self, size: int = 256, timeout: float = 0.1) -> bytes:
        if self._responses:
            return self._responses.pop(0)[:size]
        return b""


class TestHIDProtocols(unittest.TestCase):
    def test_precision_coordinate_mapping(self) -> None:
        self.assertEqual(norm_to_abs_u16(0), 1)
        self.assertEqual(norm_to_abs_u16(1000), 32767)
        self.assertEqual(norm_to_abs_u16(500), 16384)
        self.assertEqual(norm_to_abs_u16(-50), 1)
        self.assertEqual(norm_to_abs_u16(1500), 32767)

        self.assertEqual(norm_to_ch9329_u16(0), 0)
        self.assertEqual(norm_to_ch9329_u16(1000), 4095)
        self.assertEqual(norm_to_ch9329_u16(500), 2048)

    def test_binary_v1_8byte_frames(self) -> None:
        f_abs = BinaryV1Protocol.encode_abs(500, 250, buttons=1, wheel=-2)
        self.assertEqual(len(f_abs), 8)
        hdr, cmd, btns, x, y, wheel = struct.unpack("<BBBHHb", f_abs)
        self.assertEqual(hdr, 0x01)
        self.assertEqual(cmd, BinaryV1Protocol.CMD_ABS)
        self.assertEqual(btns, 1)
        self.assertEqual(x, norm_to_abs_u16(500))
        self.assertEqual(y, norm_to_abs_u16(250))
        self.assertEqual(wheel, -2)

        f_rel = BinaryV1Protocol.encode_rel(12, -8, buttons=2, wheel=1)
        self.assertEqual(len(f_rel), 8)
        self.assertEqual(f_rel[0:3], b"\x01\x02\x02")

        f_key = BinaryV1Protocol.encode_key(0x01, [0x06])
        self.assertEqual(len(f_key), 8)
        self.assertEqual(f_key[:4], b"\x01\x03\x01\x06")

        f_rel_all = BinaryV1Protocol.encode_release_all()
        self.assertEqual(f_rel_all, b"\x01\x04\x00\x00\x00\x00\x00\x00")

    def test_ch9329_frames_and_checksum(self) -> None:
        abs_frame = CH9329Protocol.encode_abs(1000, 0, buttons=1, wheel=0)
        self.assertEqual(abs_frame[0:2], b"\x57\xAB")
        self.assertEqual(abs_frame[3], CH9329Protocol.CMD_SEND_MS_ABS_DATA)
        self.assertEqual(abs_frame[4], 7)
        self.assertEqual(abs_frame[-1], sum(abs_frame[:-1]) & 0xFF)

        rel_frame = CH9329Protocol.encode_rel(-5, 10, buttons=0, wheel=-1)
        self.assertEqual(rel_frame[0:2], b"\x57\xAB")
        self.assertEqual(rel_frame[3], CH9329Protocol.CMD_SEND_MS_REL_DATA)
        self.assertEqual(rel_frame[4], 5)
        self.assertEqual(rel_frame[-1], sum(rel_frame[:-1]) & 0xFF)

        key_frame = CH9329Protocol.encode_key(0x01, [0x06])
        self.assertEqual(key_frame[0:2], b"\x57\xAB")
        self.assertEqual(key_frame[3], CH9329Protocol.CMD_SEND_KB_GENERAL_DATA)
        self.assertEqual(key_frame[4], 8)
        self.assertEqual(key_frame[5], 0x01)
        self.assertEqual(key_frame[7], 0x06)
        self.assertEqual(key_frame[-1], sum(key_frame[:-1]) & 0xFF)

    def test_kmbox_and_makcu_protocols(self) -> None:
        km = KMBoxBProtocol()
        self.assertEqual(km.encode_moveto(500, 500), b"km.moveto(16384,16384)\r\n")
        self.assertEqual(km.encode_move(10, -20), b"km.move(10,-20)\r\n")
        self.assertEqual(km.encode_button("left", True), b"km.left(1)\r\n")
        self.assertEqual(km.encode_wheel(-3), b"km.wheel(-3)\r\n")

        mk = MakcuProtocol()
        self.assertEqual(mk.encode_move(10, -20), b"km.move(10,-20)\r")

    def test_hurra_uart_autodetect_and_linear_drag(self) -> None:
        # Probe CH9329 response
        tr_ch = FakeSerialTransport(responses=[b"\x57\xAB\x00\x81\x01\x01\x84"])
        backend = HurraUartBackend(protocol="auto", transport=tr_ch)
        backend.open()
        self.assertEqual(backend.active_protocol, "ch9329")
        backend.click(500, 500, button="left")
        self.assertTrue(any(pkt.startswith(b"\x57\xAB\x00\x04") for pkt in tr_ch.written))

        # Default binary_v1 when probe yields nothing, verify deterministic linear drag (no jitter)
        tr_bin = FakeSerialTransport()
        bin_backend = HurraUartBackend(protocol="auto", transport=tr_bin)
        bin_backend.open()
        self.assertEqual(bin_backend.active_protocol, "binary_v1")
        tr_bin.written.clear()
        bin_backend.drag(0, 0, 1000, 1000, steps=4)
        xs = []
        ys = []
        for pkt in tr_bin.written:
            _, cmd, _, x, y, _ = struct.unpack("<BBBHHb", pkt)
            self.assertEqual(cmd, BinaryV1Protocol.CMD_ABS)
            xs.append(x)
            ys.append(y)
        self.assertEqual(xs, ys)
        self.assertEqual(xs[0], 1)
        self.assertEqual(xs[-1], 32767)

    def test_usb_gadget_report_length_6_quirk(self) -> None:
        tp = build_touchpad_report(500, 500, buttons=1, wheel=0)
        self.assertEqual(len(tp), 6)
        kb6 = build_keyboard_report(0x01, [0x06], report_length=6)
        self.assertEqual(len(kb6), 6)

        writes: list[tuple[str, list[int]]] = []

        class FakeHid:
            def __init__(self, dev_type: str) -> None:
                self.dev_type = dev_type

            def write(self, data: list[int]) -> None:
                if self.dev_type == "kbd" and len(data) == 8:
                    raise ValueError("expected report_length=6")
                writes.append((self.dev_type, list(data)))

        fake_mod = SimpleNamespace(
            DeviceType=SimpleNamespace(
                DEVICE_TOUCHPAD="tp",
                DEVICE_MOUSE="ms",
                DEVICE_KEYBOARD="kbd",
            ),
            Hid=FakeHid,
        )
        usb = USBGadgetBackend(maix_hid_module=fake_mod)
        usb.open()
        usb.click(500, 500)
        usb.hotkey(["ctrl", "c"])
        self.assertTrue(any(kind == "tp" and len(rep) == 6 for kind, rep in writes))
        self.assertTrue(any(kind == "kbd" and len(rep) == 6 for kind, rep in writes))

    def test_hid_manager_estop_and_watchdog(self) -> None:
        estop = EStopController(initial_active=False)
        mock = MockHIDBackend()
        cfg = HIDConfig(preferred_backend="mock", watchdog_ms=80)
        mgr = HIDManager(config=cfg, estop=estop, backends={"mock": mock})

        res = mgr.execute({"action": "mouse_button", "button": "left", "down": True, "x": 100, "y": 200})
        self.assertTrue(res["ok"])
        self.assertIn("left", mock.buttons_down)

        # Watchdog should auto-release within ~200ms
        time.sleep(0.2)
        self.assertEqual(mock.buttons_down, set())
        self.assertTrue(any(ev["action"] == "release_all" for ev in mock.events))

        # Engaging E-Stop must block further actions and emit release_all
        mock.events.clear()
        estop.set_active(True, reason="test_estop")
        self.assertTrue(any(ev["action"] == "release_all" for ev in mock.events))
        with self.assertRaises(EStopActiveError):
            mgr.execute({"action": "click", "x": 500, "y": 500})

        # release_all remains permitted during E-Stop
        rel = mgr.execute({"action": "release_all"})
        self.assertTrue(rel["ok"])

    def test_kmbox_clamp_and_non_finite_rejected(self) -> None:
        km = KMBoxBProtocol()
        self.assertEqual(km.encode_move(999999, -999999), b"km.move(32767,-32767)\r\n")
        self.assertEqual(km.encode_wheel(500), b"km.wheel(127)\r\n")
        self.assertEqual(km.encode_wheel(-500), b"km.wheel(-127)\r\n")

        for bad in (float("nan"), float("inf"), float("-inf")):
            with self.assertRaises(ValueError):
                norm_to_abs_u16(bad)
            with self.assertRaises(ValueError):
                norm_to_ch9329_u16(bad)
            with self.assertRaises(ValueError):
                clamp(bad, 0.0, 1000.0)

    def test_estop_mid_action_abort_zero_frames_after_release(self) -> None:
        estop = EStopController(initial_active=False)
        tr = FakeSerialTransport()
        uart = HurraUartBackend(protocol="binary_v1", transport=tr)
        mgr = HIDManager(
            config=HIDConfig(preferred_backend="hurra_uart", watchdog_ms=0),
            estop=estop,
            backends={"hurra_uart": uart},
        )
        errors: list[BaseException] = []

        def run_drag() -> None:
            try:
                mgr.execute(
                    {
                        "action": "drag",
                        "x1": 0,
                        "y1": 0,
                        "x2": 1000,
                        "y2": 1000,
                        "steps": 80,
                    }
                )
            except BaseException as exc:
                errors.append(exc)

        t = threading.Thread(target=run_drag)
        t.start()
        time.sleep(0.03)
        estop.set_active(True, reason="mid_drag_estop")
        t.join(timeout=2.0)
        self.assertFalse(t.is_alive())
        self.assertEqual(len(errors), 1)
        self.assertIsInstance(errors[0], EStopActiveError)

        # Final frame(s) after E-Stop must be CMD_RELEASE, never trailing move frames.
        release_frame = BinaryV1Protocol.encode_release_all()
        self.assertIn(release_frame, tr.written)
        last_release_idx = len(tr.written) - 1 - tr.written[::-1].index(release_frame)
        self.assertEqual(tr.written[last_release_idx + 1 :], [])

    def test_all_backends_abort_multi_step_actions(self) -> None:
        aborted = threading.Event()
        aborted.set()

        # USBGadgetBackend drag & type_text
        writes: list[tuple[str, list[int]]] = []

        class FakeHid:
            def __init__(self, dev_type: str) -> None:
                self.dev_type = dev_type

            def write(self, data: list[int]) -> None:
                writes.append((self.dev_type, list(data)))

        fake_mod = SimpleNamespace(
            DeviceType=SimpleNamespace(DEVICE_TOUCHPAD="tp", DEVICE_MOUSE="ms", DEVICE_KEYBOARD="kbd"),
            Hid=FakeHid,
        )
        usb = USBGadgetBackend(maix_hid_module=fake_mod)
        usb.open()
        with self.assertRaises(EStopActiveError):
            usb.drag(0, 0, 100, 100, steps=10, abort_event=aborted)
        with self.assertRaises(EStopActiveError):
            usb.type_text("abc", abort_event=aborted)
        self.assertEqual(writes, [])

        # ADBHIDBackend double_click
        adb = ADBHIDBackend()
        with self.assertRaises(EStopActiveError):
            adb.double_click(100, 100, should_abort=lambda: True)

        # BTHIDBackend drag
        bt = BTHIDBackend()
        with self.assertRaises(EStopActiveError):
            bt.drag(0, 0, 100, 100, abort_event=aborted)

        # MockHIDBackend drag
        mock = MockHIDBackend(step_delay=0.01)
        with self.assertRaises(EStopActiveError):
            mock.drag(0, 0, 100, 100, steps=10, abort_event=aborted)
        self.assertEqual(mock.events, [])

    def test_hid_watchdog_logs_warning_and_bt_hid_unpaired_available(self) -> None:
        estop = EStopController(initial_active=False)
        mock = MockHIDBackend()
        cfg = HIDConfig(preferred_backend="mock", watchdog_ms=50)
        mgr = HIDManager(config=cfg, estop=estop, backends={"mock": mock})

        with self.assertLogs("pinea_hw.hid.manager", level="WARNING") as cm:
            mgr.execute({"action": "mouse_button", "button": "left", "down": True, "x": 100, "y": 200})
            time.sleep(0.18)
        self.assertTrue(any("watchdog expired" in msg.lower() for msg in cm.output))

        def bt_handler(request: httpx.Request) -> httpx.Response:
            if request.url.path == "/internal/bthid/status":
                return httpx.Response(
                    200,
                    json={"available": True, "paired": False, "reason": "bluez hogp registered on hci0"},
                )
            return httpx.Response(404)

        bt = BTHIDBackend(core_url="http://127.0.0.1:4096")
        with patch.object(bt, "_get_client", return_value=httpx.Client(transport=httpx.MockTransport(bt_handler))):
            self.assertTrue(bt.is_available())
            self.assertFalse(bt.is_paired)
            mgr2 = HIDManager(config=HIDConfig(preferred_backend="bt_hid"), estop=estop, backends={"bt_hid": bt, "mock": MockHIDBackend()})
            self.assertIn("bt_hid", mgr2.list_backends())
            self.assertEqual(mgr2.current_backend(), "bt_hid")

    def test_hid_manager_viewport_remapping_and_reset(self) -> None:
        estop = EStopController(initial_active=False)
        mock = MockHIDBackend()
        mgr = HIDManager(config=HIDConfig(preferred_backend="mock", watchdog_ms=0), estop=estop, backends={"mock": mock})

        self.assertEqual(
            mgr.get_viewport(),
            {"x": 0.0, "y": 0.0, "w": 1.0, "h": 1.0, "active": False, "monitor_name": ""},
        )

        vp = mgr.set_viewport(0.5, 0.25, 0.5, 0.5, monitor_name="DISPLAY2")
        self.assertEqual(
            vp,
            {"x": 0.5, "y": 0.25, "w": 0.5, "h": 0.5, "active": True, "monitor_name": "DISPLAY2"},
        )

        mgr.execute({"action": "click", "x": 500, "y": 500})
        mgr.execute({"action": "move_abs", "x": 0, "y": 1000})
        mgr.execute({"action": "double_click", "x": 1000, "y": 0})
        mgr.execute({"action": "drag", "x1": 0, "y1": 0, "x2": 1000, "y2": 1000, "steps": 2})
        mgr.execute({"action": "scroll", "dx": 0, "dy": -2, "x": 200, "y": 400})
        mgr.execute({"action": "mouse_button", "button": "left", "down": True, "x": 400, "y": 600})
        mgr.execute({"action": "move_rel", "dx": 25, "dy": -15})

        by_action = {ev["action"]: ev for ev in mock.events}
        self.assertAlmostEqual(by_action["click"]["x"], 750.0)
        self.assertAlmostEqual(by_action["click"]["y"], 500.0)
        self.assertAlmostEqual(by_action["move_abs"]["x"], 500.0)
        self.assertAlmostEqual(by_action["move_abs"]["y"], 750.0)
        self.assertAlmostEqual(by_action["double_click"]["x"], 1000.0)
        self.assertAlmostEqual(by_action["double_click"]["y"], 250.0)
        self.assertAlmostEqual(by_action["drag"]["x1"], 500.0)
        self.assertAlmostEqual(by_action["drag"]["y1"], 250.0)
        self.assertAlmostEqual(by_action["drag"]["x2"], 1000.0)
        self.assertAlmostEqual(by_action["drag"]["y2"], 750.0)
        self.assertAlmostEqual(by_action["scroll"]["x"], 600.0)
        self.assertAlmostEqual(by_action["scroll"]["y"], 450.0)
        self.assertAlmostEqual(by_action["mouse_button"]["x"], 700.0)
        self.assertAlmostEqual(by_action["mouse_button"]["y"], 550.0)
        self.assertEqual(by_action["move_rel"]["dx"], 25)
        self.assertEqual(by_action["move_rel"]["dy"], -15)

        # Clamping when x + w / y + h is within 1.001 tolerance
        clamped = mgr.set_viewport(0.5, 0.25, 0.5005, 0.7505, monitor_name="EDGE")
        self.assertAlmostEqual(clamped["w"], 0.5)
        self.assertAlmostEqual(clamped["h"], 0.75)

        for bad_args in (
            (float("nan"), 0.0, 0.5, 0.5),
            (0.0, float("inf"), 0.5, 0.5),
            (-0.1, 0.0, 0.5, 0.5),
            (1.0, 0.0, 0.5, 0.5),
            (0.0, 0.0, 0.0, 0.5),
            (0.0, 0.0, 0.5, 0.005),
            (0.5, 0.0, 0.51, 0.5),
            (0.0, 0.6, 0.5, 0.41),
        ):
            with self.assertRaises(ValueError):
                mgr.set_viewport(*bad_args)

        reset = mgr.reset_viewport()
        self.assertEqual(
            reset,
            {"x": 0.0, "y": 0.0, "w": 1.0, "h": 1.0, "active": False, "monitor_name": ""},
        )
        mock.events.clear()
        mgr.execute({"action": "click", "x": 500, "y": 500})
        self.assertAlmostEqual(mock.events[0]["x"], 500.0)
        self.assertAlmostEqual(mock.events[0]["y"], 500.0)


if __name__ == "__main__":
    unittest.main()
