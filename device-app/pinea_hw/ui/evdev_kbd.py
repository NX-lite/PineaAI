"""Pure-stdlib Linux evdev keyboard listener for paired BT/USB keyboards."""

from __future__ import annotations

import glob
import logging
import os
import select
import struct
import sys
import threading
import time
from dataclasses import dataclass
from typing import Callable, Dict, List, Optional

logger = logging.getLogger(__name__)

# Linux 64-bit input_event layout: tv_sec (Q), tv_usec (Q), type (H), code (H), value (i).
INPUT_EVENT_STRUCT = struct.Struct("=QQHHi")
INPUT_EVENT_SIZE = INPUT_EVENT_STRUCT.size  # 24 bytes

EV_KEY = 0x01
KEY_RELEASE = 0
KEY_PRESS = 1
KEY_REPEAT = 2

# Standard Linux input-event-codes.h key constants.
KEY_ESC = 1
KEY_1 = 2
KEY_2 = 3
KEY_3 = 4
KEY_4 = 5
KEY_5 = 6
KEY_6 = 7
KEY_7 = 8
KEY_8 = 9
KEY_9 = 10
KEY_0 = 11
KEY_MINUS = 12
KEY_EQUAL = 13
KEY_BACKSPACE = 14
KEY_TAB = 15
KEY_Q = 16
KEY_W = 17
KEY_E = 18
KEY_R = 19
KEY_T = 20
KEY_Y = 21
KEY_U = 22
KEY_I = 23
KEY_O = 24
KEY_P = 25
KEY_LEFTBRACE = 26
KEY_RIGHTBRACE = 27
KEY_ENTER = 28
KEY_LEFTCTRL = 29
KEY_A = 30
KEY_S = 31
KEY_D = 32
KEY_F = 33
KEY_G = 34
KEY_H = 35
KEY_J = 36
KEY_K = 37
KEY_L = 38
KEY_SEMICOLON = 39
KEY_APOSTROPHE = 40
KEY_GRAVE = 41
KEY_LEFTSHIFT = 42
KEY_BACKSLASH = 43
KEY_Z = 44
KEY_X = 45
KEY_C = 46
KEY_V = 47
KEY_B = 48
KEY_N = 49
KEY_M = 50
KEY_COMMA = 51
KEY_DOT = 52
KEY_SLASH = 53
KEY_RIGHTSHIFT = 54
KEY_LEFTALT = 56
KEY_SPACE = 57
KEY_CAPSLOCK = 58
KEY_F1 = 59
KEY_F2 = 60
KEY_F3 = 61
KEY_F4 = 62
KEY_F5 = 63
KEY_F6 = 64
KEY_F7 = 65
KEY_F8 = 66
KEY_F9 = 67
KEY_F10 = 68
KEY_F11 = 87
KEY_F12 = 88
KEY_KPENTER = 96
KEY_RIGHTCTRL = 97
KEY_RIGHTALT = 100
KEY_UP = 103
KEY_LEFT = 105
KEY_RIGHT = 106
KEY_DOWN = 108
KEY_DELETE = 111

SHIFT_CODES = {KEY_LEFTSHIFT, KEY_RIGHTSHIFT}
CTRL_CODES = {KEY_LEFTCTRL, KEY_RIGHTCTRL}
ALT_CODES = {KEY_LEFTALT, KEY_RIGHTALT}

CHAR_MAP: Dict[int, tuple[str, str]] = {
    KEY_1: ("1", "!"),
    KEY_2: ("2", "@"),
    KEY_3: ("3", "#"),
    KEY_4: ("4", "$"),
    KEY_5: ("5", "%"),
    KEY_6: ("6", "^"),
    KEY_7: ("7", "&"),
    KEY_8: ("8", "*"),
    KEY_9: ("9", "("),
    KEY_0: ("0", ")"),
    KEY_MINUS: ("-", "_"),
    KEY_EQUAL: ("=", "+"),
    KEY_LEFTBRACE: ("[", "{"),
    KEY_RIGHTBRACE: ("]", "}"),
    KEY_SEMICOLON: (";", ":"),
    KEY_APOSTROPHE: ("'", '"'),
    KEY_GRAVE: ("`", "~"),
    KEY_BACKSLASH: ("\\", "|"),
    KEY_COMMA: (",", "<"),
    KEY_DOT: (".", ">"),
    KEY_SLASH: ("/", "?"),
    KEY_SPACE: (" ", " "),
    KEY_Q: ("q", "Q"),
    KEY_W: ("w", "W"),
    KEY_E: ("e", "E"),
    KEY_R: ("r", "R"),
    KEY_T: ("t", "T"),
    KEY_Y: ("y", "Y"),
    KEY_U: ("u", "U"),
    KEY_I: ("i", "I"),
    KEY_O: ("o", "O"),
    KEY_P: ("p", "P"),
    KEY_A: ("a", "A"),
    KEY_S: ("s", "S"),
    KEY_D: ("d", "D"),
    KEY_F: ("f", "F"),
    KEY_G: ("g", "G"),
    KEY_H: ("h", "H"),
    KEY_J: ("j", "J"),
    KEY_K: ("k", "K"),
    KEY_L: ("l", "L"),
    KEY_Z: ("z", "Z"),
    KEY_X: ("x", "X"),
    KEY_C: ("c", "C"),
    KEY_V: ("v", "V"),
    KEY_B: ("b", "B"),
    KEY_N: ("n", "N"),
    KEY_M: ("m", "M"),
}

KEY_NAMES: Dict[int, str] = {
    KEY_ESC: "esc",
    KEY_BACKSPACE: "backspace",
    KEY_TAB: "tab",
    KEY_ENTER: "enter",
    KEY_KPENTER: "enter",
    KEY_SPACE: "space",
    KEY_UP: "up",
    KEY_DOWN: "down",
    KEY_LEFT: "left",
    KEY_RIGHT: "right",
    KEY_DELETE: "delete",
    KEY_F1: "f1",
    KEY_F2: "f2",
    KEY_F3: "f3",
    KEY_F4: "f4",
    KEY_F5: "f5",
    KEY_F6: "f6",
    KEY_F7: "f7",
    KEY_F8: "f8",
    KEY_F9: "f9",
    KEY_F10: "f10",
    KEY_F11: "f11",
    KEY_F12: "f12",
}


@dataclass(frozen=True)
class KeyEvent:
    code: int
    key_name: str
    char: str
    pressed: bool
    repeat: bool
    shift: bool
    ctrl: bool
    alt: bool
    device: str = ""


class EvdevKeyboardListener:
    """Polls /dev/input/event* for BT/USB keyboard events using stdlib struct."""

    def __init__(
        self,
        on_key: Optional[Callable[[KeyEvent], None]] = None,
        device_glob: str = "/dev/input/event*",
        mock: bool = False,
    ) -> None:
        self.on_key = on_key
        self.device_glob = device_glob
        self.mock = mock
        self._fds: Dict[int, str] = {}
        self._shift_down = False
        self._ctrl_down = False
        self._alt_down = False
        self._caps_lock = False
        self._stop_event = threading.Event()
        self._thread: Optional[threading.Thread] = None
        self._last_scan = 0.0

    @property
    def active_devices(self) -> List[str]:
        return list(self._fds.values())

    def start(self) -> None:
        if self.mock or not sys.platform.startswith("linux"):
            return
        if self._thread is not None and self._thread.is_alive():
            return
        self._stop_event.clear()
        self._thread = threading.Thread(
            target=self._run_loop,
            name="evdev-kbd",
            daemon=True,
        )
        self._thread.start()

    def stop(self) -> None:
        self._stop_event.set()
        if self._thread is not None:
            self._thread.join(timeout=1.0)
            self._thread = None
        self._close_all()

    def _close_all(self) -> None:
        for fd in list(self._fds):
            try:
                os.close(fd)
            except OSError:
                pass
        self._fds.clear()

    @staticmethod
    def _is_keyboard_node(dev_path: str) -> bool:
        """Heuristic filter via sysfs EV bitmap to skip touchscreen/power buttons."""
        base = os.path.basename(dev_path)
        ev_caps_path = f"/sys/class/input/{base}/device/capabilities/ev"
        key_caps_path = f"/sys/class/input/{base}/device/capabilities/key"
        name_path = f"/sys/class/input/{base}/device/name"
        try:
            with open(name_path, "r", encoding="utf-8", errors="ignore") as f:
                name = f.read().strip().lower()
            if "touch" in name or "axp" in name or "pwr" in name:
                return False
            with open(ev_caps_path, "r", encoding="utf-8") as f:
                ev_mask = int(f.read().strip(), 16)
            # Bit 1 = EV_KEY, Bit 17 (0x20000) = EV_LED (keyboards have EV_KEY).
            if not (ev_mask & (1 << EV_KEY)):
                return False
            if os.path.isfile(key_caps_path):
                with open(key_caps_path, "r", encoding="utf-8") as f:
                    words = [int(w, 16) for w in f.read().strip().split() if w]
                # Require enough key bits (e.g. QWERTY Enter/Space keys in lowest word).
                if words and (words[-1] & (1 << KEY_SPACE)) == 0 and (words[-1] & (1 << KEY_ENTER)) == 0:
                    return False
            return True
        except OSError:
            # If sysfs metadata is absent (e.g. custom test fixture), allow opening.
            return True

    def scan_devices(self) -> None:
        existing_paths = set(self._fds.values())
        for path in sorted(glob.glob(self.device_glob)):
            if path in existing_paths:
                continue
            if not self._is_keyboard_node(path):
                continue
            try:
                fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK)
                self._fds[fd] = path
                logger.info("Attached evdev keyboard: %s", path)
            except OSError:
                continue

    def feed_bytes(self, raw: bytes, device: str = "mock") -> List[KeyEvent]:
        """Parse raw 24-byte input_event chunks and dispatch KeyEvents."""
        events: List[KeyEvent] = []
        offset = 0
        while offset + INPUT_EVENT_SIZE <= len(raw):
            _, _, ev_type, code, value = INPUT_EVENT_STRUCT.unpack_from(raw, offset)
            offset += INPUT_EVENT_SIZE
            if ev_type != EV_KEY:
                continue
            evt = self._handle_key_value(code, value, device=device)
            if evt is not None:
                events.append(evt)
                if self.on_key is not None:
                    try:
                        self.on_key(evt)
                    except Exception as exc:
                        logger.error("Keyboard callback error: %s", exc)
        return events

    def _handle_key_value(self, code: int, value: int, device: str = "") -> Optional[KeyEvent]:
        pressed = value in (KEY_PRESS, KEY_REPEAT)
        repeat = value == KEY_REPEAT

        if code in SHIFT_CODES:
            self._shift_down = pressed
            return None
        if code in CTRL_CODES:
            self._ctrl_down = pressed
            return None
        if code in ALT_CODES:
            self._alt_down = pressed
            return None
        if code == KEY_CAPSLOCK and value == KEY_PRESS:
            self._caps_lock = not self._caps_lock
            return None

        char = ""
        key_name = KEY_NAMES.get(code, "")
        if code in CHAR_MAP:
            lower, upper = CHAR_MAP[code]
            is_alpha = "a" <= lower <= "z"
            use_upper = self._shift_down ^ self._caps_lock if is_alpha else self._shift_down
            char = upper if use_upper else lower
            if not key_name:
                key_name = lower

        if not key_name:
            key_name = f"key_{code}"

        return KeyEvent(
            code=code,
            key_name=key_name,
            char=char,
            pressed=pressed,
            repeat=repeat,
            shift=self._shift_down,
            ctrl=self._ctrl_down,
            alt=self._alt_down,
            device=device,
        )

    def _run_loop(self) -> None:
        try:
            while not self._stop_event.is_set():
                now = time.monotonic()
                if now - self._last_scan >= 2.0:
                    self.scan_devices()
                    self._last_scan = now

                if not self._fds:
                    self._stop_event.wait(0.25)
                    continue

                try:
                    readable, _, _ = select.select(list(self._fds.keys()), [], [], 0.2)
                except (OSError, ValueError):
                    self._prune_bad_fds()
                    continue

                for fd in readable:
                    path = self._fds.get(fd, "")
                    try:
                        chunk = os.read(fd, INPUT_EVENT_SIZE * 16)
                        if chunk:
                            self.feed_bytes(chunk, device=path)
                    except BlockingIOError:
                        continue
                    except OSError:
                        self._drop_fd(fd)
        finally:
            self._close_all()

    def _drop_fd(self, fd: int) -> None:
        path = self._fds.pop(fd, "")
        try:
            os.close(fd)
        except OSError:
            pass
        if path:
            logger.info("Detached evdev keyboard: %s", path)

    def _prune_bad_fds(self) -> None:
        for fd in list(self._fds):
            try:
                os.fstat(fd)
            except OSError:
                self._drop_fd(fd)
