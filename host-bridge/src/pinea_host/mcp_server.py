"""Pure-stdlib JSON-RPC 2.0 stdio MCP server for PineaCAM Computer Use."""

from __future__ import annotations

import json
import os
import sys
from dataclasses import asdict
from typing import Any, Callable, TextIO

from pinea_host.client import PineaClient, PineaError


SUPPORTED_PROTOCOL_VERSIONS = ("2025-03-26", "2024-11-05", "2024-10-07")
SERVER_NAME = "pinea-host"
SERVER_VERSION = "0.1.0"

CONTROLLER_ROLES = frozenset({"controller", "admin", "host"})
PAIRED_ROLES = frozenset({"paired", "ordinary", "ordinary_paired", "viewer", "readonly"})
PAIRED_ALLOWED_TOOLS = frozenset({"pinea_status"})


TOOL_DEFINITIONS: list[dict[str, Any]] = [
    {
        "name": "pinea_screenshot",
        "description": (
            "Capture the current screen image from PineaCAM as a JPEG image. "
            "Screen coordinates for pointer tools use a normalized [0, 1000] grid."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {},
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_click",
        "description": "Click the mouse at normalized [0, 1000] coordinates (x, y).",
        "inputSchema": {
            "type": "object",
            "properties": {
                "x": {"type": "integer", "minimum": 0, "maximum": 1000},
                "y": {"type": "integer", "minimum": 0, "maximum": 1000},
                "button": {
                    "type": "string",
                    "enum": ["left", "right", "middle"],
                    "default": "left",
                },
            },
            "required": ["x", "y"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_double_click",
        "description": "Double-click the mouse at normalized [0, 1000] coordinates (x, y).",
        "inputSchema": {
            "type": "object",
            "properties": {
                "x": {"type": "integer", "minimum": 0, "maximum": 1000},
                "y": {"type": "integer", "minimum": 0, "maximum": 1000},
                "button": {
                    "type": "string",
                    "enum": ["left", "right", "middle"],
                    "default": "left",
                },
            },
            "required": ["x", "y"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_move",
        "description": (
            "Move the mouse pointer either to absolute normalized [0, 1000] coordinates (x, y) "
            "or by relative offsets (dx, dy)."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "x": {"type": "integer", "minimum": 0, "maximum": 1000},
                "y": {"type": "integer", "minimum": 0, "maximum": 1000},
                "dx": {"type": "integer"},
                "dy": {"type": "integer"},
            },
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_drag",
        "description": "Drag the mouse from (x1, y1) to (x2, y2) in normalized [0, 1000] coordinates.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "x1": {"type": "integer", "minimum": 0, "maximum": 1000},
                "y1": {"type": "integer", "minimum": 0, "maximum": 1000},
                "x2": {"type": "integer", "minimum": 0, "maximum": 1000},
                "y2": {"type": "integer", "minimum": 0, "maximum": 1000},
                "button": {
                    "type": "string",
                    "enum": ["left", "right", "middle"],
                    "default": "left",
                },
                "steps": {"type": "integer", "minimum": 1, "maximum": 100, "default": 12},
            },
            "required": ["x1", "y1", "x2", "y2"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_scroll",
        "description": "Scroll vertically (dy) or horizontally (dx) at normalized [0, 1000] coordinates.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "dx": {"type": "integer", "default": 0},
                "dy": {"type": "integer", "default": 0},
                "x": {"type": "integer", "minimum": 0, "maximum": 1000, "default": 500},
                "y": {"type": "integer", "minimum": 0, "maximum": 1000, "default": 500},
            },
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_type",
        "description": "Type text on the target computer via HID keyboard.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "text": {"type": "string"},
            },
            "required": ["text"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_hotkey",
        "description": "Press a key combination on the target computer (for example ['ctrl', 'c']).",
        "inputSchema": {
            "type": "object",
            "properties": {
                "keys": {
                    "type": "array",
                    "items": {"type": "string"},
                    "minItems": 1,
                },
            },
            "required": ["keys"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_mouse_button",
        "description": (
            "Press or release a mouse button at optional normalized [0, 1000] coordinates (x, y). "
            "'down' must be a strict JSON boolean (true=press, false=release)."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "button": {
                    "type": "string",
                    "enum": ["left", "right", "middle"],
                    "default": "left",
                },
                "down": {"type": "boolean"},
                "x": {"type": "integer", "minimum": 0, "maximum": 1000},
                "y": {"type": "integer", "minimum": 0, "maximum": 1000},
                "wait_ms": {"type": "integer", "minimum": 0, "maximum": 3000},
            },
            "required": ["down"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_speak",
        "description": "Speak a short status message through PineaCAM's onboard speaker.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "text": {"type": "string"},
                "interrupt": {"type": "boolean", "default": True},
            },
            "required": ["text"],
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_status",
        "description": (
            "Read PineaCAM status, active video source, native USB display fields "
            "(gud_connected, usb_display_connected, connection_epoch, baseline_complete), "
            "HID backend, and E-Stop state."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {},
            "additionalProperties": False,
        },
    },
    {
        "name": "pinea_estop",
        "description": "Activate or clear the PineaCAM emergency stop (E-Stop).",
        "inputSchema": {
            "type": "object",
            "properties": {
                "active": {"type": "boolean"},
                "reason": {"type": "string", "default": ""},
            },
            "required": ["active"],
            "additionalProperties": False,
        },
    },
]


def _text_result(text: str, is_error: bool = False) -> dict[str, Any]:
    return {"content": [{"type": "text", "text": text}], "isError": is_error}


class PineaMCPServer:
    """Line-delimited JSON-RPC 2.0 MCP server backed by PineaClient."""

    def __init__(
        self,
        client: PineaClient | None = None,
        role: str | None = None,
    ) -> None:
        self.client = client or PineaClient()
        self.initialized = False
        raw_role = role if role is not None else os.environ.get("PINEA_MCP_ROLE", "controller")
        self.role = (str(raw_role).strip().lower() or "controller")
        self._tool_handlers: dict[str, Callable[[dict[str, Any]], dict[str, Any]]] = {
            "pinea_screenshot": self._tool_screenshot,
            "pinea_click": self._tool_click,
            "pinea_double_click": self._tool_double_click,
            "pinea_move": self._tool_move,
            "pinea_drag": self._tool_drag,
            "pinea_scroll": self._tool_scroll,
            "pinea_type": self._tool_type,
            "pinea_hotkey": self._tool_hotkey,
            "pinea_mouse_button": self._tool_mouse_button,
            "pinea_speak": self._tool_speak,
            "pinea_status": self._tool_status,
            "pinea_estop": self._tool_estop,
        }

    @staticmethod
    def _is_paired_role(role_name: str) -> bool:
        norm = role_name.strip().lower()
        if norm in PAIRED_ROLES:
            return True
        return norm not in CONTROLLER_ROLES

    def _tools_for_role(self, requested_role: str | None = None) -> list[dict[str, Any]]:
        # Never allow a restricted server instance to escalate via request params.
        if self._is_paired_role(self.role):
            return [t for t in TOOL_DEFINITIONS if t["name"] in PAIRED_ALLOWED_TOOLS]
        if requested_role is not None and self._is_paired_role(requested_role):
            return [t for t in TOOL_DEFINITIONS if t["name"] in PAIRED_ALLOWED_TOOLS]
        return list(TOOL_DEFINITIONS)

    @staticmethod
    def _optional_wait_ms_kw(args: dict[str, Any]) -> dict[str, Any]:
        if "wait_ms" not in args or args["wait_ms"] is None:
            return {}
        val = args["wait_ms"]
        if isinstance(val, bool) or not isinstance(val, int) or val < 0 or val > 3000:
            raise ValueError("wait_ms must be an integer in [0, 3000]")
        return {"wait_ms": val}

    def _tool_screenshot(self, args: dict[str, Any]) -> dict[str, Any]:
        snap = self.client.snapshot()
        summary = (
            f"Captured {snap.width}x{snap.height} JPEG frame "
            f"(source={snap.source}, timestamp={snap.timestamp}). "
            "Use normalized [0, 1000] coordinates."
        )
        return {
            "content": [
                {
                    "type": "image",
                    "data": snap.image_b64,
                    "mimeType": "image/jpeg",
                },
                {"type": "text", "text": summary},
            ],
            "isError": False,
        }

    def _tool_click(self, args: dict[str, Any]) -> dict[str, Any]:
        res = self.client.click(
            x=args["x"],
            y=args["y"],
            button=args.get("button", "left"),
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_double_click(self, args: dict[str, Any]) -> dict[str, Any]:
        res = self.client.double_click(
            x=args["x"],
            y=args["y"],
            button=args.get("button", "left"),
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_move(self, args: dict[str, Any]) -> dict[str, Any]:
        wait_kw = self._optional_wait_ms_kw(args)
        if ("dx" in args or "dy" in args) and not ("x" in args and "y" in args):
            res = self.client.move_rel(
                dx=int(args.get("dx", 0)),
                dy=int(args.get("dy", 0)),
                **wait_kw,
            )
        elif "x" in args and "y" in args:
            res = self.client.move_abs(x=args["x"], y=args["y"], **wait_kw)
        else:
            raise ValueError("pinea_move requires either (x, y) or (dx, dy)")
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_drag(self, args: dict[str, Any]) -> dict[str, Any]:
        res = self.client.drag(
            x1=args["x1"],
            y1=args["y1"],
            x2=args["x2"],
            y2=args["y2"],
            button=args.get("button", "left"),
            steps=int(args.get("steps", 12)),
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_scroll(self, args: dict[str, Any]) -> dict[str, Any]:
        res = self.client.scroll(
            dx=int(args.get("dx", 0)),
            dy=int(args.get("dy", 0)),
            x=args.get("x", 500),
            y=args.get("y", 500),
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_type(self, args: dict[str, Any]) -> dict[str, Any]:
        res = self.client.type_text(
            text=args["text"],
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_hotkey(self, args: dict[str, Any]) -> dict[str, Any]:
        res = self.client.hotkey(
            keys=args["keys"],
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_mouse_button(self, args: dict[str, Any]) -> dict[str, Any]:
        if "down" not in args or not isinstance(args["down"], bool):
            raise ValueError("pinea_mouse_button requires strict boolean 'down'")
        has_x = "x" in args and args["x"] is not None
        has_y = "y" in args and args["y"] is not None
        if has_x != has_y:
            raise ValueError("pinea_mouse_button requires both 'x' and 'y' when specifying coordinates")
        res = self.client.mouse_button(
            button=args.get("button", "left"),
            down=args["down"],
            x=args.get("x"),
            y=args.get("y"),
            **self._optional_wait_ms_kw(args),
        )
        return _text_result(json.dumps({"ok": res.ok, "backend": res.backend}))

    def _tool_speak(self, args: dict[str, Any]) -> dict[str, Any]:
        resp = self.client.speak(
            text=args["text"],
            interrupt=bool(args.get("interrupt", True)),
        )
        return _text_result(json.dumps(resp))

    def _tool_status(self, args: dict[str, Any]) -> dict[str, Any]:
        st = self.client.status()
        payload = asdict(st)
        raw = payload.pop("raw", None)
        if isinstance(raw, dict):
            for key in (
                "gud_connected",
                "usb_display_connected",
                "connection_epoch",
                "baseline_complete",
                "display_role",
                "video_protocol",
                "hid_viewport",
                "bt_hid_paired",
            ):
                if key in raw:
                    payload[key] = raw[key]
        return _text_result(json.dumps(payload))

    def _tool_estop(self, args: dict[str, Any]) -> dict[str, Any]:
        if "active" not in args or not isinstance(args["active"], bool):
            raise ValueError("pinea_estop requires strict boolean 'active'")
        resp = self.client.estop(
            active=args["active"],
            reason=str(args.get("reason", "")),
        )
        return _text_result(json.dumps(resp))

    def call_tool(self, name: str, arguments: dict[str, Any] | None = None) -> dict[str, Any]:
        """Execute a registered tool by name and return an MCP tools/call result."""
        handler = self._tool_handlers.get(name)
        if handler is None:
            return _text_result(f"Unknown tool: {name}", is_error=True)
        if self._is_paired_role(self.role) and name not in PAIRED_ALLOWED_TOOLS:
            return _text_result(
                f"Tool '{name}' is not permitted for paired role '{self.role}'",
                is_error=True,
            )
        args = arguments or {}
        if not isinstance(args, dict):
            return _text_result("Tool arguments must be a JSON object", is_error=True)
        try:
            return handler(args)
        except (PineaError, KeyError, TypeError, ValueError) as exc:
            return _text_result(str(exc), is_error=True)

    def handle_message(self, msg: dict[str, Any]) -> dict[str, Any] | None:
        """Process a decoded JSON-RPC 2.0 request or notification."""
        if not isinstance(msg, dict) or msg.get("jsonrpc") != "2.0":
            return {
                "jsonrpc": "2.0",
                "id": msg.get("id") if isinstance(msg, dict) else None,
                "error": {"code": -32600, "message": "Invalid Request"},
            }

        method = msg.get("method")
        if not isinstance(method, str):
            return {
                "jsonrpc": "2.0",
                "id": msg.get("id"),
                "error": {"code": -32600, "message": "Invalid Request: missing method"},
            }

        is_notification = "id" not in msg
        req_id = msg.get("id")
        params = msg.get("params") or {}

        if method == "notifications/initialized":
            self.initialized = True
            return None

        if is_notification:
            return None

        if method == "initialize":
            client_version = params.get("protocolVersion")
            version = (
                client_version
                if client_version in SUPPORTED_PROTOCOL_VERSIONS
                else SUPPORTED_PROTOCOL_VERSIONS[1]
            )
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "protocolVersion": version,
                    "capabilities": {
                        "tools": {"listChanged": False},
                    },
                    "serverInfo": {
                        "name": SERVER_NAME,
                        "version": SERVER_VERSION,
                    },
                },
            }

        if method == "ping":
            return {"jsonrpc": "2.0", "id": req_id, "result": {}}

        if method == "tools/list":
            raw_role = params.get("role") if isinstance(params, dict) else None
            requested_role = raw_role if isinstance(raw_role, str) else None
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {"tools": self._tools_for_role(requested_role)},
            }

        if method == "tools/call":
            tool_name = params.get("name")
            if not isinstance(tool_name, str):
                return {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "error": {"code": -32602, "message": "Invalid params: missing tool name"},
                }
            result = self.call_tool(tool_name, params.get("arguments"))
            return {"jsonrpc": "2.0", "id": req_id, "result": result}

        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "error": {"code": -32601, "message": f"Method not found: {method}"},
        }

    def serve(
        self,
        stdin: TextIO | None = None,
        stdout: TextIO | None = None,
    ) -> None:
        """Run the line-delimited JSON-RPC stdio event loop until EOF."""
        in_stream = stdin or sys.stdin
        out_stream = stdout or sys.stdout

        for raw_line in in_stream:
            line = raw_line.strip()
            if not line:
                continue
            try:
                msg = json.loads(line)
            except json.JSONDecodeError as exc:
                err = {
                    "jsonrpc": "2.0",
                    "id": None,
                    "error": {"code": -32700, "message": f"Parse error: {exc}"},
                }
                out_stream.write(json.dumps(err, separators=(",", ":")) + "\n")
                out_stream.flush()
                continue

            response = self.handle_message(msg)
            if response is not None:
                out_stream.write(json.dumps(response, separators=(",", ":")) + "\n")
                out_stream.flush()
