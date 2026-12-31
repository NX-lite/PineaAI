"""Wired USB ADB input backend for controlling Android devices without USB gadget HID."""

from __future__ import annotations

import re
import shutil
import subprocess
import threading
import time
from collections.abc import Callable
from typing import Optional

from ..safety import EStopActiveError
from .base import HIDBackend, check_abort, norm_to_pixels, wait_or_abort

_ADB_KEYEVENT: dict[str, str] = {
    "enter": "KEYCODE_ENTER",
    "return": "KEYCODE_ENTER",
    "esc": "KEYCODE_ESCAPE",
    "escape": "KEYCODE_ESCAPE",
    "backspace": "KEYCODE_DEL",
    "tab": "KEYCODE_TAB",
    "space": "KEYCODE_SPACE",
    "home": "KEYCODE_HOME",
    "back": "KEYCODE_BACK",
    "up": "KEYCODE_DPAD_UP",
    "down": "KEYCODE_DPAD_DOWN",
    "left": "KEYCODE_DPAD_LEFT",
    "right": "KEYCODE_DPAD_RIGHT",
    "delete": "KEYCODE_FORWARD_DEL",
}


def is_wireless_adb_serial(serial: str) -> bool:
    """Return True if the ADB serial looks like a wireless/TCP endpoint."""
    s = (serial or "").strip()
    if not s:
        return False
    return ":" in s or "_adb-tls-connect" in s.lower()


def validate_wired_adb_serial(serial: str) -> str:
    """Validate an ADB serial is wired USB (rejecting wireless/TCP serials)."""
    s = (serial or "").strip()
    if is_wireless_adb_serial(s):
        raise ValueError(f"Wireless/TCP ADB serial is not allowed (wired USB only): {s}")
    return s


class ADBHIDBackend(HIDBackend):
    """Translates normalized [0, 1000] actions into wired USB `adb shell input` commands."""

    name = "adb"

    def __init__(
        self,
        serial: str = "",
        display_id: int = 0,
        default_width: int = 1080,
        default_height: int = 1920,
        avail_ttl_s: float = 3.0,
    ) -> None:
        self._serial = validate_wired_adb_serial(serial)
        if isinstance(display_id, bool) or int(display_id) < 0:
            raise ValueError(f"adb_display_id must be >= 0, got {display_id!r}")
        self._display_id = int(display_id)
        self._resolved_serial: str = ""
        self._width = default_width
        self._height = default_height
        self._last_x = 500.0
        self._last_y = 500.0
        self._avail_ttl_s = max(0.0, float(avail_ttl_s))
        self._avail_lock = threading.Lock()
        self._avail_cached: Optional[bool] = None
        self._avail_expires_at: float = 0.0

    @property
    def serial(self) -> str:
        return self._serial

    @property
    def display_id(self) -> int:
        return self._display_id

    def _effective_serial(self) -> str:
        if self._serial:
            return validate_wired_adb_serial(self._serial)
        if self._resolved_serial:
            return validate_wired_adb_serial(self._resolved_serial)
        return ""

    def _adb_cmd(self, *args: str) -> list[str]:
        cmd = ["adb"]
        eff_serial = self._effective_serial()
        if eff_serial:
            cmd.extend(["-s", eff_serial])
        cmd.extend(args)
        return cmd

    def is_available(self, force: bool = False) -> bool:
        """Check wired authorized ADB device availability with thread-safe TTL caching."""
        now = time.monotonic()
        with self._avail_lock:
            if not force and self._avail_cached is not None and now < self._avail_expires_at:
                return self._avail_cached
            if not shutil.which("adb"):
                avail = False
            elif self._serial:
                if is_wireless_adb_serial(self._serial):
                    avail = False
                else:
                    try:
                        proc = subprocess.run(
                            ["adb", "-s", self._serial, "get-state"],
                            capture_output=True,
                            text=True,
                            timeout=2.0,
                        )
                        avail = proc.returncode == 0 and "device" in proc.stdout.split()
                    except Exception:
                        avail = False
            else:
                try:
                    proc = subprocess.run(
                        ["adb", "devices"],
                        capture_output=True,
                        text=True,
                        timeout=2.0,
                    )
                    if proc.returncode != 0:
                        avail = False
                    elif "List of devices attached" in proc.stdout:
                        wired: list[str] = []
                        for line in proc.stdout.splitlines():
                            parts = line.strip().split()
                            if len(parts) >= 2 and parts[1] == "device" and not is_wireless_adb_serial(parts[0]):
                                wired.append(parts[0])
                        if wired:
                            self._resolved_serial = wired[0]
                            avail = True
                        else:
                            self._resolved_serial = ""
                            avail = False
                    else:
                        avail = "device" in proc.stdout.split()
                except Exception:
                    avail = False
            self._avail_cached = avail
            self._avail_expires_at = time.monotonic() + self._avail_ttl_s
            return avail

    def open(self) -> None:
        if self._serial and is_wireless_adb_serial(self._serial):
            raise ValueError(f"Wireless/TCP ADB serial is not allowed: {self._serial}")
        try:
            cmds = (
                [self._adb_cmd("shell", "wm", "size", "-d", str(self._display_id)), self._adb_cmd("shell", "wm", "size")]
                if self._display_id > 0
                else [self._adb_cmd("shell", "wm", "size")]
            )
            for cmd in cmds:
                proc = subprocess.run(
                    cmd,
                    capture_output=True,
                    text=True,
                    timeout=2.0,
                )
                if proc.returncode == 0:
                    m = re.search(r"(\d+)x(\d+)", proc.stdout)
                    if m:
                        self._width = int(m.group(1))
                        self._height = int(m.group(2))
                        break
        except Exception:
            pass

    def close(self) -> None:
        pass

    def _run_input(self, *args: str) -> None:
        if self._serial and is_wireless_adb_serial(self._serial):
            raise ValueError(f"Wireless/TCP ADB serial is not allowed: {self._serial}")
        if self._display_id > 0:
            cmd = self._adb_cmd("shell", "input", "-d", str(self._display_id), *args)
        else:
            cmd = self._adb_cmd("shell", "input", *args)
        proc = subprocess.run(
            cmd,
            capture_output=True,
            text=True,
            timeout=5.0,
        )
        if proc.returncode != 0:
            raise RuntimeError(f"adb input failed: {proc.stderr.strip()}")

    @staticmethod
    def _validate_button(button: str) -> str:
        btn = (button or "left").strip().lower()
        if btn != "left":
            raise ValueError("unsupported_adb_button")
        return btn

    def move_abs(self, x: float, y: float) -> None:
        self._last_x = float(x)
        self._last_y = float(y)

    def move_rel(self, dx: int, dy: int) -> None:
        self._last_x = max(0.0, min(1000.0, self._last_x + dx))
        self._last_y = max(0.0, min(1000.0, self._last_y + dy))

    def mouse_button(
        self,
        button: str,
        down: bool,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        if not isinstance(down, bool):
            raise ValueError("mouse_button requires strict boolean 'down'")
        self._validate_button(button)
        if down:
            raise NotImplementedError("ADB backend does not support stateful mouse_button hold; use click or drag")
        if x is not None and y is not None:
            self.move_abs(x, y)

    def click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
    ) -> None:
        self._validate_button(button)
        tx = self._last_x if x is None else float(x)
        ty = self._last_y if y is None else float(y)
        self._last_x, self._last_y = tx, ty
        px, py = norm_to_pixels(tx, ty, self._width, self._height)
        self._run_input("tap", str(px), str(py))

    def double_click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        self._validate_button(button)
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self.click(x=x, y=y, button=button)
        if wait_or_abort(0.06, should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self.click(x=x, y=y, button=button)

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
        self._validate_button(button)
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        px1, py1 = norm_to_pixels(x1, y1, self._width, self._height)
        px2, py2 = norm_to_pixels(x2, y2, self._width, self._height)
        duration_ms = max(80, int(steps) * 15)
        self._run_input("swipe", str(px1), str(py1), str(px2), str(py2), str(duration_ms))

    def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        cx = self._last_x if x is None else float(x)
        cy = self._last_y if y is None else float(y)
        px, py = norm_to_pixels(cx, cy, self._width, self._height)
        tx = max(0, min(self._width - 1, px - int(dx) * 40))
        ty = max(0, min(self._height - 1, py + int(dy) * 80))
        self._run_input("swipe", str(px), str(py), str(tx), str(ty), "160")

    def type_text(
        self,
        text: str,
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        escaped = text.replace(" ", "%s").replace("'", "\\'").replace('"', '\\"')
        self._run_input("text", escaped)

    def hotkey(self, keys: list[str]) -> None:
        for raw in keys:
            k = raw.strip().lower()
            if k in _ADB_KEYEVENT:
                self._run_input("keyevent", _ADB_KEYEVENT[k])

    def release_all(self) -> None:
        pass
