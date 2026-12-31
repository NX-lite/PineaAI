"""Base HID interfaces, precision coordinate mappers, and USB HID keycode tables."""

from __future__ import annotations

import math
import threading
import time
from abc import ABC, abstractmethod
from collections.abc import Callable
from typing import Any, Optional

from ..safety import EStopActiveError

MOD_CTRL = 0x01
MOD_SHIFT = 0x02
MOD_ALT = 0x04
MOD_META = 0x08
MOD_RCTRL = 0x10
MOD_RSHIFT = 0x20
MOD_RALT = 0x40
MOD_RMETA = 0x80

MODIFIER_NAMES: dict[str, int] = {
    "ctrl": MOD_CTRL,
    "control": MOD_CTRL,
    "lctrl": MOD_CTRL,
    "shift": MOD_SHIFT,
    "lshift": MOD_SHIFT,
    "alt": MOD_ALT,
    "option": MOD_ALT,
    "lalt": MOD_ALT,
    "meta": MOD_META,
    "cmd": MOD_META,
    "command": MOD_META,
    "win": MOD_META,
    "super": MOD_META,
    "gui": MOD_META,
    "lmeta": MOD_META,
    "rctrl": MOD_RCTRL,
    "rshift": MOD_RSHIFT,
    "ralt": MOD_RALT,
    "rmeta": MOD_RMETA,
}

SPECIAL_KEYCODES: dict[str, int] = {
    "enter": 0x28,
    "return": 0x28,
    "esc": 0x29,
    "escape": 0x29,
    "backspace": 0x2A,
    "tab": 0x2B,
    "space": 0x2C,
    "minus": 0x2D,
    "equal": 0x2E,
    "leftbrace": 0x2F,
    "rightbrace": 0x30,
    "backslash": 0x31,
    "semicolon": 0x33,
    "apostrophe": 0x34,
    "grave": 0x35,
    "comma": 0x36,
    "dot": 0x37,
    "period": 0x37,
    "slash": 0x38,
    "capslock": 0x39,
    "f1": 0x3A,
    "f2": 0x3B,
    "f3": 0x3C,
    "f4": 0x3D,
    "f5": 0x3E,
    "f6": 0x3F,
    "f7": 0x40,
    "f8": 0x41,
    "f9": 0x42,
    "f10": 0x43,
    "f11": 0x44,
    "f12": 0x45,
    "printscreen": 0x46,
    "scrolllock": 0x47,
    "pause": 0x48,
    "insert": 0x49,
    "home": 0x4A,
    "pageup": 0x4B,
    "delete": 0x4C,
    "del": 0x4C,
    "end": 0x4D,
    "pagedown": 0x4E,
    "right": 0x4F,
    "left": 0x50,
    "down": 0x51,
    "up": 0x52,
}

_PUNCTUATION_MAP: dict[str, tuple[int, int]] = {
    " ": (0, 0x2C),
    "\n": (0, 0x28),
    "\r": (0, 0x28),
    "\t": (0, 0x2B),
    "-": (0, 0x2D),
    "_": (MOD_SHIFT, 0x2D),
    "=": (0, 0x2E),
    "+": (MOD_SHIFT, 0x2E),
    "[": (0, 0x2F),
    "{": (MOD_SHIFT, 0x2F),
    "]": (0, 0x30),
    "}": (MOD_SHIFT, 0x30),
    "\\": (0, 0x31),
    "|": (MOD_SHIFT, 0x31),
    ";": (0, 0x33),
    ":": (MOD_SHIFT, 0x33),
    "'": (0, 0x34),
    '"': (MOD_SHIFT, 0x34),
    "`": (0, 0x35),
    "~": (MOD_SHIFT, 0x35),
    ",": (0, 0x36),
    "<": (MOD_SHIFT, 0x36),
    ".": (0, 0x37),
    ">": (MOD_SHIFT, 0x37),
    "/": (0, 0x38),
    "?": (MOD_SHIFT, 0x38),
    "!": (MOD_SHIFT, 0x1E),
    "@": (MOD_SHIFT, 0x1F),
    "#": (MOD_SHIFT, 0x20),
    "$": (MOD_SHIFT, 0x21),
    "%": (MOD_SHIFT, 0x22),
    "^": (MOD_SHIFT, 0x23),
    "&": (MOD_SHIFT, 0x24),
    "*": (MOD_SHIFT, 0x25),
    "(": (MOD_SHIFT, 0x26),
    ")": (MOD_SHIFT, 0x27),
}


def validate_finite_float(value: Any, name: str = "value") -> float:
    if isinstance(value, bool):
        raise ValueError(f"{name} must be a number, got bool")
    val = float(value)
    if not math.isfinite(val):
        raise ValueError(f"{name} must be finite")
    return val


def validate_coord(value: Any, name: str = "coord") -> float:
    val = validate_finite_float(value, name=name)
    if val < 0.0 or val > 1000.0:
        raise ValueError(f"{name} out of range [0, 1000]: {val}")
    return val


def validate_int_value(
    value: Any,
    name: str = "value",
    min_val: Optional[int] = None,
    max_val: Optional[int] = None,
) -> int:
    if isinstance(value, bool):
        raise ValueError(f"{name} must be an integer, got bool")
    if isinstance(value, float) and not math.isfinite(value):
        raise ValueError(f"{name} must be finite")
    ival = int(value)
    if min_val is not None and ival < min_val:
        raise ValueError(f"{name} must be >= {min_val}: {ival}")
    if max_val is not None and ival > max_val:
        raise ValueError(f"{name} must be <= {max_val}: {ival}")
    return ival


def check_abort(
    should_abort: Optional[Callable[[], bool]] = None,
    abort_event: Optional[threading.Event] = None,
) -> bool:
    if abort_event is not None and abort_event.is_set():
        return True
    if should_abort is not None and should_abort():
        return True
    return False


def wait_or_abort(
    seconds: float,
    should_abort: Optional[Callable[[], bool]] = None,
    abort_event: Optional[threading.Event] = None,
) -> bool:
    """Sleep up to `seconds`, returning True immediately when aborted."""
    if check_abort(should_abort, abort_event):
        return True
    if seconds <= 0:
        return False
    if abort_event is not None:
        if abort_event.wait(seconds):
            return True
        return check_abort(should_abort, abort_event)
    time.sleep(seconds)
    return check_abort(should_abort, abort_event)


def clamp(value: float, low: float, high: float) -> float:
    val = validate_finite_float(value, name="value")
    return max(low, min(high, val))


def norm_to_abs_u16(value: float) -> int:
    """Map normalized [0, 1000] coordinate directly to HID absolute [1, 32767]."""
    clamped = clamp(validate_finite_float(value, name="coord"), 0.0, 1000.0)
    return max(1, min(32767, round(1.0 + (clamped / 1000.0) * 32766.0)))


def norm_to_ch9329_u16(value: float) -> int:
    """Map normalized [0, 1000] coordinate directly to CH9329 absolute [0, 4095]."""
    clamped = clamp(validate_finite_float(value, name="coord"), 0.0, 1000.0)
    return max(0, min(4095, round((clamped / 1000.0) * 4095.0)))


def norm_to_pixels(x: float, y: float, width: int, height: int) -> tuple[int, int]:
    """Map normalized [0, 1000] coordinates to pixel coordinates."""
    px = round((clamp(validate_finite_float(x, name="x"), 0.0, 1000.0) / 1000.0) * max(1, width - 1))
    py = round((clamp(validate_finite_float(y, name="y"), 0.0, 1000.0) / 1000.0) * max(1, height - 1))
    return int(px), int(py)


def button_to_mask(button: str) -> int:
    name = (button or "left").strip().lower()
    if name == "left":
        return 0x01
    if name == "right":
        return 0x02
    if name == "middle":
        return 0x04
    raise ValueError(f"Unsupported mouse button: {button}")


def char_to_hid(ch: str) -> Optional[tuple[int, int]]:
    """Translate a single ASCII character into (modifier_mask, usb_hid_usage_id)."""
    if len(ch) != 1:
        return None
    if "a" <= ch <= "z":
        return (0, 0x04 + (ord(ch) - ord("a")))
    if "A" <= ch <= "Z":
        return (MOD_SHIFT, 0x04 + (ord(ch) - ord("A")))
    if "1" <= ch <= "9":
        return (0, 0x1E + (ord(ch) - ord("1")))
    if ch == "0":
        return (0, 0x27)
    return _PUNCTUATION_MAP.get(ch)


def keys_to_hid(keys: list[str]) -> tuple[int, list[int]]:
    """Convert key name list (e.g. ['ctrl', 'c']) into (modifier_mask, usage_ids[:6])."""
    modifier = 0
    usages: list[int] = []
    for raw in keys:
        key = raw.strip().lower()
        if not key:
            continue
        if key in MODIFIER_NAMES:
            modifier |= MODIFIER_NAMES[key]
            continue
        if key in SPECIAL_KEYCODES:
            code = SPECIAL_KEYCODES[key]
            if code not in usages:
                usages.append(code)
            continue
        if len(raw) == 1:
            mapped = char_to_hid(raw.lower())
            if mapped is not None:
                code = mapped[1]
                if code not in usages:
                    usages.append(code)
                continue
        raise ValueError(f"Unknown HID key name: {raw}")
    return modifier, usages[:6]


class HIDBackend(ABC):
    """Abstract HID actuator operating in normalized [0, 1000] precision coordinates."""

    name: str = "base"

    @abstractmethod
    def is_available(self) -> bool:
        """Return True when the backend hardware or service is reachable."""

    @abstractmethod
    def open(self) -> None:
        """Open transport / gadget handles."""

    @abstractmethod
    def close(self) -> None:
        """Release transport / gadget handles."""

    @abstractmethod
    def move_abs(self, x: float, y: float) -> None:
        """Move pointer directly to normalized [0, 1000] coordinates without jitter."""

    @abstractmethod
    def move_rel(self, dx: int, dy: int) -> None:
        """Move pointer relatively in delta units."""

    @abstractmethod
    def mouse_button(
        self,
        button: str,
        down: bool,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        """Press or release a mouse button, optionally at normalized (x, y)."""

    @abstractmethod
    def click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
    ) -> None:
        """Perform a single click."""

    def double_click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        """Perform a double click."""
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self.click(x=x, y=y, button=button)
        if wait_or_abort(0.05, should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self.click(x=x, y=y, button=button)

    @abstractmethod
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
        """Linearly drag from (x1, y1) to (x2, y2) in deterministic steps."""

    @abstractmethod
    def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        """Scroll vertically (dy) and/or horizontally (dx)."""

    @abstractmethod
    def type_text(
        self,
        text: str,
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        """Type text string."""

    @abstractmethod
    def hotkey(self, keys: list[str]) -> None:
        """Press and release a key combination."""

    @abstractmethod
    def release_all(self) -> None:
        """Release all held mouse buttons and keyboard keys."""
