"""Sync and async HTTP client for the PineaCAM FastAPI gateway."""

from __future__ import annotations

import asyncio
import base64
import json
import math
import os
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from typing import Any


DEFAULT_GATEWAY_URL = "http://127.0.0.1:8080"
VALID_BUTTONS = frozenset({"left", "right", "middle"})


class PineaError(Exception):
    """Base exception for PineaCAM host-bridge client errors."""


class PineaHTTPError(PineaError):
    """Raised when the PineaCAM gateway returns an HTTP error or unreachable failure."""

    def __init__(
        self,
        message: str,
        status_code: int = 0,
        error: str = "",
        body: dict[str, Any] | None = None,
    ) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.error = error
        self.body = body or {}


class PineaEStopError(PineaHTTPError):
    """Raised when an operation is blocked because E-Stop is active (HTTP 423)."""


def clamp_coord(value: int | float) -> int:
    """Clamp a normalized coordinate into the [0, 1000] integer range."""
    return max(0, min(1000, int(round(value))))


@dataclass
class Snapshot:
    """Captured frame from PineaCAM video source."""

    image_bytes: bytes
    image_b64: str
    width: int
    height: int
    timestamp: float
    source: str
    connection_epoch: int = 0
    baseline_complete: bool = True
    display_role: str = ""

    @classmethod
    def from_raw(cls, body: bytes, headers: dict[str, str]) -> Snapshot:
        """Construct a Snapshot from raw JPEG bytes and response headers."""
        lowered = {k.lower(): v for k, v in headers.items()}
        width = int(lowered.get("x-frame-width", "0") or 0)
        height = int(lowered.get("x-frame-height", "0") or 0)
        ts_raw = lowered.get("x-frame-timestamp", "")
        timestamp = float(ts_raw) if ts_raw else time.time()
        source = lowered.get("x-video-source", "unknown")
        epoch = int(lowered.get("x-connection-epoch", "0") or 0)
        baseline_raw = lowered.get("x-baseline-complete", "").strip().lower()
        baseline_complete = baseline_raw not in ("0", "false", "no") if baseline_raw else True
        display_role = lowered.get("x-display-role", "")
        image_b64 = base64.b64encode(body).decode("ascii")
        return cls(
            image_bytes=body,
            image_b64=image_b64,
            width=width,
            height=height,
            timestamp=timestamp,
            source=source,
            connection_epoch=epoch,
            baseline_complete=baseline_complete,
            display_role=display_role,
        )

    @classmethod
    def from_json(cls, payload: dict[str, Any]) -> Snapshot:
        """Construct a Snapshot from the ?format=json response payload."""
        image_b64 = str(payload.get("image_b64", ""))
        image_bytes = base64.b64decode(image_b64) if image_b64 else b""
        return cls(
            image_bytes=image_bytes,
            image_b64=image_b64,
            width=int(payload.get("width", 0) or 0),
            height=int(payload.get("height", 0) or 0),
            timestamp=float(payload.get("timestamp", 0.0) or 0.0),
            source=str(payload.get("source", "unknown")),
            connection_epoch=int(payload.get("connection_epoch", 0) or 0),
            baseline_complete=bool(payload.get("baseline_complete", True)),
            display_role=str(payload.get("display_role", "") or ""),
        )


@dataclass
class DeviceStatus:
    """Status snapshot returned by GET /api/v1/status."""

    ok: bool
    mode: str
    estop: bool
    video_source: str
    video_sources: list[str]
    hid_backend: str
    hid_backends: list[str]
    core_online: bool
    memory_mb: dict[str, float]
    width: int
    height: int
    gud_connected: bool = False
    usb_display_connected: bool = False
    connection_epoch: int = 0
    baseline_complete: bool = False
    display_role: str = ""
    video_protocol: str = ""
    hid_viewport: dict[str, Any] = field(default_factory=dict)
    bt_hid_paired: bool = False
    raw: dict[str, Any] = field(default_factory=dict)

    @classmethod
    def from_dict(cls, payload: dict[str, Any]) -> DeviceStatus:
        """Parse status JSON dictionary into a DeviceStatus instance."""
        mem_raw = payload.get("memory_mb") or {}
        memory_mb = {str(k): float(v) for k, v in mem_raw.items()}
        vp_raw = payload.get("hid_viewport")
        hid_viewport = dict(vp_raw) if isinstance(vp_raw, dict) else {}
        return cls(
            ok=bool(payload.get("ok", False)),
            mode=str(payload.get("mode", "unknown")),
            estop=bool(payload.get("estop", False)),
            video_source=str(payload.get("video_source", "")),
            video_sources=[str(s) for s in (payload.get("video_sources") or [])],
            hid_backend=str(payload.get("hid_backend", "")),
            hid_backends=[str(s) for s in (payload.get("hid_backends") or [])],
            core_online=bool(payload.get("core_online", False)),
            memory_mb=memory_mb,
            width=int(payload.get("width", 0) or 0),
            height=int(payload.get("height", 0) or 0),
            gud_connected=bool(payload.get("gud_connected", False)),
            usb_display_connected=bool(payload.get("usb_display_connected", False)),
            connection_epoch=int(payload.get("connection_epoch", 0) or 0),
            baseline_complete=bool(payload.get("baseline_complete", False)),
            display_role=str(payload.get("display_role", "") or ""),
            video_protocol=str(payload.get("video_protocol") or payload.get("protocol") or ""),
            hid_viewport=hid_viewport,
            bt_hid_paired=bool(payload.get("bt_hid_paired", False)),
            raw=dict(payload),
        )


@dataclass
class HIDResult:
    """Response from POST /api/v1/hid/action."""

    ok: bool
    backend: str
    raw: dict[str, Any] = field(default_factory=dict)

    @classmethod
    def from_dict(cls, payload: dict[str, Any]) -> HIDResult:
        """Parse HID action response JSON into an HIDResult."""
        return cls(
            ok=bool(payload.get("ok", False)),
            backend=str(payload.get("backend", "")),
            raw=dict(payload),
        )


class PineaClient:
    """Synchronous pure-stdlib HTTP client for PineaCAM gateway (:8080)."""

    def __init__(
        self,
        base_url: str | None = None,
        timeout: float = 10.0,
        token: str | None = None,
    ) -> None:
        raw_url = base_url or os.environ.get("PINEA_GATEWAY_URL") or DEFAULT_GATEWAY_URL
        self.base_url = raw_url.rstrip("/")
        self.timeout = timeout
        self.token = token if token is not None else os.environ.get("PINEA_HOST_TOKEN")

    def __enter__(self) -> PineaClient:
        return self

    def __exit__(self, exc_type: Any, exc_val: Any, exc_tb: Any) -> None:
        self.close()

    def close(self) -> None:
        """Close any held client resources."""
        return None

    def _headers(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        headers: dict[str, str] = {"Accept": "application/json"}
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        if extra:
            headers.update(extra)
        return headers

    def _request_raw(
        self,
        method: str,
        path: str,
        json_body: dict[str, Any] | None = None,
        accept: str = "application/json",
    ) -> tuple[int, dict[str, str], bytes]:
        url = f"{self.base_url}{path}"
        data: bytes | None = None
        extra_headers = {"Accept": accept}
        if json_body is not None:
            data = json.dumps(json_body).encode("utf-8")
            extra_headers["Content-Type"] = "application/json"

        req = urllib.request.Request(
            url,
            data=data,
            headers=self._headers(extra_headers),
            method=method,
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                resp_headers = {k: v for k, v in resp.headers.items()}
                return resp.status, resp_headers, resp.read()
        except urllib.error.HTTPError as exc:
            raw_err = exc.read()
            parsed: dict[str, Any] = {}
            err_code = ""
            if raw_err:
                try:
                    parsed = json.loads(raw_err.decode("utf-8"))
                    err_code = str(parsed.get("error", ""))
                except (UnicodeDecodeError, json.JSONDecodeError):
                    parsed = {"raw": raw_err.decode("utf-8", errors="replace")}
            msg = f"HTTP {exc.code} for {method} {path}"
            if err_code:
                msg = f"{msg}: {err_code}"
            if exc.code == 423 or err_code == "estop_active":
                raise PineaEStopError(
                    msg, status_code=exc.code, error=err_code or "estop_active", body=parsed
                ) from exc
            raise PineaHTTPError(
                msg, status_code=exc.code, error=err_code, body=parsed
            ) from exc
        except urllib.error.URLError as exc:
            raise PineaHTTPError(
                f"Connection error for {method} {path}: {exc.reason}",
                status_code=0,
                error="connection_error",
            ) from exc

    def _request_json(
        self,
        method: str,
        path: str,
        json_body: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        _, _, body = self._request_raw(method, path, json_body=json_body)
        if not body:
            return {}
        try:
            data = json.loads(body.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise PineaError(f"Invalid JSON response from {method} {path}: {exc}") from exc
        if not isinstance(data, dict):
            raise PineaError(f"Expected JSON object from {method} {path}")
        return data

    def status(self) -> DeviceStatus:
        """Query GET /api/v1/status."""
        payload = self._request_json("GET", "/api/v1/status")
        return DeviceStatus.from_dict(payload)

    def snapshot(self, format: str = "raw") -> Snapshot:
        """Capture a screenshot via GET /api/v1/video/snapshot."""
        if format == "json":
            payload = self._request_json("GET", "/api/v1/video/snapshot?format=json")
            return Snapshot.from_json(payload)
        if format != "raw":
            raise ValueError(f"Unsupported snapshot format: {format}")
        _, headers, body = self._request_raw(
            "GET", "/api/v1/video/snapshot", accept="image/jpeg"
        )
        return Snapshot.from_raw(body, headers)

    def hid_action(self, payload: dict[str, Any]) -> HIDResult:
        """Send a raw HID action dictionary to POST /api/v1/hid/action."""
        resp = self._request_json("POST", "/api/v1/hid/action", json_body=payload)
        return HIDResult.from_dict(resp)

    def _validate_button(self, button: str) -> str:
        btn = button.lower()
        if btn not in VALID_BUTTONS:
            raise ValueError(f"Invalid mouse button '{button}'; expected left, right, or middle")
        return btn

    def _validate_wait_ms(self, wait_ms: int | None) -> int | None:
        if wait_ms is None:
            return None
        if isinstance(wait_ms, bool) or not isinstance(wait_ms, int):
            raise ValueError("wait_ms must be an integer in [0, 3000]")
        if wait_ms < 0 or wait_ms > 3000:
            raise ValueError(f"wait_ms out of range [0, 3000]: {wait_ms}")
        return wait_ms

    def _with_wait_ms(self, payload: dict[str, Any], wait_ms: int | None) -> dict[str, Any]:
        validated = self._validate_wait_ms(wait_ms)
        if validated is not None:
            payload["wait_ms"] = validated
        return payload

    def move_abs(
        self, x: int | float, y: int | float, wait_ms: int | None = None
    ) -> HIDResult:
        """Move pointer to normalized [0, 1000] coordinates."""
        return self.hid_action(
            self._with_wait_ms(
                {"action": "move_abs", "x": clamp_coord(x), "y": clamp_coord(y)},
                wait_ms,
            )
        )

    def move_rel(
        self, dx: int, dy: int, wait_ms: int | None = None
    ) -> HIDResult:
        """Move pointer by relative delta."""
        return self.hid_action(
            self._with_wait_ms(
                {"action": "move_rel", "dx": int(dx), "dy": int(dy)},
                wait_ms,
            )
        )

    def click(
        self,
        x: int | float,
        y: int | float,
        button: str = "left",
        wait_ms: int | None = None,
    ) -> HIDResult:
        """Click at normalized [0, 1000] coordinates."""
        btn = self._validate_button(button)
        return self.hid_action(
            self._with_wait_ms(
                {
                    "action": "click",
                    "x": clamp_coord(x),
                    "y": clamp_coord(y),
                    "button": btn,
                },
                wait_ms,
            )
        )

    def double_click(
        self,
        x: int | float,
        y: int | float,
        button: str = "left",
        wait_ms: int | None = None,
    ) -> HIDResult:
        """Double-click at normalized [0, 1000] coordinates."""
        btn = self._validate_button(button)
        return self.hid_action(
            self._with_wait_ms(
                {
                    "action": "double_click",
                    "x": clamp_coord(x),
                    "y": clamp_coord(y),
                    "button": btn,
                },
                wait_ms,
            )
        )

    def drag(
        self,
        x1: int | float,
        y1: int | float,
        x2: int | float,
        y2: int | float,
        button: str = "left",
        steps: int = 12,
        wait_ms: int | None = None,
    ) -> HIDResult:
        """Drag pointer from (x1, y1) to (x2, y2) in normalized [0, 1000] coordinates."""
        btn = self._validate_button(button)
        return self.hid_action(
            self._with_wait_ms(
                {
                    "action": "drag",
                    "x1": clamp_coord(x1),
                    "y1": clamp_coord(y1),
                    "x2": clamp_coord(x2),
                    "y2": clamp_coord(y2),
                    "button": btn,
                    "steps": max(1, int(steps)),
                },
                wait_ms,
            )
        )

    def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: int | float = 500,
        y: int | float = 500,
        wait_ms: int | None = None,
    ) -> HIDResult:
        """Scroll wheel at normalized [0, 1000] coordinates."""
        return self.hid_action(
            self._with_wait_ms(
                {
                    "action": "scroll",
                    "dx": int(dx),
                    "dy": int(dy),
                    "x": clamp_coord(x),
                    "y": clamp_coord(y),
                },
                wait_ms,
            )
        )

    def type_text(self, text: str, wait_ms: int | None = None) -> HIDResult:
        """Type text via HID keyboard."""
        return self.hid_action(
            self._with_wait_ms({"action": "type", "text": str(text)}, wait_ms)
        )

    def hotkey(self, keys: list[str], wait_ms: int | None = None) -> HIDResult:
        """Press a key chord such as ['ctrl', 'c']."""
        if not keys:
            raise ValueError("hotkey requires at least one key")
        return self.hid_action(
            self._with_wait_ms(
                {"action": "hotkey", "keys": [str(k) for k in keys]},
                wait_ms,
            )
        )

    def mouse_button(
        self,
        button: str = "left",
        down: bool = True,
        x: int | float | None = None,
        y: int | float | None = None,
        wait_ms: int | None = None,
    ) -> HIDResult:
        """Press or release a mouse button via POST /api/v1/hid/action with strict bool 'down'."""
        if not isinstance(down, bool):
            raise ValueError("mouse_button requires strict boolean 'down'")
        if (x is None) != (y is None):
            raise ValueError("mouse_button requires both 'x' and 'y' when specifying coordinates")
        btn = self._validate_button(button)
        payload: dict[str, Any] = {
            "action": "mouse_button",
            "button": btn,
            "down": down,
        }
        if x is not None and y is not None:
            payload["x"] = clamp_coord(x)
            payload["y"] = clamp_coord(y)
        return self.hid_action(self._with_wait_ms(payload, wait_ms))

    def release_all(self) -> HIDResult:
        """Release all pressed HID buttons and keys."""
        return self.hid_action({"action": "release_all"})

    def set_mode(
        self,
        mode: str | None = None,
        video_source: str | None = None,
        hid_backend: str | None = None,
    ) -> dict[str, Any]:
        """Update gateway mode, native USB video source, or HID backend via POST /api/v1/mode.

        Camera-based KVM sources (e.g. builtin_cam) are rejected; use native USB
        display sources ('gud', 'adb', 'uvc') rather than legacy network fallbacks.
        """
        body: dict[str, Any] = {}
        if mode is not None:
            norm_mode = str(mode).strip().lower()
            if norm_mode not in ("chat", "remote"):
                raise ValueError(f"Invalid mode {mode!r}; expected 'chat' or 'remote'")
            body["mode"] = norm_mode
        if video_source is not None:
            norm_src = str(video_source).strip().lower()
            if norm_src in ("builtin_cam", "camera"):
                raise ValueError(
                    f"Video source {video_source!r} is disabled: camera-based KVM is prohibited"
                )
            body["video_source"] = str(video_source).strip()
        if hid_backend is not None:
            body["hid_backend"] = str(hid_backend).strip()
        if not body:
            raise ValueError("set_mode requires at least one of mode, video_source, or hid_backend")
        return self._request_json("POST", "/api/v1/mode", json_body=body)

    def set_viewport(
        self,
        x: float | None = 0.0,
        y: float | None = 0.0,
        w: float | None = 1.0,
        h: float | None = 1.0,
        monitor_name: str = "",
        *,
        reset: bool = False,
        pointer_mode: str | None = None,
        span_x: int | None = None,
        span_y: int | None = None,
        origin_x: int | None = None,
        origin_y: int | None = None,
    ) -> dict[str, Any]:
        """Configure or reset the normalized [0, 1] HID viewport and optional pointer mode."""
        if not isinstance(reset, bool):
            raise ValueError("reset must be a boolean")
        pointer_payload: dict[str, Any] = {}
        if pointer_mode is not None:
            norm_pm = str(pointer_mode).strip().lower()
            if norm_pm not in ("auto", "touchpad", "rel_homing"):
                raise ValueError(f"Invalid pointer_mode {pointer_mode!r}")
            pointer_payload["pointer_mode"] = norm_pm
        for key, val in (
            ("span_x", span_x),
            ("span_y", span_y),
            ("origin_x", origin_x),
            ("origin_y", origin_y),
        ):
            if val is not None:
                if isinstance(val, bool) or not isinstance(val, int):
                    raise ValueError(f"{key} must be an integer")
                pointer_payload[key] = val

        if reset:
            body: dict[str, Any] = {"reset": True, **pointer_payload}
            return self._request_json("POST", "/api/v1/hid/viewport", json_body=body)

        has_coords = any(v is not None for v in (x, y, w, h))
        if pointer_payload and not has_coords and not monitor_name:
            return self._request_json("POST", "/api/v1/hid/viewport", json_body=pointer_payload)

        if x is None or y is None or w is None or h is None:
            raise ValueError("set_viewport requires x, y, w, and h when setting viewport coordinates")
        fx, fy, fw, fh = float(x), float(y), float(w), float(h)
        for name, val in (("x", fx), ("y", fy), ("w", fw), ("h", fh)):
            if not math.isfinite(val):
                raise ValueError(f"{name} must be finite")
        if fx < 0.0 or fx >= 1.0:
            raise ValueError(f"x out of range [0.0, 1.0): {fx}")
        if fy < 0.0 or fy >= 1.0:
            raise ValueError(f"y out of range [0.0, 1.0): {fy}")
        if fw < 0.01 or fw > 1.0:
            raise ValueError(f"w out of range [0.01, 1.0]: {fw}")
        if fh < 0.01 or fh > 1.0:
            raise ValueError(f"h out of range [0.01, 1.0]: {fh}")
        body = {
            "x": fx,
            "y": fy,
            "w": fw,
            "h": fh,
            "monitor_name": str(monitor_name or ""),
            **pointer_payload,
        }
        return self._request_json("POST", "/api/v1/hid/viewport", json_body=body)

    def estop(self, active: bool, reason: str = "") -> dict[str, Any]:
        """Set or clear the hardware E-Stop via POST /api/v1/estop."""
        return self._request_json(
            "POST",
            "/api/v1/estop",
            json_body={"active": bool(active), "reason": str(reason)},
        )

    def speak(self, text: str, interrupt: bool = True) -> dict[str, Any]:
        """Speak text through PineaCAM speaker via POST /api/v1/voice/speak."""
        return self._request_json(
            "POST",
            "/api/v1/voice/speak",
            json_body={"text": str(text), "interrupt": bool(interrupt)},
        )


class AsyncPineaClient:
    """Asynchronous wrapper around PineaClient using asyncio.to_thread."""

    def __init__(
        self,
        base_url: str | None = None,
        timeout: float = 10.0,
        token: str | None = None,
    ) -> None:
        self._sync = PineaClient(base_url=base_url, timeout=timeout, token=token)

    @property
    def base_url(self) -> str:
        return self._sync.base_url

    async def __aenter__(self) -> AsyncPineaClient:
        return self

    async def __aexit__(self, exc_type: Any, exc_val: Any, exc_tb: Any) -> None:
        await self.close()

    async def close(self) -> None:
        self._sync.close()

    async def status(self) -> DeviceStatus:
        return await asyncio.to_thread(self._sync.status)

    async def snapshot(self, format: str = "raw") -> Snapshot:
        return await asyncio.to_thread(self._sync.snapshot, format)

    async def hid_action(self, payload: dict[str, Any]) -> HIDResult:
        return await asyncio.to_thread(self._sync.hid_action, payload)

    async def move_abs(
        self, x: int | float, y: int | float, wait_ms: int | None = None
    ) -> HIDResult:
        return await asyncio.to_thread(self._sync.move_abs, x, y, wait_ms)

    async def move_rel(
        self, dx: int, dy: int, wait_ms: int | None = None
    ) -> HIDResult:
        return await asyncio.to_thread(self._sync.move_rel, dx, dy, wait_ms)

    async def click(
        self,
        x: int | float,
        y: int | float,
        button: str = "left",
        wait_ms: int | None = None,
    ) -> HIDResult:
        return await asyncio.to_thread(self._sync.click, x, y, button, wait_ms)

    async def double_click(
        self,
        x: int | float,
        y: int | float,
        button: str = "left",
        wait_ms: int | None = None,
    ) -> HIDResult:
        return await asyncio.to_thread(self._sync.double_click, x, y, button, wait_ms)

    async def drag(
        self,
        x1: int | float,
        y1: int | float,
        x2: int | float,
        y2: int | float,
        button: str = "left",
        steps: int = 12,
        wait_ms: int | None = None,
    ) -> HIDResult:
        return await asyncio.to_thread(
            self._sync.drag, x1, y1, x2, y2, button, steps, wait_ms
        )

    async def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: int | float = 500,
        y: int | float = 500,
        wait_ms: int | None = None,
    ) -> HIDResult:
        return await asyncio.to_thread(self._sync.scroll, dx, dy, x, y, wait_ms)

    async def type_text(self, text: str, wait_ms: int | None = None) -> HIDResult:
        return await asyncio.to_thread(self._sync.type_text, text, wait_ms)

    async def hotkey(self, keys: list[str], wait_ms: int | None = None) -> HIDResult:
        return await asyncio.to_thread(self._sync.hotkey, keys, wait_ms)

    async def mouse_button(
        self,
        button: str = "left",
        down: bool = True,
        x: int | float | None = None,
        y: int | float | None = None,
        wait_ms: int | None = None,
    ) -> HIDResult:
        return await asyncio.to_thread(
            self._sync.mouse_button, button, down, x, y, wait_ms
        )

    async def release_all(self) -> HIDResult:
        return await asyncio.to_thread(self._sync.release_all)

    async def set_mode(
        self,
        mode: str | None = None,
        video_source: str | None = None,
        hid_backend: str | None = None,
    ) -> dict[str, Any]:
        return await asyncio.to_thread(self._sync.set_mode, mode, video_source, hid_backend)

    async def set_viewport(
        self,
        x: float | None = 0.0,
        y: float | None = 0.0,
        w: float | None = 1.0,
        h: float | None = 1.0,
        monitor_name: str = "",
        *,
        reset: bool = False,
        pointer_mode: str | None = None,
        span_x: int | None = None,
        span_y: int | None = None,
        origin_x: int | None = None,
        origin_y: int | None = None,
    ) -> dict[str, Any]:
        return await asyncio.to_thread(
            self._sync.set_viewport,
            x,
            y,
            w,
            h,
            monitor_name,
            reset=reset,
            pointer_mode=pointer_mode,
            span_x=span_x,
            span_y=span_y,
            origin_x=origin_x,
            origin_y=origin_y,
        )

    async def estop(self, active: bool, reason: str = "") -> dict[str, Any]:
        return await asyncio.to_thread(self._sync.estop, active, reason)

    async def speak(self, text: str, interrupt: bool = True) -> dict[str, Any]:
        return await asyncio.to_thread(self._sync.speak, text, interrupt)
