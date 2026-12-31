"""Unit and wire-level HTTP tests for pinea_host.client and CLI probe."""

from __future__ import annotations

import base64
import io
import json
import threading
import unittest
from contextlib import redirect_stdout
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

from pinea_host.cli import main as cli_main
from pinea_host.client import (
    AsyncPineaClient,
    PineaClient,
    PineaEStopError,
    PineaHTTPError,
    clamp_coord,
)


FAKE_JPEG = b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00\xff\xd9"


class _MockGatewayState:
    def __init__(self) -> None:
        self.estop = False
        self.actions: list[dict[str, Any]] = []
        self.spoken: list[dict[str, Any]] = []
        self.estop_calls: list[dict[str, Any]] = []
        self.mode_calls: list[dict[str, Any]] = []
        self.viewport_calls: list[dict[str, Any]] = []
        self.snapshot_requests: int = 0


def _make_handler(state: _MockGatewayState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            return

        def _send_json(self, code: int, payload: dict[str, Any]) -> None:
            body = json.dumps(payload).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self) -> None:
            if self.path == "/api/v1/status":
                self._send_json(
                    200,
                    {
                        "ok": True,
                        "mode": "remote",
                        "estop": state.estop,
                        "video_source": "gud",
                        "video_sources": ["gud", "adb"],
                        "gud_connected": True,
                        "usb_display_connected": False,
                        "connection_epoch": 3,
                        "baseline_complete": True,
                        "display_role": "usb_virtual_display",
                        "video_protocol": "idd-bulk",
                        "hid_backend": "usb_gadget",
                        "hid_backends": ["usb_gadget", "bt_hid"],
                        "core_online": True,
                        "memory_mb": {"total": 447.0, "available": 220.0, "rss": 38.5},
                        "width": 1280,
                        "height": 720,
                    },
                )
                return

            if self.path == "/api/v1/video/snapshot":
                state.snapshot_requests += 1
                self.send_response(200)
                self.send_header("Content-Type", "image/jpeg")
                self.send_header("Content-Length", str(len(FAKE_JPEG)))
                self.send_header("X-Frame-Width", "1280")
                self.send_header("X-Frame-Height", "720")
                self.send_header("X-Frame-Timestamp", "1734770000.5")
                self.send_header("X-Video-Source", "mock")
                self.end_headers()
                self.wfile.write(FAKE_JPEG)
                return

            if self.path == "/api/v1/video/snapshot?format=json":
                self._send_json(
                    200,
                    {
                        "image_b64": base64.b64encode(FAKE_JPEG).decode("ascii"),
                        "width": 1280,
                        "height": 720,
                        "timestamp": 1734770001.25,
                        "source": "mock",
                    },
                )
                return

            self._send_json(404, {"ok": False, "error": "not_found"})

        def do_POST(self) -> None:
            length = int(self.headers.get("Content-Length", "0") or 0)
            raw = self.rfile.read(length)
            payload = json.loads(raw.decode("utf-8")) if raw else {}

            if self.path == "/api/v1/hid/action":
                if state.estop:
                    self._send_json(423, {"ok": False, "error": "estop_active"})
                    return
                state.actions.append(payload)
                self._send_json(200, {"ok": True, "backend": "usb_gadget"})
                return

            if self.path == "/api/v1/estop":
                state.estop = bool(payload.get("active", False))
                state.estop_calls.append(payload)
                self._send_json(200, {"ok": True, "estop": state.estop})
                return

            if self.path == "/api/v1/voice/speak":
                state.spoken.append(payload)
                self._send_json(200, {"ok": True})
                return

            if self.path == "/api/v1/mode":
                state.mode_calls.append(payload)
                self._send_json(200, {"ok": True, **payload})
                return

            if self.path == "/api/v1/hid/viewport":
                state.viewport_calls.append(payload)
                self._send_json(200, {"ok": True, "viewport": payload})
                return

            self._send_json(404, {"ok": False, "error": "not_found"})

    return Handler


class TestPineaClient(unittest.TestCase):
    def setUp(self) -> None:
        self.state = _MockGatewayState()
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _make_handler(self.state))
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        host, port = self.server.server_address
        self.base_url = f"http://{host}:{port}"

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=2.0)

    def test_clamp_coord(self) -> None:
        self.assertEqual(clamp_coord(-15), 0)
        self.assertEqual(clamp_coord(1250), 1000)
        self.assertEqual(clamp_coord(499.6), 500)

    def test_status_and_snapshots(self) -> None:
        with PineaClient(self.base_url) as client:
            st = client.status()
            self.assertTrue(st.ok)
            self.assertEqual(st.mode, "remote")
            self.assertEqual(st.video_source, "gud")
            self.assertTrue(st.gud_connected)
            self.assertEqual(st.connection_epoch, 3)
            self.assertTrue(st.baseline_complete)
            self.assertEqual(st.display_role, "usb_virtual_display")
            self.assertEqual(st.video_protocol, "idd-bulk")
            self.assertEqual(st.hid_backend, "usb_gadget")
            self.assertEqual(st.width, 1280)

            snap_raw = client.snapshot("raw")
            self.assertEqual(snap_raw.image_bytes, FAKE_JPEG)
            self.assertEqual(snap_raw.width, 1280)
            self.assertEqual(snap_raw.height, 720)
            self.assertEqual(snap_raw.source, "mock")
            self.assertAlmostEqual(snap_raw.timestamp, 1734770000.5)

            snap_json = client.snapshot("json")
            self.assertEqual(snap_json.image_bytes, FAKE_JPEG)
            self.assertAlmostEqual(snap_json.timestamp, 1734770001.25)

    def test_hid_actions_and_estop_423(self) -> None:
        client = PineaClient(self.base_url)
        res = client.click(1200, -5, button="right")
        self.assertTrue(res.ok)
        self.assertEqual(res.backend, "usb_gadget")
        self.assertEqual(
            self.state.actions[-1],
            {"action": "click", "x": 1000, "y": 0, "button": "right"},
        )

        client.double_click(250, 300)
        client.move_abs(100, 200)
        client.move_rel(-10, 15)
        client.drag(100, 100, 400, 400, steps=8)
        client.scroll(dx=0, dy=-3, x=500, y=500)
        client.type_text("hello")
        client.hotkey(["ctrl", "c"])
        client.release_all()
        self.assertEqual(len(self.state.actions), 9)

        estop_resp = client.estop(True, reason="test")
        self.assertTrue(estop_resp["estop"])

        with self.assertRaises(PineaEStopError) as ctx:
            client.click(500, 500)
        self.assertEqual(ctx.exception.status_code, 423)
        self.assertEqual(ctx.exception.error, "estop_active")

        client.estop(False)
        res2 = client.click(500, 500)
        self.assertTrue(res2.ok)

        speak_resp = client.speak("ready", interrupt=False)
        self.assertTrue(speak_resp["ok"])
        self.assertEqual(self.state.spoken[-1], {"text": "ready", "interrupt": False})

    def test_invalid_button_and_unreachable(self) -> None:
        client = PineaClient(self.base_url)
        with self.assertRaises(ValueError):
            client.click(10, 10, button="side")

        dead = PineaClient("http://127.0.0.1:1", timeout=0.5)
        with self.assertRaises(PineaHTTPError):
            dead.status()

    def test_async_client(self) -> None:
        import asyncio

        async def _run() -> None:
            async with AsyncPineaClient(self.base_url) as client:
                st = await client.status()
                self.assertTrue(st.ok)
                snap = await client.snapshot()
                self.assertEqual(snap.image_bytes, FAKE_JPEG)
                res = await client.click(500, 500)
                self.assertTrue(res.ok)

        asyncio.run(_run())

    def test_mouse_button_strict_bool_wait_ms_and_set_mode_no_camera(self) -> None:
        client = PineaClient(self.base_url)
        res = client.mouse_button("left", True, x=100, y=200, wait_ms=25)
        self.assertTrue(res.ok)
        self.assertEqual(
            self.state.actions[-1],
            {"action": "mouse_button", "button": "left", "down": True, "x": 100, "y": 200, "wait_ms": 25},
        )
        for bad_down in ("false", 0, 1):
            with self.assertRaises(ValueError):
                client.mouse_button("left", bad_down)  # type: ignore[arg-type]
        with self.assertRaises(ValueError):
            client.mouse_button("left", True, x=100, y=None)
        with self.assertRaises(ValueError):
            client.click(10, 10, wait_ms=3001)
        with self.assertRaises(ValueError):
            client.set_mode(video_source="builtin_cam")
        with self.assertRaises(ValueError):
            client.set_mode(video_source="camera")

        mode_resp = client.set_mode(mode="remote", video_source="gud")
        self.assertTrue(mode_resp["ok"])
        self.assertEqual(self.state.mode_calls[-1], {"mode": "remote", "video_source": "gud"})
        client.set_viewport(0.5, 0.0, 0.5, 1.0, monitor_name="DISPLAY2")
        self.assertEqual(self.state.viewport_calls[-1]["monitor_name"], "DISPLAY2")

    def test_cli_probe(self) -> None:
        # Default probe MUST NOT request /api/v1/video/snapshot (S10).
        buf = io.StringIO()
        with redirect_stdout(buf):
            code = cli_main(["probe", "--url", self.base_url, "--json"])
        self.assertEqual(code, 0)
        data = json.loads(buf.getvalue())
        self.assertTrue(data["ok"])
        self.assertFalse(data["snapshot_fetched"])
        self.assertNotIn("jpeg_valid", data)
        self.assertTrue(data["gud_connected"])
        self.assertEqual(data["connection_epoch"], 3)
        self.assertTrue(data["baseline_complete"])
        self.assertEqual(self.state.snapshot_requests, 0)

        # Explicit --snapshot fetches /api/v1/video/snapshot.
        buf_snap = io.StringIO()
        with redirect_stdout(buf_snap):
            code_snap = cli_main(["probe", "--url", self.base_url, "--snapshot", "--json"])
        self.assertEqual(code_snap, 0)
        data_snap = json.loads(buf_snap.getvalue())
        self.assertTrue(data_snap["ok"])
        self.assertTrue(data_snap["snapshot_fetched"])
        self.assertTrue(data_snap["jpeg_valid"])
        self.assertEqual(data_snap["frame_width"], 1280)
        self.assertEqual(self.state.snapshot_requests, 1)


if __name__ == "__main__":
    unittest.main()
