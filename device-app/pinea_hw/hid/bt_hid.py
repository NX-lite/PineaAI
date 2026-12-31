"""Bluetooth HID HOGP backend forwarding actions to core-go D-Bus service."""

from __future__ import annotations

import threading
import time
from collections.abc import Callable
from typing import Any, Optional

import httpx

from ..safety import EStopActiveError
from .base import HIDBackend, check_abort


class BTHIDBackend(HIDBackend):
    """Forwards normalized HID actions to core-go's BlueZ HOGP endpoints."""

    name = "bt_hid"

    def __init__(
        self,
        core_url: str = "http://127.0.0.1:4096",
        timeout: float = 2.0,
        avail_ttl_s: float = 3.0,
    ) -> None:
        self._core_url = core_url.rstrip("/")
        self._timeout = timeout
        self._avail_ttl_s = max(0.0, float(avail_ttl_s))
        self._client_lock = threading.Lock()
        self._client: Optional[httpx.Client] = None
        self._status_lock = threading.Lock()
        self._avail_cached: Optional[bool] = None
        self._avail_expires_at: float = 0.0
        self._paired = False
        self._reason = ""

    @property
    def is_paired(self) -> bool:
        with self._status_lock:
            return self._paired

    def status_info(self) -> dict[str, Any]:
        avail = self.is_available()
        with self._status_lock:
            return {
                "available": avail,
                "paired": self._paired,
                "reason": self._reason,
            }

    def set_core_url(self, core_url: str) -> None:
        self._core_url = core_url.rstrip("/")
        with self._status_lock:
            self._avail_cached = None
            self._avail_expires_at = 0.0

    def _get_client(self) -> httpx.Client:
        with self._client_lock:
            if self._client is None:
                self._client = httpx.Client(timeout=self._timeout)
            return self._client

    def is_available(self, force: bool = False) -> bool:
        """Probe BlueZ HOGP status with thread-safe TTL caching."""
        now = time.monotonic()
        with self._status_lock:
            if not force and self._avail_cached is not None and now < self._avail_expires_at:
                return self._avail_cached
            try:
                resp = self._get_client().get(f"{self._core_url}/internal/bthid/status", timeout=0.6)
                if resp.status_code != 200:
                    self._paired = False
                    self._reason = f"status_http_{resp.status_code}"
                    avail = False
                else:
                    data = resp.json()
                    self._paired = bool(data.get("paired", False))
                    self._reason = str(data.get("reason", ""))
                    avail = bool(data.get("available", False))
            except Exception as exc:
                self._paired = False
                self._reason = str(exc)
                avail = False
            self._avail_cached = avail
            self._avail_expires_at = time.monotonic() + self._avail_ttl_s
            return avail

    def open(self) -> None:
        self._get_client()

    def close(self) -> None:
        with self._client_lock:
            if self._client is not None:
                self._client.close()
                self._client = None
        with self._status_lock:
            self._avail_cached = None
            self._avail_expires_at = 0.0

    def _post_action(self, payload: dict[str, Any]) -> None:
        resp = self._get_client().post(f"{self._core_url}/internal/bthid/action", json=payload)
        resp.raise_for_status()

    def move_abs(self, x: float, y: float) -> None:
        self._post_action({"action": "move_abs", "x": x, "y": y})

    def move_rel(self, dx: int, dy: int) -> None:
        self._post_action({"action": "move_rel", "dx": dx, "dy": dy})

    def mouse_button(
        self,
        button: str,
        down: bool,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        payload: dict[str, Any] = {
            "action": "mouse_button",
            "button": button,
            "down": down,
        }
        if x is not None and y is not None:
            payload["x"] = x
            payload["y"] = y
        self._post_action(payload)

    def click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
    ) -> None:
        payload: dict[str, Any] = {"action": "click", "button": button}
        if x is not None and y is not None:
            payload["x"] = x
            payload["y"] = y
        self._post_action(payload)

    def double_click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        payload: dict[str, Any] = {"action": "double_click", "button": button}
        if x is not None and y is not None:
            payload["x"] = x
            payload["y"] = y
        self._post_action(payload)

    def drag(
        self,
        x1: float,
        y1: float,
        x2: float,
        y2: float,
        button: str = "left",
        steps: int = 12,
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self._post_action(
            {
                "action": "drag",
                "x1": x1,
                "y1": y1,
                "x2": x2,
                "y2": y2,
                "button": button,
                "steps": steps,
            }
        )

    def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        payload: dict[str, Any] = {"action": "scroll", "dx": dx, "dy": dy}
        if x is not None and y is not None:
            payload["x"] = x
            payload["y"] = y
        self._post_action(payload)

    def type_text(
        self,
        text: str,
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self._post_action({"action": "type", "text": text})

    def hotkey(self, keys: list[str]) -> None:
        self._post_action({"action": "hotkey", "keys": keys})

    def release_all(self) -> None:
        self._post_action({"action": "release_all"})
