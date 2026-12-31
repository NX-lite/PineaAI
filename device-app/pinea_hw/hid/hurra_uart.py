"""External UART/CDC HID backend (VoltCyclone/Hurra RP2350, KMBox B+, MAKCU, CH9329).

Uses Python stdlib `termios` + `os` directly so zero third-party serial packages
are required on MaixCAM2.
"""

from __future__ import annotations

import glob
import os
import select
import struct
import termios
import threading
import time
from collections.abc import Callable
from typing import Optional, Protocol

from ..safety import EStopActiveError
from .base import (
    HIDBackend,
    button_to_mask,
    char_to_hid,
    check_abort,
    clamp,
    keys_to_hid,
    norm_to_abs_u16,
    norm_to_ch9329_u16,
    wait_or_abort,
)

_BAUD_MAP: dict[int, int] = {
    9600: termios.B9600,
    19200: termios.B19200,
    38400: termios.B38400,
    57600: termios.B57600,
    115200: termios.B115200,
    230400: termios.B230400,
}
if hasattr(termios, "B460800"):
    _BAUD_MAP[460800] = termios.B460800
if hasattr(termios, "B921600"):
    _BAUD_MAP[921600] = termios.B921600


class SerialTransport(Protocol):
    """Minimal serial I/O transport interface."""

    def open(self) -> None: ...
    def close(self) -> None: ...
    def write(self, data: bytes) -> int: ...
    def read(self, size: int = 256, timeout: float = 0.1) -> bytes: ...


class TermiosSerialTransport:
    """POSIX termios serial transport implemented strictly with stdlib os + termios."""

    def __init__(self, port: str, baudrate: int = 115200) -> None:
        self.port = port
        self.baudrate = baudrate
        self._fd: Optional[int] = None

    def open(self) -> None:
        if self._fd is not None:
            return
        fd = os.open(self.port, os.O_RDWR | os.O_NOCTTY | os.O_NONBLOCK)
        try:
            attrs = termios.tcgetattr(fd)
            attrs[0] &= ~(
                termios.IGNBRK
                | termios.BRKINT
                | termios.PARMRK
                | termios.ISTRIP
                | termios.INLCR
                | termios.IGNCR
                | termios.ICRNL
                | termios.IXON
            )
            attrs[1] &= ~termios.OPOST
            attrs[2] &= ~(termios.CSIZE | termios.PARENB | termios.CSTOPB)
            attrs[2] |= termios.CS8 | termios.CREAD | termios.CLOCAL
            attrs[3] &= ~(termios.ECHO | termios.ECHONL | termios.ICANON | termios.ISIG | termios.IEXTEN)
            attrs[6][termios.VMIN] = 0
            attrs[6][termios.VTIME] = 1

            baud_const = _BAUD_MAP.get(self.baudrate, termios.B115200)
            attrs[4] = baud_const
            attrs[5] = baud_const
            termios.tcsetattr(fd, termios.TCSANOW, attrs)
            termios.tcflush(fd, termios.TCIOFLUSH)
        except Exception:
            os.close(fd)
            raise
        self._fd = fd

    def close(self) -> None:
        if self._fd is not None:
            try:
                os.close(self._fd)
            finally:
                self._fd = None

    def write(self, data: bytes) -> int:
        if self._fd is None:
            self.open()
        assert self._fd is not None
        view = memoryview(data)
        total = 0
        deadline = time.monotonic() + 1.0
        while total < len(data):
            try:
                written = os.write(self._fd, view[total:])
                if written <= 0:
                    raise OSError("Zero bytes written to serial port")
                total += written
            except BlockingIOError:
                if time.monotonic() > deadline:
                    raise TimeoutError(f"Serial write timeout on {self.port}")
                select.select([], [self._fd], [], 0.05)
        return total

    def read(self, size: int = 256, timeout: float = 0.1) -> bytes:
        if self._fd is None:
            return b""
        ready, _, _ = select.select([self._fd], [], [], max(0.0, timeout))
        if not ready:
            return b""
        try:
            return os.read(self._fd, size)
        except BlockingIOError:
            return b""


class BinaryV1Protocol:
    """8-byte 0x01 binary protocol for VoltCyclone / Hurra RP2350 USB passthrough."""

    HEADER = 0x01
    CMD_ABS = 0x01
    CMD_REL = 0x02
    CMD_KEY = 0x03
    CMD_RELEASE = 0x04

    @staticmethod
    def encode_abs(x_norm: float, y_norm: float, buttons: int = 0, wheel: int = 0) -> bytes:
        x_u16 = norm_to_abs_u16(x_norm)
        y_u16 = norm_to_abs_u16(y_norm)
        wheel_i8 = int(clamp(wheel, -127, 127))
        return struct.pack(
            "<BBBHHb",
            BinaryV1Protocol.HEADER,
            BinaryV1Protocol.CMD_ABS,
            buttons & 0x07,
            x_u16,
            y_u16,
            wheel_i8,
        )

    @staticmethod
    def encode_rel(dx: int, dy: int, buttons: int = 0, wheel: int = 0) -> bytes:
        dx_i8 = int(clamp(dx, -127, 127))
        dy_i8 = int(clamp(dy, -127, 127))
        wheel_i8 = int(clamp(wheel, -127, 127))
        return struct.pack(
            "<BBBbbbBB",
            BinaryV1Protocol.HEADER,
            BinaryV1Protocol.CMD_REL,
            buttons & 0x07,
            dx_i8,
            dy_i8,
            wheel_i8,
            0,
            0,
        )

    @staticmethod
    def encode_key(modifier: int, keys: list[int]) -> bytes:
        padded = (list(keys) + [0, 0, 0, 0, 0])[:5]
        return struct.pack(
            "<BBBBBBBB",
            BinaryV1Protocol.HEADER,
            BinaryV1Protocol.CMD_KEY,
            modifier & 0xFF,
            padded[0] & 0xFF,
            padded[1] & 0xFF,
            padded[2] & 0xFF,
            padded[3] & 0xFF,
            padded[4] & 0xFF,
        )

    @staticmethod
    def encode_release_all() -> bytes:
        return struct.pack("<BBBBBBBB", BinaryV1Protocol.HEADER, BinaryV1Protocol.CMD_RELEASE, 0, 0, 0, 0, 0, 0)


class KMBoxBProtocol:
    """KMBox B+ ASCII serial command encoder."""

    EOL = "\r\n"

    def encode_moveto(self, x_norm: float, y_norm: float) -> bytes:
        x_u16 = norm_to_abs_u16(x_norm)
        y_u16 = norm_to_abs_u16(y_norm)
        return f"km.moveto({x_u16},{y_u16}){self.EOL}".encode("ascii")

    def encode_move(self, dx: int, dy: int) -> bytes:
        dx_c = int(clamp(dx, -32767, 32767))
        dy_c = int(clamp(dy, -32767, 32767))
        return f"km.move({dx_c},{dy_c}){self.EOL}".encode("ascii")

    def encode_button(self, button: str, down: bool) -> bytes:
        name = button.strip().lower()
        if name not in ("left", "right", "middle"):
            raise ValueError(f"Unsupported KMBox button: {button}")
        val = 1 if down else 0
        return f"km.{name}({val}){self.EOL}".encode("ascii")

    def encode_wheel(self, dy: int) -> bytes:
        dy_c = int(clamp(dy, -127, 127))
        return f"km.wheel({dy_c}){self.EOL}".encode("ascii")

    def encode_keydown(self, usage_id: int) -> bytes:
        return f"km.keydown({int(usage_id)}){self.EOL}".encode("ascii")

    def encode_keyup(self, usage_id: int) -> bytes:
        return f"km.keyup({int(usage_id)}){self.EOL}".encode("ascii")

    def encode_release_all(self) -> bytes:
        return f"km.left(0){self.EOL}km.right(0){self.EOL}km.middle(0){self.EOL}".encode("ascii")


class MakcuProtocol(KMBoxBProtocol):
    """MAKCU serial command encoder (CR-terminated KMBox-compatible text protocol)."""

    EOL = "\r"


class CH9329Protocol:
    """WCH CH9329 UART-to-USB-HID framing protocol (0x57 0xAB + checksum)."""

    HEAD = b"\x57\xAB"
    ADDR = 0x00
    CMD_GET_INFO = 0x01
    CMD_SEND_KB_GENERAL_DATA = 0x02
    CMD_SEND_MS_ABS_DATA = 0x04
    CMD_SEND_MS_REL_DATA = 0x05

    @classmethod
    def build_frame(cls, cmd: int, data: bytes, addr: int = ADDR) -> bytes:
        body = cls.HEAD + bytes([addr & 0xFF, cmd & 0xFF, len(data) & 0xFF]) + data
        checksum = sum(body) & 0xFF
        return body + bytes([checksum])

    @classmethod
    def encode_get_info(cls) -> bytes:
        return cls.build_frame(cls.CMD_GET_INFO, b"")

    @classmethod
    def encode_abs(cls, x_norm: float, y_norm: float, buttons: int = 0, wheel: int = 0) -> bytes:
        x_u16 = norm_to_ch9329_u16(x_norm)
        y_u16 = norm_to_ch9329_u16(y_norm)
        wheel_u8 = int(clamp(wheel, -127, 127)) & 0xFF
        data = struct.pack("<BBHHB", 0x02, buttons & 0x07, x_u16, y_u16, wheel_u8)
        return cls.build_frame(cls.CMD_SEND_MS_ABS_DATA, data)

    @classmethod
    def encode_rel(cls, dx: int, dy: int, buttons: int = 0, wheel: int = 0) -> bytes:
        dx_u8 = int(clamp(dx, -127, 127)) & 0xFF
        dy_u8 = int(clamp(dy, -127, 127)) & 0xFF
        wheel_u8 = int(clamp(wheel, -127, 127)) & 0xFF
        data = bytes([0x01, buttons & 0x07, dx_u8, dy_u8, wheel_u8])
        return cls.build_frame(cls.CMD_SEND_MS_REL_DATA, data)

    @classmethod
    def encode_key(cls, modifier: int, keys: list[int]) -> bytes:
        padded = (list(keys) + [0, 0, 0, 0, 0, 0])[:6]
        data = bytes([modifier & 0xFF, 0x00] + [k & 0xFF for k in padded])
        return cls.build_frame(cls.CMD_SEND_KB_GENERAL_DATA, data)

    @classmethod
    def encode_release_all(cls) -> list[bytes]:
        return [cls.encode_key(0, []), cls.encode_rel(0, 0, buttons=0, wheel=0)]


_MOD_BIT_TO_HID_KEY: dict[int, int] = {
    0x01: 0xE0,  # Left Ctrl
    0x02: 0xE1,  # Left Shift
    0x04: 0xE2,  # Left Alt
    0x08: 0xE3,  # Left Meta
    0x10: 0xE4,  # Right Ctrl
    0x20: 0xE5,  # Right Shift
    0x40: 0xE6,  # Right Alt
    0x80: 0xE7,  # Right Meta
}


class HurraUartBackend(HIDBackend):
    """External RP2350 / CH9329 / KMBox B+ / MAKCU UART HID passthrough backend."""

    name = "hurra_uart"

    def __init__(
        self,
        serial_ports: Optional[list[str]] = None,
        baudrate: int = 115200,
        protocol: str = "auto",
        transport: Optional[SerialTransport] = None,
    ) -> None:
        self._serial_ports = serial_ports or ["/dev/ttyACM0", "/dev/ttyUSB0"]
        self._baudrate = baudrate
        self._configured_protocol = (protocol or "auto").lower()
        self._active_protocol = (
            "binary_v1" if self._configured_protocol == "auto" else self._configured_protocol
        )
        self._transport = transport
        self._last_x = 500.0
        self._last_y = 500.0
        self._buttons = 0

    def _discover_port(self) -> Optional[str]:
        candidates = list(self._serial_ports)
        for pattern in ("/dev/ttyACM*", "/dev/ttyUSB*"):
            for p in sorted(glob.glob(pattern)):
                if p not in candidates:
                    candidates.append(p)
        for p in candidates:
            if os.path.exists(p):
                return p
        return None

    def is_available(self) -> bool:
        if self._transport is not None:
            return True
        return self._discover_port() is not None

    def open(self) -> None:
        if self._transport is None:
            port = self._discover_port()
            if not port:
                raise RuntimeError("No UART/CDC HID serial port found")
            self._transport = TermiosSerialTransport(port, baudrate=self._baudrate)
        self._transport.open()
        if self._configured_protocol == "auto":
            self._active_protocol = self._probe_protocol()
        else:
            self._active_protocol = self._configured_protocol

    def close(self) -> None:
        if self._transport is not None:
            self._transport.close()

    @property
    def active_protocol(self) -> str:
        return self._active_protocol

    def _probe_protocol(self) -> str:
        assert self._transport is not None
        try:
            self._transport.write(CH9329Protocol.encode_get_info())
            resp = self._transport.read(64, timeout=0.05)
            if resp.startswith(CH9329Protocol.HEAD):
                return "ch9329"
            self._transport.write(b"km.version()\r")
            resp = self._transport.read(64, timeout=0.05)
            lower = resp.lower()
            if b"makcu" in lower:
                return "makcu"
            if b"km" in lower:
                return "kmbox_b"
        except Exception:
            pass
        return "binary_v1"

    def _write(self, data: bytes) -> None:
        if self._transport is None:
            self.open()
        assert self._transport is not None
        self._transport.write(data)

    def _send_key_report(self, modifier: int, keys: list[int]) -> None:
        proto = self._active_protocol
        if proto == "binary_v1":
            self._write(BinaryV1Protocol.encode_key(modifier, keys))
        elif proto == "ch9329":
            self._write(CH9329Protocol.encode_key(modifier, keys))
        elif proto in ("kmbox_b", "makcu"):
            enc = MakcuProtocol() if proto == "makcu" else KMBoxBProtocol()
            mod_keys = [k for bit, k in _MOD_BIT_TO_HID_KEY.items() if modifier & bit]
            for k in mod_keys + keys:
                self._write(enc.encode_keydown(k))
            for k in reversed(mod_keys + keys):
                self._write(enc.encode_keyup(k))
        else:
            raise ValueError(f"Unsupported UART HID protocol: {proto}")

    def move_abs(self, x: float, y: float) -> None:
        self._last_x = clamp(float(x), 0.0, 1000.0)
        self._last_y = clamp(float(y), 0.0, 1000.0)
        proto = self._active_protocol
        if proto == "binary_v1":
            self._write(BinaryV1Protocol.encode_abs(self._last_x, self._last_y, buttons=self._buttons))
        elif proto == "ch9329":
            self._write(CH9329Protocol.encode_abs(self._last_x, self._last_y, buttons=self._buttons))
        elif proto in ("kmbox_b", "makcu"):
            enc = MakcuProtocol() if proto == "makcu" else KMBoxBProtocol()
            self._write(enc.encode_moveto(self._last_x, self._last_y))
        else:
            raise ValueError(f"Unsupported UART HID protocol: {proto}")

    def move_rel(self, dx: int, dy: int) -> None:
        proto = self._active_protocol
        if proto == "binary_v1":
            self._write(BinaryV1Protocol.encode_rel(dx, dy, buttons=self._buttons))
        elif proto == "ch9329":
            self._write(CH9329Protocol.encode_rel(dx, dy, buttons=self._buttons))
        elif proto in ("kmbox_b", "makcu"):
            enc = MakcuProtocol() if proto == "makcu" else KMBoxBProtocol()
            self._write(enc.encode_move(dx, dy))
        else:
            raise ValueError(f"Unsupported UART HID protocol: {proto}")

    def mouse_button(
        self,
        button: str,
        down: bool,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        if x is not None and y is not None:
            self.move_abs(x, y)
        mask = button_to_mask(button)
        if down:
            self._buttons |= mask
        else:
            self._buttons &= ~mask

        proto = self._active_protocol
        if proto == "binary_v1":
            self._write(BinaryV1Protocol.encode_abs(self._last_x, self._last_y, buttons=self._buttons))
        elif proto == "ch9329":
            self._write(CH9329Protocol.encode_abs(self._last_x, self._last_y, buttons=self._buttons))
        elif proto in ("kmbox_b", "makcu"):
            enc = MakcuProtocol() if proto == "makcu" else KMBoxBProtocol()
            self._write(enc.encode_button(button, down))
        else:
            raise ValueError(f"Unsupported UART HID protocol: {proto}")

    def click(
        self,
        x: Optional[float] = None,
        y: Optional[float] = None,
        button: str = "left",
    ) -> None:
        self.mouse_button(button, True, x=x, y=y)
        self.mouse_button(button, False, x=x, y=y)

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
        steps = max(1, int(steps))
        self.move_abs(x1, y1)
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self.mouse_button(button, True, x=x1, y=y1)
        for i in range(1, steps + 1):
            if check_abort(should_abort, abort_event):
                raise EStopActiveError("estop_active")
            t = i / float(steps)
            self.move_abs(x1 + (x2 - x1) * t, y1 + (y2 - y1) * t)
            if wait_or_abort(0.005, should_abort, abort_event):
                raise EStopActiveError("estop_active")
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        self.mouse_button(button, False, x=x2, y=y2)

    def scroll(
        self,
        dx: int = 0,
        dy: int = 0,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        if x is not None and y is not None:
            self.move_abs(x, y)
        proto = self._active_protocol
        if proto == "binary_v1":
            self._write(
                BinaryV1Protocol.encode_abs(self._last_x, self._last_y, buttons=self._buttons, wheel=dy)
            )
        elif proto == "ch9329":
            self._write(
                CH9329Protocol.encode_abs(self._last_x, self._last_y, buttons=self._buttons, wheel=dy)
            )
        elif proto in ("kmbox_b", "makcu"):
            enc = MakcuProtocol() if proto == "makcu" else KMBoxBProtocol()
            self._write(enc.encode_wheel(dy))
        else:
            raise ValueError(f"Unsupported UART HID protocol: {proto}")

    def type_text(
        self,
        text: str,
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        for ch in text:
            if check_abort(should_abort, abort_event):
                raise EStopActiveError("estop_active")
            mapped = char_to_hid(ch)
            if mapped is None:
                continue
            mod, usage = mapped
            self._send_key_report(mod, [usage])
            if self._active_protocol in ("binary_v1", "ch9329"):
                self._send_key_report(0, [])

    def hotkey(self, keys: list[str]) -> None:
        mod, usages = keys_to_hid(keys)
        self._send_key_report(mod, usages)
        if self._active_protocol in ("binary_v1", "ch9329"):
            self._send_key_report(0, [])

    def release_all(self) -> None:
        self._buttons = 0
        proto = self._active_protocol
        if proto == "binary_v1":
            self._write(BinaryV1Protocol.encode_release_all())
        elif proto == "ch9329":
            for frame in CH9329Protocol.encode_release_all():
                self._write(frame)
        elif proto in ("kmbox_b", "makcu"):
            enc = MakcuProtocol() if proto == "makcu" else KMBoxBProtocol()
            self._write(enc.encode_release_all())
