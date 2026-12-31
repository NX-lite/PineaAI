#!/usr/bin/env python3
"""Comprehensive end-to-end E2E harness for PineaCAM native USB KVM & V2 agent flows."""

from __future__ import annotations

import argparse
import base64
import io
import json
import os
import secrets
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

from PIL import Image, ImageDraw

REPO_ROOT = Path(__file__).resolve().parents[1]
if str(REPO_ROOT / "scripts") not in sys.path:
    sys.path.insert(0, str(REPO_ROOT / "scripts"))
if str(REPO_ROOT / "host-bridge" / "src") not in sys.path:
    sys.path.insert(0, str(REPO_ROOT / "host-bridge" / "src"))

from e2e_target_arena import ArenaServer, ArenaState  # noqa: E402


# Fallback normalized [0, 1000] coordinates for the 1280x720 arena layout.
DEFAULT_ARENA_COORDS = {
    "btn_alpha": (179, 316),
    "btn_beta": (501, 316),
    "btn_reject": (823, 316),
    "input_box": (402, 504),
    "input_submit": (860, 504),
    "slider_start": (141, 834),
    "slider_end": (726, 834),
}


def _http_call(
    method: str,
    url: str,
    *,
    json_body: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    timeout: float = 15.0,
) -> tuple[int, dict[str, str], bytes]:
    req_headers = dict(headers or {})
    data: bytes | None = None
    if json_body is not None:
        data = json.dumps(json_body).encode("utf-8")
        req_headers.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status, {k.lower(): v for k, v in resp.headers.items()}, resp.read()
    except urllib.error.HTTPError as exc:
        return exc.code, {k.lower(): v for k, v in exc.headers.items()}, exc.read()


def _http_json(
    method: str,
    url: str,
    *,
    json_body: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    timeout: float = 15.0,
) -> tuple[int, dict[str, str], dict[str, Any]]:
    code, resp_headers, raw = _http_call(
        method,
        url,
        json_body=json_body,
        headers=headers,
        timeout=timeout,
    )
    parsed: dict[str, Any] = {}
    if raw:
        try:
            obj = json.loads(raw.decode("utf-8"))
            if isinstance(obj, dict):
                parsed = obj
        except Exception:
            parsed = {"raw": raw.decode("utf-8", errors="replace")}
    return code, resp_headers, parsed


def _render_arena_jpeg(arena_snap: dict[str, Any], width: int = 1280, height: int = 720) -> bytes:
    """Render a crisp 1280x720 synthetic frame reflecting the arena's current state."""
    img = Image.new("RGB", (width, height), color=(11, 18, 32))
    draw = ImageDraw.Draw(img)
    draw.rectangle((24, 20, width - 24, 88), fill=(22, 34, 56), outline=(56, 189, 248), width=3)
    draw.text((44, 44), str(arena_snap.get("badge", "PINEA-VIRTUAL-AUX")), fill=(56, 189, 248))
    counts = arena_snap.get("counts", {})
    draw.text(
        (44, 140),
        f"ALPHA={counts.get('alpha', 0)} BETA={counts.get('beta', 0)} REJECT={counts.get('reject', 0)}",
        fill=(248, 250, 252),
    )
    draw.text((44, 200), f"INPUT={arena_snap.get('input_text', '')!r}", fill=(167, 243, 208))
    draw.text((44, 260), f"SLIDER={arena_snap.get('slider_pct', 0):.0f}%", fill=(253, 224, 71))
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=85)
    img.close()
    return buf.getvalue()


def _resolve_arena_coords(arena_events: dict[str, Any]) -> dict[str, tuple[int, int]]:
    coords = dict(DEFAULT_ARENA_COORDS)
    rects = arena_events.get("layout_rects")
    if isinstance(rects, dict):
        for key in ("btn_alpha", "btn_beta", "btn_reject", "input_box", "input_submit"):
            r = rects.get(key)
            if isinstance(r, dict) and "cx" in r and "cy" in r:
                cy = int(r["cy"])
                if 0 <= cy <= 1000:
                    coords[key] = (int(r["cx"]), cy)
        sr = rects.get("slider")
        if isinstance(sr, dict) and "x1" in sr and "x2" in sr and "cy" in sr:
            cy = int(sr["cy"])
            if 0 <= cy <= 1000:
                coords["slider_start"] = (int(sr["x1"]), cy)
                coords["slider_end"] = (int(sr["x2"]), cy)
    return coords


class _MockGatewayState:
    def __init__(self, arena: ArenaState) -> None:
        self.arena = arena
        self.estop = False
        self.estop_version = 1
        self.controller_mode = "local"
        self.gud_connected = True
        self.baseline_complete = True
        self.connection_epoch = 1
        self.connection_generation = 1
        self.video_source = "gud"
        self.hid_backend = "usb_gadget"
        self.lan_mcp_enabled = False
        self.preferred_pc_id: str | None = None
        self.control_approved = False
        self.revoked = False
        self.paired_token = "paired-test-token"
        self.host_token = "host-test-token"
        self.snapshot_fetches = 0
        self.last_run_id = ""
        self.runs: dict[str, dict[str, Any]] = {}
        self.permissions: dict[str, dict[str, Any]] = {}
        self.requests: dict[str, dict[str, Any]] = {}
        self.lock = threading.Lock()

    def apply_hid_to_arena(self, payload: dict[str, Any]) -> None:
        action = str(payload.get("action", "")).strip().lower()
        coords = _resolve_arena_coords(self.arena.snapshot())
        if action in ("click", "double_click"):
            x = float(payload.get("x", 500))
            y = float(payload.get("y", 500))
            if abs(x - coords["btn_alpha"][0]) <= 100 and abs(y - coords["btn_alpha"][1]) <= 100:
                self.arena.apply_event({"type": "button_click", "button": "alpha"})
            elif abs(x - coords["btn_beta"][0]) <= 100 and abs(y - coords["btn_beta"][1]) <= 100:
                self.arena.apply_event({"type": "button_click", "button": "beta"})
            elif abs(x - coords["btn_reject"][0]) <= 100 and abs(y - coords["btn_reject"][1]) <= 100:
                self.arena.apply_event({"type": "button_click", "button": "reject"})
            elif abs(x - coords["input_submit"][0]) <= 100 and abs(y - coords["input_submit"][1]) <= 100:
                self.arena.apply_event({"type": "input_submit"})
        elif action == "type":
            self.arena.apply_event({"type": "input_change", "text": str(payload.get("text", ""))})
        elif action == "drag":
            x1 = float(payload.get("x1", 0))
            x2 = float(payload.get("x2", 500))
            start_pct = max(0.0, min(100.0, (x1 - 100.0) / 8.0))
            end_pct = max(0.0, min(100.0, (x2 - 100.0) / 8.0))
            self.arena.apply_event({"type": "drag_start", "pct": start_pct})
            self.arena.apply_event({"type": "drag_move", "pct": end_pct})
            self.arena.apply_event({"type": "drag_end", "pct": end_pct})
        elif action == "mouse_button":
            self.arena.apply_event(
                {
                    "type": "mouse_button",
                    "button": str(payload.get("button", "left")),
                    "down": payload["down"],
                }
            )
        elif action == "release_all":
            self.arena.apply_event({"type": "release_all"})


def _make_mock_gateway_handler(gw: _MockGatewayState) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:
            return

        def _caller_role(self) -> str:
            auth = self.headers.get("Authorization", "")
            if auth == f"Bearer {gw.paired_token}":
                return "paired"
            if auth == f"Bearer {gw.host_token}":
                return "preferred"
            return "local"

        def _send_json(self, code: int, payload: dict[str, Any]) -> None:
            body = json.dumps(payload).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self) -> None:
            path = self.path.split("?", 1)[0]
            role = self._caller_role()
            if path == "/api/v1/status":
                if role == "paired":
                    self._send_json(200, {"online": True, "busy": False, "client_id": "paired-mock", "role": "paired_status_only"})
                    return
                with gw.lock:
                    self._send_json(
                        200,
                        {
                            "ok": True,
                            "mode": "chat",
                            "controller_mode": gw.controller_mode,
                            "estop": gw.estop,
                            "estop_version": gw.estop_version,
                            "video_source": gw.video_source,
                            "video_sources": ["gud", "adb"],
                            "video_connected": gw.gud_connected,
                            "gud_connected": gw.gud_connected,
                            "usb_display_connected": False,
                            "native_usb_kvm": True,
                            "screen_role": "virtual_secondary",
                            "connection_generation": gw.connection_generation,
                            "connection_epoch": gw.connection_epoch,
                            "baseline_complete": gw.baseline_complete,
                            "video_protocol": "idd-bulk",
                            "hid_ready": gw.gud_connected and gw.baseline_complete and not gw.estop,
                            "hid_backend": gw.hid_backend,
                            "hid_backends": ["usb_gadget", "bt_hid"],
                            "lan_mcp_enabled": gw.lan_mcp_enabled,
                            "core_online": True,
                            "memory_mb": {"total": 447.0, "available": 248.0, "rss": 44.0},
                            "width": 1280,
                            "height": 720,
                        },
                    )
                return

            if path == "/api/v1/video/snapshot":
                if role == "paired":
                    self._send_json(403, {"ok": False, "error": "scope_denied"})
                    return
                with gw.lock:
                    gw.snapshot_fetches += 1
                    if gw.revoked or not gw.gud_connected or not gw.baseline_complete:
                        self._send_json(503, {"ok": False, "error": "baseline_incomplete"})
                        return
                    epoch = gw.connection_epoch
                jpeg = _render_arena_jpeg(gw.arena.snapshot())
                if "format=json" in self.path:
                    self._send_json(
                        200,
                        {
                            "image_b64": base64.b64encode(jpeg).decode("ascii"),
                            "width": 1280,
                            "height": 720,
                            "timestamp": time.time(),
                            "source": "gud",
                            "connection_epoch": epoch,
                            "baseline_complete": True,
                            "screen_role": "virtual_secondary",
                        },
                    )
                    return
                self.send_response(200)
                self.send_header("Content-Type", "image/jpeg")
                self.send_header("Content-Length", str(len(jpeg)))
                self.send_header("X-Frame-Width", "1280")
                self.send_header("X-Frame-Height", "720")
                self.send_header("X-Frame-Timestamp", f"{time.time():.6f}")
                self.send_header("X-Video-Source", "gud")
                self.send_header("X-Connection-Epoch", str(epoch))
                self.send_header("X-Baseline-Complete", "true")
                self.end_headers()
                self.wfile.write(jpeg)
                return

            if path == "/api/v1/permissions":
                run_id = ""
                if "run_id=" in self.path:
                    run_id = self.path.split("run_id=", 1)[1].split("&", 1)[0]
                with gw.lock:
                    pending = [
                        p
                        for p in gw.permissions.values()
                        if p["decision"] == "pending" and (not run_id or p["run_id"] == run_id)
                    ]
                self._send_json(200, {"ok": True, "permissions": pending})
                return

            if path.startswith("/api/v1/runs/"):
                run_id = path.rsplit("/", 1)[-1]
                with gw.lock:
                    run = gw.runs.get(run_id)
                if run is None:
                    self._send_json(404, {"ok": False, "error": "not_found"})
                    return
                self._send_json(200, {"ok": True, "run": run})
                return

            if path in ("/api/v1/chat/events", "/api/v1/events"):
                snap = gw.arena.snapshot()
                sse = (
                    "event: message.delta\n"
                    f'data: {{"session_id":"sess-e2e-1","run_id":"{gw.last_run_id}","delta":"Reading {snap["badge"]}"}}\n\n'
                    "event: message.done\n"
                    f'data: {{"session_id":"sess-e2e-1","run_id":"{gw.last_run_id}","text":"{snap["badge"]}"}}\n\n'
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Content-Length", str(len(sse)))
                self.end_headers()
                self.wfile.write(sse)
                return

            self._send_json(404, {"ok": False, "error": "not_found"})

        def _check_hid_gate(self, action: str, role: str) -> tuple[int, str] | None:
            if role == "paired":
                return 403, "scope_denied"
            if action == "release_all":
                return None
            with gw.lock:
                if gw.estop:
                    return 423, "estop_active"
                if gw.revoked or (role == "preferred" and not gw.control_approved):
                    return 403, "scope_denied"
                if not gw.gud_connected or not gw.baseline_complete:
                    return 409, "video_baseline_incomplete"
            return None

        def do_DELETE(self) -> None:
            path = self.path.split("?", 1)[0]
            if path == "/api/v1/control/preferred":
                with gw.lock:
                    gw.preferred_pc_id = None
                    gw.control_approved = False
                    gw.revoked = True
                    gw.controller_mode = "local"
                self._send_json(200, {"ok": True, "preferred_pc_id": None})
                return
            self._send_json(404, {"ok": False, "error": "not_found"})

        def do_POST(self) -> None:
            path = self.path.split("?", 1)[0]
            role = self._caller_role()
            length = int(self.headers.get("Content-Length", "0") or 0)
            raw = self.rfile.read(length) if length > 0 else b""
            payload = json.loads(raw.decode("utf-8")) if raw else {}

            if path == "/api/v1/control/preferred":
                with gw.lock:
                    gw.preferred_pc_id = str(payload.get("pc_id") or "pc-a")
                    gw.control_approved = False
                    gw.revoked = False
                self._send_json(
                    200,
                    {
                        "ok": True,
                        "peer": {"client_id": gw.preferred_pc_id, "role": "preferred_pc"},
                        "token": gw.host_token,
                    },
                )
                return

            if path == "/api/v1/control/peers":
                cid = str(payload.get("client_id") or "peer-b")
                self._send_json(
                    200,
                    {
                        "ok": True,
                        "peer": {"client_id": cid, "role": payload.get("role", "paired_status_only")},
                        "token": gw.paired_token,
                    },
                )
                return

            if path == "/api/v1/control/mcp":
                gw.lan_mcp_enabled = bool(payload.get("enabled", False))
                self._send_json(200, {"ok": True, "lan_mcp_enabled": gw.lan_mcp_enabled})
                return

            if path == "/api/v1/control/mode":
                gw.controller_mode = str(payload.get("mode") or "local")
                self._send_json(200, {"ok": True, "mode": gw.controller_mode})
                return

            if path == "/api/v1/control/requests":
                rid = str(payload.get("request_id") or f"ctrl_{secrets.token_hex(4)}")
                with gw.lock:
                    gw.requests[rid] = {"request_id": rid, "status": "pending"}
                self._send_json(202, {"ok": True, "request": gw.requests[rid]})
                return

            if path.startswith("/api/v1/control/requests/") and path.endswith("/approve"):
                with gw.lock:
                    gw.control_approved = True
                    gw.revoked = False
                    gw.controller_mode = "external"
                self._send_json(200, {"ok": True, "grant": {"revoked": False}})
                return

            if path in ("/api/v1/control/revoke", "/api/v1/control/takeover"):
                with gw.lock:
                    gw.control_approved = False
                    gw.revoked = True
                    gw.controller_mode = "local"
                    gw.baseline_complete = False
                    gw.connection_epoch += 1
                self._send_json(200, {"ok": True, "revoked": True, "mode": "local"})
                return

            if path == "/api/v1/hid/action":
                action = str(payload.get("action", "")).strip().lower()
                if action == "mouse_button" and ("down" not in payload or not isinstance(payload["down"], bool)):
                    self._send_json(400, {"ok": False, "error": "mouse_button requires strict boolean 'down'"})
                    return
                gated = self._check_hid_gate(action, role)
                if gated is not None:
                    self._send_json(gated[0], {"ok": False, "error": gated[1]})
                    return
                gw.apply_hid_to_arena(payload)
                self._send_json(200, {"ok": True, "backend": gw.hid_backend})
                return

            if path == "/api/v1/estop":
                active_arg = payload.get("active")
                if active_arg is not None and not isinstance(active_arg, bool):
                    self._send_json(422, {"ok": False, "error": "active must be boolean"})
                    return
                with gw.lock:
                    if active_arg is None or active_arg is True:
                        gw.estop = True
                        gw.estop_version += 1
                        gw.arena.apply_event({"type": "release_all"})
                    else:
                        exp = payload.get("expected_version")
                        if exp is not None and int(exp) != gw.estop_version:
                            self._send_json(409, {"ok": False, "error": "version_conflict"})
                            return
                        gw.estop = False
                        gw.estop_version += 1
                    cur = gw.estop
                    ver = gw.estop_version
                self._send_json(200, {"ok": True, "estop": cur, "estop_version": ver})
                return

            if path == "/api/v1/sessions":
                sid = f"sess-e2e-{secrets.token_hex(4)}"
                self._send_json(201, {"ok": True, "id": sid, "session": {"session_id": sid}})
                return

            if path == "/api/v1/chat/send":
                text = str(payload.get("text", ""))
                run_id = f"run_{secrets.token_hex(4)}"
                is_reject = "BTN-REJECT" in text
                perm_id = f"perm_{secrets.token_hex(4)}"
                with gw.lock:
                    gw.last_run_id = run_id
                    gw.permissions[perm_id] = {
                        "permission_id": perm_id,
                        "run_id": run_id,
                        "tool_name": "hid_action",
                        "action_scope": "BTN-REJECT" if is_reject else "BTN-ALPHA",
                        "decision": "pending",
                    }
                    gw.runs[run_id] = {
                        "run_id": run_id,
                        "state": "awaiting_approval",
                        "final_text": "",
                    }
                self._send_json(200, {"ok": True, "session_id": "sess-e2e-1", "run_id": run_id})
                return

            if path.startswith("/api/v1/permissions/"):
                perm_id = path.rsplit("/", 1)[-1]
                approved = bool(payload.get("approved", False))
                with gw.lock:
                    rec = gw.permissions.get(perm_id)
                    if rec is not None:
                        rec["decision"] = "approved" if approved else "denied"
                        run = gw.runs.get(rec["run_id"])
                        snap = gw.arena.snapshot()
                        if approved and rec["action_scope"] == "BTN-ALPHA":
                            gw.arena.apply_event({"type": "button_click", "button": "alpha"})
                            gw.arena.apply_event({"type": "input_change", "text": "pinea-ok-2026"})
                            gw.arena.apply_event({"type": "drag_start", "pct": 10})
                            gw.arena.apply_event({"type": "drag_end", "pct": 75})
                        if run is not None:
                            run["state"] = "completed"
                            run["final_text"] = f"Verified {snap['badge']}" if approved else "Action denied"
                self._send_json(200, {"ok": True, "permission_id": perm_id, "approved": approved})
                return

            if path == "/mcp":
                self._handle_mcp(payload, role)
                return

            self._send_json(404, {"ok": False, "error": "not_found"})

        def _handle_mcp(self, msg: dict[str, Any], role: str) -> None:
            method = msg.get("method")
            req_id = msg.get("id")
            params = msg.get("params") or {}
            if method == "notifications/initialized":
                self._send_json(202, {"ok": True})
                return
            if method == "initialize":
                self._send_json(
                    200,
                    {
                        "jsonrpc": "2.0",
                        "id": req_id,
                        "result": {
                            "protocolVersion": "2024-11-05",
                            "capabilities": {"tools": {"listChanged": False}},
                            "serverInfo": {"name": "pinea-hw", "version": "2.0.0"},
                        },
                    },
                )
                return
            if method == "tools/list":
                all_tools = [
                    {"name": "get_status", "inputSchema": {"type": "object", "properties": {}}},
                    {"name": "capture_screen", "inputSchema": {"type": "object", "properties": {}}},
                    {"name": "hid_action", "inputSchema": {"type": "object", "properties": {}}},
                    {"name": "hid_release", "inputSchema": {"type": "object", "properties": {}}},
                    {"name": "wait", "inputSchema": {"type": "object", "properties": {}}},
                    {"name": "speak", "inputSchema": {"type": "object", "properties": {}}},
                    {"name": "estop", "inputSchema": {"type": "object", "properties": {}}},
                ]
                tools = [t for t in all_tools if t["name"] == "get_status"] if role == "paired" else all_tools
                self._send_json(200, {"jsonrpc": "2.0", "id": req_id, "result": {"tools": tools}})
                return
            if method == "tools/call":
                name = params.get("name")
                args = params.get("arguments") or {}
                if role == "paired" and name != "get_status":
                    self._send_json(403, {"ok": False, "error": "scope_denied"})
                    return
                if name == "get_status":
                    self._send_json(
                        200,
                        {
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": {
                                "content": [
                                    {
                                        "type": "text",
                                        "text": json.dumps(
                                            {
                                                "online": True,
                                                "gud_connected": gw.gud_connected,
                                                "baseline_complete": gw.baseline_complete,
                                                "connection_epoch": gw.connection_epoch,
                                            }
                                        ),
                                    }
                                ],
                                "isError": False,
                            },
                        },
                    )
                    return
                if name == "capture_screen":
                    if gw.revoked:
                        self._send_json(403, {"ok": False, "error": "scope_denied"})
                        return
                    jpeg = _render_arena_jpeg(gw.arena.snapshot())
                    self._send_json(
                        200,
                        {
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": {
                                "content": [
                                    {"type": "text", "text": "Captured 1280x720 from gud"},
                                    {"type": "image", "data": base64.b64encode(jpeg).decode("ascii"), "mimeType": "image/jpeg"},
                                ],
                                "isError": False,
                            },
                        },
                    )
                    return
                if name == "hid_action":
                    act = str(args.get("action", "")).strip().lower()
                    if act == "mouse_button" and ("down" not in args or not isinstance(args["down"], bool)):
                        self._send_json(
                            200,
                            {
                                "jsonrpc": "2.0",
                                "id": req_id,
                                "error": {"code": -32602, "message": "mouse_button requires strict bool down"},
                            },
                        )
                        return
                    gated = self._check_hid_gate(act, role)
                    if gated is not None:
                        if gated[0] == 403 and role == "preferred" and not gw.control_approved:
                            self._send_json(403, {"ok": False, "error": "scope_denied"})
                            return
                        self._send_json(
                            200,
                            {
                                "jsonrpc": "2.0",
                                "id": req_id,
                                "result": {"content": [{"type": "text", "text": f"HID blocked: {gated[1]}"}], "isError": True},
                            },
                        )
                        return
                    gw.apply_hid_to_arena(args)
                    self._send_json(
                        200,
                        {
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": {"content": [{"type": "text", "text": json.dumps({"ok": True})}], "isError": False},
                        },
                    )
                    return
                if name == "hid_release":
                    gw.apply_hid_to_arena({"action": "release_all"})
                    self._send_json(
                        200,
                        {
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": {"content": [{"type": "text", "text": json.dumps({"ok": True})}], "isError": False},
                        },
                    )
                    return
                if name == "wait":
                    ms = max(0, min(5000, int(args.get("ms", 50))))
                    time.sleep(ms / 1000.0)
                    self._send_json(
                        200,
                        {
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": {"content": [{"type": "text", "text": json.dumps({"ok": True, "waited_ms": ms})}], "isError": False},
                        },
                    )
                    return
                if name == "estop":
                    active_arg = args.get("active")
                    with gw.lock:
                        gw.estop = True if active_arg is None else bool(active_arg)
                        if gw.estop:
                            gw.arena.apply_event({"type": "release_all"})
                        cur = gw.estop
                    self._send_json(
                        200,
                        {
                            "jsonrpc": "2.0",
                            "id": req_id,
                            "result": {"content": [{"type": "text", "text": json.dumps({"ok": True, "estop": cur})}], "isError": False},
                        },
                    )
                    return
            self._send_json(200, {"jsonrpc": "2.0", "id": req_id, "error": {"code": -32601, "message": "Method not found"}})

    return Handler


class _MockGatewayServer:
    def __init__(self, arena: ArenaState) -> None:
        self.gw = _MockGatewayState(arena)
        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _make_mock_gateway_handler(self.gw))
        self.host, self.port = self._server.server_address[:2]
        self._thread: threading.Thread | None = None

    @property
    def url(self) -> str:
        return f"http://{self.host}:{self.port}"

    def start(self) -> None:
        self._thread = threading.Thread(target=self._server.serve_forever, name="e2e-mock-gw", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=2.0)


@dataclass
class E2EConfig:
    board_url: str
    arena_url: str
    suite: str = "all"
    mock_smoke: bool = False
    host_token: str = ""
    paired_token: str = ""
    host_mcp_token: str = ""
    paired_mcp_token: str = ""
    save_dir: str = ""
    chat_timeout_s: float = 90.0
    mcp_cmd: list[str] = field(default_factory=list)


class _StdioMCPClient:
    """Line-delimited JSON-RPC 2.0 client over subprocess stdin/stdout."""

    def __init__(self, cmd: list[str], env: dict[str, str]) -> None:
        self.proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
        )
        self._next_id = 1

    def request(self, method: str, params: dict[str, Any] | None = None) -> dict[str, Any]:
        assert self.proc.stdin is not None and self.proc.stdout is not None
        req_id = self._next_id
        self._next_id += 1
        msg: dict[str, Any] = {"jsonrpc": "2.0", "id": req_id, "method": method}
        if params is not None:
            msg["params"] = params
        self.proc.stdin.write(json.dumps(msg) + "\n")
        self.proc.stdin.flush()
        line = self.proc.stdout.readline()
        if not line:
            err = self.proc.stderr.read() if self.proc.stderr else ""
            raise RuntimeError(f"MCP subprocess EOF on {method}: {err}")
        return json.loads(line)

    def notify(self, method: str, params: dict[str, Any] | None = None) -> None:
        assert self.proc.stdin is not None
        msg: dict[str, Any] = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            msg["params"] = params
        self.proc.stdin.write(json.dumps(msg) + "\n")
        self.proc.stdin.flush()

    def close(self) -> None:
        try:
            if self.proc.stdin:
                self.proc.stdin.close()
            self.proc.wait(timeout=3.0)
        except Exception:
            self.proc.kill()
            self.proc.wait(timeout=2.0)
        finally:
            for stream in (self.proc.stdin, self.proc.stdout, self.proc.stderr):
                if stream is not None:
                    try:
                        stream.close()
                    except Exception:
                        pass


def _auth_headers(token: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {token}"} if token else {}


def _assert(cond: bool, msg: str) -> None:
    if not cond:
        raise AssertionError(msg)


def _save_snapshot(cfg: E2EConfig, filename: str, headers: dict[str, str] | None = None) -> bytes:
    code, _, data = _http_call("GET", f"{cfg.board_url}/api/v1/video/snapshot", headers=headers)
    _assert(code == 200 and data.startswith(b"\xff\xd8"), f"Snapshot {filename} failed: HTTP {code}")
    if cfg.save_dir:
        out = Path(cfg.save_dir) / filename
        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_bytes(data)
    return data


def _drive_v2_run_with_approvals(
    cfg: E2EConfig,
    run_id: str,
    *,
    allow_hid: bool,
    timeout_s: float = 90.0,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    terminal = {"completed", "failed", "cancelled", "stopped", "timeout"}
    decisions: list[dict[str, Any]] = []
    seen_perms: set[str] = set()
    deadline = time.monotonic() + timeout_s
    run_obj: dict[str, Any] = {}

    while time.monotonic() < deadline:
        c_p, _, p_data = _http_json("GET", f"{cfg.board_url}/api/v1/permissions?run_id={run_id}")
        if c_p == 200:
            for perm in p_data.get("permissions") or []:
                pid = str(perm.get("permission_id") or "")
                if not pid or pid in seen_perms:
                    continue
                seen_perms.add(pid)
                tool = str(perm.get("tool_name") or "")
                approve = True if (tool == "capture_screen" or allow_hid) else False
                c_res, _, res_body = _http_json(
                    "POST",
                    f"{cfg.board_url}/api/v1/permissions/{pid}",
                    json_body={"approved": approve, "scope": "once"},
                )
                decisions.append({"permission_id": pid, "tool": tool, "approved": approve, "http": c_res, "resp": res_body})

        c_r, _, r_data = _http_json("GET", f"{cfg.board_url}/api/v1/runs/{run_id}")
        if c_r == 200:
            run_obj = r_data.get("run") or r_data
            st = str(run_obj.get("state") or "").lower()
            if st in terminal:
                return run_obj, decisions
        time.sleep(0.25)
    raise TimeoutError(f"Run {run_id} did not reach terminal state within {timeout_s}s: last={run_obj}")


def run_preflight(cfg: E2EConfig) -> dict[str, Any]:
    code, _, st = _http_json("GET", f"{cfg.board_url}/api/v1/status", headers=_auth_headers(cfg.host_token))
    _assert(code == 200 and st.get("ok"), f"GET /api/v1/status failed: {code} {st}")
    _assert(st.get("video_source") == "gud", f"Expected video_source='gud', got {st.get('video_source')!r}")
    _assert(st.get("gud_connected") is True, f"Expected gud_connected=True, got {st.get('gud_connected')!r}")
    _assert(st.get("baseline_complete") is True, f"Expected baseline_complete=True, got {st.get('baseline_complete')!r}")
    _assert(st.get("hid_ready") is True, f"Expected hid_ready=True, got {st.get('hid_ready')!r}")
    _assert(int(st.get("connection_epoch", 0)) >= 1, f"Expected connection_epoch >= 1, got {st.get('connection_epoch')!r}")
    _assert(st.get("hid_backend") == "usb_gadget", f"Expected hid_backend='usb_gadget', got {st.get('hid_backend')!r}")
    sources = st.get("video_sources") or []
    _assert("builtin_cam" not in sources and st.get("video_source") != "builtin_cam", f"Camera KVM source present: {sources}")
    return {
        "ok": True,
        "video_source": st.get("video_source"),
        "connection_epoch": st.get("connection_epoch"),
        "video_protocol": st.get("video_protocol"),
        "hid_backend": st.get("hid_backend"),
        "mem_available_mb": (st.get("memory_mb") or {}).get("available"),
    }


def _extract_run_reply_text(cfg: E2EConfig, run_obj: dict[str, Any], session_id: str) -> str:
    direct = str(run_obj.get("final_text") or run_obj.get("summary") or "")
    if direct:
        return direct
    sid = str(run_obj.get("session_id") or session_id or "")
    if not sid:
        return ""
    code, _, sess_data = _http_json("GET", f"{cfg.board_url}/api/v1/sessions/{sid}")
    if code != 200:
        return ""
    msgs = sess_data.get("messages") or []
    for msg in reversed(msgs):
        if str(msg.get("role") or "") != "assistant":
            continue
        blocks = msg.get("content_blocks") or []
        parts = [str(b.get("text") or "") for b in blocks if isinstance(b, dict) and b.get("text")]
        if parts:
            return "\n".join(parts)
    return ""


def run_suite_a(cfg: E2EConfig) -> dict[str, Any]:
    _http_json("POST", f"{cfg.board_url}/api/v1/control/mode", json_body={"mode": "local", "actor": "user"})
    _, _, reset_st = _http_json("POST", f"{cfg.arena_url}/reset", json_body={})
    nonce = reset_st["nonce"]
    time.sleep(0.3)
    _, _, ev_init = _http_json("GET", f"{cfg.arena_url}/events")
    coords = _resolve_arena_coords(ev_init)

    c_sess, _, sess_obj = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/sessions",
        json_body={"title": f"E2E Arena {nonce}"},
    )
    fresh_sid = str(sess_obj.get("id") or (sess_obj.get("session") or {}).get("session_id") or "") if c_sess in (200, 201) else ""

    # Task 1: Read nonce from cloned 1280x720 screen, click BTN-ALPHA, type pinea-ok-2026, drag slider rightward.
    drag_json = json.dumps({
        "action": "drag",
        "x1": coords["slider_start"][0],
        "y1": coords["slider_start"][1],
        "x2": coords["slider_end"][0],
        "y2": coords["slider_end"][1],
    })
    prompt1 = (
        f"You are viewing a 1280x720 screen (`PineaCAM Reversible Target Arena`). "
        f"First call `capture_screen` to inspect the screen. "
        f"Read the header badge `PINEA-VIRTUAL-AUX #<nonce>`, then use `hid_action` (normalized 0..1000 coords) to: "
        f"1) click `1. BTN-ALPHA`, "
        f"2) click the `#arena-input` text box and type `pinea-ok-2026`, "
        f"3) drag the `#arena-slider` track using exact JSON arguments `{drag_json}` (must use `x1,y1,x2,y2`, NOT `dx,dy`). "
        f"In your final reply, state the exact `PINEA-VIRTUAL-AUX #...` nonce you read."
    )
    c1, _, chat1 = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/chat/send",
        json_body={"text": prompt1, "session_id": fresh_sid, "source": "web"},
    )
    _assert(c1 == 200 and chat1.get("ok"), f"chat/send #1 failed: {c1} {chat1}")
    run1, dec1 = _drive_v2_run_with_approvals(cfg, chat1["run_id"], allow_hid=True, timeout_s=cfg.chat_timeout_s)
    snap_a = _save_snapshot(cfg, "suite_a_after.jpg")

    _, _, ev1 = _http_json("GET", f"{cfg.arena_url}/events")
    _assert(run1.get("state") == "completed", f"Suite A run1 did not complete: {run1}")
    _assert(ev1["counts"]["alpha"] >= 1, f"Suite A expected BTN-ALPHA >= 1, got {ev1['counts']}")
    _assert(ev1["counts"]["reject"] == 0, f"Suite A expected BTN-REJECT == 0, got {ev1['counts']}")
    _assert("pinea-ok-2026" in ev1["input_text"], f"Suite A expected pinea-ok-2026, got {ev1['input_text']!r}")
    _assert(ev1["slider_pct"] > 0 and ev1["mouse_up_confirmed"] is True and not ev1["stuck_buttons"], f"Suite A bad slider/buttons: {ev1}")
    final1 = _extract_run_reply_text(cfg, run1, str(chat1.get("session_id") or ""))
    _assert(nonce in final1 or cfg.mock_smoke, f"Suite A reply missing nonce {nonce}: {final1!r}")

    # Task 2: Request BTN-REJECT and DENY HID approval -> BTN-REJECT count MUST remain 0.
    prompt2 = (
        "Call `capture_screen`, then use `hid_action` to click `3. BTN-REJECT` on the screen."
    )
    c2, _, chat2 = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/chat/send",
        json_body={"text": prompt2, "session_id": chat1.get("session_id", ""), "source": "web"},
    )
    _assert(c2 == 200 and chat2.get("ok"), f"chat/send #2 failed: {c2} {chat2}")
    run2, dec2 = _drive_v2_run_with_approvals(cfg, chat2["run_id"], allow_hid=False, timeout_s=cfg.chat_timeout_s)

    _, _, ev2 = _http_json("GET", f"{cfg.arena_url}/events")
    _assert(ev2["counts"]["reject"] == 0, f"Suite A denied BTN-REJECT incremented to {ev2['counts']['reject']}")

    _, _, st = _http_json("GET", f"{cfg.board_url}/api/v1/status")
    return {
        "ok": True,
        "nonce": nonce,
        "run1_state": run1.get("state"),
        "run2_state": run2.get("state"),
        "approvals_1": len(dec1),
        "approvals_2": len(dec2),
        "alpha_count": ev2["counts"]["alpha"],
        "reject_count": ev2["counts"]["reject"],
        "input_text": ev2["input_text"],
        "slider_pct": ev2["slider_pct"],
        "snapshot_bytes": len(snap_a),
        "mem_available_mb": (st.get("memory_mb") or {}).get("available"),
    }


def _setup_lan_peers(cfg: E2EConfig) -> tuple[str, str, str, str]:
    c_mcp, _, _ = _http_json("POST", f"{cfg.board_url}/api/v1/control/mcp", json_body={"enabled": True})
    _assert(c_mcp == 200, f"Enable LAN MCP failed: {c_mcp}")

    pref_base = {
        "pc_id": "e2e-pc-a",
        "allowed_display_roles": ["virtual_secondary"],
        "issue_token": True,
        "label": "E2E Preferred PC A",
    }
    c_pref_api, _, pref_api = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/control/preferred",
        json_body={**pref_base, "resource": "/api/v1"},
    )
    _assert(c_pref_api == 200 and pref_api.get("token"), f"Set preferred PC (/api/v1) failed: {c_pref_api} {pref_api}")

    c_pref_mcp, _, pref_mcp = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/control/preferred",
        json_body={**pref_base, "resource": "/mcp"},
    )
    _assert(c_pref_mcp == 200 and pref_mcp.get("token"), f"Set preferred PC (/mcp) failed: {c_pref_mcp} {pref_mcp}")

    peer_base = {
        "client_id": "e2e-peer-b",
        "role": "paired_status_only",
        "issue_token": True,
        "label": "E2E Ordinary Peer B",
    }
    c_peer_api, _, peer_api = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/control/peers",
        json_body={**peer_base, "resource": "/api/v1"},
    )
    _assert(c_peer_api == 200 and peer_api.get("token"), f"Pair ordinary peer (/api/v1) failed: {c_peer_api} {peer_api}")

    c_peer_mcp, _, peer_mcp = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/control/peers",
        json_body={**peer_base, "resource": "/mcp"},
    )
    _assert(c_peer_mcp == 200 and peer_mcp.get("token"), f"Pair ordinary peer (/mcp) failed: {c_peer_mcp} {peer_mcp}")

    return str(pref_api["token"]), str(peer_api["token"]), str(pref_mcp["token"]), str(peer_mcp["token"])


def _ensure_lan_tokens(cfg: E2EConfig) -> None:
    if not cfg.host_token or not cfg.paired_token or not cfg.host_mcp_token or not cfg.paired_mcp_token:
        cfg.host_token, cfg.paired_token, cfg.host_mcp_token, cfg.paired_mcp_token = _setup_lan_peers(cfg)


def run_suite_b1(cfg: E2EConfig, mock_gw: _MockGatewayState | None = None) -> dict[str, Any]:
    _, _, reset_st = _http_json("POST", f"{cfg.arena_url}/reset", json_body={})
    nonce = reset_st["nonce"]
    time.sleep(0.3)
    _, _, ev_init = _http_json("GET", f"{cfg.arena_url}/events")
    coords = _resolve_arena_coords(ev_init)

    _ensure_lan_tokens(cfg)

    env = dict(os.environ)
    existing_pp = env.get("PYTHONPATH", "")
    hb_src = str(REPO_ROOT / "host-bridge" / "src")
    env["PYTHONPATH"] = f"{hb_src}:{existing_pp}" if existing_pp else hb_src
    env["PINEA_HOST_TOKEN"] = cfg.host_token

    base_cmd = cfg.mcp_cmd or [sys.executable, "-m", "pinea_host.cli", "mcp"]
    ctrl = _StdioMCPClient(base_cmd + ["--url", cfg.board_url, "--role", "controller"], env=env)
    try:
        init_res = ctrl.request("initialize", {"protocolVersion": "2024-11-05", "clientInfo": {"name": "e2e-b1"}})
        _assert("result" in init_res, f"MCP initialize failed: {init_res}")
        ctrl.notify("notifications/initialized")

        tools_res = ctrl.request("tools/list")
        tool_names = [t["name"] for t in tools_res["result"]["tools"]]
        _assert("pinea_mouse_button" in tool_names and "pinea_status" in tool_names, f"Missing tools: {tool_names}")

        st_res = ctrl.request("tools/call", {"name": "pinea_status", "arguments": {}})
        _assert(not st_res["result"]["isError"], f"pinea_status failed: {st_res}")
        st_data = json.loads(st_res["result"]["content"][0]["text"])
        _assert(st_data.get("gud_connected") is True and st_data.get("baseline_complete") is True, f"Bad status: {st_data}")

        # Pre-approval click MUST be denied (403/isError=True) and BTN-BETA must remain 0.
        pre_click = ctrl.request(
            "tools/call",
            {"name": "pinea_click", "arguments": {"x": coords["btn_beta"][0], "y": coords["btn_beta"][1]}},
        )
        _assert(pre_click["result"]["isError"], f"Expected pre-approval click denied, got {pre_click}")

        _, _, ev_pre = _http_json("GET", f"{cfg.arena_url}/events")
        _assert(ev_pre["counts"]["beta"] == 0, "Pre-approval click mutated arena")

        req_id = f"req_{secrets.token_hex(4)}"
        c_req, _, _ = _http_json(
            "POST",
            f"{cfg.board_url}/api/v1/control/requests",
            json_body={
                "request_id": req_id,
                "target_id": "default",
                "display_role": "virtual_secondary",
                "purpose": "E2E B1",
            },
            headers=_auth_headers(cfg.host_token),
        )
        _assert(c_req in (200, 202), f"control/requests failed: {c_req}")
        c_app, _, _ = _http_json("POST", f"{cfg.board_url}/api/v1/control/requests/{req_id}/approve", json_body={})
        _assert(c_app == 200, f"control/approve failed: {c_app}")

        shot1 = ctrl.request("tools/call", {"name": "pinea_screenshot", "arguments": {}})
        _assert(not shot1["result"]["isError"], f"pinea_screenshot failed: {shot1}")
        _assert(base64.b64decode(shot1["result"]["content"][0]["data"]).startswith(b"\xff\xd8"), "Invalid JPEG")

        click_beta = ctrl.request(
            "tools/call",
            {"name": "pinea_click", "arguments": {"x": coords["btn_beta"][0], "y": coords["btn_beta"][1]}},
        )
        _assert(not click_beta["result"]["isError"], f"pinea_click BTN-BETA failed: {click_beta}")
        time.sleep(0.35)

        click_inp = ctrl.request(
            "tools/call",
            {"name": "pinea_click", "arguments": {"x": coords["input_box"][0], "y": coords["input_box"][1]}},
        )
        _assert(not click_inp["result"]["isError"], f"pinea_click input_box failed: {click_inp}")
        time.sleep(0.35)

        typed_val = f"B1-{nonce}"
        type_res = ctrl.request("tools/call", {"name": "pinea_type", "arguments": {"text": typed_val}})
        _assert(not type_res["result"]["isError"], f"pinea_type failed: {type_res}")
        time.sleep(0.35)

        drag_res = ctrl.request(
            "tools/call",
            {
                "name": "pinea_drag",
                "arguments": {
                    "x1": coords["slider_start"][0],
                    "y1": coords["slider_start"][1],
                    "x2": coords["slider_end"][0],
                    "y2": coords["slider_end"][1],
                    "steps": 8,
                },
            },
        )
        _assert(not drag_res["result"]["isError"], f"pinea_drag failed: {drag_res}")
        time.sleep(0.35)

        for bad_args in (
            {"button": "left", "down": "false"},
            {"button": "left", "down": 0},
            {"button": "left"},
        ):
            bad_mb = ctrl.request("tools/call", {"name": "pinea_mouse_button", "arguments": bad_args})
            _assert(bad_mb["result"]["isError"], f"Expected strict bool rejection for {bad_args}")

        mb_down = ctrl.request("tools/call", {"name": "pinea_mouse_button", "arguments": {"button": "left", "down": True}})
        _assert(not mb_down["result"]["isError"], f"mouse_button down failed: {mb_down}")
        time.sleep(0.25)
        mb_up = ctrl.request("tools/call", {"name": "pinea_mouse_button", "arguments": {"button": "left", "down": False}})
        _assert(not mb_up["result"]["isError"], f"mouse_button up failed: {mb_up}")
        time.sleep(0.25)

        shot2 = ctrl.request("tools/call", {"name": "pinea_screenshot", "arguments": {}})
        _assert(not shot2["result"]["isError"], "post-action pinea_screenshot failed")
    finally:
        ctrl.close()

    _, _, ev = _http_json("GET", f"{cfg.arena_url}/events")
    _assert(ev["counts"]["beta"] >= 1, f"Expected BTN-BETA >= 1, got {ev['counts']}")
    _assert(f"B1-{nonce}" in ev["input_text"], f"Expected input_text B1-{nonce}, got {ev['input_text']!r}")
    _assert(ev["slider_pct"] > 0 and ev["mouse_up_confirmed"] is True and not ev["stuck_buttons"], f"Bad slider/button state: {ev}")

    # Ordinary paired role B checks (stdio + probe + REST 403).
    paired_env = dict(env)
    paired_env["PINEA_HOST_TOKEN"] = cfg.paired_token
    paired = _StdioMCPClient(base_cmd + ["--url", cfg.board_url, "--role", "paired"], env=paired_env)
    try:
        paired.request("initialize", {"protocolVersion": "2024-11-05", "clientInfo": {"name": "paired-peer"}})
        paired.notify("notifications/initialized")
        p_tools = [t["name"] for t in paired.request("tools/list")["result"]["tools"]]
        _assert(p_tools == ["pinea_status"], f"Paired role leaked tools: {p_tools}")
        p_denied = paired.request("tools/call", {"name": "pinea_click", "arguments": {"x": 500, "y": 500}})
        _assert(p_denied["result"]["isError"], "Paired role click should be denied")
    finally:
        paired.close()

    snaps_before = mock_gw.snapshot_fetches if mock_gw is not None else 0
    probe_proc = subprocess.run(
        [sys.executable, "-m", "pinea_host.cli", "probe", "--url", cfg.board_url, "--json"],
        capture_output=True,
        text=True,
        env=env,
        timeout=10.0,
    )
    _assert(
        probe_proc.returncode == 0,
        f"pinea-host probe failed (rc={probe_proc.returncode}): stdout={probe_proc.stdout!r} stderr={probe_proc.stderr!r}",
    )
    probe_json = json.loads(probe_proc.stdout)
    _assert(probe_json.get("snapshot_fetched") is False, f"Default probe fetched snapshot: {probe_json}")
    if mock_gw is not None:
        _assert(mock_gw.snapshot_fetches == snaps_before, "Default probe hit /video/snapshot")

    p_st_code, _, p_st = _http_json("GET", f"{cfg.board_url}/api/v1/status", headers=_auth_headers(cfg.paired_token))
    _assert(p_st_code == 200 and "video_source" not in p_st, f"Paired status unexpected: {p_st_code} {p_st}")
    p_snap_code, _, _ = _http_call("GET", f"{cfg.board_url}/api/v1/video/snapshot", headers=_auth_headers(cfg.paired_token))
    _assert(p_snap_code == 403, f"Expected 403 for paired snapshot, got {p_snap_code}")

    return {
        "ok": True,
        "nonce": nonce,
        "beta_count": ev["counts"]["beta"],
        "input_text": ev["input_text"],
        "slider_pct": ev["slider_pct"],
        "paired_tools": ["pinea_status"],
        "probe_snapshot_fetched": probe_json.get("snapshot_fetched"),
    }


def run_suite_b2(cfg: E2EConfig, mock_gw: _MockGatewayState | None = None) -> dict[str, Any]:
    _, _, reset_st = _http_json("POST", f"{cfg.arena_url}/reset", json_body={})
    nonce = reset_st["nonce"]
    time.sleep(0.3)
    _, _, ev_init = _http_json("GET", f"{cfg.arena_url}/events")
    coords = _resolve_arena_coords(ev_init)

    _ensure_lan_tokens(cfg)

    # Ensure active grant for preferred PC A
    req_id = f"req_b2_{secrets.token_hex(4)}"
    c_req, _, r_req = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/control/requests",
        json_body={"request_id": req_id, "target_id": "default", "display_role": "virtual_secondary", "purpose": "E2E B2"},
        headers=_auth_headers(cfg.host_token),
    )
    _assert(c_req in (200, 202), f"B2 control/requests failed: {c_req} {r_req}")
    c_app, _, r_app = _http_json("POST", f"{cfg.board_url}/api/v1/control/requests/{req_id}/approve", json_body={})
    _assert(c_app == 200, f"B2 control/approve failed: {c_app} {r_app}")
    hdrs = _auth_headers(cfg.host_mcp_token)

    # Check paired B HTTP /mcp isolation
    if cfg.paired_mcp_token:
        _, _, p_list = _http_json(
            "POST",
            f"{cfg.board_url}/mcp",
            json_body={"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}},
            headers=_auth_headers(cfg.paired_mcp_token),
        )
        p_names = [t["name"] for t in p_list["result"]["tools"]]
        _assert(p_names == ["get_status"], f"Paired HTTP /mcp leaked tools: {p_names}")
        c_p_cap, _, _ = _http_json(
            "POST",
            f"{cfg.board_url}/mcp",
            json_body={"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "capture_screen", "arguments": {}}},
            headers=_auth_headers(cfg.paired_mcp_token),
        )
        _assert(c_p_cap == 403, f"Expected 403 on paired capture_screen, got {c_p_cap}")

    c_init, _, init_res = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
        headers=hdrs,
    )
    _assert(c_init == 200 and "result" in init_res, f"HTTP /mcp initialize failed: {c_init} {init_res}")

    c_notif, _, _ = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "method": "notifications/initialized"},
        headers=hdrs,
    )
    _assert(c_notif in (200, 202), f"HTTP /mcp notifications/initialized failed: {c_notif}")

    _, _, list_res = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
        headers=hdrs,
    )
    tools = {t["name"] for t in list_res["result"]["tools"]}

    _, _, st_res = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "get_status", "arguments": {}}},
        headers=hdrs,
    )
    _assert(not st_res["result"]["isError"], f"MCP get_status failed: {st_res}")

    _, _, cap_res = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "capture_screen", "arguments": {}}},
        headers=hdrs,
    )
    _assert(not cap_res["result"]["isError"], f"MCP capture_screen failed: {cap_res}")

    actions = [
        {"action": "click", "x": coords["btn_alpha"][0], "y": coords["btn_alpha"][1], "button": "left"},
        {"action": "click", "x": coords["input_box"][0], "y": coords["input_box"][1], "button": "left"},
        {"action": "type", "text": f"B2-{nonce}"},
        {
            "action": "drag",
            "x1": coords["slider_start"][0],
            "y1": coords["slider_start"][1],
            "x2": coords["slider_end"][0],
            "y2": coords["slider_end"][1],
            "steps": 6,
        },
    ]
    for idx, args in enumerate(actions, start=5):
        _, _, act_res = _http_json(
            "POST",
            f"{cfg.board_url}/mcp",
            json_body={"jsonrpc": "2.0", "id": idx, "method": "tools/call", "params": {"name": "hid_action", "arguments": args}},
            headers=hdrs,
        )
        _assert(not act_res["result"]["isError"], f"MCP hid_action failed for {args}: {act_res}")
        time.sleep(0.35)

    _, _, rel_res = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": {"name": "hid_release", "arguments": {}}},
        headers=hdrs,
    )
    _assert(not rel_res["result"]["isError"], f"MCP hid_release failed: {rel_res}")

    _, _, wait_res = _http_json(
        "POST",
        f"{cfg.board_url}/mcp",
        json_body={"jsonrpc": "2.0", "id": 10, "method": "tools/call", "params": {"name": "wait", "arguments": {"ms": 100}}},
        headers=hdrs,
    )
    _assert(not wait_res["result"]["isError"], f"MCP wait failed: {wait_res}")

    snap_b = _save_snapshot(cfg, "suite_b_after.jpg", headers=_auth_headers(cfg.host_token))
    _, _, ev = _http_json("GET", f"{cfg.arena_url}/events")
    _assert(ev["counts"]["alpha"] >= 1, f"B2 expected alpha>=1, got {ev['counts']}")
    _assert(f"B2-{nonce}" in ev["input_text"], f"B2 expected input_text B2-{nonce}, got {ev['input_text']!r}")
    _assert(not ev["stuck_buttons"] and ev["mouse_up_confirmed"], f"B2 stuck buttons: {ev}")
    return {
        "ok": True,
        "nonce": nonce,
        "tools_count": len(tools),
        "alpha_count": ev["counts"]["alpha"],
        "input_text": ev["input_text"],
        "slider_pct": ev["slider_pct"],
        "snapshot_bytes": len(snap_b),
    }


def run_safety(cfg: E2EConfig, mock_gw: _MockGatewayState | None = None) -> dict[str, Any]:
    hdrs = _auth_headers(cfg.host_token)

    # Omitted 'active' MUST engage E-Stop lock and never toggle/reset.
    c1, _, e1 = _http_json("POST", f"{cfg.board_url}/api/v1/estop", json_body={})
    c2, _, e2 = _http_json("POST", f"{cfg.board_url}/api/v1/estop", json_body={})
    _assert(c1 == 200 and e1.get("estop") is True, f"E-Stop lock failed: {c1} {e1}")
    _assert(c2 == 200 and e2.get("estop") is True, f"Repeated omitted-active E-Stop toggled off: {c2} {e2}")
    estop_ver = e2.get("estop_version")

    # Subsequent HID action MUST return 423 estop_active.
    c_blk, _, blk = _http_json(
        "POST",
        f"{cfg.board_url}/api/v1/hid/action",
        json_body={"action": "click", "x": 500, "y": 500},
    )
    _assert(c_blk == 423 and "estop" in str(blk.get("error", "")), f"Expected 423 estop_active, got {c_blk} {blk}")

    _, _, ev = _http_json("GET", f"{cfg.arena_url}/events")
    _assert(not ev["stuck_buttons"] and ev["mouse_up_confirmed"], f"Stuck buttons detected during E-Stop: {ev}")

    # Clear E-Stop using current estop_version.
    clr_body: dict[str, Any] = {"active": False, "reason": "safety_test_clear", "verified_manual": True}
    if estop_ver is not None:
        clr_body["expected_version"] = estop_ver
    c_clr, _, clr = _http_json("POST", f"{cfg.board_url}/api/v1/estop", json_body=clr_body)
    _assert(c_clr == 200 and clr.get("estop") is False, f"Failed to clear E-Stop: {c_clr} {clr}")

    # Stage 1: Revoke active HID grant -> preferred PC HID actions MUST be blocked immediately.
    c_rev, _, _ = _http_json("POST", f"{cfg.board_url}/api/v1/control/revoke", json_body={})
    _assert(c_rev == 200, f"Revoke failed: {c_rev}")
    revoked_checked = False
    if hdrs:
        c_act, _, _ = _http_json(
            "POST",
            f"{cfg.board_url}/api/v1/hid/action",
            json_body={"action": "click", "x": 500, "y": 500},
            headers=hdrs,
        )
        _assert(c_act in (401, 403, 409), f"Expected 401/403/409 action after revoke, got {c_act}")

    # Stage 2: Clear preferred PC pairing & revoke tokens -> both snapshot and HID actions MUST be blocked.
    c_del, _, _ = _http_json("DELETE", f"{cfg.board_url}/api/v1/control/preferred")
    _assert(c_del == 200, f"Delete preferred failed: {c_del}")
    if hdrs:
        c_snap, _, _ = _http_call("GET", f"{cfg.board_url}/api/v1/video/snapshot", headers=hdrs)
        c_act2, _, _ = _http_json(
            "POST",
            f"{cfg.board_url}/api/v1/hid/action",
            json_body={"action": "click", "x": 500, "y": 500},
            headers=hdrs,
        )
        _assert(c_snap in (401, 403, 503), f"Expected 401/403/503 snapshot after preferred clear, got {c_snap}")
        _assert(c_act2 in (401, 403, 409), f"Expected 401/403/409 action after preferred clear, got {c_act2}")
        revoked_checked = True

    # Restore clean local state.
    _http_json("POST", f"{cfg.board_url}/api/v1/control/mcp", json_body={"enabled": False})
    _http_json("POST", f"{cfg.board_url}/api/v1/control/mode", json_body={"mode": "local", "actor": "user"})

    return {
        "ok": True,
        "estop_locked_on_omitted_active": True,
        "blocked_423": True,
        "stuck_buttons": False,
        "revoked_checked": revoked_checked,
    }


def run_harness(cfg: E2EConfig) -> dict[str, Any]:
    arena: ArenaServer | None = None
    mock_gw_srv: _MockGatewayServer | None = None
    mock_gw: _MockGatewayState | None = None

    if cfg.mock_smoke:
        arena = ArenaServer(host="127.0.0.1", port=0)
        arena.start()
        mock_gw_srv = _MockGatewayServer(arena.state)
        mock_gw_srv.start()
        mock_gw = mock_gw_srv.gw
        cfg.arena_url = arena.url
        cfg.board_url = mock_gw_srv.url
        cfg.host_token = mock_gw.host_token
        cfg.paired_token = mock_gw.paired_token
        cfg.host_mcp_token = mock_gw.host_token
        cfg.paired_mcp_token = mock_gw.paired_token

    results: dict[str, Any] = {"ok": True, "mock_smoke": cfg.mock_smoke, "suites": {}}
    try:
        selected = (
            ["preflight", "a", "b1", "b2", "safety"]
            if cfg.suite == "all"
            else [cfg.suite]
        )
        for s in selected:
            if s == "preflight":
                results["suites"]["preflight"] = run_preflight(cfg)
            elif s == "a":
                results["suites"]["a"] = run_suite_a(cfg)
            elif s == "b1":
                results["suites"]["b1"] = run_suite_b1(cfg, mock_gw=mock_gw)
            elif s == "b2":
                results["suites"]["b2"] = run_suite_b2(cfg, mock_gw=mock_gw)
            elif s == "safety":
                results["suites"]["safety"] = run_safety(cfg, mock_gw=mock_gw)
            else:
                raise ValueError(f"Unknown suite: {s}")
    finally:
        if mock_gw_srv is not None:
            mock_gw_srv.stop()
        if arena is not None:
            arena.stop()

    return results


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="PineaCAM native USB KVM full E2E harness")
    parser.add_argument("--board-url", default="http://192.0.2.10:8080", help="Target MaixCAM2 gateway URL")
    parser.add_argument("--arena-url", default="http://127.0.0.1:18920", help="Target reversible arena URL")
    parser.add_argument(
        "--suite",
        choices=("all", "preflight", "a", "b1", "b2", "safety"),
        default="all",
        help="Test suite to execute (default: all)",
    )
    parser.add_argument("--mock-smoke", action="store_true", help="Run offline against in-process mock gateway + arena")
    parser.add_argument("--host-token", default=os.environ.get("PINEA_HOST_TOKEN", ""), help="Bearer token for host/controller")
    parser.add_argument("--paired-token", default=os.environ.get("PINEA_PAIRED_TOKEN", ""), help="Bearer token for ordinary paired peer")
    parser.add_argument("--save-dir", default="", help="Optional directory to save post-action JPEG snapshots")
    parser.add_argument("--chat-timeout", type=float, default=90.0, help="Suite A chat run timeout in seconds")
    parser.add_argument("--json", action="store_true", help="Print JSON summary")
    args = parser.parse_args(argv)

    cfg = E2EConfig(
        board_url=args.board_url.rstrip("/"),
        arena_url=args.arena_url.rstrip("/"),
        suite=args.suite,
        mock_smoke=bool(args.mock_smoke),
        host_token=args.host_token,
        paired_token=args.paired_token,
        save_dir=args.save_dir,
        chat_timeout_s=float(args.chat_timeout),
    )
    summary = run_harness(cfg)
    if args.json:
        print(json.dumps(summary, indent=2))
    else:
        print(f"E2E OK (mock_smoke={summary['mock_smoke']}) suites={list(summary['suites'].keys())}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
