"""HID backend orchestration, E-Stop enforcement, and input release watchdog."""

from __future__ import annotations

import inspect
import logging
import threading
from typing import Any, Optional

from ..config import HIDConfig
from ..safety import EStopActiveError, EStopController
from .adb_hid import ADBHIDBackend
from .base import HIDBackend, button_to_mask, char_to_hid, validate_coord, validate_finite_float, validate_int_value, wait_or_abort
from .bt_hid import BTHIDBackend
from .hurra_uart import HurraUartBackend
from .mock_hid import MockHIDBackend
from .usb_gadget import USBGadgetBackend

logger = logging.getLogger(__name__)

_MAX_DRAG_STEPS = 200


class HIDManager:
    """Manages active HID backend, E-Stop gating, and hardware release watchdog."""

    def __init__(
        self,
        config: Optional[HIDConfig] = None,
        estop: Optional[EStopController] = None,
        core_url: str = "http://127.0.0.1:4096",
        backends: Optional[dict[str, HIDBackend]] = None,
        allow_mock: bool = True,
    ) -> None:
        self._config = config or HIDConfig()
        self._allow_mock = bool(allow_mock)
        self._estop = estop or EStopController()
        self._lock = threading.Lock()
        self._io_lock = threading.RLock()
        self._abort_event = threading.Event()
        if self._estop.is_active():
            self._abort_event.set()
        self._watchdog_timer: Optional[threading.Timer] = None
        self._watchdog_gen: int = 0
        self._held_buttons: set[str] = set()
        self._opened = False
        self._video_manager: Optional[Any] = None
        self._abs_pointer_mode_override: Optional[str] = None
        self._viewport_x: float = 0.0
        self._viewport_y: float = 0.0
        self._viewport_w: float = 1.0
        self._viewport_h: float = 1.0
        self._viewport_active: bool = False
        self._viewport_monitor: str = ""

        if backends is not None:
            self._backends = dict(backends)
        else:
            self._backends = {
                "hurra_uart": HurraUartBackend(
                    serial_ports=self._config.serial_ports,
                    baudrate=self._config.baudrate,
                    protocol=self._config.uart_protocol,
                ),
                "usb_gadget": USBGadgetBackend(),
                "bt_hid": BTHIDBackend(core_url=core_url),
                "adb": ADBHIDBackend(
                    serial=self._config.adb_serial,
                    display_id=self._config.adb_display_id,
                ),
            }
            if self._allow_mock:
                self._backends["mock"] = MockHIDBackend()

        self._active_name = self._select_initial_backend(self._config.preferred_backend)
        self._estop.on_change(self._on_estop_change)

    def _select_initial_backend(self, preferred: str) -> str:
        if preferred and preferred != "auto" and preferred in self._backends:
            if (self._allow_mock or preferred != "mock") and self._backends[preferred].is_available():
                return preferred
        order = (
            ("hurra_uart", "usb_gadget", "bt_hid", "adb", "mock")
            if self._allow_mock
            else ("hurra_uart", "usb_gadget", "bt_hid", "adb")
        )
        for name in order:
            backend = self._backends.get(name)
            if backend is not None and backend.is_available():
                return name
        if not self._allow_mock:
            if "usb_gadget" in self._backends:
                return "usb_gadget"
            for name in self._backends:
                if name != "mock":
                    return name
        return next(iter(self._backends.keys()))

    def _on_estop_change(self, active: bool, reason: str) -> None:
        if active:
            self._abort_event.set()
            self._cancel_watchdog()
            io_busy = not self._io_lock.acquire(blocking=False)
            if not io_busy:
                self._io_lock.release()
            non_blocking = io_busy or reason in ("ui_top_bar", "ui_reset", "physical_keyboard")
            try:
                self.release_all(non_blocking=non_blocking)
            except Exception as exc:
                logger.warning("HID release_all on E-Stop failed: %s", exc)
        else:
            self._abort_event.clear()

    def list_backends(self) -> list[str]:
        return [
            name
            for name, backend in self._backends.items()
            if (self._allow_mock or name != "mock") and backend.is_available()
        ]

    def current_backend(self) -> str:
        with self._lock:
            return self._active_name

    def get_backend(self, name: Optional[str] = None) -> HIDBackend:
        with self._lock:
            target = name or self._active_name
            return self._backends[target]

    def set_backend(self, name: str) -> str:
        if name == "auto":
            name = self._select_initial_backend("auto")
        if name not in self._backends or (not self._allow_mock and name == "mock"):
            raise ValueError(f"Unknown HID backend: {name}")
        target = self._backends[name]
        if not target.is_available():
            raise RuntimeError(f"HID backend {name} is not available")

        with self._io_lock:
            with self._lock:
                old_name = self._active_name
                if old_name != name:
                    try:
                        self._backends[old_name].release_all()
                        self._backends[old_name].close()
                    except Exception as exc:
                        logger.debug("Error closing HID backend %s: %s", old_name, exc)
                    self._active_name = name
                    self._opened = False
        if name == "usb_gadget":
            self._sync_usb_pointer_mode()
        return name

    def bind_video_manager(self, video_manager: Any) -> None:
        with self._lock:
            self._video_manager = video_manager
        self._sync_usb_pointer_mode()

    def _sync_usb_pointer_mode(self) -> None:
        with self._lock:
            if getattr(self, "_active_name", "") != "usb_gadget":
                return
            if self._abs_pointer_mode_override is not None or self._video_manager is None:
                return
            backend = self._backends.get("usb_gadget")
            if backend is None or not hasattr(backend, "set_abs_pointer_mode"):
                return
            topo = str(getattr(self._video_manager, "desired_topology", "clone") or "clone").strip().lower()
            target_mode = "hybrid_ext" if topo == "extend" else "touchpad"
            backend.set_abs_pointer_mode(target_mode)

    def configure_pointer_mode(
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
        """Configure USB gadget absolute pointer mode ('auto', 'touchpad', 'rel_homing', or 'hybrid_ext')."""
        norm = str(mode or "").strip().lower()
        if norm not in ("auto", "touchpad", "rel_homing", "hybrid_ext"):
            raise ValueError(f"Unsupported pointer mode: {mode}")
        with self._lock:
            if norm == "auto":
                self._abs_pointer_mode_override = None
                topo = str(getattr(self._video_manager, "desired_topology", "clone") or "clone").strip().lower()
                effective = "hybrid_ext" if topo == "extend" else "touchpad"
            else:
                self._abs_pointer_mode_override = norm
                effective = norm

            backend = self._backends.get("usb_gadget")
            if backend is not None and hasattr(backend, "set_abs_pointer_mode"):
                kwargs: dict[str, Any] = {
                    "span_x": span_x,
                    "span_y": span_y,
                    "origin_x": origin_x,
                    "origin_y": origin_y,
                }
                if primary_w is not None:
                    kwargs["primary_w"] = primary_w
                if primary_h is not None:
                    kwargs["primary_h"] = primary_h
                if sec_w is not None:
                    kwargs["sec_w"] = sec_w
                if sec_h is not None:
                    kwargs["sec_h"] = sec_h
                info = backend.set_abs_pointer_mode(effective, **kwargs)
            else:
                info = {"mode": effective}
            return {**info, "override": self._abs_pointer_mode_override}

    def get_pointer_mode(self) -> dict[str, Any]:
        with self._lock:
            backend = self._backends.get("usb_gadget")
            if backend is not None and hasattr(backend, "get_abs_pointer_mode"):
                info = backend.get_abs_pointer_mode()
            else:
                info = {"mode": self._abs_pointer_mode_override or "touchpad"}
            return {**info, "override": self._abs_pointer_mode_override}

    def sync_topology(
        self,
        topology: str,
        display_config: Optional[dict[str, Any]] = None,
    ) -> dict[str, Any]:
        """Synchronize viewport and usb_gadget pointer_mode with negotiated USB display topology."""
        norm = str(topology or "").strip().lower()
        if norm == "extend":
            self.reset_viewport()
            dc = display_config or {}
            raw_w = int(dc.get("width") or 0)
            raw_h = int(dc.get("height") or 0)
            sec_w = raw_w if raw_w > 0 else 1280
            sec_h = raw_h if raw_h > 0 else 720
            return self.configure_pointer_mode("hybrid_ext", sec_w=sec_w, sec_h=sec_h)
        if norm in ("clone", "internal"):
            self.reset_viewport()
            return self.configure_pointer_mode("touchpad")
        return self.get_pointer_mode()

    def open(self) -> None:
        with self._io_lock:
            with self._lock:
                if not self._opened:
                    self._backends[self._active_name].open()
                    self._opened = True

    def close(self) -> None:
        self._abort_event.set()
        self._cancel_watchdog()
        with self._io_lock:
            with self._lock:
                self._held_buttons.clear()
                if self._opened:
                    try:
                        self._backends[self._active_name].release_all()
                    finally:
                        self._backends[self._active_name].close()
                        self._opened = False

    def _cancel_watchdog(self) -> None:
        with self._lock:
            self._watchdog_gen += 1
            if self._watchdog_timer is not None:
                self._watchdog_timer.cancel()
                self._watchdog_timer = None

    def _arm_watchdog(self) -> None:
        timeout_ms = int(self._config.watchdog_ms)
        if timeout_ms <= 0:
            return
        with self._lock:
            self._watchdog_gen += 1
            gen = self._watchdog_gen
            if self._watchdog_timer is not None:
                self._watchdog_timer.cancel()
            timer = threading.Timer(timeout_ms / 1000.0, self._watchdog_expired, args=(gen,))
            timer.daemon = True
            timer.start()
            self._watchdog_timer = timer

    def _watchdog_expired(self, gen: Optional[int] = None) -> None:
        with self._lock:
            if gen is not None and gen != self._watchdog_gen:
                return
            backend_name = self._active_name
        logger.warning(
            "HID watchdog expired after %dms; auto-releasing inputs on backend=%s",
            int(self._config.watchdog_ms),
            backend_name,
        )
        try:
            self.release_all()
        except Exception as exc:
            logger.warning("HID watchdog release_all error: %s", exc)

    def _release_all_locked(self) -> None:
        with self._lock:
            backend = self._backends[self._active_name]
            if not self._opened:
                backend.open()
                self._opened = True
        backend.release_all()

    def release_all(self, *, non_blocking: bool = False) -> None:
        with self._lock:
            self._held_buttons.clear()
        self._cancel_watchdog()
        if non_blocking:
            def _bg_release() -> None:
                try:
                    with self._io_lock:
                        self._release_all_locked()
                except Exception as exc:
                    logger.warning("HID async release_all failed: %s", exc)

            threading.Thread(target=_bg_release, name="pinea-hid-release", daemon=True).start()
            return
        with self._io_lock:
            self._release_all_locked()

    def set_viewport(
        self,
        x: float,
        y: float,
        w: float,
        h: float,
        monitor_name: str = "",
    ) -> dict[str, Any]:
        """Restrict absolute HID coordinates to a normalized [0, 1] sub-viewport."""
        vx = validate_finite_float(x, name="x")
        vy = validate_finite_float(y, name="y")
        vw = validate_finite_float(w, name="w")
        vh = validate_finite_float(h, name="h")
        if vx < 0.0 or vx >= 1.0:
            raise ValueError(f"x out of range [0.0, 1.0): {vx}")
        if vy < 0.0 or vy >= 1.0:
            raise ValueError(f"y out of range [0.0, 1.0): {vy}")
        if vw < 0.01 or vw > 1.0:
            raise ValueError(f"w out of range [0.01, 1.0]: {vw}")
        if vh < 0.01 or vh > 1.0:
            raise ValueError(f"h out of range [0.01, 1.0]: {vh}")
        if vx + vw > 1.001:
            raise ValueError(f"x + w exceeds 1.0: {vx + vw}")
        if vy + vh > 1.001:
            raise ValueError(f"y + h exceeds 1.0: {vy + vh}")
        if monitor_name is None:
            mon = ""
        elif isinstance(monitor_name, str):
            mon = monitor_name
        else:
            raise ValueError("monitor_name must be a string")

        vw = min(vw, 1.0 - vx)
        vh = min(vh, 1.0 - vy)
        with self._lock:
            self._viewport_x = vx
            self._viewport_y = vy
            self._viewport_w = vw
            self._viewport_h = vh
            self._viewport_active = True
            self._viewport_monitor = mon
            return self._viewport_dict_locked()

    def reset_viewport(self) -> dict[str, Any]:
        """Reset HID viewport mapping back to the full desktop."""
        with self._lock:
            self._viewport_x = 0.0
            self._viewport_y = 0.0
            self._viewport_w = 1.0
            self._viewport_h = 1.0
            self._viewport_active = False
            self._viewport_monitor = ""
            return self._viewport_dict_locked()

    def get_viewport(self) -> dict[str, Any]:
        """Return the current HID viewport mapping state."""
        with self._lock:
            return self._viewport_dict_locked()

    def _viewport_dict_locked(self) -> dict[str, Any]:
        return {
            "x": self._viewport_x,
            "y": self._viewport_y,
            "w": self._viewport_w,
            "h": self._viewport_h,
            "active": self._viewport_active,
            "monitor_name": self._viewport_monitor,
        }

    def _remap_coords(self, x_norm: float, y_norm: float) -> tuple[float, float]:
        with self._lock:
            if not self._viewport_active:
                return x_norm, y_norm
            vx = self._viewport_x
            vy = self._viewport_y
            vw = self._viewport_w
            vh = self._viewport_h
        mx = max(0.0, min(1000.0, (vx + (x_norm / 1000.0) * vw) * 1000.0))
        my = max(0.0, min(1000.0, (vy + (y_norm / 1000.0) * vh) * 1000.0))
        return mx, my

    def execute(self, payload: dict[str, Any]) -> dict[str, Any]:
        """Validate E-Stop, validate inputs, and dispatch an action payload to the active HID backend."""
        action = str(payload.get("action", "")).strip().lower()
        if not action:
            raise ValueError("Missing 'action' field")
        raw_wait = payload.get("wait_ms", 0)
        wait_ms = validate_int_value(
            0 if raw_wait is None else raw_wait,
            name="wait_ms",
            min_val=0,
            max_val=3000,
        )

        if action == "release_all":
            self.release_all()
            return {"ok": True, "backend": self.current_backend()}

        if action == "sequence":
            raw_actions = payload.get("actions")
            if not isinstance(raw_actions, list) or not raw_actions:
                raise ValueError("sequence requires non-empty 'actions' list")
            if len(raw_actions) > 10:
                raise ValueError("sequence accepts at most 10 steps")
            for idx, item in enumerate(raw_actions):
                if not isinstance(item, dict) or not str(item.get("action") or "").strip():
                    raise ValueError(f"sequence step {idx} must be an object with 'action'")
                sub_a = str(item["action"]).strip().lower()
                if sub_a == "sequence":
                    raise ValueError("nested sequence action is not allowed")
            self._estop.require_clear()
            for item in raw_actions:
                self._estop.require_clear()
                sub_a = str(item["action"]).strip().lower()
                if sub_a == "wait":
                    ms_val = validate_int_value(item.get("ms", item.get("wait_ms", 0)), name="ms", min_val=0, max_val=3000)
                    if ms_val > 0 and wait_or_abort(ms_val / 1000.0, should_abort=self._estop.is_active, abort_event=self._abort_event):
                        raise EStopActiveError("estop_active")
                else:
                    self.execute(dict(item))
            if wait_ms > 0 and wait_or_abort(wait_ms / 1000.0, should_abort=self._estop.is_active, abort_event=self._abort_event):
                raise EStopActiveError("estop_active")
            return {"ok": True, "backend": self.current_backend()}

        self._estop.require_clear()
        if not self._estop.is_active():
            self._abort_event.clear()

        with self._io_lock:
            self._estop.require_clear()
            self.open()
            backend = self.get_backend()
            if self.current_backend() == "usb_gadget" and action in (
                "move_abs",
                "click",
                "double_click",
                "drag",
                "scroll",
                "mouse_button",
            ):
                self._sync_usb_pointer_mode()
            if action == "mouse_button":
                raw_btn = str(payload.get("button", "left"))
                button_to_mask(raw_btn)
                if "down" not in payload or type(payload["down"]) is not bool:
                    raise ValueError("mouse_button requires strict boolean 'down'")
                if payload["down"]:
                    with self._lock:
                        self._held_buttons.add(raw_btn.strip().lower())
                    self._arm_watchdog()

            try:
                if action == "move_abs":
                    x = validate_coord(payload["x"], name="x")
                    y = validate_coord(payload["y"], name="y")
                    x, y = self._remap_coords(x, y)
                    backend.move_abs(x, y)
                elif action == "move_rel":
                    dx = validate_int_value(payload["dx"], name="dx", min_val=-32767, max_val=32767)
                    dy = validate_int_value(payload["dy"], name="dy", min_val=-32767, max_val=32767)
                    backend.move_rel(dx, dy)
                elif action == "click":
                    raw_x = payload.get("x")
                    raw_y = payload.get("y")
                    if (raw_x is None) != (raw_y is None):
                        raise ValueError("click requires both 'x' and 'y' when specifying coordinates")
                    x = validate_coord(raw_x, name="x") if raw_x is not None else None
                    y = validate_coord(raw_y, name="y") if raw_y is not None else None
                    if x is not None and y is not None:
                        x, y = self._remap_coords(x, y)
                    btn = str(payload.get("button", "left"))
                    button_to_mask(btn)
                    backend.click(x=x, y=y, button=btn)
                elif action == "double_click":
                    raw_x = payload.get("x")
                    raw_y = payload.get("y")
                    if (raw_x is None) != (raw_y is None):
                        raise ValueError("double_click requires both 'x' and 'y' when specifying coordinates")
                    x = validate_coord(raw_x, name="x") if raw_x is not None else None
                    y = validate_coord(raw_y, name="y") if raw_y is not None else None
                    if x is not None and y is not None:
                        x, y = self._remap_coords(x, y)
                    btn = str(payload.get("button", "left"))
                    button_to_mask(btn)
                    backend.double_click(
                        x=x,
                        y=y,
                        button=btn,
                        should_abort=self._estop.is_active,
                        abort_event=self._abort_event,
                    )
                elif action == "drag":
                    x1 = validate_coord(payload["x1"], name="x1")
                    y1 = validate_coord(payload["y1"], name="y1")
                    x2 = validate_coord(payload["x2"], name="x2")
                    y2 = validate_coord(payload["y2"], name="y2")
                    x1, y1 = self._remap_coords(x1, y1)
                    x2, y2 = self._remap_coords(x2, y2)
                    btn = str(payload.get("button", "left"))
                    button_to_mask(btn)
                    steps = validate_int_value(
                        payload.get("steps", 12),
                        name="steps",
                        min_val=1,
                        max_val=_MAX_DRAG_STEPS,
                    )
                    backend.drag(
                        x1,
                        y1,
                        x2,
                        y2,
                        button=btn,
                        steps=steps,
                        should_abort=self._estop.is_active,
                        abort_event=self._abort_event,
                    )
                elif action == "scroll":
                    raw_x = payload.get("x")
                    raw_y = payload.get("y")
                    if (raw_x is None) != (raw_y is None):
                        raise ValueError("scroll requires both 'x' and 'y' when specifying coordinates")
                    x = validate_coord(raw_x, name="x") if raw_x is not None else None
                    y = validate_coord(raw_y, name="y") if raw_y is not None else None
                    if x is not None and y is not None:
                        x, y = self._remap_coords(x, y)
                    dx = validate_int_value(payload.get("dx", 0), name="dx", min_val=-127, max_val=127)
                    dy = validate_int_value(payload.get("dy", 0), name="dy", min_val=-127, max_val=127)
                    backend.scroll(dx=dx, dy=dy, x=x, y=y)
                elif action == "type":
                    raw_text = payload.get("text", "")
                    if not isinstance(raw_text, str):
                        raise ValueError("type 'text' must be a string")
                    unmappable = [ch for ch in raw_text if char_to_hid(ch) is None]
                    if unmappable:
                        raise ValueError(
                            "HID type only supports ASCII printable characters (cannot type non-ASCII text); "
                            "use ASCII text or click/double_click the visible icon on screen"
                        )
                    backend.type_text(
                        raw_text,
                        should_abort=self._estop.is_active,
                        abort_event=self._abort_event,
                    )
                elif action == "hotkey":
                    keys = payload.get("keys") or []
                    if not isinstance(keys, list) or not keys:
                        raise ValueError("hotkey requires non-empty 'keys' list")
                    key_list = [str(k) for k in keys]
                    hotkey_kwargs: dict[str, Any] = {}
                    try:
                        params = inspect.signature(backend.hotkey).parameters
                        accepts_kwargs = any(
                            p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values()
                        )
                        if accepts_kwargs or "should_abort" in params:
                            hotkey_kwargs["should_abort"] = self._estop.is_active
                        if accepts_kwargs or "abort_event" in params:
                            hotkey_kwargs["abort_event"] = self._abort_event
                    except (TypeError, ValueError):
                        pass
                    backend.hotkey(key_list, **hotkey_kwargs)
                elif action == "mouse_button":
                    raw_x = payload.get("x")
                    raw_y = payload.get("y")
                    if (raw_x is None) != (raw_y is None):
                        raise ValueError("mouse_button requires both 'x' and 'y' when specifying coordinates")
                    x = validate_coord(raw_x, name="x") if raw_x is not None else None
                    y = validate_coord(raw_y, name="y") if raw_y is not None else None
                    if x is not None and y is not None:
                        x, y = self._remap_coords(x, y)
                    btn = str(payload.get("button", "left"))
                    button_to_mask(btn)
                    if "down" not in payload or type(payload["down"]) is not bool:
                        raise ValueError("mouse_button requires strict boolean 'down'")
                    down = bool(payload["down"])
                    btn_norm = btn.strip().lower()
                    try:
                        backend.mouse_button(
                            button=btn,
                            down=down,
                            x=x,
                            y=y,
                        )
                    except Exception:
                        if down:
                            with self._lock:
                                self._held_buttons.discard(btn_norm)
                        raise
                    if not down:
                        with self._lock:
                            self._held_buttons.discard(btn_norm)
                else:
                    raise ValueError(f"Unsupported HID action: {action}")
                if wait_ms > 0:
                    if wait_or_abort(
                        wait_ms / 1000.0,
                        should_abort=self._estop.is_active,
                        abort_event=self._abort_event,
                    ):
                        raise EStopActiveError("estop_active")
            except EStopActiveError:
                try:
                    self.release_all()
                except Exception:
                    pass
                raise
            finally:
                with self._lock:
                    has_held = bool(self._held_buttons)
                if not has_held:
                    self._cancel_watchdog()

        return {"ok": True, "backend": self.current_backend()}
