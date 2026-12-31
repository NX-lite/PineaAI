"""USB OTG Gadget HID backend via maix.hid and raw /dev/hidg* nodes.

Handles the MaixCAM2 `/opt/scripts/usb-gadget.sh` quirk where `hid.GS0` sets
`report_length=6` even when an 8-byte boot keyboard descriptor is present.
"""

from __future__ import annotations

import glob
import logging
import os
import threading
from collections.abc import Callable
from typing import Any, Optional

from ..safety import EStopActiveError
from .base import (
    HIDBackend,
    button_to_mask,
    char_to_hid,
    check_abort,
    clamp,
    keys_to_hid,
    norm_to_abs_u16,
    wait_or_abort,
)

logger = logging.getLogger(__name__)


def _probe_usb_gadget_int_attr(attr: str) -> dict[str, int]:
    """Read integer USB gadget HID function attributes from configfs if available."""
    values: dict[str, int] = {}
    pattern = f"/sys/kernel/config/usb_gadget/*/functions/hid.*/{attr}"
    for path in sorted(glob.glob(pattern)):
        try:
            func_name = os.path.basename(os.path.dirname(path))
            with open(path, "r", encoding="utf-8") as f:
                values[func_name] = int(f.read().strip())
        except Exception:
            continue
    return values


def probe_usb_gadget_report_lengths() -> dict[str, int]:
    """Read configured USB gadget HID report_length values from configfs if available."""
    return _probe_usb_gadget_int_attr("report_length")


def probe_usb_gadget_protocols() -> dict[str, int]:
    """Read configured USB gadget HID protocol values from configfs if available."""
    return _probe_usb_gadget_int_attr("protocol")


def build_touchpad_report(x_norm: float, y_norm: float, buttons: int = 0, wheel: int = 0) -> list[int]:
    """Build 6-byte absolute touchpad report: [buttons, x_lo, x_hi, y_lo, y_hi, wheel]."""
    x_u16 = norm_to_abs_u16(x_norm)
    y_u16 = norm_to_abs_u16(y_norm)
    wheel_u8 = int(clamp(wheel, -127, 127)) & 0xFF
    return [
        buttons & 0x07,
        x_u16 & 0xFF,
        (x_u16 >> 8) & 0xFF,
        y_u16 & 0xFF,
        (y_u16 >> 8) & 0xFF,
        wheel_u8,
    ]


def build_mouse_report(dx: int, dy: int, buttons: int = 0, wheel: int = 0) -> list[int]:
    """Build 4-byte relative mouse report: [buttons, dx, dy, wheel]."""
    dx_u8 = int(clamp(dx, -127, 127)) & 0xFF
    dy_u8 = int(clamp(dy, -127, 127)) & 0xFF
    wheel_u8 = int(clamp(wheel, -127, 127)) & 0xFF
    return [buttons & 0x07, dx_u8, dy_u8, wheel_u8]


def build_keyboard_report(modifier: int, keys: list[int], report_length: int = 8) -> list[int]:
    """Build boot keyboard report, adapting cleanly if gadget report_length is 6."""
    padded = (list(keys) + [0, 0, 0, 0, 0, 0])[:6]
    full = [modifier & 0xFF, 0x00] + [k & 0xFF for k in padded]
    if report_length > 0 and report_length < len(full):
        return full[:report_length]
    return full


class USBGadgetBackend(HIDBackend):
    """Drives MaixCAM2 USB-C OTG HID via maix.hid with raw /dev/hidg* fallback."""

    name = "usb_gadget"

    def __init__(
        self,
        maix_hid_module: Any = None,
        key_hold_s: float = 0.02,
        inter_key_s: float = 0.015,
        hotkey_hold_s: float = 0.04,
        abs_pointer_mode: str = "touchpad",
        rel_span_x: int = 1230,
        rel_span_y: int = 770,
        rel_origin_x: int = 0,
        rel_origin_y: int = 0,
        rel_home_steps: int = 28,
        rel_step_delay_s: float = 0.002,
        ext_primary_w: int = 1920,
        ext_primary_h: int = 1080,
        ext_sec_w: int = 1280,
        ext_sec_h: int = 720,
        ext_rel_scale_x: float = 1.0,
        ext_rel_scale_y: float = 1.0,
        ext_step_chunk: int = 16,
    ) -> None:
        norm_mode = str(abs_pointer_mode or "touchpad").strip().lower()
        if norm_mode not in ("touchpad", "rel_homing", "hybrid_ext"):
            raise ValueError(f"Unsupported abs_pointer_mode: {abs_pointer_mode}")
        self._maix_hid = maix_hid_module
        self._key_hold_s = max(0.0, float(key_hold_s))
        self._inter_key_s = max(0.0, float(inter_key_s))
        self._hotkey_hold_s = max(0.0, float(hotkey_hold_s))
        self._abs_pointer_mode = norm_mode
        self._rel_span_x = max(1, int(rel_span_x))
        self._rel_span_y = max(1, int(rel_span_y))
        self._rel_origin_x = int(rel_origin_x)
        self._rel_origin_y = int(rel_origin_y)
        self._rel_home_steps = max(1, int(rel_home_steps))
        self._rel_step_delay_s = max(0.0, float(rel_step_delay_s))
        self._ext_primary_w = max(1, int(ext_primary_w))
        self._ext_primary_h = max(1, int(ext_primary_h))
        self._ext_sec_w = max(1, int(ext_sec_w))
        self._ext_sec_h = max(1, int(ext_sec_h))
        self._ext_rel_scale_x = max(0.1, float(ext_rel_scale_x))
        self._ext_rel_scale_y = max(0.1, float(ext_rel_scale_y))
        self._ext_step_chunk = max(1, min(127, int(ext_step_chunk)))
        self._touchpad: Any = None
        self._mouse: Any = None
        self._keyboard: Any = None
        self._hidg_fd: Optional[int] = None
        self._report_lengths: dict[str, int] = {}
        self._last_x = 500.0
        self._last_y = 500.0
        self._last_move_mode = "abs"
        self._buttons = 0
        self._kbd_report_length = 8

    def set_abs_pointer_mode(
        self,
        mode: str,
        *,
        span_x: Optional[int] = None,
        span_y: Optional[int] = None,
        origin_x: Optional[int] = None,
        origin_y: Optional[int] = None,
        primary_w: Optional[int] = None,
        primary_h: Optional[int] = None,
        sec_w: Optional[int] = None,
        sec_h: Optional[int] = None,
    ) -> dict[str, Any]:
        norm = str(mode or "").strip().lower()
        if norm not in ("touchpad", "rel_homing", "hybrid_ext"):
            raise ValueError(f"Unsupported abs_pointer_mode: {mode}")
        self._abs_pointer_mode = norm
        if span_x is not None:
            self._rel_span_x = max(1, int(span_x))
        if span_y is not None:
            self._rel_span_y = max(1, int(span_y))
        if origin_x is not None:
            self._rel_origin_x = int(origin_x)
        if origin_y is not None:
            self._rel_origin_y = int(origin_y)
        if primary_w is not None and int(primary_w) > 0:
            self._ext_primary_w = int(primary_w)
        if primary_h is not None and int(primary_h) > 0:
            self._ext_primary_h = int(primary_h)
        if sec_w is not None and int(sec_w) > 0:
            self._ext_sec_w = int(sec_w)
        if sec_h is not None and int(sec_h) > 0:
            self._ext_sec_h = int(sec_h)
        return self.get_abs_pointer_mode()

    def get_abs_pointer_mode(self) -> dict[str, Any]:
        return {
            "mode": self._abs_pointer_mode,
            "span_x": self._rel_span_x,
            "span_y": self._rel_span_y,
            "origin_x": self._rel_origin_x,
            "origin_y": self._rel_origin_y,
            "home_steps": self._rel_home_steps,
            "step_delay_s": self._rel_step_delay_s,
            "primary_w": self._ext_primary_w,
            "primary_h": self._ext_primary_h,
            "sec_w": self._ext_sec_w,
            "sec_h": self._ext_sec_h,
        }

    def _use_rel_homing(self) -> bool:
        return self._abs_pointer_mode == "rel_homing" and self._mouse is not None

    def _use_hybrid_ext(self) -> bool:
        return self._abs_pointer_mode == "hybrid_ext" and self._mouse is not None

    def _step_mouse_rel(
        self,
        dx: int,
        dy: int,
        *,
        buttons: int,
        max_chunk: int = 25,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        rem_x = int(dx)
        rem_y = int(dy)
        limit = max(1, min(127, int(max_chunk)))
        while rem_x != 0 or rem_y != 0:
            if check_abort(should_abort, abort_event):
                raise EStopActiveError("estop_active")
            cx = max(-limit, min(limit, rem_x))
            cy = max(-limit, min(limit, rem_y))
            self._write_mouse(build_mouse_report(cx, cy, buttons=buttons))
            rem_x -= cx
            rem_y -= cy
            if (rem_x != 0 or rem_y != 0) and self._rel_step_delay_s > 0.0:
                if wait_or_abort(self._rel_step_delay_s, should_abort, abort_event):
                    raise EStopActiveError("estop_active")

    def _get_maix_hid(self) -> Any:
        if self._maix_hid is not None:
            return self._maix_hid
        from maix import hid

        return hid

    def is_available(self) -> bool:
        try:
            self._get_maix_hid()
            return os.path.exists("/dev/hidg0") or len(probe_usb_gadget_report_lengths()) > 0
        except ImportError:
            return os.path.exists("/dev/hidg0")

    def open(self) -> None:
        self._report_lengths = probe_usb_gadget_report_lengths()
        protocols = probe_usb_gadget_protocols()
        kbd_len: Optional[int] = None
        for func in sorted(self._report_lengths):
            length = self._report_lengths[func]
            # protocol == 1 identifies the USB HID boot keyboard function in configfs.
            if protocols.get(func) == 1 and length in (6, 8):
                kbd_len = length
                break
        if kbd_len is None:
            for func in ("hid.GS2", "hid.GS0"):
                length = self._report_lengths.get(func)
                if length in (6, 8):
                    kbd_len = length
                    break
        if kbd_len is not None:
            self._kbd_report_length = kbd_len

        try:
            hid_mod = self._get_maix_hid()
            dev_type = hid_mod.DeviceType
            try:
                self._touchpad = hid_mod.Hid(dev_type.DEVICE_TOUCHPAD)
            except Exception as exc:
                logger.debug("DEVICE_TOUCHPAD init failed: %s", exc)
            try:
                self._mouse = hid_mod.Hid(dev_type.DEVICE_MOUSE)
            except Exception as exc:
                logger.debug("DEVICE_MOUSE init failed: %s", exc)
            try:
                self._keyboard = hid_mod.Hid(dev_type.DEVICE_KEYBOARD)
            except Exception as exc:
                logger.debug("DEVICE_KEYBOARD init failed: %s", exc)
        except ImportError:
            if os.path.exists("/dev/hidg0"):
                self._hidg_fd = os.open("/dev/hidg0", os.O_WRONLY | os.O_NONBLOCK)
            else:
                raise RuntimeError("Neither maix.hid nor /dev/hidg0 is available")

    def close(self) -> None:
        for dev in (self._touchpad, self._mouse, self._keyboard):
            if dev is not None and hasattr(dev, "close"):
                try:
                    dev.close()
                except Exception:
                    pass
        self._touchpad = None
        self._mouse = None
        self._keyboard = None
        if self._hidg_fd is not None:
            try:
                os.close(self._hidg_fd)
            finally:
                self._hidg_fd = None

    def _write_touchpad(self, report: list[int]) -> None:
        if self._touchpad is not None:
            self._touchpad.write(report)
        elif self._hidg_fd is not None:
            os.write(self._hidg_fd, bytes(report))
        else:
            raise RuntimeError("USB gadget touchpad device not open")

    def _write_mouse(self, report: list[int]) -> None:
        if self._mouse is not None:
            self._mouse.write(report)
        elif self._hidg_fd is not None:
            length = self._report_lengths.get("hid.GS0", len(report))
            data = bytes(report + [0] * max(0, length - len(report)))[:length]
            os.write(self._hidg_fd, data)
        else:
            raise RuntimeError("USB gadget mouse device not open")

    def _write_keyboard(self, modifier: int, keys: list[int]) -> None:
        if self._keyboard is not None:
            report = build_keyboard_report(modifier, keys, self._kbd_report_length)
            try:
                self._keyboard.write(report)
            except Exception as exc:
                fallback_len = 8 if len(report) == 6 else (6 if len(report) == 8 else 0)
                if fallback_len:
                    try:
                        self._keyboard.write(build_keyboard_report(modifier, keys, fallback_len))
                        self._kbd_report_length = fallback_len
                        return
                    except Exception:
                        pass
                raise RuntimeError(
                    f"USB gadget keyboard write failed (report_length={self._kbd_report_length}): {exc}"
                ) from exc
        elif self._hidg_fd is not None:
            report = build_keyboard_report(modifier, keys, self._report_lengths.get("hid.GS0", 8))
            os.write(self._hidg_fd, bytes(report))

    def move_abs(self, x: float, y: float) -> None:
        self._last_x = clamp(float(x), 0.0, 1000.0)
        self._last_y = clamp(float(y), 0.0, 1000.0)
        if self._use_hybrid_ext():
            self._last_move_mode = "hybrid_ext"
            sec_y_px = (self._last_y / 1000.0) * float(max(1, self._ext_sec_h - 1))
            primary_y_norm = clamp(
                (sec_y_px / float(max(1, self._ext_primary_h - 1))) * 1000.0,
                0.0,
                1000.0,
            )
            if self._touchpad is not None or self._hidg_fd is not None:
                self._write_touchpad(build_touchpad_report(1000.0, primary_y_norm, buttons=self._buttons))
                if self._rel_step_delay_s > 0.0:
                    time.sleep(self._rel_step_delay_s)
            sec_x_px = (self._last_x / 1000.0) * float(max(1, self._ext_sec_w - 1))
            rel_dx = max(1, int(round((1.0 + sec_x_px) / self._ext_rel_scale_x)))
            self._step_mouse_rel(
                rel_dx,
                0,
                buttons=self._buttons,
                max_chunk=self._ext_step_chunk,
            )
            return
        if self._use_rel_homing():
            self._last_move_mode = "rel"
            for _ in range(self._rel_home_steps):
                self._write_mouse(build_mouse_report(-127, -127, buttons=self._buttons))
                if self._rel_step_delay_s > 0.0:
                    time.sleep(self._rel_step_delay_s)
            target_dx = self._rel_origin_x + round((self._last_x / 1000.0) * self._rel_span_x)
            target_dy = self._rel_origin_y + round((self._last_y / 1000.0) * self._rel_span_y)
            self._step_mouse_rel(target_dx, target_dy, buttons=self._buttons)
            return
        self._last_move_mode = "abs"
        self._write_touchpad(build_touchpad_report(self._last_x, self._last_y, buttons=self._buttons))

    def move_rel(self, dx: int, dy: int) -> None:
        self._last_move_mode = "rel"
        self._write_mouse(build_mouse_report(dx, dy, buttons=self._buttons))

    def mouse_button(
        self,
        button: str,
        down: bool,
        x: Optional[float] = None,
        y: Optional[float] = None,
    ) -> None:
        mask = button_to_mask(button)
        if x is None and y is None:
            if down:
                self._buttons |= mask
            else:
                self._buttons &= ~mask
            if self._mouse is not None:
                self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons))
                return
            self._write_touchpad(build_touchpad_report(self._last_x, self._last_y, buttons=self._buttons))
            return

        if x is not None and y is not None and (self._use_rel_homing() or self._use_hybrid_ext()):
            tx = clamp(float(x), 0.0, 1000.0)
            ty = clamp(float(y), 0.0, 1000.0)
            expected_mode = "hybrid_ext" if self._use_hybrid_ext() else "rel"
            if (
                down
                or abs(tx - self._last_x) > 1e-6
                or abs(ty - self._last_y) > 1e-6
                or self._last_move_mode != expected_mode
            ):
                self.move_abs(tx, ty)
            if down:
                self._buttons |= mask
            else:
                self._buttons &= ~mask
            self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons))
            return

        if x is not None and y is not None:
            self._last_x = clamp(float(x), 0.0, 1000.0)
            self._last_y = clamp(float(y), 0.0, 1000.0)
            self._last_move_mode = "abs"
        if down:
            self._buttons |= mask
        else:
            self._buttons &= ~mask
        self._write_touchpad(build_touchpad_report(self._last_x, self._last_y, buttons=self._buttons))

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
        if self._use_rel_homing() or self._use_hybrid_ext():
            sx = clamp(float(x1), 0.0, 1000.0)
            sy = clamp(float(y1), 0.0, 1000.0)
            ex = clamp(float(x2), 0.0, 1000.0)
            ey = clamp(float(y2), 0.0, 1000.0)
            self.move_abs(sx, sy)
            if check_abort(should_abort, abort_event):
                raise EStopActiveError("estop_active")
            mask = button_to_mask(button)
            self._buttons |= mask
            self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons))
            if self._use_hybrid_ext():
                total_dx = round(((ex - sx) / 1000.0) * float(max(1, self._ext_sec_w - 1)) / self._ext_rel_scale_x)
                total_dy = round(((ey - sy) / 1000.0) * float(max(1, self._ext_sec_h - 1)) / self._ext_rel_scale_y)
            else:
                total_dx = round(((ex - sx) / 1000.0) * self._rel_span_x)
                total_dy = round(((ey - sy) / 1000.0) * self._rel_span_y)
            sent_dx = 0
            sent_dy = 0
            for i in range(1, steps + 1):
                if check_abort(should_abort, abort_event):
                    raise EStopActiveError("estop_active")
                t = i / float(steps)
                target_dx = round(total_dx * t)
                target_dy = round(total_dy * t)
                step_dx = target_dx - sent_dx
                step_dy = target_dy - sent_dy
                sent_dx = target_dx
                sent_dy = target_dy
                self._step_mouse_rel(
                    step_dx,
                    step_dy,
                    buttons=self._buttons,
                    should_abort=should_abort,
                    abort_event=abort_event,
                )
                if wait_or_abort(0.005, should_abort, abort_event):
                    raise EStopActiveError("estop_active")
            self._last_x = ex
            self._last_y = ey
            self._last_move_mode = "hybrid_ext" if self._use_hybrid_ext() else "rel"
            if check_abort(should_abort, abort_event):
                raise EStopActiveError("estop_active")
            self._buttons &= ~mask
            self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons))
            return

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
        if x is None and y is None and self._mouse is not None:
            self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons, wheel=dy))
            return
        if x is not None and y is not None and (self._use_rel_homing() or self._use_hybrid_ext()):
            self.move_abs(x, y)
            self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons, wheel=dy))
            return
        if x is not None and y is not None:
            self._last_x = clamp(float(x), 0.0, 1000.0)
            self._last_y = clamp(float(y), 0.0, 1000.0)
            self._last_move_mode = "abs"
        if self._touchpad is not None or self._hidg_fd is not None:
            self._write_touchpad(
                build_touchpad_report(self._last_x, self._last_y, buttons=self._buttons, wheel=dy)
            )
        elif self._mouse is not None:
            self._write_mouse(build_mouse_report(0, 0, buttons=self._buttons, wheel=dy))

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
            self._write_keyboard(mod, [usage])
            if wait_or_abort(self._key_hold_s, should_abort, abort_event):
                self._write_keyboard(0, [])
                raise EStopActiveError("estop_active")
            self._write_keyboard(0, [])
            if wait_or_abort(self._inter_key_s, should_abort, abort_event):
                raise EStopActiveError("estop_active")

    def hotkey(
        self,
        keys: list[str],
        *,
        should_abort: Optional[Callable[[], bool]] = None,
        abort_event: Optional[threading.Event] = None,
    ) -> None:
        if check_abort(should_abort, abort_event):
            raise EStopActiveError("estop_active")
        mod, usages = keys_to_hid(keys)
        self._write_keyboard(mod, usages)
        if wait_or_abort(self._hotkey_hold_s, should_abort, abort_event):
            self._write_keyboard(0, [])
            raise EStopActiveError("estop_active")
        self._write_keyboard(0, [])
        if wait_or_abort(min(self._inter_key_s, 0.02), should_abort, abort_event):
            raise EStopActiveError("estop_active")

    def release_all(self) -> None:
        self._buttons = 0
        skip_touchpad = self._last_move_mode in ("rel", "hybrid_ext") and self._mouse is not None
        if not skip_touchpad:
            try:
                if self._touchpad is not None or self._hidg_fd is not None:
                    self._write_touchpad(build_touchpad_report(self._last_x, self._last_y, buttons=0, wheel=0))
            except Exception:
                pass
        try:
            if self._mouse is not None:
                self._write_mouse(build_mouse_report(0, 0, buttons=0, wheel=0))
        except Exception:
            pass
        try:
            if self._keyboard is not None or self._hidg_fd is not None:
                self._write_keyboard(0, [])
        except Exception:
            pass
