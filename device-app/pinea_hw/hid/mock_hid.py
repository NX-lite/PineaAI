"""In-memory mock HID backend for macOS development and automated testing."""

from __future__ import annotations

import threading
from collections.abc import Callable
from typing import Any, Optional

from ..safety import EStopActiveError
from .base import HIDBackend, check_abort, wait_or_abort


class MockHIDBackend(HIDBackend):
    """Records all executed HID actions in memory without touching OS devices."""

    name = "mock"

    def __init__(self, step_delay: float = 0.0) -> None:
        self._lock = threading.Lock()
        self.events: list[dict[str, Any]] = []
        self.cursor: tuple[float, float] = (500.0, 500.0)
        self.buttons_down: set[str] = set()
        self._step_delay = max(0.0, float(step_delay))

    def is_available(self) -> bool:
        return True

    def open(self) -> None:
        pass

    def close(self) -> None:
        pass

    def _record(self, event: dict[str, Any]) -> None:
        with self._lock:
            self.events.append(event)

    def move_abs(self, x: float, y: float) -> None:
        self.cursor = (float(x), float(y))
        self._record({"action": "move_abs", "x": float(x), "y": float(y)})

    def move_rel(self, dx: int, dy: int) -> None:
        self.cursor = (
            max(0.0, min(1000.0, self.cursor[0] + dx)),
            max(0.0, min(1000.0, self.cursor[1] + dy)),
        )
        self._record({"action": "move_rel", "dx": int(dx), "dy": int(dy)})

    def mouse_button(
        self,
        button: str,
        down: bool,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        if x is not None and y is not None:
            self.cursor = (float(x), float(y))
        if down:
            self.buttons_down.add(button)
        else:
            self.buttons_down.discard(button)
        self._record({"action": "mouse_button", "button": button, "down": down, "x": x, "y": y})

    def click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
    ) -> None:
        if x is not None and y is not None:
            self.cursor = (float(x), float(y))
        self._record({"action": "click", "x": x, "y": y, "button": button})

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
        if self._step_delay > 0 and wait_or_abort(self._step_delay, should_abort, abort_event):
            raise EStopActiveError("estop_active")
        if x is not None and y is not None:
            self.cursor = (float(x), float(y))
        self._record({"action": "double_click", "x": x, "y": y, "button": button})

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
        steps = max(1, int(steps))
        for i in range(1, steps + 1):
            if check_abort(should_abort, abort_event):
                raise EStopActiveError("estop_active")
            if self._step_delay > 0 and wait_or_abort(self._step_delay, should_abort, abort_event):
                raise EStopActiveError("estop_active")
            t = i / float(steps)
            self.cursor = (float(x1) + (float(x2) - float(x1)) * t, float(y1) + (float(y2) - float(y1)) * t)
        self._record(
            {
                "action": "drag",
                "x1": float(x1),
                "y1": float(y1),
                "x2": float(x2),
                "y2": float(y2),
                "button": button,
                "steps": int(steps),
            }
        )

    def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        if x is not None and y is not None:
            self.cursor = (float(x), float(y))
        self._record({"action": "scroll", "dx": int(dx), "dy": int(dy), "x": x, "y": y})

    def type_text(
        self,
        text: str,
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        if self._step_delay > 0:
            for _ in text:
                if wait_or_abort(self._step_delay, should_abort, abort_event):
                    raise EStopActiveError("estop_active")
        self._record({"action": "type", "text": text})

    def hotkey(self, keys: list[str]) -> None:
        self._record({"action": "hotkey", "keys": list(keys)})

    def release_all(self) -> None:
        self.buttons_down.clear()
        self._record({"action": "release_all"})
