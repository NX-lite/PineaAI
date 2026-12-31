"""Thread-safe Emergency Stop controller shared across HID, Voice, and Gateway."""

from __future__ import annotations

import json
import logging
import threading
import time
from collections.abc import Callable
from typing import Optional

import httpx

logger = logging.getLogger(__name__)


class EStopActiveError(RuntimeError):
    """Raised when an operation is blocked because E-Stop is active."""


class EStopController:
    """Coordinates hardware emergency-stop state and notifies listeners on change."""

    def __init__(
        self,
        initial_active: bool = False,
        core_url: Optional[str] = None,
        core_transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        self._lock = threading.Lock()
        self._active = bool(initial_active)
        self._reason = "initial_config" if initial_active else ""
        self._updated_at = time.time()
        self._core_url = core_url.rstrip("/") if core_url else None
        self._core_transport = core_transport
        self._http_lock = threading.Lock()
        self._http_client: Optional[httpx.Client] = None
        self._callbacks: list[Callable[[bool, str], None]] = []

    def is_active(self) -> bool:
        with self._lock:
            return self._active

    @property
    def reason(self) -> str:
        with self._lock:
            return self._reason

    @property
    def updated_at(self) -> float:
        with self._lock:
            return self._updated_at

    def on_change(self, callback: Callable[[bool, str], None]) -> None:
        """Register a listener invoked as callback(active, reason) when state changes."""
        with self._lock:
            self._callbacks.append(callback)

    def set_core_url(self, core_url: Optional[str]) -> None:
        with self._lock:
            self._core_url = core_url.rstrip("/") if core_url else None

    def set_active(
        self,
        active: bool,
        reason: str = "",
        *,
        forward_to_core: bool = True,
        async_callbacks: bool = False,
    ) -> bool:
        """Set E-Stop state, notify local listeners, and forward to core-go."""
        active = bool(active)
        with self._lock:
            self._active = active
            self._reason = reason
            self._updated_at = time.time()
            callbacks = list(self._callbacks)
            core_url = self._core_url

        def _notify_all() -> None:
            for cb in callbacks:
                try:
                    cb(active, reason)
                except Exception as exc:
                    logger.warning("E-Stop callback failed: %s", exc)

            if forward_to_core and core_url:
                self._forward_core(core_url, active, reason)

        if async_callbacks or reason in ("ui_top_bar", "ui_reset", "physical_keyboard"):
            threading.Thread(target=_notify_all, name="pinea-estop-notify", daemon=True).start()
        else:
            _notify_all()

        return active

    def toggle(self, reason: str = "manual_toggle", *, async_callbacks: bool = False) -> bool:
        return self.set_active(
            not self.is_active(),
            reason=reason,
            async_callbacks=async_callbacks,
        )

    def require_clear(self) -> None:
        if self.is_active():
            raise EStopActiveError(self._reason or "estop_active")

    def close(self) -> None:
        with self._http_lock:
            if self._http_client is not None:
                try:
                    self._http_client.close()
                finally:
                    self._http_client = None

    def _get_client(self) -> httpx.Client:
        with self._http_lock:
            if self._http_client is None:
                self._http_client = httpx.Client(timeout=1.0, transport=self._core_transport)
            return self._http_client

    def _forward_core(self, core_url: str, active: bool, reason: str) -> None:
        try:
            self._get_client().post(
                f"{core_url}/estop",
                json={"active": active, "reason": reason},
                timeout=1.0,
            )
        except Exception as exc:
            logger.debug("Unable to forward E-Stop to core %s: %s", core_url, exc)


class CoreEStopSubscriber:
    """Lightweight SSE subscriber keeping EStopController synced with core-go /events."""

    def __init__(
        self,
        core_url: str,
        estop: EStopController,
        *,
        stop_event: Optional[threading.Event] = None,
        transport: Optional[httpx.BaseTransport] = None,
        reconnect_delay: float = 1.5,
    ) -> None:
        self._core_url = core_url.rstrip("/")
        self._estop = estop
        self._stop_event = stop_event or threading.Event()
        self._owns_stop_event = stop_event is None
        self._transport = transport
        self._reconnect_delay = max(0.05, float(reconnect_delay))
        self._thread: Optional[threading.Thread] = None

    def start(self) -> None:
        if self._thread is not None and self._thread.is_alive():
            return
        if self._owns_stop_event:
            self._stop_event.clear()
        self._thread = threading.Thread(target=self._run, name="core-estop-sse", daemon=True)
        self._thread.start()

    def stop(self, timeout: float = 1.5) -> None:
        self._stop_event.set()
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=timeout)
        self._thread = None

    def _dispatch_event(self, ev_type: str, raw_data: str) -> None:
        if ev_type != "estop.triggered":
            return
        try:
            payload = json.loads(raw_data)
        except Exception:
            return
        if not isinstance(payload, dict):
            return
        active = bool(payload.get("active", False))
        reason = str(payload.get("reason", "core_event"))
        self._estop.set_active(active, reason=reason, forward_to_core=False)

    def _run(self) -> None:
        url = f"{self._core_url}/events"
        while not self._stop_event.is_set():
            try:
                with httpx.Client(
                    timeout=httpx.Timeout(connect=2.0, read=30.0, write=5.0, pool=5.0),
                    transport=self._transport,
                ) as client:
                    with client.stream("GET", url) as resp:
                        if resp.status_code != 200:
                            self._stop_event.wait(self._reconnect_delay)
                            continue
                        ev_type = "message"
                        data_lines: list[str] = []
                        for line in resp.iter_lines():
                            if self._stop_event.is_set():
                                break
                            if line == "":
                                if data_lines:
                                    self._dispatch_event(ev_type, "\n".join(data_lines))
                                ev_type = "message"
                                data_lines.clear()
                                continue
                            if line.startswith(":"):
                                continue
                            if line.startswith("event:"):
                                ev_type = line[6:].strip()
                            elif line.startswith("data:"):
                                data_lines.append(line[5:].strip())
            except Exception:
                self._stop_event.wait(self._reconnect_delay)
