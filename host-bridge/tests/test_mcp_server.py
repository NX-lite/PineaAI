"""Unit tests for the pure-stdlib JSON-RPC 2.0 stdio MCP server."""

from __future__ import annotations

import base64
import io
import json
import unittest
from typing import Any

from pinea_host.client import DeviceStatus, HIDResult, PineaEStopError, Snapshot
from pinea_host.mcp_server import PineaMCPServer


class _StubClient:
    def __init__(self) -> None:
        self.calls: list[tuple[str, Any]] = []
        self.raise_estop = False

    def status(self) -> DeviceStatus:
        self.calls.append(("status", None))
        return DeviceStatus(
            ok=True,
            mode="remote",
            estop=self.raise_estop,
            video_source="gud",
            video_sources=["gud", "adb"],
            hid_backend="usb_gadget",
            hid_backends=["usb_gadget"],
            core_online=True,
            memory_mb={"total": 447.0, "available": 200.0, "rss": 32.0},
            width=1280,
            height=720,
            gud_connected=True,
            usb_display_connected=False,
            connection_epoch=5,
            baseline_complete=True,
            display_role="usb_virtual_display",
            video_protocol="idd-bulk",
            raw={
                "gud_connected": True,
                "usb_display_connected": False,
                "connection_epoch": 5,
                "baseline_complete": True,
                "display_role": "usb_virtual_display",
                "video_protocol": "idd-bulk",
                "hid_viewport": {"x": 0.0, "y": 0.0, "w": 1.0, "h": 1.0, "active": False},
            },
        )

    def snapshot(self, format: str = "raw") -> Snapshot:
        self.calls.append(("snapshot", format))
        raw = b"\xff\xd8\xff\xd9"
        return Snapshot(
            image_bytes=raw,
            image_b64=base64.b64encode(raw).decode("ascii"),
            width=1280,
            height=720,
            timestamp=1734770000.0,
            source="mock",
        )

    def _hid(self, name: str, data: dict[str, Any]) -> HIDResult:
        if self.raise_estop:
            raise PineaEStopError("HTTP 423: estop_active", status_code=423, error="estop_active")
        self.calls.append((name, data))
        return HIDResult(ok=True, backend="usb_gadget")

    def click(self, x: int, y: int, button: str = "left") -> HIDResult:
        return self._hid("click", {"x": x, "y": y, "button": button})

    def double_click(self, x: int, y: int, button: str = "left") -> HIDResult:
        return self._hid("double_click", {"x": x, "y": y, "button": button})

    def move_abs(self, x: int, y: int) -> HIDResult:
        return self._hid("move_abs", {"x": x, "y": y})

    def move_rel(self, dx: int, dy: int) -> HIDResult:
        return self._hid("move_rel", {"dx": dx, "dy": dy})

    def drag(
        self, x1: int, y1: int, x2: int, y2: int, button: str = "left", steps: int = 12
    ) -> HIDResult:
        return self._hid(
            "drag",
            {"x1": x1, "y1": y1, "x2": x2, "y2": y2, "button": button, "steps": steps},
        )

    def scroll(self, dx: int = 0, dy: int = 0, x: int = 500, y: int = 500) -> HIDResult:
        return self._hid("scroll", {"dx": dx, "dy": dy, "x": x, "y": y})

    def type_text(self, text: str) -> HIDResult:
        return self._hid("type", {"text": text})

    def hotkey(self, keys: list[str], wait_ms: int | None = None) -> HIDResult:
        return self._hid("hotkey", {"keys": keys, "wait_ms": wait_ms})

    def mouse_button(
        self,
        button: str = "left",
        down: bool = True,
        x: int | None = None,
        y: int | None = None,
        wait_ms: int | None = None,
    ) -> HIDResult:
        return self._hid(
            "mouse_button",
            {"button": button, "down": down, "x": x, "y": y, "wait_ms": wait_ms},
        )

    def speak(self, text: str, interrupt: bool = True) -> dict[str, Any]:
        self.calls.append(("speak", {"text": text, "interrupt": interrupt}))
        return {"ok": True}

    def estop(self, active: bool, reason: str = "") -> dict[str, Any]:
        self.raise_estop = active
        self.calls.append(("estop", {"active": active, "reason": reason}))
        return {"ok": True, "estop": active}


class TestMCPServer(unittest.TestCase):
    def setUp(self) -> None:
        self.client = _StubClient()
        self.server = PineaMCPServer(client=self.client)  # type: ignore[arg-type]

    def test_handshake_and_tools_list_stdio(self) -> None:
        requests = [
            {
                "jsonrpc": "2.0",
                "id": 1,
                "method": "initialize",
                "params": {"protocolVersion": "2024-11-05", "clientInfo": {"name": "test"}},
            },
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "id": 2, "method": "ping"},
            {"jsonrpc": "2.0", "id": 3, "method": "tools/list"},
        ]
        stdin = io.StringIO("\n".join(json.dumps(r) for r in requests) + "\n")
        stdout = io.StringIO()
        self.server.serve(stdin=stdin, stdout=stdout)

        lines = [json.loads(line) for line in stdout.getvalue().strip().splitlines()]
        # notifications/initialized produces no output line.
        self.assertEqual(len(lines), 3)
        self.assertTrue(self.server.initialized)

        init_resp, ping_resp, list_resp = lines
        self.assertEqual(init_resp["id"], 1)
        self.assertEqual(init_resp["result"]["protocolVersion"], "2024-11-05")
        self.assertEqual(init_resp["result"]["serverInfo"]["name"], "pinea-host")
        self.assertEqual(ping_resp, {"jsonrpc": "2.0", "id": 2, "result": {}})

        tools = list_resp["result"]["tools"]
        names = [t["name"] for t in tools]
        self.assertEqual(len(names), 12)
        self.assertEqual(
            set(names),
            {
                "pinea_screenshot",
                "pinea_click",
                "pinea_double_click",
                "pinea_move",
                "pinea_drag",
                "pinea_scroll",
                "pinea_type",
                "pinea_hotkey",
                "pinea_mouse_button",
                "pinea_speak",
                "pinea_status",
                "pinea_estop",
            },
        )

    def test_all_twelve_tools_dispatch_and_strict_bool(self) -> None:
        cases = [
            ("pinea_screenshot", {}),
            ("pinea_click", {"x": 100, "y": 200, "button": "left"}),
            ("pinea_double_click", {"x": 120, "y": 220}),
            ("pinea_move", {"x": 300, "y": 400}),
            ("pinea_move", {"dx": 15, "dy": -10}),
            ("pinea_drag", {"x1": 10, "y1": 20, "x2": 300, "y2": 400, "steps": 6}),
            ("pinea_scroll", {"dy": -5, "x": 500, "y": 500}),
            ("pinea_type", {"text": "hello world"}),
            ("pinea_hotkey", {"keys": ["ctrl", "c"]}),
            ("pinea_mouse_button", {"button": "left", "down": True, "x": 150, "y": 250}),
            ("pinea_mouse_button", {"button": "left", "down": False, "x": 150, "y": 250}),
            ("pinea_speak", {"text": "done", "interrupt": True}),
            ("pinea_status", {}),
            ("pinea_estop", {"active": True, "reason": "safety"}),
        ]
        for idx, (name, args) in enumerate(cases, start=10):
            resp = self.server.handle_message(
                {
                    "jsonrpc": "2.0",
                    "id": idx,
                    "method": "tools/call",
                    "params": {"name": name, "arguments": args},
                }
            )
            assert resp is not None
            self.assertFalse(resp["result"]["isError"], f"{name} failed: {resp}")

        shot = self.server.call_tool("pinea_screenshot", {})
        self.assertEqual(shot["content"][0]["type"], "image")
        self.assertEqual(shot["content"][0]["mimeType"], "image/jpeg")
        self.assertIn("1280x720", shot["content"][1]["text"])

        # Strict bool enforcement for pinea_mouse_button and pinea_estop
        for bad in ("false", "true", 0, 1):
            bad_mb = self.server.call_tool("pinea_mouse_button", {"button": "left", "down": bad})
            self.assertTrue(bad_mb["isError"])
            bad_es = self.server.call_tool("pinea_estop", {"active": bad})
            self.assertTrue(bad_es["isError"])
        missing_down = self.server.call_tool("pinea_mouse_button", {"button": "left"})
        self.assertTrue(missing_down["isError"])

        # After pinea_estop(active=True), HID click returns isError=True cleanly.
        blocked = self.server.call_tool("pinea_click", {"x": 500, "y": 500})
        self.assertTrue(blocked["isError"])
        self.assertIn("estop_active", blocked["content"][0]["text"])

    def test_paired_role_filters_tools_list_and_blocks_calls(self) -> None:
        for role_name in ("paired", "ordinary", "viewer", "untrusted"):
            srv = PineaMCPServer(client=self.client, role=role_name)  # type: ignore[arg-type]
            list_resp = srv.handle_message(
                {
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "tools/list",
                    "params": {"role": "controller"},
                }
            )
            assert list_resp is not None
            tool_names = [t["name"] for t in list_resp["result"]["tools"]]
            self.assertEqual(tool_names, ["pinea_status"], msg=f"role={role_name}")

            status_res = srv.call_tool("pinea_status", {})
            self.assertFalse(status_res["isError"])
            status_payload = json.loads(status_res["content"][0]["text"])
            self.assertTrue(status_payload["gud_connected"])
            self.assertEqual(status_payload["connection_epoch"], 5)
            self.assertTrue(status_payload["baseline_complete"])

            for forbidden_tool, args in (
                ("pinea_screenshot", {}),
                ("pinea_click", {"x": 100, "y": 100}),
                ("pinea_mouse_button", {"button": "left", "down": True}),
                ("pinea_estop", {"active": True}),
            ):
                denied = srv.call_tool(forbidden_tool, args)
                self.assertTrue(denied["isError"], msg=f"{forbidden_tool} should fail for {role_name}")
                self.assertIn("not permitted", denied["content"][0]["text"])

    def test_parse_error_and_unknown_method(self) -> None:
        stdin = io.StringIO("{bad json\n")
        stdout = io.StringIO()
        self.server.serve(stdin=stdin, stdout=stdout)
        err = json.loads(stdout.getvalue().strip())
        self.assertEqual(err["error"]["code"], -32700)

        unknown = self.server.handle_message({"jsonrpc": "2.0", "id": 9, "method": "nope"})
        assert unknown is not None
        self.assertEqual(unknown["error"]["code"], -32601)


if __name__ == "__main__":
    unittest.main()
