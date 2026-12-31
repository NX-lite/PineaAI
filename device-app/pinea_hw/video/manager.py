"""Single-frame buffered video manager with hot source switching and native USB KVM gating."""

from __future__ import annotations

import gc
import logging
import threading
import time
from collections.abc import Callable, Iterator
from dataclasses import replace
from typing import Any, Optional

from ..config import VideoConfig
from .adb_screen import ADBScreenSource
from .base import VideoFrame, VideoSource
from .gud_display import GUDVideoSource
from .mock_video import MockVideoSource
from .usb_display import USBDisplaySource

logger = logging.getLogger(__name__)

_AUTO_PRIORITY = ("gud", "adb", "mock")
_LEGACY_AUTO_PRIORITY = ("gud", "usb_display", "adb", "mock")
_DISALLOWED_CAMERA_SOURCES = frozenset({"builtin_cam"})


class VideoManager:
    """Manages active native USB VideoSource and retains only the latest valid JPEG frame."""

    def __init__(
        self,
        config: Optional[VideoConfig] = None,
        sources: Optional[dict[str, VideoSource]] = None,
        idle_close_s: float = 5.0,
        on_disconnect_cb: Optional[Callable[[], None]] = None,
        allow_mock: bool = True,
    ) -> None:
        self._config = config or VideoConfig()
        self._allow_mock = bool(allow_mock)
        self._native_usb_kvm = bool(getattr(self._config, "native_usb_kvm", True))
        self._lock = threading.Lock()
        self._source_op_lock = threading.RLock()
        self._frame_lock = threading.Lock()
        self._frame_cond = threading.Condition(self._frame_lock)
        self._frame_seq: int = 0
        self._source_generation: int = 1
        self._baseline_complete: bool = False
        self._connection_epoch: int = 0
        self._frozen: bool = False
        self._protocol: str = ""
        self._display_role: str = ""
        self._desired_topology: str = "clone"
        self._config_seq: int = 0
        self._display_config: dict[str, Any] = {
            "width": 1920,
            "height": 1080,
            "refresh_hz": 60,
            "topology": "clone",
            "stream_max_width": 1280,
            "stream_max_height": 720,
            "max_refresh_hz": 60,
            "config_seq": 0,
        }
        self._latest_frame: Optional[VideoFrame] = None
        self._running = False
        self._thread: Optional[threading.Thread] = None
        self._stop_event = threading.Event()
        self._wake_event = threading.Event()
        self._demand_until: float = 0.0
        self._idle_close_s: float = max(0.05, float(idle_close_s))
        self._on_disconnect_cbs: list[Callable[[], None]] = (
            [on_disconnect_cb] if on_disconnect_cb is not None else []
        )
        self._usb_was_connected: bool = False
        self._gud_was_connected: bool = False
        self._last_gud_epoch: int = 0

        if sources is not None:
            filtered: dict[str, VideoSource] = {}
            for name, src in sources.items():
                if name in _DISALLOWED_CAMERA_SOURCES:
                    continue
                if self._native_usb_kvm and name == "usb_display":
                    continue
                filtered[name] = src
            self._sources = filtered
        else:
            self._sources = {
                "gud": GUDVideoSource(base_url=self._config.gud_url),
                "adb": ADBScreenSource(
                    serial=self._config.adb_serial,
                    display_id=self._config.adb_display_id,
                    jpeg_quality=self._config.jpeg_quality,
                    max_width=self._config.width,
                ),
            }
            if not self._native_usb_kvm:
                self._sources["usb_display"] = USBDisplaySource(
                    port=self._config.usb_display_port,
                    timeout_s=self._config.usb_display_timeout_s,
                    width=self._config.width,
                    height=self._config.height,
                    jpeg_quality=self._config.jpeg_quality,
                    keep_listening=True,
                    on_frame_cb=self._on_usb_display_frame,
                )
            if self._allow_mock:
                self._sources["mock"] = MockVideoSource(
                    width=self._config.width,
                    height=self._config.height,
                    jpeg_quality=self._config.jpeg_quality,
                )

        if not self._sources:
            raise ValueError("VideoManager requires at least one non-camera video source")

        self._preferred_source = (self._config.preferred_source or "auto").strip() or "auto"
        usb_src = self._sources.get("usb_display")
        if hasattr(usb_src, "set_on_frame_callback"):
            usb_src.set_on_frame_callback(self._on_usb_display_frame)
        if hasattr(usb_src, "set_on_disconnect_callback"):
            usb_src.set_on_disconnect_callback(self._on_usb_display_disconnect)

        self._active_name = self._select_initial_source(self._preferred_source)
        self._init_active_metadata()

    @staticmethod
    def _is_source_active_for_auto(src: VideoSource) -> bool:
        if hasattr(src, "is_connected"):
            return bool(src.is_available() and src.is_connected())
        return bool(src.is_available())

    def _select_initial_source(self, preferred: str) -> str:
        if preferred and preferred != "auto" and preferred in self._sources:
            if (self._allow_mock or preferred != "mock") and self._sources[preferred].is_available():
                return preferred
        priority = _AUTO_PRIORITY if self._native_usb_kvm else _LEGACY_AUTO_PRIORITY
        for name in priority:
            if not self._allow_mock and name == "mock":
                continue
            src = self._sources.get(name)
            if src is not None and self._is_source_active_for_auto(src):
                return name
        for name, src in self._sources.items():
            if not self._allow_mock and name == "mock":
                continue
            if src.is_available():
                return name
        if not self._allow_mock:
            for fallback in ("gud", "adb"):
                if fallback in self._sources:
                    return fallback
            for name in self._sources:
                if name != "mock":
                    return name
        return next(iter(self._sources.keys()))

    def _init_active_metadata(self) -> None:
        src = self._sources.get(self._active_name)
        if src is None:
            return
        if self._active_name == "gud":
            connected = self.is_gud_connected()
            self._gud_was_connected = connected
            self._connection_epoch = int(getattr(src, "connection_epoch", 0))
            self._last_gud_epoch = self._connection_epoch
            self._baseline_complete = bool(getattr(src, "baseline_complete", False)) if connected else False
            self._protocol = str(getattr(src, "protocol", "") or "")
            self._display_role = str(getattr(src, "display_role", "") or "usb_virtual_display")
        elif self._active_name == "adb":
            self._baseline_complete = bool(src.is_available())
            self._connection_epoch = 1 if self._baseline_complete else 0
            self._protocol = "adb"
            self._display_role = "wired_adb_screen"
        elif self._active_name == "mock":
            self._baseline_complete = True
            self._connection_epoch = 1
            self._protocol = "mock"
            self._display_role = "mock"
        else:
            self._baseline_complete = bool(getattr(src, "baseline_complete", True))
            self._connection_epoch = int(getattr(src, "connection_epoch", 0))
            self._protocol = str(getattr(src, "protocol", "") or self._active_name)
            self._display_role = str(getattr(src, "display_role", "") or "")

    def list_sources(self) -> list[str]:
        return [
            name
            for name, src in self._sources.items()
            if (self._allow_mock or name != "mock") and src.is_available()
        ]

    def current_source(self) -> str:
        with self._lock:
            return self._active_name

    @property
    def source_generation(self) -> int:
        with self._lock:
            return self._source_generation

    @property
    def connection_epoch(self) -> int:
        with self._lock:
            if self._active_name == "gud":
                src = self._sources.get("gud")
                if src is not None and hasattr(src, "connection_epoch"):
                    return int(src.connection_epoch)
            return self._connection_epoch

    @property
    def baseline_complete(self) -> bool:
        return self.is_baseline_complete()

    @property
    def display_role(self) -> str:
        with self._lock:
            if self._active_name == "gud":
                src = self._sources.get("gud")
                if src is not None and hasattr(src, "display_role"):
                    role = str(src.display_role or "")
                    if role:
                        return role
            return self._display_role

    @property
    def protocol(self) -> str:
        with self._lock:
            if self._active_name == "gud":
                src = self._sources.get("gud")
                if src is not None and hasattr(src, "protocol"):
                    proto = str(src.protocol or "")
                    if proto:
                        return proto
            return self._protocol

    def is_frozen(self) -> bool:
        with self._lock:
            return self._frozen

    def set_frozen(self, frozen: bool) -> bool:
        """Set preview freeze state independently of baseline_complete."""
        with self._lock:
            self._frozen = bool(frozen)
            return self._frozen

    def is_baseline_complete(self) -> bool:
        """Return baseline completeness from source metadata, independent of freeze state."""
        with self._lock:
            name = self._active_name
            src = self._sources.get(name)
            tracked = self._baseline_complete
        if src is None:
            return False
        if name == "gud":
            connected = self.is_gud_connected()
            if not connected:
                return False
            if hasattr(src, "baseline_complete"):
                return bool(src.baseline_complete)
            return tracked
        if name == "adb":
            return bool(src.is_available()) and tracked
        if hasattr(src, "baseline_complete"):
            return bool(src.baseline_complete)
        return tracked

    def is_source_connected(self) -> bool:
        """Return True if the active video source is currently connected/available."""
        with self._lock:
            name = self._active_name
            src = self._sources.get(name)
        if src is None:
            return False
        if name == "gud":
            return self.is_gud_connected()
        if name == "usb_display":
            return self.is_usb_display_connected()
        if hasattr(src, "is_connected"):
            try:
                return bool(src.is_connected())
            except Exception:
                return False
        try:
            return bool(src.is_available())
        except Exception:
            return False

    def hid_ready_check(self) -> tuple[bool, str]:
        """Verify active video source is connected with a complete, current baseline."""
        with self._lock:
            name = self._active_name
            src = self._sources.get(name)
            gen = self._source_generation
            tracked_baseline = self._baseline_complete
        with self._frame_lock:
            latest = self._latest_frame

        if src is None:
            return False, "video_source_missing"

        if name == "gud":
            if not self.is_gud_connected():
                return False, "video_disconnected"
            if hasattr(src, "baseline_complete") and not bool(src.baseline_complete):
                return False, "video_baseline_incomplete"
        elif name == "usb_display":
            if self._native_usb_kvm:
                return False, "usb_display_disabled"
            if not self.is_usb_display_connected():
                return False, "video_disconnected"
        else:
            if hasattr(src, "is_connected"):
                if not bool(src.is_connected()):
                    return False, "video_disconnected"
            elif not bool(src.is_available()):
                return False, "video_disconnected"
            if hasattr(src, "baseline_complete") and not bool(src.baseline_complete):
                return False, "video_baseline_incomplete"

        if not tracked_baseline:
            return False, "video_baseline_incomplete"

        if latest is not None:
            if latest.source != name or latest.source_generation not in (0, gen):
                return False, "video_frame_stale"
            if not latest.baseline_complete:
                return False, "video_baseline_incomplete"
            if name == "gud" and hasattr(src, "connection_epoch"):
                if int(latest.connection_epoch) != int(src.connection_epoch):
                    return False, "video_epoch_mismatch"

        return True, "ok"

    def status_metadata(self) -> dict[str, Any]:
        """Return consolidated native USB video status metadata with a single probe."""
        name = self.current_source()
        gud_ok = self.is_gud_connected() if "gud" in self._sources else False
        usb_ok = self.is_usb_display_connected()
        with self._lock:
            src = self._sources.get(name)
            epoch = self._connection_epoch
            tracked_baseline = self._baseline_complete
            role = self._display_role
            proto = self._protocol
            gen = self._source_generation
            frozen = self._frozen
            desired_topo = self._desired_topology
            cfg_seq = self._config_seq
            disp_cfg = dict(self._display_config)
            gud_src = self._sources.get("gud")
            if gud_src is not None:
                if hasattr(gud_src, "desired_topology"):
                    desired_topo = str(getattr(gud_src, "desired_topology") or desired_topo)
                if hasattr(gud_src, "config_seq"):
                    cfg_seq = int(getattr(gud_src, "config_seq") or cfg_seq)
                if hasattr(gud_src, "display_config"):
                    src_dc = getattr(gud_src, "display_config")
                    if isinstance(src_dc, dict) and src_dc:
                        disp_cfg = dict(src_dc)

        if name == "gud":
            connected = gud_ok
            baseline = bool(gud_ok and getattr(src, "baseline_complete", gud_ok)) if src is not None else False
        elif name == "usb_display":
            connected = usb_ok
            baseline = usb_ok and tracked_baseline
        elif name == "adb" and src is not None:
            connected = bool(src.is_available())
            baseline = connected and tracked_baseline
        elif src is not None:
            connected = bool(src.is_connected()) if hasattr(src, "is_connected") else bool(src.is_available())
            baseline = connected and (bool(src.baseline_complete) if hasattr(src, "baseline_complete") else tracked_baseline)
        else:
            connected = False
            baseline = False

        video_sources: list[str] = []
        for src_name, s_obj in self._sources.items():
            if not self._allow_mock and src_name == "mock":
                continue
            if src_name == "gud":
                if gud_ok:
                    video_sources.append(src_name)
            elif src_name == "usb_display":
                if usb_ok:
                    video_sources.append(src_name)
            elif s_obj.is_available():
                video_sources.append(src_name)

        return {
            "video_source": name,
            "video_sources": video_sources,
            "connected": connected,
            "gud_connected": gud_ok,
            "usb_display_connected": usb_ok,
            "connection_epoch": epoch,
            "baseline_complete": baseline,
            "display_role": role,
            "protocol": proto,
            "source_generation": gen,
            "frozen": frozen,
            "native_usb_kvm": self._native_usb_kvm,
            "desired_topology": desired_topo,
            "config_seq": cfg_seq,
            "display_config": disp_cfg,
        }

    @property
    def desired_topology(self) -> str:
        with self._lock:
            return self._desired_topology

    def get_display_config(self) -> dict[str, Any]:
        """Return active USB display negotiation config from pinea-gud (or cached fallback)."""
        gud_src = self._sources.get("gud")
        if gud_src is not None and hasattr(gud_src, "get_display_config"):
            cfg = gud_src.get_display_config()
            with self._lock:
                self._display_config = dict(cfg)
                self._desired_topology = str(cfg.get("topology") or self._desired_topology)
                self._config_seq = int(cfg.get("config_seq") or self._config_seq)
            return dict(cfg)
        with self._lock:
            return dict(self._display_config)

    def set_display_config(
        self,
        *,
        width: Optional[int] = None,
        height: Optional[int] = None,
        refresh_hz: Optional[int] = None,
        topology: Optional[str | int] = None,
        stream_max_width: Optional[int] = None,
        stream_max_height: Optional[int] = None,
        max_refresh_hz: Optional[int] = None,
    ) -> dict[str, Any]:
        """Update USB display negotiation & topology on pinea-gud and sync local metadata."""
        gud_src = self._sources.get("gud")
        if gud_src is not None and hasattr(gud_src, "set_display_config"):
            cfg = gud_src.set_display_config(
                width=width,
                height=height,
                refresh_hz=refresh_hz,
                topology=topology,
                stream_max_width=stream_max_width,
                stream_max_height=stream_max_height,
                max_refresh_hz=max_refresh_hz,
            )
        else:
            from .gud_display import normalize_topology_name

            with self._lock:
                cfg = dict(self._display_config)
                if width is not None:
                    if isinstance(width, bool) or not isinstance(width, int) or (width != 0 and not (640 <= width <= 3840)):
                        raise ValueError("width must be 0 or in [640, 3840]")
                    cfg["width"] = width
                if height is not None:
                    if isinstance(height, bool) or not isinstance(height, int) or (height != 0 and not (480 <= height <= 2160)):
                        raise ValueError("height must be 0 or in [480, 2160]")
                    cfg["height"] = height
                if refresh_hz is not None:
                    if isinstance(refresh_hz, bool) or not isinstance(refresh_hz, int) or (refresh_hz != 0 and not (10 <= refresh_hz <= 120)):
                        raise ValueError("refresh_hz must be 0 or in [10, 120]")
                    cfg["refresh_hz"] = refresh_hz
                if stream_max_width is not None:
                    cfg["stream_max_width"] = int(stream_max_width)
                if stream_max_height is not None:
                    cfg["stream_max_height"] = int(stream_max_height)
                if max_refresh_hz is not None:
                    cfg["max_refresh_hz"] = int(max_refresh_hz)
                if topology is not None:
                    cfg["topology"] = normalize_topology_name(topology)
                cfg["config_seq"] = (int(cfg.get("config_seq", 0)) % 255) + 1

        eff_topo = str(cfg.get("topology") or self._desired_topology).strip().lower()
        with self._lock:
            self._display_config = dict(cfg)
            self._desired_topology = eff_topo
            self._config_seq = int(cfg.get("config_seq") or self._config_seq)
            if eff_topo == "extend":
                self._display_role = "virtual_secondary"
            elif eff_topo == "clone":
                self._display_role = "primary_mirror"
            elif eff_topo == "internal":
                self._display_role = "primary_independent"
        return dict(cfg)

    def is_gud_connected(self) -> bool:
        src = self._sources.get("gud")
        if src is None or not hasattr(src, "is_connected"):
            return False
        try:
            connected = bool(src.is_connected())
        except Exception:
            connected = False

        epoch = int(getattr(src, "connection_epoch", 0))
        baseline = bool(getattr(src, "baseline_complete", connected)) if connected else False
        proto = str(getattr(src, "protocol", "") or "")
        role = str(getattr(src, "display_role", "") or "")
        fire_cb = False

        with self._lock:
            epoch_changed = self._last_gud_epoch != 0 and epoch != self._last_gud_epoch
            if connected:
                if epoch_changed and self._active_name == "gud":
                    fire_cb = True
                self._gud_was_connected = True
            elif self._gud_was_connected:
                self._gud_was_connected = False
                fire_cb = True

            if epoch != 0:
                self._last_gud_epoch = epoch

            if self._active_name == "gud":
                self._connection_epoch = epoch
                self._baseline_complete = baseline
                if proto:
                    self._protocol = proto
                if role:
                    self._display_role = role

        if (not connected or not baseline or epoch_changed) and self.current_source() == "gud":
            with self._frame_cond:
                if self._latest_frame is not None and self._latest_frame.source == "gud":
                    self._latest_frame = None
                    self._frame_cond.notify_all()

        if fire_cb:
            self._fire_disconnect_callbacks()
        return connected

    def _fire_disconnect_callbacks(self) -> None:
        with self._lock:
            callbacks = list(self._on_disconnect_cbs)
        for cb in callbacks:
            try:
                cb()
            except Exception as exc:
                logger.debug("VideoManager on_disconnect_cb error: %s", exc)

    def add_on_disconnect_callback(self, cb: Callable[[], None]) -> None:
        """Register an additional callback invoked when native USB or usb_display disconnects."""
        with self._lock:
            if cb not in self._on_disconnect_cbs:
                self._on_disconnect_cbs.append(cb)

    def set_on_disconnect_callback(self, cb: Optional[Callable[[], None]]) -> None:
        """Register or clear the callback invoked when native USB or usb_display disconnects."""
        with self._lock:
            self._on_disconnect_cbs = [] if cb is None else [cb]

    def set_on_usb_disconnect_callback(self, cb: Optional[Callable[[], None]]) -> None:
        """Register or clear the callback invoked when native USB or usb_display disconnects."""
        self.set_on_disconnect_callback(cb)

    def _on_usb_display_disconnect(self) -> None:
        with self._lock:
            self._usb_was_connected = False
        self._fire_disconnect_callbacks()

    def is_usb_display_connected(self) -> bool:
        if self._native_usb_kvm:
            return False
        src = self._sources.get("usb_display")
        if src is None or not hasattr(src, "is_connected"):
            return False
        try:
            connected = bool(src.is_connected())
        except Exception:
            return False
        if not hasattr(src, "set_on_disconnect_callback"):
            fire_cb = False
            with self._lock:
                if connected:
                    self._usb_was_connected = True
                elif self._usb_was_connected:
                    self._usb_was_connected = False
                    fire_cb = True
            if fire_cb:
                self._on_usb_display_disconnect()
        return connected

    def _on_usb_display_frame(self, frame: VideoFrame) -> None:
        if self._native_usb_kvm:
            return
        switched = False
        old_src: Optional[VideoSource] = None
        with self._lock:
            if self._preferred_source == "auto" and self._active_name not in ("gud", "usb_display"):
                old_src = self._sources.get(self._active_name)
                self._source_generation += 1
                self._active_name = "usb_display"
                switched = True
            should_publish = self._active_name == "usb_display"
            gen = self._source_generation
            if should_publish:
                self._baseline_complete = bool(frame.baseline_complete)

        if old_src is not None:
            try:
                with self._source_op_lock:
                    old_src.close()
            except Exception as exc:
                logger.debug("Error closing video source during usb_display auto-switch: %s", exc)

        if should_publish:
            tagged = frame if frame.source_generation == gen else replace(frame, source_generation=gen)
            with self._frame_cond:
                if not self._frozen:
                    self._latest_frame = tagged
                    self._frame_seq += 1
                self._frame_cond.notify_all()
        if switched:
            self._wake_event.set()

    def push_usb_display_frame(
        self,
        jpeg_bytes: bytes,
        *,
        width: int = 0,
        height: int = 0,
        virtual_display: bool = False,
    ) -> tuple[int, int, int]:
        """Push an HTTP JPEG frame into the legacy usb_display receiver when enabled."""
        if self._native_usb_kvm:
            raise RuntimeError("usb_display /video/push is disabled in native USB KVM mode")
        src = self._sources.get("usb_display")
        if src is None or not hasattr(src, "ingest_jpeg"):
            raise RuntimeError("usb_display source is not configured")
        seq, w, h = src.ingest_jpeg(
            jpeg_bytes,
            width=width,
            height=height,
            virtual_display=virtual_display,
        )
        if not hasattr(src, "set_on_frame_callback") and self.current_source() == "usb_display":
            with self._lock:
                gen = self._source_generation
            with self._source_op_lock:
                frame = src.read_frame()
            if frame is not None:
                tagged = frame if frame.source_generation == gen else replace(frame, source_generation=gen)
                with self._lock:
                    if self._active_name != "usb_display" or self._source_generation != gen:
                        return seq, w, h
                    self._baseline_complete = bool(tagged.baseline_complete)
                with self._frame_cond:
                    if not self._frozen:
                        self._latest_frame = tagged
                        self._frame_seq += 1
                    self._frame_cond.notify_all()
        return seq, w, h

    @property
    def width(self) -> int:
        with self._frame_lock:
            if self._latest_frame is not None:
                return self._latest_frame.width
        with self._lock:
            src = self._sources.get(self._active_name)
        return int(getattr(src, "_width", self._config.width))

    @property
    def height(self) -> int:
        with self._frame_lock:
            if self._latest_frame is not None:
                return self._latest_frame.height
        with self._lock:
            src = self._sources.get(self._active_name)
        return int(getattr(src, "_height", self._config.height))

    def set_source(self, name: str) -> str:
        """Switch active video source, incrementing source_generation to drop late frames."""
        requested = name
        if name in _DISALLOWED_CAMERA_SOURCES:
            raise ValueError(f"Camera screen capture source '{name}' is disabled for KVM")
        if self._native_usb_kvm and name == "usb_display":
            raise ValueError("Network usb_display is disabled when native_usb_kvm=True")
        if name == "auto":
            name = self._select_initial_source("auto")
        if name not in self._sources or (not self._allow_mock and name == "mock"):
            raise ValueError(f"Unknown video source: {name}")
        target = self._sources[name]
        if name != "gud" and not target.is_available():
            raise RuntimeError(f"Video source {name} is not available")

        with self._lock:
            self._preferred_source = "auto" if requested == "auto" else name
            old_name = self._active_name
            if old_name != name:
                try:
                    with self._source_op_lock:
                        self._sources[old_name].close()
                except Exception as exc:
                    logger.debug("Error closing video source %s: %s", old_name, exc)
            self._source_generation += 1
            self._active_name = name
            if name == "gud":
                self._baseline_complete = bool(getattr(target, "baseline_complete", False))
                self._connection_epoch = int(getattr(target, "connection_epoch", 0))
                self._protocol = str(getattr(target, "protocol", "") or "")
                self._display_role = str(getattr(target, "display_role", "") or "usb_virtual_display")
            elif name == "adb":
                self._baseline_complete = bool(target.is_available())
                self._connection_epoch = 1 if self._baseline_complete else 0
                self._protocol = "adb"
                self._display_role = "wired_adb_screen"
            elif name == "mock":
                self._baseline_complete = True
                self._connection_epoch = 1
                self._protocol = "mock"
                self._display_role = "mock"
            else:
                self._baseline_complete = bool(getattr(target, "baseline_complete", True))
                self._connection_epoch = int(getattr(target, "connection_epoch", 0))
                self._protocol = str(getattr(target, "protocol", "") or name)
                self._display_role = str(getattr(target, "display_role", "") or "")
        with self._frame_cond:
            self._latest_frame = None
            self._frame_cond.notify_all()
        self._wake_event.set()
        return name

    def mark_active(self, seconds: float = 2.0) -> None:
        """Keep capture sources aware of active viewer demand."""
        now = time.monotonic()
        deadline = now + max(0.0, float(seconds))
        with self._lock:
            was_idle = now > self._demand_until
            if deadline > self._demand_until:
                self._demand_until = deadline
        if was_idle:
            self._wake_event.set()

    def start(self) -> None:
        if not self._native_usb_kvm:
            usb_src = self._sources.get("usb_display")
            if isinstance(usb_src, USBDisplaySource) and self._config.usb_display_port != 0:
                try:
                    usb_src.start()
                except OSError as exc:
                    logger.warning("Failed to start USBDisplaySource TCP listener: %s", exc)

        with self._lock:
            if self._running:
                return
            self._stop_event.clear()
            self._wake_event.clear()
            self._running = True
            self._thread = threading.Thread(target=self._capture_loop, name="pinea-video", daemon=True)
            self._thread.start()

    def stop(self) -> None:
        with self._lock:
            self._running = False
            thread = self._thread
            self._thread = None
            active = self._sources.get(self._active_name)
        self._stop_event.set()
        self._wake_event.set()
        with self._frame_cond:
            self._frame_cond.notify_all()
        if thread is not None and thread.is_alive():
            thread.join(timeout=2.0)
        if active is not None:
            try:
                with self._source_op_lock:
                    active.close()
            except Exception as exc:
                logger.debug("Error closing active video source: %s", exc)
        usb_src = self._sources.get("usb_display")
        if hasattr(usb_src, "set_on_frame_callback"):
            usb_src.set_on_frame_callback(None)
        if hasattr(usb_src, "set_on_disconnect_callback"):
            usb_src.set_on_disconnect_callback(None)
        if isinstance(usb_src, USBDisplaySource):
            try:
                usb_src.stop()
            except Exception as exc:
                logger.debug("Error stopping USBDisplaySource listener: %s", exc)
        gud_src = self._sources.get("gud")
        if gud_src is not None and gud_src is not active:
            try:
                with self._source_op_lock:
                    gud_src.close()
            except Exception as exc:
                logger.debug("Error closing GUDVideoSource: %s", exc)

    def _publish_captured_frame(self, name: str, src: VideoSource, gen: int, frame: VideoFrame) -> bool:
        """Validate source_generation and update metadata/latest frame atomically."""
        if frame.source_generation not in (0, gen):
            return False

        tagged = frame if frame.source_generation == gen else replace(frame, source_generation=gen)

        with self._lock:
            if not self._running or self._active_name != name or gen != self._source_generation:
                return False

            src_baseline = getattr(src, "baseline_complete", None)
            eff_baseline = bool(tagged.baseline_complete) and (
                True if src_baseline is None else bool(src_baseline)
            )

            self._baseline_complete = eff_baseline
            if tagged.connection_epoch:
                self._connection_epoch = int(tagged.connection_epoch)
            elif hasattr(src, "connection_epoch"):
                self._connection_epoch = int(src.connection_epoch)
            if tagged.display_role:
                self._display_role = tagged.display_role
            elif hasattr(src, "display_role") and src.display_role:
                self._display_role = str(src.display_role)
            if hasattr(src, "protocol") and src.protocol:
                self._protocol = str(src.protocol)

            frozen = self._frozen

        if not eff_baseline:
            with self._frame_cond:
                self._latest_frame = None
                self._frame_cond.notify_all()
            return False

        with self._frame_cond:
            if not frozen:
                self._latest_frame = tagged
                self._frame_seq += 1
            self._frame_cond.notify_all()
        return True

    def _capture_loop(self) -> None:
        interval = 1.0 / max(1, int(self._config.fps))
        frames = 0
        while not self._stop_event.is_set():
            self._wake_event.clear()
            with self._lock:
                if not self._running:
                    break
                name = self._active_name
                src = self._sources[name]
                gen = self._source_generation

            if name == "usb_display":
                try:
                    with self._source_op_lock:
                        frame = src.read_frame()
                    if frame is not None and frame.source_generation in (0, gen):
                        tagged = frame if frame.source_generation == gen else replace(frame, source_generation=gen)
                        with self._lock:
                            if self._active_name != name or gen != self._source_generation:
                                continue
                            frozen = self._frozen
                            self._baseline_complete = bool(tagged.baseline_complete)
                        with self._frame_cond:
                            prev = self._latest_frame
                            if tagged.timestamp == 0.0:
                                allow_update = (
                                    prev is None
                                    or prev is tagged
                                    or not (hasattr(src, "is_connected") and src.is_connected())
                                )
                            else:
                                allow_update = (
                                    prev is None
                                    or prev.source != "usb_display"
                                    or tagged.timestamp >= prev.timestamp
                                )
                            if allow_update and not frozen:
                                self._latest_frame = tagged
                                self._frame_seq += 1
                                self._frame_cond.notify_all()
                except Exception as exc:
                    logger.warning("Video capture error on %s: %s", name, exc)
                self._wake_event.wait(timeout=0.5)
                continue

            if not self._native_usb_kvm:
                self.is_usb_display_connected()

            if name == "gud":
                connected = self.is_gud_connected()
                if not connected or (hasattr(src, "baseline_complete") and not bool(src.baseline_complete)):
                    with self._lock:
                        if self._active_name == "gud" and gen == self._source_generation:
                            self._baseline_complete = False
                    with self._frame_cond:
                        self._latest_frame = None
                        self._frame_cond.notify_all()
                    self._wake_event.wait(timeout=min(interval, 0.2))
                    continue

            t0 = time.monotonic()
            try:
                with self._source_op_lock:
                    frame = src.read_frame()
                if frame is None:
                    self._stop_event.wait(timeout=0.03)
                    continue
                self._publish_captured_frame(name, src, gen, frame)
                frame = None
                frames += 1
                if frames % 100 == 0:
                    gc.collect(0)
            except Exception as exc:
                if name == "gud":
                    with self._lock:
                        if self._active_name == "gud" and gen == self._source_generation:
                            self._baseline_complete = bool(getattr(src, "baseline_complete", False))
                    if not self._baseline_complete:
                        with self._frame_cond:
                            self._latest_frame = None
                            self._frame_cond.notify_all()
                    self.is_gud_connected()
                else:
                    logger.warning("Video capture error on %s: %s", name, exc)
                self._stop_event.wait(timeout=0.25)
                continue
            elapsed = time.monotonic() - t0
            effective_interval = interval
            if name == "gud":
                with self._lock:
                    has_demand = time.monotonic() <= self._demand_until
                effective_interval = min(interval, 0.033) if has_demand else max(interval, 1.0)
            sleep_for = effective_interval - elapsed
            if sleep_for > 0:
                self._wake_event.wait(timeout=sleep_for)

    def _is_cached_frame_valid(self, frame: VideoFrame, active_name: str, gen: int) -> bool:
        if frame.source != active_name:
            return False
        if frame.source_generation not in (0, gen):
            return False
        if not frame.baseline_complete:
            return False
        if active_name == "gud":
            if not self.is_gud_connected():
                return False
            src = self._sources.get("gud")
            if src is not None:
                if hasattr(src, "baseline_complete") and not bool(src.baseline_complete):
                    return False
                if hasattr(src, "connection_epoch") and int(frame.connection_epoch) != int(src.connection_epoch):
                    return False
        elif active_name == "usb_display":
            if frame.timestamp > 0.0 and not self.is_usb_display_connected():
                return False
        return True

    def get_latest_frame(self, refresh: bool = False, timeout_s: float = 3.5) -> VideoFrame:
        """Return latest valid buffered frame, dropping stale/incomplete/old-generation frames."""
        timeout_val = max(0.0, float(timeout_s))
        self.mark_active(2.0)

        with self._lock:
            name = self._active_name
            gen = self._source_generation
            loop_alive = self._running and self._thread is not None and self._thread.is_alive()

        with self._frame_cond:
            cached = self._latest_frame
            start_seq = self._frame_seq

        if not refresh and cached is not None and self._is_cached_frame_valid(cached, name, gen):
            return cached
        if cached is not None and not self._is_cached_frame_valid(cached, name, gen):
            with self._frame_cond:
                if self._latest_frame is cached:
                    self._latest_frame = None

        if loop_alive:
            if timeout_val <= 0.0:
                with self._lock:
                    cur_name = self._active_name
                    cur_gen = self._source_generation
                with self._frame_cond:
                    cur = self._latest_frame
                if not refresh and cur is not None and self._is_cached_frame_valid(cur, cur_name, cur_gen):
                    return cur
                raise TimeoutError(f"Video source {cur_name} returned no frame within {timeout_s:.1f}s")

            self._wake_event.set()
            deadline = time.monotonic() + timeout_val
            while not self._stop_event.is_set():
                with self._lock:
                    cur_name = self._active_name
                    cur_gen = self._source_generation
                with self._frame_cond:
                    cur = self._latest_frame
                    seq = self._frame_seq
                    if (
                        cur is not None
                        and ((not refresh) or seq > start_seq)
                        and self._is_cached_frame_valid(cur, cur_name, cur_gen)
                    ):
                        return cur
                    remaining = deadline - time.monotonic()
                    if remaining <= 0.0:
                        break
                    self._frame_cond.wait(timeout=min(remaining, 0.2))
                self.mark_active(min(2.0, max(0.5, deadline - time.monotonic() + 0.5)))
            with self._lock:
                name = self._active_name
            raise TimeoutError(f"Video source {name} returned no frame within {timeout_s:.1f}s")

        deadline = time.monotonic() + timeout_val
        while True:
            with self._lock:
                name = self._active_name
                src = self._sources[name]
                gen = self._source_generation
            if name == "gud" and (
                not self.is_gud_connected()
                or (hasattr(src, "baseline_complete") and not bool(src.baseline_complete))
            ):
                if time.monotonic() >= deadline:
                    raise TimeoutError(f"Video source {name} returned no frame within {timeout_s:.1f}s")
                time.sleep(0.03)
                continue
            with self._source_op_lock:
                frame = src.read_frame()
            if frame is not None:
                if frame.source_generation not in (0, gen):
                    continue
                tagged = frame if frame.source_generation == gen else replace(frame, source_generation=gen)
                with self._lock:
                    if name != self._active_name or gen != self._source_generation:
                        continue
                    src_baseline = getattr(src, "baseline_complete", None)
                    eff_baseline = bool(tagged.baseline_complete) and (
                        True if src_baseline is None else bool(src_baseline)
                    )
                    self._baseline_complete = eff_baseline
                    if tagged.connection_epoch:
                        self._connection_epoch = int(tagged.connection_epoch)
                    if tagged.display_role:
                        self._display_role = tagged.display_role
                    if hasattr(src, "protocol") and src.protocol:
                        self._protocol = str(src.protocol)
                    frozen = self._frozen
                if eff_baseline:
                    with self._frame_cond:
                        if not frozen:
                            self._latest_frame = tagged
                            self._frame_seq += 1
                        self._frame_cond.notify_all()
                    return tagged
            if time.monotonic() >= deadline:
                raise TimeoutError(f"Video source {name} returned no frame within {timeout_s:.1f}s")
            time.sleep(0.03)

    def get_snapshot(self, timeout_s: float = 3.5) -> VideoFrame:
        return self.get_latest_frame(refresh=True, timeout_s=timeout_s)

    def format_mjpeg_part(self, frame: VideoFrame) -> bytes:
        header = (
            b"--frame\r\n"
            b"Content-Type: image/jpeg\r\n"
            + f"Content-Length: {len(frame.jpeg)}\r\n\r\n".encode("ascii")
        )
        return header + frame.jpeg + b"\r\n"

    def mjpeg_generator(self, fps: float = 10.0, max_frames: int = 0) -> Iterator[bytes]:
        """Yield multipart MJPEG frames capped at the requested FPS."""
        interval = 1.0 / max(1.0, min(30.0, float(fps)))
        count = 0
        while max_frames <= 0 or count < max_frames:
            t0 = time.monotonic()
            self.mark_active(2.0)
            frame = self.get_latest_frame(refresh=not self._running)
            yield self.format_mjpeg_part(frame)
            count += 1
            if max_frames > 0 and count >= max_frames:
                break
            elapsed = time.monotonic() - t0
            if elapsed < interval:
                time.sleep(interval - elapsed)
