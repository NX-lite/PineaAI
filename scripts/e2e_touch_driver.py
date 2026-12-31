#!/usr/bin/env python3
"""Inject real Linux kernel multi-touch events into /dev/input/event* on MaixCAM2/PineaCAM.

Builds 64-bit aarch64 Linux ``struct input_event`` (24-byte ``<qqHHi``) packets for
Multi-Touch Protocol Type B (default) or Type A, maps 640x480 landscape UI coordinates
to the 480x640 portrait touch controller, and provides tap, hold, sequence, device
inspection, raw calibration, and framebuffer snapshot commands.
"""

from __future__ import annotations

import argparse
import dataclasses
import fcntl
import json
import os
import struct
import sys
import time
import zlib
from pathlib import Path
from typing import Any, Dict, Iterable, List, Optional, Sequence, Tuple

# ---------------------------------------------------------------------------
# Linux input_event & Multi-Touch Protocol Constants (64-bit aarch64)
# ---------------------------------------------------------------------------

INPUT_EVENT_FORMAT = "<qqHHi"
INPUT_EVENT_SIZE = struct.calcsize(INPUT_EVENT_FORMAT)  # 24 bytes

EV_SYN = 0x00
EV_KEY = 0x01
EV_ABS = 0x03

SYN_REPORT = 0x00
SYN_MT_REPORT = 0x02

BTN_TOUCH = 0x14A

ABS_X = 0x00
ABS_Y = 0x01
ABS_PRESSURE = 0x18
ABS_MT_SLOT = 0x2F
ABS_MT_TOUCH_MAJOR = 0x30
ABS_MT_POSITION_X = 0x35
ABS_MT_POSITION_Y = 0x36
ABS_MT_TRACKING_ID = 0x39
ABS_MT_PRESSURE = 0x3A

DEFAULT_DEVICE = "/dev/input/event1"
DEFAULT_FB_DEVICE = "/dev/fb0"
DEFAULT_UI_W = 640
DEFAULT_UI_H = 480
DEFAULT_RAW_W = 480
DEFAULT_RAW_H = 640

# ioctl helpers (asm-generic/ioctl.h)
_IOC_WRITE = 1
_IOC_READ = 2


def _ioc(direction: int, ioc_type: int, nr: int, size: int) -> int:
    return (direction << 30) | (size << 16) | (ioc_type << 8) | nr


def _eviocgname(length: int) -> int:
    return _ioc(_IOC_READ, ord("E"), 0x06, length)


def _eviocgabs(abs_code: int) -> int:
    return _ioc(_IOC_READ, ord("E"), 0x40 + abs_code, 24)


def _eviocgbit(ev_type: int, length: int) -> int:
    return _ioc(_IOC_READ, ord("E"), 0x20 + ev_type, length)


FBIOGET_VSCREENINFO = 0x4600
FBIOGET_FSCREENINFO = 0x4602

VALID_MAPPINGS = ("auto", "cw90", "ccw90", "none", "flip", "cw90_flip", "transpose")
ROTATION_TO_MAPPING = {
    0: "none",
    90: "cw90",
    180: "flip",
    270: "ccw90",
}


@dataclasses.dataclass(frozen=True)
class AbsAxisInfo:
    """Linux input_absinfo fields for an EV_ABS axis."""

    value: int
    minimum: int
    maximum: int
    fuzz: int
    flat: int
    resolution: int


@dataclasses.dataclass(frozen=True)
class DeviceCaps:
    """Non-intrusive capability snapshot from /dev/input/event* ioctls."""

    device: str
    name: str
    supports_mt_type_b: bool
    supports_btn_touch: bool
    abs_axes: Dict[str, AbsAxisInfo]


def _clamp(value: int, low: int, high: int) -> int:
    return max(low, min(high, value))


def _scale_coord(val: int, src_dim: int, dst_dim: int) -> int:
    if src_dim <= 1 or dst_dim <= 1:
        return 0
    if src_dim == dst_dim:
        return _clamp(int(val), 0, dst_dim - 1)
    scaled = int(round(val * (dst_dim - 1) / (src_dim - 1)))
    return _clamp(scaled, 0, dst_dim - 1)


def resolve_mapping(
    mapping: str = "auto",
    rotation: Optional[int] = None,
    *,
    raw_w: int = DEFAULT_RAW_W,
    raw_h: int = DEFAULT_RAW_H,
    ui_w: int = DEFAULT_UI_W,
    ui_h: int = DEFAULT_UI_H,
    device: Optional[str] = None,
) -> str:
    """Resolve explicit rotation/mapping or infer orientation from geometry and device caps."""
    if rotation is not None:
        if rotation not in ROTATION_TO_MAPPING:
            raise ValueError(f"Unsupported rotation {rotation}; expected 0, 90, 180, or 270")
        return ROTATION_TO_MAPPING[rotation]

    norm = mapping.strip().lower()
    if norm not in VALID_MAPPINGS:
        raise ValueError(f"Unsupported mapping {mapping!r}; expected one of {VALID_MAPPINGS}")

    if norm != "auto":
        return norm

    env_override = os.environ.get("PINEA_TOUCH_MAPPING", "").strip().lower()
    if env_override and env_override != "auto" and env_override in VALID_MAPPINGS:
        return env_override

    eff_raw_w, eff_raw_h = raw_w, raw_h
    if device and os.path.exists(device):
        try:
            caps = query_device_caps(device)
            ax_x = caps.abs_axes.get("ABS_MT_POSITION_X") or caps.abs_axes.get("ABS_X")
            ax_y = caps.abs_axes.get("ABS_MT_POSITION_Y") or caps.abs_axes.get("ABS_Y")
            if ax_x and ax_y and ax_x.maximum > 0 and ax_y.maximum > 0:
                eff_raw_w = ax_x.maximum if ax_x.maximum in (480, 640) else ax_x.maximum + 1
                eff_raw_h = ax_y.maximum if ax_y.maximum in (480, 640) else ax_y.maximum + 1
        except OSError:
            pass

    if (ui_w > ui_h) != (eff_raw_w > eff_raw_h):
        return "cw90"
    return "none"


def map_coords(
    lx: int,
    ly: int,
    *,
    mapping: str = "cw90",
    rotation: Optional[int] = None,
    ui_w: int = DEFAULT_UI_W,
    ui_h: int = DEFAULT_UI_H,
    raw_w: int = DEFAULT_RAW_W,
    raw_h: int = DEFAULT_RAW_H,
    device: Optional[str] = None,
) -> Tuple[int, int]:
    """Map logical UI coordinates (lx, ly) to raw touch controller coordinates (raw_x, raw_y).

    Supported mappings for 640x480 landscape -> 480x640 portrait:
      - cw90 (rotation=90):   raw_x = (raw_w - 1) - ly, raw_y = lx
      - ccw90 (rotation=270): raw_x = ly,               raw_y = (raw_h - 1) - lx
      - flip (rotation=180):  raw_x = (raw_w - 1) - sx, raw_y = (raw_h - 1) - sy
      - none (rotation=0):    raw_x = sx,               raw_y = sy
      - cw90_flip:            raw_x = (raw_w - 1) - ly, raw_y = (raw_h - 1) - lx
      - transpose:            raw_x = ly,               raw_y = lx
    """
    eff_mapping = resolve_mapping(
        mapping=mapping,
        rotation=rotation,
        raw_w=raw_w,
        raw_h=raw_h,
        ui_w=ui_w,
        ui_h=ui_h,
        device=device,
    )
    clx = _clamp(int(lx), 0, max(0, ui_w - 1))
    cly = _clamp(int(ly), 0, max(0, ui_h - 1))

    if eff_mapping == "cw90":
        rx = (raw_w - 1) - _scale_coord(cly, ui_h, raw_w)
        ry = _scale_coord(clx, ui_w, raw_h)
    elif eff_mapping == "ccw90":
        rx = _scale_coord(cly, ui_h, raw_w)
        ry = (raw_h - 1) - _scale_coord(clx, ui_w, raw_h)
    elif eff_mapping == "flip":
        rx = (raw_w - 1) - _scale_coord(clx, ui_w, raw_w)
        ry = (raw_h - 1) - _scale_coord(cly, ui_h, raw_h)
    elif eff_mapping == "none":
        rx = _scale_coord(clx, ui_w, raw_w)
        ry = _scale_coord(cly, ui_h, raw_h)
    elif eff_mapping == "cw90_flip":
        rx = (raw_w - 1) - _scale_coord(cly, ui_h, raw_w)
        ry = (raw_h - 1) - _scale_coord(clx, ui_w, raw_h)
    elif eff_mapping == "transpose":
        rx = _scale_coord(cly, ui_h, raw_w)
        ry = _scale_coord(clx, ui_w, raw_h)
    else:
        raise ValueError(f"Unhandled mapping: {eff_mapping!r}")

    return _clamp(rx, 0, max(0, raw_w - 1)), _clamp(ry, 0, max(0, raw_h - 1))


def split_timestamp(timestamp: Optional[float] = None) -> Tuple[int, int]:
    """Convert floating epoch seconds to (tv_sec, tv_usec) without microsecond overflow."""
    ts = time.time() if timestamp is None else float(timestamp)
    sec = int(ts)
    usec = int(round((ts - sec) * 1_000_000))
    if usec >= 1_000_000:
        sec += 1
        usec -= 1_000_000
    elif usec < 0:
        sec -= 1
        usec += 1_000_000
    return sec, usec


def build_input_event(
    event_type: int,
    code: int,
    value: int,
    timestamp: Optional[float] = None,
) -> bytes:
    """Pack a single 24-byte 64-bit Linux ``struct input_event`` packet."""
    tv_sec, tv_usec = split_timestamp(timestamp)
    return struct.pack(INPUT_EVENT_FORMAT, tv_sec, tv_usec, event_type, code, int(value))


def unpack_input_event(packet: bytes) -> Tuple[int, int, int, int, int]:
    """Unpack a 24-byte Linux ``struct input_event`` packet."""
    if len(packet) != INPUT_EVENT_SIZE:
        raise ValueError(f"Expected {INPUT_EVENT_SIZE} bytes, got {len(packet)}")
    return struct.unpack(INPUT_EVENT_FORMAT, packet)


def build_touch_down_packets(
    raw_x: int,
    raw_y: int,
    *,
    slot: int = 0,
    tracking_id: int = 1,
    touch_major: int = 20,
    type_a: bool = False,
    include_single_touch: bool = False,
    timestamp: Optional[float] = None,
) -> bytes:
    """Build packed input_event bytes for finger down + SYN_REPORT."""
    ts = time.time() if timestamp is None else float(timestamp)
    events: List[Tuple[int, int, int]] = []
    if type_a:
        events.extend(
            [
                (EV_ABS, ABS_MT_TRACKING_ID, tracking_id),
                (EV_ABS, ABS_MT_POSITION_X, raw_x),
                (EV_ABS, ABS_MT_POSITION_Y, raw_y),
                (EV_ABS, ABS_MT_TOUCH_MAJOR, touch_major),
                (EV_SYN, SYN_MT_REPORT, 0),
                (EV_KEY, BTN_TOUCH, 1),
            ]
        )
    else:
        events.extend(
            [
                (EV_ABS, ABS_MT_SLOT, slot),
                (EV_ABS, ABS_MT_TRACKING_ID, tracking_id),
                (EV_ABS, ABS_MT_POSITION_X, raw_x),
                (EV_ABS, ABS_MT_POSITION_Y, raw_y),
                (EV_ABS, ABS_MT_TOUCH_MAJOR, touch_major),
                (EV_KEY, BTN_TOUCH, 1),
            ]
        )
    if include_single_touch:
        events.extend([(EV_ABS, ABS_X, raw_x), (EV_ABS, ABS_Y, raw_y)])
    events.append((EV_SYN, SYN_REPORT, 0))
    return b"".join(build_input_event(et, ec, ev, ts) for et, ec, ev in events)


def build_touch_move_packets(
    raw_x: int,
    raw_y: int,
    *,
    slot: int = 0,
    tracking_id: int = 1,
    touch_major: int = 20,
    type_a: bool = False,
    include_single_touch: bool = False,
    timestamp: Optional[float] = None,
) -> bytes:
    """Build packed input_event bytes for finger move/update + SYN_REPORT."""
    ts = time.time() if timestamp is None else float(timestamp)
    events: List[Tuple[int, int, int]] = []
    if type_a:
        events.extend(
            [
                (EV_ABS, ABS_MT_TRACKING_ID, tracking_id),
                (EV_ABS, ABS_MT_POSITION_X, raw_x),
                (EV_ABS, ABS_MT_POSITION_Y, raw_y),
                (EV_ABS, ABS_MT_TOUCH_MAJOR, touch_major),
                (EV_SYN, SYN_MT_REPORT, 0),
            ]
        )
    else:
        events.extend(
            [
                (EV_ABS, ABS_MT_SLOT, slot),
                (EV_ABS, ABS_MT_POSITION_X, raw_x),
                (EV_ABS, ABS_MT_POSITION_Y, raw_y),
                (EV_ABS, ABS_MT_TOUCH_MAJOR, touch_major),
            ]
        )
    if include_single_touch:
        events.extend([(EV_ABS, ABS_X, raw_x), (EV_ABS, ABS_Y, raw_y)])
    events.append((EV_SYN, SYN_REPORT, 0))
    return b"".join(build_input_event(et, ec, ev, ts) for et, ec, ev in events)


def build_touch_up_packets(
    *,
    slot: int = 0,
    type_a: bool = False,
    timestamp: Optional[float] = None,
) -> bytes:
    """Build packed input_event bytes for finger release + SYN_REPORT."""
    ts = time.time() if timestamp is None else float(timestamp)
    if type_a:
        events = [
            (EV_KEY, BTN_TOUCH, 0),
            (EV_SYN, SYN_MT_REPORT, 0),
            (EV_SYN, SYN_REPORT, 0),
        ]
    else:
        events = [
            (EV_ABS, ABS_MT_SLOT, slot),
            (EV_ABS, ABS_MT_TRACKING_ID, -1),
            (EV_KEY, BTN_TOUCH, 0),
            (EV_SYN, SYN_REPORT, 0),
        ]
    return b"".join(build_input_event(et, ec, ev, ts) for et, ec, ev in events)


class EvdevTouchWriter:
    """Writes synthesized touch packets directly to a Linux /dev/input/event* device."""

    def __init__(
        self,
        device: str = DEFAULT_DEVICE,
        *,
        slot: int = 0,
        touch_major: int = 20,
        type_a: bool = False,
        include_single_touch: bool = False,
        dry_run: bool = False,
        start_tracking_id: int = 1,
    ) -> None:
        self.device = device
        self.slot = slot
        self.touch_major = touch_major
        self.type_a = type_a
        self.include_single_touch = include_single_touch
        self.dry_run = dry_run
        self._next_tracking_id = max(1, int(start_tracking_id))
        self._fd: Optional[int] = None
        self.bytes_written = 0
        self.events_written = 0

    def __enter__(self) -> "EvdevTouchWriter":
        if not self.dry_run:
            self._fd = os.open(self.device, os.O_WRONLY)
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        if self._fd is not None:
            try:
                os.close(self._fd)
            finally:
                self._fd = None

    def _emit(self, payload: bytes) -> None:
        self.bytes_written += len(payload)
        self.events_written += len(payload) // INPUT_EVENT_SIZE
        if self.dry_run:
            return
        if self._fd is None:
            raise RuntimeError("EvdevTouchWriter must be used inside a context manager")
        view = memoryview(payload)
        offset = 0
        while offset < len(payload):
            written = os.write(self._fd, view[offset:])
            if written <= 0:
                raise OSError("Short write to input device")
            offset += written

    def tap_raw(self, raw_x: int, raw_y: int, hold_ms: float = 80.0) -> int:
        """Perform a tap (down -> hold -> up) at raw controller coordinates."""
        tid = self._next_tracking_id
        self._next_tracking_id += 1
        self._emit(
            build_touch_down_packets(
                raw_x,
                raw_y,
                slot=self.slot,
                tracking_id=tid,
                touch_major=self.touch_major,
                type_a=self.type_a,
                include_single_touch=self.include_single_touch,
            )
        )
        if hold_ms > 0:
            time.sleep(hold_ms / 1000.0)
        self._emit(build_touch_up_packets(slot=self.slot, type_a=self.type_a))
        return tid

    def hold_raw(
        self,
        raw_x: int,
        raw_y: int,
        duration_s: float = 1.2,
        keepalive_ms: float = 0.0,
    ) -> int:
        """Hold a touch point for duration_s seconds, then release."""
        tid = self._next_tracking_id
        self._next_tracking_id += 1
        self._emit(
            build_touch_down_packets(
                raw_x,
                raw_y,
                slot=self.slot,
                tracking_id=tid,
                touch_major=self.touch_major,
                type_a=self.type_a,
                include_single_touch=self.include_single_touch,
            )
        )
        end_ts = time.monotonic() + max(0.0, float(duration_s))
        if keepalive_ms > 0:
            step = keepalive_ms / 1000.0
            while True:
                remaining = end_ts - time.monotonic()
                if remaining <= 0:
                    break
                time.sleep(min(step, remaining))
                if time.monotonic() < end_ts:
                    self._emit(
                        build_touch_move_packets(
                            raw_x,
                            raw_y,
                            slot=self.slot,
                            tracking_id=tid,
                            touch_major=self.touch_major,
                            type_a=self.type_a,
                            include_single_touch=self.include_single_touch,
                        )
                    )
        else:
            remaining = end_ts - time.monotonic()
            if remaining > 0:
                time.sleep(remaining)
        self._emit(build_touch_up_packets(slot=self.slot, type_a=self.type_a))
        return tid

    def swipe_raw(
        self,
        x1: int,
        y1: int,
        x2: int,
        y2: int,
        duration_ms: float = 250.0,
        steps: int = 12,
    ) -> int:
        """Perform a linear swipe from (x1, y1) to (x2, y2) in raw coordinates."""
        tid = self._next_tracking_id
        self._next_tracking_id += 1
        steps = max(2, int(steps))
        step_sleep = max(0.0, duration_ms / 1000.0) / steps
        self._emit(
            build_touch_down_packets(
                x1,
                y1,
                slot=self.slot,
                tracking_id=tid,
                touch_major=self.touch_major,
                type_a=self.type_a,
                include_single_touch=self.include_single_touch,
            )
        )
        for i in range(1, steps + 1):
            if step_sleep > 0:
                time.sleep(step_sleep)
            t = i / steps
            cx = int(round(x1 + (x2 - x1) * t))
            cy = int(round(y1 + (y2 - y1) * t))
            self._emit(
                build_touch_move_packets(
                    cx,
                    cy,
                    slot=self.slot,
                    tracking_id=tid,
                    touch_major=self.touch_major,
                    type_a=self.type_a,
                    include_single_touch=self.include_single_touch,
                )
            )
        self._emit(build_touch_up_packets(slot=self.slot, type_a=self.type_a))
        return tid


def _test_bit(bitmask: bytes, bit: int) -> bool:
    byte_idx = bit // 8
    if byte_idx >= len(bitmask):
        return False
    return bool(bitmask[byte_idx] & (1 << (bit % 8)))


def query_device_caps(device: str = DEFAULT_DEVICE) -> DeviceCaps:
    """Query evdev device name, ABS axis ranges, and MT capabilities via read-only ioctls."""
    fd = os.open(device, os.O_RDONLY | os.O_NONBLOCK)
    try:
        name_buf = bytearray(256)
        try:
            fcntl.ioctl(fd, _eviocgname(len(name_buf)), name_buf, True)
            name = name_buf.split(b"\x00", 1)[0].decode("utf-8", errors="replace")
        except OSError:
            name = ""

        key_bits = bytearray(96)
        supports_btn_touch = False
        try:
            fcntl.ioctl(fd, _eviocgbit(EV_KEY, len(key_bits)), key_bits, True)
            supports_btn_touch = _test_bit(bytes(key_bits), BTN_TOUCH)
        except OSError:
            pass

        abs_bits = bytearray(8)
        try:
            fcntl.ioctl(fd, _eviocgbit(EV_ABS, len(abs_bits)), abs_bits, True)
        except OSError:
            abs_bits = bytearray(8)

        axes_to_check = (
            ("ABS_X", ABS_X),
            ("ABS_Y", ABS_Y),
            ("ABS_MT_SLOT", ABS_MT_SLOT),
            ("ABS_MT_TOUCH_MAJOR", ABS_MT_TOUCH_MAJOR),
            ("ABS_MT_POSITION_X", ABS_MT_POSITION_X),
            ("ABS_MT_POSITION_Y", ABS_MT_POSITION_Y),
            ("ABS_MT_TRACKING_ID", ABS_MT_TRACKING_ID),
        )
        abs_axes: Dict[str, AbsAxisInfo] = {}
        for label, code in axes_to_check:
            if not _test_bit(bytes(abs_bits), code):
                continue
            abs_buf = bytearray(24)
            try:
                fcntl.ioctl(fd, _eviocgabs(code), abs_buf, True)
                vals = struct.unpack("<6i", abs_buf)
                abs_axes[label] = AbsAxisInfo(*vals)
            except OSError:
                continue

        supports_mt_type_b = "ABS_MT_SLOT" in abs_axes and "ABS_MT_TRACKING_ID" in abs_axes
        return DeviceCaps(
            device=device,
            name=name,
            supports_mt_type_b=supports_mt_type_b,
            supports_btn_touch=supports_btn_touch,
            abs_axes=abs_axes,
        )
    finally:
        os.close(fd)


def find_device_holders(device: str) -> List[Tuple[int, str]]:
    """Inspect /proc/*/fd to list processes currently holding the target device open."""
    holders: List[Tuple[int, str]] = []
    proc_root = Path("/proc")
    if not proc_root.is_dir():
        return holders
    target = os.path.realpath(device)
    self_pid = os.getpid()
    for entry in proc_root.iterdir():
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        if pid == self_pid:
            continue
        fd_dir = entry / "fd"
        try:
            for fd_link in fd_dir.iterdir():
                try:
                    if os.path.realpath(str(fd_link)) == target:
                        cmdline = (
                            (entry / "cmdline")
                            .read_bytes()
                            .replace(b"\x00", b" ")
                            .decode("utf-8", errors="replace")
                            .strip()
                        )
                        holders.append((pid, cmdline or entry.name))
                        break
                except OSError:
                    continue
        except OSError:
            continue
    return holders


def _write_png_rgb(path: Path, width: int, height: int, rgb_bytes: bytes) -> None:
    """Write an RGB888 buffer to PNG using PIL when present or stdlib zlib fallback."""
    try:
        from PIL import Image  # type: ignore

        img = Image.frombytes("RGB", (width, height), rgb_bytes)
        img.save(path, format="PNG")
        return
    except ImportError:
        pass

    def chunk(tag: bytes, data: bytes) -> bytes:
        crc = zlib.crc32(tag + data) & 0xFFFFFFFF
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", crc)

    stride = width * 3
    raw_rows = bytearray()
    for y in range(height):
        raw_rows.append(0)
        start = y * stride
        raw_rows.extend(rgb_bytes[start : start + stride])

    ihdr = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    idat = zlib.compress(bytes(raw_rows), level=6)
    png_data = (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", ihdr)
        + chunk(b"IDAT", idat)
        + chunk(b"IEND", b"")
    )
    path.write_bytes(png_data)


def _rotate_rgb(
    rgb: bytes,
    width: int,
    height: int,
    rotate_deg: int,
) -> Tuple[int, int, bytes]:
    """Rotate RGB888 buffer clockwise by 0, 90, 180, or 270 degrees."""
    deg = rotate_deg % 360
    if deg == 0:
        return width, height, rgb
    try:
        from PIL import Image  # type: ignore

        img = Image.frombytes("RGB", (width, height), rgb)
        if deg == 90:
            img = img.transpose(Image.Transpose.ROTATE_270)
        elif deg == 180:
            img = img.transpose(Image.Transpose.ROTATE_180)
        elif deg == 270:
            img = img.transpose(Image.Transpose.ROTATE_90)
        return img.width, img.height, img.tobytes()
    except ImportError:
        pass

    out = bytearray(width * height * 3)
    if deg == 90:
        new_w, new_h = height, width
        for y in range(height):
            for x in range(width):
                nx = height - 1 - y
                ny = x
                src = (y * width + x) * 3
                dst = (ny * new_w + nx) * 3
                out[dst : dst + 3] = rgb[src : src + 3]
        return new_w, new_h, bytes(out)
    if deg == 270:
        new_w, new_h = height, width
        for y in range(height):
            for x in range(width):
                nx = y
                ny = width - 1 - x
                src = (y * width + x) * 3
                dst = (ny * new_w + nx) * 3
                out[dst : dst + 3] = rgb[src : src + 3]
        return new_w, new_h, bytes(out)
    if deg == 180:
        for y in range(height):
            for x in range(width):
                nx = width - 1 - x
                ny = height - 1 - y
                src = (y * width + x) * 3
                dst = (ny * width + nx) * 3
                out[dst : dst + 3] = rgb[src : src + 3]
        return width, height, bytes(out)
    raise ValueError(f"Unsupported rotation angle: {rotate_deg}")


def read_framebuffer_to_png(
    output_png: str,
    *,
    fb_device: str = DEFAULT_FB_DEVICE,
    fb_rotate: str = "auto",
    ui_w: int = DEFAULT_UI_W,
    ui_h: int = DEFAULT_UI_H,
) -> Dict[str, Any]:
    """Capture /dev/fb0 raw framebuffer and write an RGB PNG snapshot."""
    fd = os.open(fb_device, os.O_RDONLY)
    try:
        vinfo = bytearray(160)
        fcntl.ioctl(fd, FBIOGET_VSCREENINFO, vinfo, True)
        xres, yres, _xv, _yv, xoff, yoff, bpp, _gray = struct.unpack_from("<8I", vinfo, 0)
        r_off, r_len, _ = struct.unpack_from("<3I", vinfo, 32)
        g_off, g_len, _ = struct.unpack_from("<3I", vinfo, 44)
        b_off, b_len, _ = struct.unpack_from("<3I", vinfo, 56)

        finfo = bytearray(80)
        line_length = 0
        try:
            fcntl.ioctl(fd, FBIOGET_FSCREENINFO, finfo, True)
            # On 64-bit Linux fb_fix_screeninfo, __u32 line_length sits at byte offset 48.
            line_length = struct.unpack_from("<I", finfo, 48)[0]
        except OSError:
            pass

        bytes_pp = max(1, bpp // 8)
        stride = line_length if line_length >= xres * bytes_pp else xres * bytes_pp
        offset_bytes = yoff * stride + xoff * bytes_pp
        total_bytes = stride * yres
        os.lseek(fd, offset_bytes, os.SEEK_SET)
        raw = os.read(fd, total_bytes)
    finally:
        os.close(fd)

    if len(raw) < stride * yres:
        raise RuntimeError(f"Short framebuffer read: got {len(raw)} bytes, expected {stride * yres}")

    rgb = bytearray(xres * yres * 3)
    if bpp == 32:
        r_byte = (r_off // 8) if r_len == 8 else 2
        g_byte = (g_off // 8) if g_len == 8 else 1
        b_byte = (b_off // 8) if b_len == 8 else 0
        out_idx = 0
        for y in range(yres):
            row_start = y * stride
            for x in range(xres):
                px = row_start + x * 4
                rgb[out_idx] = raw[px + r_byte]
                rgb[out_idx + 1] = raw[px + g_byte]
                rgb[out_idx + 2] = raw[px + b_byte]
                out_idx += 3
    elif bpp == 24:
        r_byte = (r_off // 8) if r_len == 8 else 2
        g_byte = (g_off // 8) if g_len == 8 else 1
        b_byte = (b_off // 8) if b_len == 8 else 0
        out_idx = 0
        for y in range(yres):
            row_start = y * stride
            for x in range(xres):
                px = row_start + x * 3
                rgb[out_idx] = raw[px + r_byte]
                rgb[out_idx + 1] = raw[px + g_byte]
                rgb[out_idx + 2] = raw[px + b_byte]
                out_idx += 3
    elif bpp == 16:
        out_idx = 0
        for y in range(yres):
            row_start = y * stride
            for x in range(xres):
                val = struct.unpack_from("<H", raw, row_start + x * 2)[0]
                rgb[out_idx] = ((val >> 11) & 0x1F) * 255 // 31
                rgb[out_idx + 1] = ((val >> 5) & 0x3F) * 255 // 63
                rgb[out_idx + 2] = (val & 0x1F) * 255 // 31
                out_idx += 3
    else:
        raise ValueError(f"Unsupported framebuffer depth: {bpp} bpp")

    if fb_rotate == "auto":
        deg = 90 if (xres < yres and ui_w > ui_h) else 0
    else:
        deg = int(fb_rotate)

    out_w, out_h, rotated = _rotate_rgb(bytes(rgb), xres, yres, deg)
    out_path = Path(output_png)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    _write_png_rgb(out_path, out_w, out_h, rotated)
    return {
        "fb_device": fb_device,
        "fb_size": [xres, yres],
        "bpp": bpp,
        "rotated_cw_deg": deg,
        "output_size": [out_w, out_h],
        "output_png": str(out_path),
    }


def run_sequence(
    steps: Sequence[Dict[str, Any]],
    *,
    writer: EvdevTouchWriter,
    mapping: str,
    rotation: Optional[int],
    ui_w: int,
    ui_h: int,
    raw_w: int,
    raw_h: int,
) -> List[Dict[str, Any]]:
    """Execute a JSON list of tap, hold, swipe, and sleep steps."""
    results: List[Dict[str, Any]] = []
    for idx, step in enumerate(steps):
        if not isinstance(step, dict):
            raise ValueError(f"Sequence step {idx} must be a JSON object")
        action = str(step.get("action") or "").strip().lower()
        if not action:
            if "tap" in step:
                action = "tap"
            elif "hold" in step:
                action = "hold"
            elif "sleep" in step or "ms" in step or "s" in step:
                action = "sleep"

        if action == "sleep":
            dur_s = float(step["s"]) if "s" in step else float(step.get("ms", 100)) / 1000.0
            if dur_s > 0:
                time.sleep(dur_s)
            results.append({"step": idx, "action": "sleep", "duration_s": dur_s})
            continue

        if action in ("tap", "hold"):
            coords = step.get(action)
            if isinstance(coords, (list, tuple)) and len(coords) >= 2:
                lx, ly = int(coords[0]), int(coords[1])
            else:
                lx, ly = int(step["x"]), int(step["y"])
            rx, ry = map_coords(
                lx,
                ly,
                mapping=mapping,
                rotation=rotation,
                ui_w=ui_w,
                ui_h=ui_h,
                raw_w=raw_w,
                raw_h=raw_h,
                device=writer.device,
            )
            if action == "tap":
                hold_ms = float(step.get("hold_ms", 80.0))
                tid = writer.tap_raw(rx, ry, hold_ms=hold_ms)
                results.append(
                    {
                        "step": idx,
                        "action": "tap",
                        "ui": [lx, ly],
                        "raw": [rx, ry],
                        "hold_ms": hold_ms,
                        "tracking_id": tid,
                    }
                )
            else:
                dur_s = (
                    float(step["duration_s"])
                    if "duration_s" in step
                    else float(step.get("duration_ms", 1200)) / 1000.0
                )
                keepalive_ms = float(step.get("keepalive_ms", 0.0))
                tid = writer.hold_raw(rx, ry, duration_s=dur_s, keepalive_ms=keepalive_ms)
                results.append(
                    {
                        "step": idx,
                        "action": "hold",
                        "ui": [lx, ly],
                        "raw": [rx, ry],
                        "duration_s": dur_s,
                        "tracking_id": tid,
                    }
                )
            post_sleep_ms = float(step.get("sleep_ms", 0.0))
            if post_sleep_ms > 0:
                time.sleep(post_sleep_ms / 1000.0)
            continue

        if action == "swipe":
            x1, y1 = int(step["x1"]), int(step["y1"])
            x2, y2 = int(step["x2"]), int(step["y2"])
            rx1, ry1 = map_coords(
                x1,
                y1,
                mapping=mapping,
                rotation=rotation,
                ui_w=ui_w,
                ui_h=ui_h,
                raw_w=raw_w,
                raw_h=raw_h,
                device=writer.device,
            )
            rx2, ry2 = map_coords(
                x2,
                y2,
                mapping=mapping,
                rotation=rotation,
                ui_w=ui_w,
                ui_h=ui_h,
                raw_w=raw_w,
                raw_h=raw_h,
                device=writer.device,
            )
            dur_ms = float(step.get("duration_ms", 250.0))
            n_steps = int(step.get("steps", 12))
            tid = writer.swipe_raw(rx1, ry1, rx2, ry2, duration_ms=dur_ms, steps=n_steps)
            results.append(
                {
                    "step": idx,
                    "action": "swipe",
                    "ui_from": [x1, y1],
                    "ui_to": [x2, y2],
                    "raw_from": [rx1, ry1],
                    "raw_to": [rx2, ry2],
                    "duration_ms": dur_ms,
                    "tracking_id": tid,
                }
            )
            continue

        raise ValueError(f"Unknown sequence action at step {idx}: {action!r}")
    return results


def _calibrate_raw(args: argparse.Namespace) -> Dict[str, Any]:
    """Probe maix.touchscreen directly when no UI process holds the touch device."""
    holders = find_device_holders(args.device)
    if holders and not args.force:
        raise RuntimeError(
            f"Refusing calibrate-raw while {args.device} is held by {holders}. "
            "Stop main.py first or pass --force."
        )

    from maix import touchscreen  # type: ignore

    ts = touchscreen.TouchScreen()
    if args.interactive:
        samples: List[Dict[str, Any]] = []
        deadline = time.monotonic() + float(args.timeout_s)
        while time.monotonic() < deadline:
            tx, ty, pressed = ts.read()
            if pressed:
                samples.append({"tx": int(tx), "ty": int(ty), "pressed": bool(pressed)})
                if len(samples) >= args.max_samples:
                    break
            time.sleep(0.02)
        return {"mode": "interactive", "samples": samples}

    # Inject a known asymmetric raw point to identify exact maix.touchscreen orientation.
    probe_rx, probe_ry = 111, 222
    observed: Optional[Tuple[int, int, bool]] = None
    with EvdevTouchWriter(
        args.device,
        slot=args.slot,
        touch_major=args.touch_major,
        type_a=args.type_a,
        include_single_touch=args.with_single_touch,
    ) as writer:
        writer._emit(
            build_touch_down_packets(
                probe_rx,
                probe_ry,
                slot=args.slot,
                tracking_id=1,
                touch_major=args.touch_major,
                type_a=args.type_a,
                include_single_touch=args.with_single_touch,
            )
        )
        deadline = time.monotonic() + 0.5
        while time.monotonic() < deadline:
            tx, ty, pressed = ts.read()
            if pressed:
                observed = (int(tx), int(ty), bool(pressed))
                break
            time.sleep(0.01)
        writer._emit(build_touch_up_packets(slot=args.slot, type_a=args.type_a))

    matched: List[str] = []
    if observed is not None:
        ox, oy, _ = observed
        for cand in ("cw90", "ccw90", "none", "flip", "cw90_flip", "transpose"):
            mx, my = map_coords(
                ox,
                oy,
                mapping=cand,
                ui_w=args.ui_w,
                ui_h=args.ui_h,
                raw_w=args.raw_w,
                raw_h=args.raw_h,
            )
            if abs(mx - probe_rx) <= 1 and abs(my - probe_ry) <= 1:
                matched.append(cand)

    return {
        "mode": "auto-probe",
        "injected_raw": [probe_rx, probe_ry],
        "maix_touchscreen_read": list(observed) if observed is not None else None,
        "matched_mappings": matched,
    }


def run_self_test() -> int:
    """Verify 24-byte struct input_event framing and all coordinate transforms."""
    # 1. Packet size and round-trip pack/unpack checks
    assert INPUT_EVENT_SIZE == 24, f"Unexpected INPUT_EVENT_SIZE={INPUT_EVENT_SIZE}"
    pkt = build_input_event(EV_ABS, ABS_MT_POSITION_X, 321, timestamp=1700000000.125)
    assert len(pkt) == 24
    sec, usec, etype, code, val = unpack_input_event(pkt)
    assert (sec, usec, etype, code, val) == (1700000000, 125000, EV_ABS, ABS_MT_POSITION_X, 321)

    # Timestamp edge case: fractional seconds near 1.0 must normalize usec < 1_000_000
    s2, u2 = split_timestamp(10.9999999)
    assert (s2, u2) == (11, 0), f"Bad timestamp normalization: {(s2, u2)}"

    # 2. Type B down / move / up packet counts and values
    down_b = build_touch_down_packets(120, 340, slot=0, tracking_id=7, touch_major=20, timestamp=100.5)
    assert len(down_b) == 7 * 24
    down_events = [
        unpack_input_event(down_b[i : i + 24])[2:]
        for i in range(0, len(down_b), 24)
    ]
    assert down_events == [
        (EV_ABS, ABS_MT_SLOT, 0),
        (EV_ABS, ABS_MT_TRACKING_ID, 7),
        (EV_ABS, ABS_MT_POSITION_X, 120),
        (EV_ABS, ABS_MT_POSITION_Y, 340),
        (EV_ABS, ABS_MT_TOUCH_MAJOR, 20),
        (EV_KEY, BTN_TOUCH, 1),
        (EV_SYN, SYN_REPORT, 0),
    ]

    up_b = build_touch_up_packets(slot=0, timestamp=100.6)
    assert len(up_b) == 4 * 24
    up_events = [
        unpack_input_event(up_b[i : i + 24])[2:]
        for i in range(0, len(up_b), 24)
    ]
    assert up_events == [
        (EV_ABS, ABS_MT_SLOT, 0),
        (EV_ABS, ABS_MT_TRACKING_ID, -1),
        (EV_KEY, BTN_TOUCH, 0),
        (EV_SYN, SYN_REPORT, 0),
    ]

    # 3. Type A down / up packet checks
    down_a = build_touch_down_packets(120, 340, tracking_id=3, type_a=True, timestamp=100.5)
    assert len(down_a) == 7 * 24
    up_a = build_touch_up_packets(type_a=True, timestamp=100.6)
    assert len(up_a) == 3 * 24

    # 4. Coordinate transforms (640x480 logical -> 480x640 raw)
    # cw90: raw_x = 479 - ly, raw_y = lx
    assert map_coords(0, 0, mapping="cw90") == (479, 0)
    assert map_coords(639, 479, mapping="cw90") == (0, 639)
    assert map_coords(525, 144, rotation=90) == (335, 525)

    # ccw90: raw_x = ly, raw_y = 639 - lx
    assert map_coords(0, 0, mapping="ccw90") == (0, 639)
    assert map_coords(639, 479, mapping="ccw90") == (479, 0)
    assert map_coords(525, 144, rotation=270) == (144, 114)

    # flip (180) and none (0) on equal dims and scaled dims
    assert map_coords(100, 50, mapping="none", ui_w=480, ui_h=640, raw_w=480, raw_h=640) == (100, 50)
    assert map_coords(0, 0, mapping="flip") == (479, 639)
    assert map_coords(639, 479, mapping="flip") == (0, 0)

    # Clamping out-of-range coordinates
    assert map_coords(-50, 999, mapping="cw90") == (0, 0)
    assert map_coords(999, -20, mapping="cw90") == (479, 639)

    # 5. Dry-run tap/hold/sequence execution
    steps = [
        {"action": "tap", "x": 80, "y": 454, "hold_ms": 0},
        {"action": "hold", "x": 525, "y": 144, "duration_s": 0.0},
        {"action": "swipe", "x1": 100, "y1": 200, "x2": 300, "y2": 200, "duration_ms": 0, "steps": 3},
        {"action": "sleep", "ms": 0},
    ]
    with EvdevTouchWriter(dry_run=True) as writer:
        seq_res = run_sequence(
            steps,
            writer=writer,
            mapping="cw90",
            rotation=None,
            ui_w=640,
            ui_h=480,
            raw_w=480,
            raw_h=640,
        )
        assert len(seq_res) == 4
        # tap: 7+4=11 events; hold: 7+4=11 events; swipe(3): 7 + 3*5 + 4 = 26 events => 48 events
        assert writer.events_written == 48, f"Expected 48 events, got {writer.events_written}"
        assert writer.bytes_written == 48 * 24

    summary = {
        "self_test": "PASS",
        "input_event_bytes": INPUT_EVENT_SIZE,
        "cw90_ptt_525_144": list(map_coords(525, 144, mapping="cw90")),
        "ccw90_ptt_525_144": list(map_coords(525, 144, mapping="ccw90")),
        "dry_run_events": 48,
        "dry_run_bytes": 48 * 24,
    }
    print(json.dumps(summary, ensure_ascii=False))
    return 0


def _build_common_parser(use_suppress: bool = False) -> argparse.ArgumentParser:
    default_fn = (lambda v: argparse.SUPPRESS) if use_suppress else (lambda v: v)
    parser = argparse.ArgumentParser(add_help=False)
    parser.add_argument(
        "--device",
        default=default_fn(DEFAULT_DEVICE),
        help=f"Linux evdev input device path (default: {DEFAULT_DEVICE})",
    )
    parser.add_argument(
        "--mapping",
        choices=VALID_MAPPINGS,
        default=default_fn("auto"),
        help="Logical-to-raw coordinate mapping (default: auto -> cw90 on 480x640 portrait)",
    )
    parser.add_argument(
        "--rotation",
        type=int,
        choices=(0, 90, 180, 270),
        default=default_fn(None),
        help="Display rotation degrees (0=none, 90=cw90, 180=flip, 270=ccw90); overrides --mapping",
    )
    parser.add_argument("--ui-w", type=int, default=default_fn(DEFAULT_UI_W), help="Logical UI width (default: 640)")
    parser.add_argument("--ui-h", type=int, default=default_fn(DEFAULT_UI_H), help="Logical UI height (default: 480)")
    parser.add_argument("--raw-w", type=int, default=default_fn(DEFAULT_RAW_W), help="Raw sensor width (default: 480)")
    parser.add_argument("--raw-h", type=int, default=default_fn(DEFAULT_RAW_H), help="Raw sensor height (default: 640)")
    parser.add_argument("--slot", type=int, default=default_fn(0), help="MT Type B slot index (default: 0)")
    parser.add_argument(
        "--touch-major",
        type=int,
        default=default_fn(20),
        help="ABS_MT_TOUCH_MAJOR contact size (default: 20)",
    )
    parser.add_argument(
        "--type-a",
        action="store_true",
        default=default_fn(False),
        help="Emit Multi-Touch Protocol Type A (SYN_MT_REPORT) instead of Type B",
    )
    parser.add_argument(
        "--with-single-touch",
        action="store_true",
        default=default_fn(False),
        help="Also emit legacy ABS_X / ABS_Y events alongside MT coordinates",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        default=default_fn(False),
        help="Compute transforms and packet byte counts without opening the input device",
    )
    return parser


def build_parser() -> argparse.ArgumentParser:
    """Create CLI argument parser with root flags and subcommands."""
    root_common = _build_common_parser(use_suppress=False)
    sub_common = _build_common_parser(use_suppress=True)

    parser = argparse.ArgumentParser(
        prog="e2e_touch_driver.py",
        parents=[root_common],
        description="Real-screen evdev touch event injector for MaixCAM2/PineaCAM.",
    )
    parser.add_argument(
        "--self-test",
        action="store_true",
        help="Run built-in 24-byte packet framing and coordinate transform unit tests",
    )

    sub = parser.add_subparsers(dest="command", metavar="COMMAND")

    p_tap = sub.add_parser("tap", parents=[sub_common], help="Tap logical UI coordinate (lx, ly)")
    p_tap.add_argument("lx", type=int, help="Logical X coordinate (0..ui_w-1)")
    p_tap.add_argument("ly", type=int, help="Logical Y coordinate (0..ui_h-1)")
    p_tap.add_argument("--hold-ms", type=float, default=80.0, help="Tap dwell time in ms (default: 80)")

    p_hold = sub.add_parser("hold", parents=[sub_common], help="Press and hold at (lx, ly)")
    p_hold.add_argument("lx", type=int, help="Logical X coordinate (0..ui_w-1)")
    p_hold.add_argument("ly", type=int, help="Logical Y coordinate (0..ui_h-1)")
    p_hold.add_argument("--duration-s", type=float, default=1.2, help="Hold duration in seconds (default: 1.2)")
    p_hold.add_argument(
        "--keepalive-ms",
        type=float,
        default=0.0,
        help="Optional move-report keepalive interval in ms while holding (default: 0)",
    )

    p_seq = sub.add_parser(
        "sequence",
        parents=[sub_common],
        help="Run a JSON array of tap/hold/swipe/sleep steps (inline JSON, @file.json, or -)",
    )
    p_seq.add_argument("json_steps", help="JSON array string, @path/to/steps.json, or '-' for stdin")

    sub.add_parser(
        "detect-mapping",
        parents=[sub_common],
        help="Inspect /dev/input/event* capabilities via non-intrusive ioctls",
    )

    p_cal = sub.add_parser(
        "calibrate-raw",
        parents=[sub_common],
        help="Probe maix.touchscreen.TouchScreen directly (requires main.py stopped)",
    )
    p_cal.add_argument("--interactive", action="store_true", help="Read live physical finger touches")
    p_cal.add_argument("--timeout-s", type=float, default=5.0, help="Interactive timeout seconds (default: 5)")
    p_cal.add_argument("--max-samples", type=int, default=5, help="Max interactive samples (default: 5)")
    p_cal.add_argument("--force", action="store_true", help="Run even if another process holds the evdev node")

    p_fb = sub.add_parser(
        "read-fb",
        parents=[sub_common],
        help="Snapshot /dev/fb0 framebuffer to a PNG file",
    )
    p_fb.add_argument("output_png", help="Destination PNG file path")
    p_fb.add_argument("--fb-device", default=DEFAULT_FB_DEVICE, help=f"Framebuffer device (default: {DEFAULT_FB_DEVICE})")
    p_fb.add_argument(
        "--fb-rotate",
        choices=("auto", "0", "90", "180", "270"),
        default="auto",
        help="Clockwise rotation applied to captured framebuffer (default: auto)",
    )

    return parser


def _load_json_steps(spec: str) -> List[Dict[str, Any]]:
    if spec == "-":
        raw_text = sys.stdin.read()
    elif spec.startswith("@"):
        raw_text = Path(spec[1:]).read_text(encoding="utf-8")
    else:
        raw_text = spec
    data = json.loads(raw_text)
    if not isinstance(data, list):
        raise ValueError("sequence payload must be a JSON array")
    return data


def main(argv: Optional[Sequence[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)

    if args.self_test:
        return run_self_test()

    if not args.command:
        parser.print_help()
        return 0

    if args.command == "detect-mapping":
        caps = query_device_caps(args.device)
        eff = resolve_mapping(
            mapping=args.mapping,
            rotation=args.rotation,
            raw_w=args.raw_w,
            raw_h=args.raw_h,
            ui_w=args.ui_w,
            ui_h=args.ui_h,
            device=args.device,
        )
        out = {
            "device": caps.device,
            "name": caps.name,
            "supports_mt_type_b": caps.supports_mt_type_b,
            "supports_btn_touch": caps.supports_btn_touch,
            "abs_axes": {k: dataclasses.asdict(v) for k, v in caps.abs_axes.items()},
            "recommended_mapping": eff,
            "holders": [{"pid": pid, "cmd": cmd} for pid, cmd in find_device_holders(args.device)],
        }
        print(json.dumps(out, ensure_ascii=False, indent=2))
        return 0

    if args.command == "calibrate-raw":
        print(json.dumps(_calibrate_raw(args), ensure_ascii=False, indent=2))
        return 0

    if args.command == "read-fb":
        info = read_framebuffer_to_png(
            args.output_png,
            fb_device=args.fb_device,
            fb_rotate=args.fb_rotate,
            ui_w=args.ui_w,
            ui_h=args.ui_h,
        )
        print(json.dumps(info, ensure_ascii=False))
        return 0

    eff_mapping = resolve_mapping(
        mapping=args.mapping,
        rotation=args.rotation,
        raw_w=args.raw_w,
        raw_h=args.raw_h,
        ui_w=args.ui_w,
        ui_h=args.ui_h,
        device=None if args.dry_run else args.device,
    )

    with EvdevTouchWriter(
        args.device,
        slot=args.slot,
        touch_major=args.touch_major,
        type_a=args.type_a,
        include_single_touch=args.with_single_touch,
        dry_run=args.dry_run,
    ) as writer:
        if args.command == "tap":
            rx, ry = map_coords(
                args.lx,
                args.ly,
                mapping=eff_mapping,
                ui_w=args.ui_w,
                ui_h=args.ui_h,
                raw_w=args.raw_w,
                raw_h=args.raw_h,
            )
            tid = writer.tap_raw(rx, ry, hold_ms=args.hold_ms)
            print(
                json.dumps(
                    {
                        "action": "tap",
                        "mapping": eff_mapping,
                        "ui": [args.lx, args.ly],
                        "raw": [rx, ry],
                        "hold_ms": args.hold_ms,
                        "tracking_id": tid,
                        "events": writer.events_written,
                        "bytes": writer.bytes_written,
                        "dry_run": args.dry_run,
                    },
                    ensure_ascii=False,
                )
            )
            return 0

        if args.command == "hold":
            rx, ry = map_coords(
                args.lx,
                args.ly,
                mapping=eff_mapping,
                ui_w=args.ui_w,
                ui_h=args.ui_h,
                raw_w=args.raw_w,
                raw_h=args.raw_h,
            )
            tid = writer.hold_raw(
                rx,
                ry,
                duration_s=args.duration_s,
                keepalive_ms=args.keepalive_ms,
            )
            print(
                json.dumps(
                    {
                        "action": "hold",
                        "mapping": eff_mapping,
                        "ui": [args.lx, args.ly],
                        "raw": [rx, ry],
                        "duration_s": args.duration_s,
                        "tracking_id": tid,
                        "events": writer.events_written,
                        "bytes": writer.bytes_written,
                        "dry_run": args.dry_run,
                    },
                    ensure_ascii=False,
                )
            )
            return 0

        if args.command == "sequence":
            steps = _load_json_steps(args.json_steps)
            results = run_sequence(
                steps,
                writer=writer,
                mapping=eff_mapping,
                rotation=None,
                ui_w=args.ui_w,
                ui_h=args.ui_h,
                raw_w=args.raw_w,
                raw_h=args.raw_h,
            )
            print(
                json.dumps(
                    {
                        "action": "sequence",
                        "mapping": eff_mapping,
                        "steps": results,
                        "events": writer.events_written,
                        "bytes": writer.bytes_written,
                        "dry_run": args.dry_run,
                    },
                    ensure_ascii=False,
                )
            )
            return 0

    parser.print_help()
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
