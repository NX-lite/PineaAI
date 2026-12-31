"""GUD / Native USB Bulk Display loopback video source backed by pinea-gud."""

from __future__ import annotations

import io
import threading
import time
from typing import Any, Optional

import httpx
from PIL import Image

from .base import VideoFrame, VideoSource

_TOPOLOGY_INT_TO_STR: dict[int, str] = {
    0: "unchanged",
    1: "clone",
    2: "extend",
    3: "internal",
}
_TOPOLOGY_STR_TO_INT: dict[str, int] = {v: k for k, v in _TOPOLOGY_INT_TO_STR.items()}


def normalize_topology_name(value: Any, *, default: str = "clone") -> str:
    """Normalize topology value (int 0..3 or string) to canonical lowercase name."""
    if value is None:
        return default
    if isinstance(value, bool):
        raise ValueError("topology must not be a boolean")
    if isinstance(value, int):
        if value not in _TOPOLOGY_INT_TO_STR:
            raise ValueError(f"Unsupported topology code: {value}")
        return _TOPOLOGY_INT_TO_STR[value]
    s = str(value).strip().lower()
    if s in ("0", "1", "2", "3"):
        return _TOPOLOGY_INT_TO_STR[int(s)]
    if s in _TOPOLOGY_STR_TO_INT:
        return s
    raise ValueError(f"Unsupported display topology: {value!r}")


class GUDVideoSource(VideoSource):
    """Polls pinea-gud loopback HTTP endpoints (/status, /frame.jpg, /display-config, /topology)."""

    name = "gud"

    def __init__(
        self,
        base_url: str = "http://127.0.0.1:4097",
        timeout: float = 0.8,
        timeout_s: Optional[float] = None,
        transport: Optional[httpx.BaseTransport] = None,
        connected_ttl_s: float = 2.5,
        offline_ttl_s: float = 4.0,
    ) -> None:
        self._base_url = (base_url or "http://127.0.0.1:4097").rstrip("/")
        eff_timeout = timeout_s if timeout_s is not None else timeout
        self._timeout = max(0.1, float(eff_timeout))
        self._transport = transport
        self._connected_ttl_s = max(0.0, float(connected_ttl_s))
        self._offline_ttl_s = max(0.0, float(offline_ttl_s))
        self._client_lock = threading.Lock()
        self._client: Optional[httpx.Client] = None
        self._status_lock = threading.Lock()
        self._status_cached: Optional[bool] = None
        self._status_expires_at: float = 0.0
        self._frame_lock = threading.Lock()
        self._latest_frame: Optional[VideoFrame] = None
        self._connected = False
        self._connection_epoch: int = 0
        self._baseline_complete: bool = False
        self._protocol: str = ""
        self._display_role: str = ""
        self._frame_seq: int = 0
        self._width = 1280
        self._height = 720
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

    def _get_client(self) -> httpx.Client:
        with self._client_lock:
            if self._client is None:
                self._client = httpx.Client(timeout=self._timeout, transport=self._transport)
            return self._client

    @property
    def connection_epoch(self) -> int:
        with self._status_lock:
            return self._connection_epoch

    @property
    def baseline_complete(self) -> bool:
        with self._status_lock:
            return self._connected and self._baseline_complete

    @property
    def has_full_frame(self) -> bool:
        return self.baseline_complete

    @property
    def protocol(self) -> str:
        with self._status_lock:
            return self._protocol

    @property
    def display_role(self) -> str:
        with self._status_lock:
            return self._display_role

    @property
    def frame_seq(self) -> int:
        with self._status_lock:
            return self._frame_seq

    @property
    def desired_topology(self) -> str:
        with self._status_lock:
            return self._desired_topology

    @property
    def config_seq(self) -> int:
        with self._status_lock:
            return self._config_seq

    @property
    def display_config(self) -> dict[str, Any]:
        with self._status_lock:
            return dict(self._display_config)

    def status_snapshot(self) -> dict[str, Any]:
        with self._status_lock:
            return {
                "connected": self._connected,
                "connection_epoch": self._connection_epoch,
                "baseline_complete": self._connected and self._baseline_complete,
                "protocol": self._protocol,
                "display_role": self._display_role,
                "frame_seq": self._frame_seq,
                "width": self._width,
                "height": self._height,
                "desired_topology": self._desired_topology,
                "config_seq": self._config_seq,
                "display_config": dict(self._display_config),
            }

    def _clear_stale_frame(self) -> None:
        with self._frame_lock:
            self._latest_frame = None

    def _apply_display_config_payload_locked(self, cfg: dict[str, Any]) -> dict[str, Any]:
        merged = dict(self._display_config)
        w = cfg.get("desired_width", cfg.get("width"))
        h = cfg.get("desired_height", cfg.get("height"))
        hz = cfg.get("desired_refresh_hz", cfg.get("refresh_hz"))
        smw = cfg.get("stream_max_width")
        smh = cfg.get("stream_max_height")
        mhz = cfg.get("max_refresh_hz")
        topo_raw = cfg.get("desired_topology", cfg.get("topology"))
        cseq_raw = cfg.get("config_seq")

        if isinstance(w, int) and not isinstance(w, bool) and w >= 0:
            merged["width"] = w
        if isinstance(h, int) and not isinstance(h, bool) and h >= 0:
            merged["height"] = h
        if isinstance(hz, int) and not isinstance(hz, bool) and hz >= 0:
            merged["refresh_hz"] = hz
        if isinstance(smw, int) and not isinstance(smw, bool) and smw > 0:
            merged["stream_max_width"] = smw
        if isinstance(smh, int) and not isinstance(smh, bool) and smh > 0:
            merged["stream_max_height"] = smh
        if isinstance(mhz, int) and not isinstance(mhz, bool) and mhz > 0:
            merged["max_refresh_hz"] = mhz
        if topo_raw is not None:
            try:
                topo_name = normalize_topology_name(topo_raw, default=self._desired_topology)
                merged["topology"] = topo_name
                self._desired_topology = topo_name
            except ValueError:
                pass
        cseq = _parse_nonneg_int_any(cseq_raw, default=self._config_seq)
        merged["config_seq"] = cseq
        self._config_seq = cseq
        self._display_config = merged
        return dict(merged)

    def _apply_status_payload_locked(self, data: dict[str, Any]) -> bool:
        connected = bool(data.get("ok", True) and data.get("connected", data.get("usb_connected", False)))
        prev_epoch = self._connection_epoch
        epoch_raw = data.get("connection_epoch", data.get("epoch"))
        epoch = _parse_nonneg_int_any(epoch_raw, default=prev_epoch)
        if "baseline_complete" in data:
            baseline = bool(data.get("baseline_complete")) and connected
        elif "has_full_frame" in data:
            baseline = bool(data.get("has_full_frame")) and connected
        else:
            baseline = connected

        proto_raw = data.get("protocol")
        if proto_raw is None or str(proto_raw).strip() == "":
            proto_raw = data.get("mode") or data.get("transport")
        proto = str(proto_raw or "").strip()

        role = str(data.get("display_role") or "").strip()
        if not role and proto:
            role = _infer_display_role(proto)

        seq_raw = data.get("frame_seq")
        if seq_raw is None:
            seq_raw = data.get("frames")
        frame_seq = _parse_nonneg_int_any(seq_raw, default=self._frame_seq)

        w = data.get("width")
        h = data.get("height")
        if isinstance(w, int) and w > 0:
            self._width = w
        if isinstance(h, int) and h > 0:
            self._height = h

        dc_raw = data.get("display_config")
        if isinstance(dc_raw, dict):
            self._apply_display_config_payload_locked(dc_raw)
        if "desired_topology" in data:
            try:
                topo_name = normalize_topology_name(data.get("desired_topology"), default=self._desired_topology)
                self._desired_topology = topo_name
                self._display_config["topology"] = topo_name
            except ValueError:
                pass
        if "config_seq" in data:
            cseq = _parse_nonneg_int_any(data.get("config_seq"), default=self._config_seq)
            self._config_seq = cseq
            self._display_config["config_seq"] = cseq

        self._connected = connected
        self._connection_epoch = epoch
        self._baseline_complete = baseline
        if proto:
            self._protocol = proto
        self._display_role = role
        self._frame_seq = frame_seq

        if not connected or not baseline or (prev_epoch != 0 and epoch != prev_epoch):
            self._clear_stale_frame()

        if connected:
            self._status_cached = True
            self._status_expires_at = time.monotonic() + self._connected_ttl_s
        else:
            self._status_cached = None
            self._status_expires_at = 0.0
        return connected

    def is_connected(self, force: bool = False) -> bool:
        """Probe pinea-gud /status with TTL caching and negative backoff."""
        now = time.monotonic()
        with self._status_lock:
            if not force and self._status_cached is not None and now < self._status_expires_at:
                return self._status_cached
            probe_timeout = min(self._timeout, 0.35)
            try:
                resp = self._get_client().get(
                    f"{self._base_url}/status",
                    timeout=probe_timeout,
                )
                if resp.status_code != 200:
                    self._connected = False
                    self._baseline_complete = False
                    self._status_cached = False
                    self._status_expires_at = time.monotonic() + self._offline_ttl_s
                    self._clear_stale_frame()
                    return False
                data = resp.json()
                if not isinstance(data, dict):
                    self._connected = False
                    self._baseline_complete = False
                    self._status_cached = False
                    self._status_expires_at = time.monotonic() + self._offline_ttl_s
                    self._clear_stale_frame()
                    return False
                return self._apply_status_payload_locked(data)
            except Exception:
                self._connected = False
                self._baseline_complete = False
                self._status_cached = False
                self._status_expires_at = time.monotonic() + self._offline_ttl_s
                self._clear_stale_frame()
                return False

    def is_available(self, force: bool = False) -> bool:
        return self.is_connected(force=force)

    def get_display_config(self) -> dict[str, Any]:
        """Fetch current USB display negotiation & topology config from pinea-gud."""
        resp = self._get_client().get(
            f"{self._base_url}/display-config",
            timeout=self._timeout,
        )
        if resp.status_code != 200:
            raise RuntimeError(f"GUD /display-config failed: HTTP {resp.status_code}")
        data = resp.json()
        if not isinstance(data, dict):
            raise RuntimeError("GUD /display-config returned invalid JSON object")
        payload = data.get("display_config") if isinstance(data.get("display_config"), dict) else data
        with self._status_lock:
            return self._apply_display_config_payload_locked(payload)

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
        """Update pinea-gud display negotiation config (/display-config or /topology)."""
        body: dict[str, Any] = {}
        if width is not None:
            if isinstance(width, bool) or not isinstance(width, int) or (width != 0 and not (640 <= width <= 3840)):
                raise ValueError("width must be 0 or in [640, 3840]")
            body["width"] = width
        if height is not None:
            if isinstance(height, bool) or not isinstance(height, int) or (height != 0 and not (480 <= height <= 2160)):
                raise ValueError("height must be 0 or in [480, 2160]")
            body["height"] = height
        if refresh_hz is not None:
            if (
                isinstance(refresh_hz, bool)
                or not isinstance(refresh_hz, int)
                or (refresh_hz != 0 and not (10 <= refresh_hz <= 120))
            ):
                raise ValueError("refresh_hz must be 0 or in [10, 120]")
            body["refresh_hz"] = refresh_hz
        if stream_max_width is not None:
            if isinstance(stream_max_width, bool) or not isinstance(stream_max_width, int) or not (320 <= stream_max_width <= 3840):
                raise ValueError("stream_max_width must be in [320, 3840]")
            body["stream_max_width"] = stream_max_width
        if stream_max_height is not None:
            if isinstance(stream_max_height, bool) or not isinstance(stream_max_height, int) or not (240 <= stream_max_height <= 2160):
                raise ValueError("stream_max_height must be in [240, 2160]")
            body["stream_max_height"] = stream_max_height
        if max_refresh_hz is not None:
            if isinstance(max_refresh_hz, bool) or not isinstance(max_refresh_hz, int) or not (10 <= max_refresh_hz <= 120):
                raise ValueError("max_refresh_hz must be in [10, 120]")
            body["max_refresh_hz"] = max_refresh_hz
        topo_norm: Optional[str] = None
        if topology is not None:
            topo_norm = normalize_topology_name(topology)
            body["topology"] = topo_norm

        if not body:
            return self.get_display_config()

        if topo_norm in ("clone", "extend", "internal") and len(body) == 1:
            resp = self._get_client().post(
                f"{self._base_url}/topology",
                json={"topology": topo_norm},
                timeout=self._timeout,
            )
            if resp.status_code == 404:
                resp = self._get_client().post(
                    f"{self._base_url}/display-config",
                    json=body,
                    timeout=self._timeout,
                )
        else:
            resp = self._get_client().post(
                f"{self._base_url}/display-config",
                json=body,
                timeout=self._timeout,
            )

        if resp.status_code != 200:
            raise RuntimeError(f"GUD display config update failed: HTTP {resp.status_code}")
        data = resp.json()
        if not isinstance(data, dict):
            raise RuntimeError("GUD display config update returned invalid JSON")
        payload = data.get("display_config") if isinstance(data.get("display_config"), dict) else data
        with self._status_lock:
            merged = self._apply_display_config_payload_locked(payload)
            self._status_cached = None
            self._status_expires_at = 0.0
            return merged

    def open(self) -> None:
        self._get_client()

    def close(self) -> None:
        with self._client_lock:
            if self._client is not None:
                try:
                    self._client.close()
                finally:
                    self._client = None
        self._clear_stale_frame()
        with self._status_lock:
            self._status_cached = None
            self._status_expires_at = 0.0
            self._connected = False
            self._baseline_complete = False

    def latest_frame(self) -> Optional[VideoFrame]:
        with self._status_lock:
            if not self._connected or not self._baseline_complete:
                return None
        with self._frame_lock:
            return self._latest_frame

    def read_frame(self) -> VideoFrame:
        resp = self._get_client().get(
            f"{self._base_url}/frame.jpg",
            timeout=self._timeout,
        )
        if resp.status_code != 200 or not resp.content:
            err_detail = ""
            if resp.status_code == 503:
                try:
                    err_json = resp.json()
                    if isinstance(err_json, dict) and err_json.get("error"):
                        err_detail = str(err_json["error"])
                except Exception:
                    err_detail = ""
                with self._status_lock:
                    self._baseline_complete = False
                    if "baseline_incomplete" not in err_detail or "disconnected" in err_detail:
                        self._connected = False
                    self._status_cached = None
                    self._status_expires_at = 0.0
                self._clear_stale_frame()
            suffix = f" ({err_detail})" if err_detail else ""
            raise RuntimeError(f"GUD /frame.jpg failed: HTTP {resp.status_code}{suffix}")

        jpeg_bytes = resp.content
        width = _parse_positive_int(resp.headers.get("X-Frame-Width") or resp.headers.get("X-Width"))
        height = _parse_positive_int(resp.headers.get("X-Frame-Height") or resp.headers.get("X-Height"))
        ts = _parse_timestamp(resp.headers.get("X-Frame-Timestamp"))

        if width <= 0 or height <= 0:
            with Image.open(io.BytesIO(jpeg_bytes)) as img:
                width, height = img.size

        hdr_epoch = _parse_nonneg_int_opt(resp.headers.get("X-Connection-Epoch"))
        hdr_baseline = _parse_bool_header(resp.headers.get("X-Baseline-Complete"))
        hdr_proto = (resp.headers.get("X-GUD-Protocol") or resp.headers.get("X-Video-Protocol") or "").strip()
        hdr_role = (resp.headers.get("X-Display-Role") or "").strip()

        with self._status_lock:
            if hdr_epoch is not None:
                self._connection_epoch = hdr_epoch
            if hdr_proto:
                self._protocol = hdr_proto
            if hdr_role:
                self._display_role = hdr_role
            elif not self._display_role and self._protocol:
                self._display_role = _infer_display_role(self._protocol)

            if hdr_baseline is not None:
                self._baseline_complete = hdr_baseline
            else:
                self._baseline_complete = True

            self._width = width
            self._height = height
            self._connected = True
            self._status_cached = True
            self._status_expires_at = time.monotonic() + self._connected_ttl_s
            epoch = self._connection_epoch
            baseline = self._baseline_complete
            role = self._display_role

        frame = VideoFrame(
            jpeg=jpeg_bytes,
            width=width,
            height=height,
            timestamp=ts,
            source=self.name,
            connection_epoch=epoch,
            baseline_complete=baseline,
            display_role=role,
        )
        with self._frame_lock:
            self._latest_frame = frame if baseline else None
        return frame


def _infer_display_role(protocol: str) -> str:
    p = protocol.strip().lower()
    if p in ("idd-bulk", "idd_bulk", "pnib"):
        return "usb_virtual_display"
    if p in ("driverkit", "macos-usb", "macos_driverkit"):
        return "usb_virtual_display"
    if p in ("gud", "ffs"):
        return "usb_virtual_display"
    if p == "adb":
        return "wired_adb_screen"
    return "usb_virtual_display"


def _parse_positive_int(raw: Optional[str]) -> int:
    if raw:
        try:
            val = int(raw.strip())
            if val > 0:
                return val
        except ValueError:
            pass
    return 0


def _parse_nonneg_int_opt(raw: Optional[str]) -> Optional[int]:
    if raw is None or not raw.strip():
        return None
    try:
        val = int(raw.strip())
        return val if val >= 0 else None
    except ValueError:
        return None


def _parse_nonneg_int_any(raw: Any, default: int = 0) -> int:
    if raw is None or isinstance(raw, bool):
        return default
    try:
        val = int(raw)
        return val if val >= 0 else default
    except (TypeError, ValueError):
        return default


def _parse_bool_header(raw: Optional[str]) -> Optional[bool]:
    if raw is None or not raw.strip():
        return None
    val = raw.strip().lower()
    if val in ("1", "true", "yes", "on"):
        return True
    if val in ("0", "false", "no", "off"):
        return False
    return None


def _parse_timestamp(raw: Optional[str]) -> float:
    if not raw:
        return time.time()
    try:
        val = float(raw.strip())
        return val if val > 0 else time.time()
    except ValueError:
        return time.time()
