"""Cross-platform screen capture, virtual display, and PNVD/HTTP push sender."""

from __future__ import annotations

import ctypes
import hashlib
import io
import json
import os
import re
import selectors
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Callable, Protocol, Sequence

from pinea_host.client import DEFAULT_GATEWAY_URL, PineaError


PNVD_MAGIC = b"PNVD"
PNVD_VERSION = 1
PNVD_CODEC_JPEG = 1
PNVD_FLAG_VIRTUAL = 0x01
PNVD_HEADER_STRUCT = struct.Struct("!4sBBHHHII")  # 20 bytes big-endian
PNVD_MAX_PAYLOAD = 4 * 1024 * 1024  # 4 MiB

DEFAULT_TCP_PORT = 8081
DEFAULT_HTTP_PORT = 8080
MAX_FRAME_DIMENSION = 4096
DEFAULT_MAX_WIDTH = 1920
DEFAULT_MAX_HEIGHT = 1080
DEFAULT_MDNS_TIMEOUT = 0.8
DEFAULT_ERROR_LOG_INTERVAL_SEC = 2.0
DEFAULT_PROBE_HOSTS: tuple[str, ...] = ("10.139.38.1", "10.139.37.1", "127.0.0.1")
DEFAULT_KEEPALIVE_SEC = 2.0


class PineaDisplayError(PineaError):
    """Raised when screen capture, virtual display setup, or frame push fails."""


@dataclass
class MonitorInfo:
    """Metadata describing a physical or virtual display output."""

    index: int
    name: str
    width: int
    height: int
    x: int = 0
    y: int = 0
    display_id: int | None = None
    is_primary: bool = False
    is_virtual: bool = False


@dataclass
class CapturedFrame:
    """Single captured JPEG frame and its dimensions/digest."""

    jpeg_bytes: bytes
    width: int
    height: int
    sha256: str


@dataclass
class DisplayStats:
    """Summary counters for a display streaming session."""

    frames_captured: int = 0
    frames_sent: int = 0
    frames_skipped: int = 0
    bytes_sent: int = 0
    errors: int = 0


class FrameTransport(Protocol):
    """Transport interface for pushing JPEG frames to PineaCAM."""

    def send_frame(
        self,
        jpeg_bytes: bytes,
        width: int,
        height: int,
        seq: int,
        *,
        virtual: bool = False,
    ) -> None:
        ...

    def close(self) -> None:
        ...


def encode_pnvd_frame(
    jpeg_bytes: bytes,
    width: int,
    height: int,
    seq: int,
    *,
    virtual: bool = False,
    codec: int = PNVD_CODEC_JPEG,
) -> bytes:
    """Encode a 20-byte PNVD big-endian header followed by the JPEG payload."""
    payload_len = len(jpeg_bytes)
    if payload_len < 1 or payload_len > PNVD_MAX_PAYLOAD:
        raise ValueError(
            f"JPEG payload length {payload_len} outside valid range 1..{PNVD_MAX_PAYLOAD}"
        )
    if not (0 <= width <= 65535 and 0 <= height <= 65535):
        raise ValueError(f"Frame dimensions ({width}x{height}) exceed uint16 range")
    flags = PNVD_FLAG_VIRTUAL if virtual else 0
    header = PNVD_HEADER_STRUCT.pack(
        PNVD_MAGIC,
        PNVD_VERSION,
        codec & 0xFF,
        flags,
        width,
        height,
        seq & 0xFFFFFFFF,
        payload_len,
    )
    return header + jpeg_bytes


def decode_pnvd_header(header: bytes) -> dict[str, Any]:
    """Decode and validate a 20-byte PNVD header."""
    if len(header) != PNVD_HEADER_STRUCT.size:
        raise ValueError(
            f"Expected {PNVD_HEADER_STRUCT.size}-byte PNVD header, got {len(header)}"
        )
    magic, version, codec, flags, width, height, seq, payload_len = (
        PNVD_HEADER_STRUCT.unpack(header)
    )
    if magic != PNVD_MAGIC:
        raise ValueError(f"Invalid PNVD magic: {magic!r}")
    return {
        "version": version,
        "codec": codec,
        "flags": flags,
        "virtual": bool(flags & PNVD_FLAG_VIRTUAL),
        "width": width,
        "height": height,
        "seq": seq,
        "payload_len": payload_len,
    }


def parse_jpeg_dimensions(data: bytes) -> tuple[int, int]:
    """Extract (width, height) from a JPEG stream using pure Python stdlib."""
    if len(data) < 4 or not data.startswith(b"\xff\xd8"):
        return 0, 0
    pos = 2
    size = len(data)
    while pos + 1 < size:
        if data[pos] != 0xFF:
            pos += 1
            continue
        while pos < size and data[pos] == 0xFF:
            pos += 1
        if pos >= size:
            break
        marker = data[pos]
        pos += 1
        if marker in (0x00, 0x01) or (0xD0 <= marker <= 0xD9):
            if marker == 0xD9:
                break
            continue
        if pos + 2 > size:
            break
        seg_len = struct.unpack(">H", data[pos : pos + 2])[0]
        if seg_len < 2 or pos + seg_len > size:
            break
        if marker in (
            0xC0, 0xC1, 0xC2, 0xC3,
            0xC5, 0xC6, 0xC7,
            0xC9, 0xCA, 0xCB,
            0xCD, 0xCE, 0xCF,
        ):
            if pos + 7 <= size:
                height, width = struct.unpack(">HH", data[pos + 3 : pos + 7])
                return int(width), int(height)
            break
        pos += seg_len
    return 0, 0


def _run_bounded_command(cmd: Sequence[str], timeout: float) -> str:
    """Run a command with a strict <=1.0s timeout, terminating any long-running process."""
    bounded = min(1.0, max(0.05, float(timeout)))
    try:
        proc = subprocess.Popen(
            list(cmd),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
    except OSError:
        return ""

    try:
        out, _ = proc.communicate(timeout=bounded)
        return out or ""
    except subprocess.TimeoutExpired as exc:
        proc.terminate()
        try:
            rest, _ = proc.communicate(timeout=0.2)
        except subprocess.TimeoutExpired:
            proc.kill()
            rest, _ = proc.communicate(timeout=0.2)
        if rest:
            return rest
        if isinstance(exc.stdout, bytes):
            return exc.stdout.decode("utf-8", errors="replace")
        return exc.stdout or ""


def _parse_mdns_candidates(output: str) -> list[str]:
    """Extract unique maixcam2-*.local hostnames from dns-sd or avahi-browse output."""
    candidates: list[str] = []
    seen: set[str] = set()

    def _add(hostname: str) -> None:
        norm = hostname.strip().rstrip(".").lower()
        if not norm:
            return
        if not norm.endswith(".local"):
            norm = f"{norm}.local"
        if norm not in seen:
            seen.add(norm)
            candidates.append(norm)

    for line in output.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        if stripped.startswith("="):
            parts = stripped.split(";")
            if len(parts) >= 7:
                host_field = parts[6].strip()
                if "maixcam2" in host_field.lower():
                    _add(host_field)
                    continue
        if " Rmv " in f" {stripped} ":
            continue
        match = re.search(r"\b(maixcam2(?:-[A-Za-z0-9-]+)?)\b", stripped, re.IGNORECASE)
        if match:
            _add(match.group(1))

    if "maixcam2.local" not in seen:
        candidates.append("maixcam2.local")
    return candidates


def discover_mdns_hosts(timeout: float = DEFAULT_MDNS_TIMEOUT) -> list[str]:
    """Discover maixcam2-*.local mDNS hosts within a <=1.0s bounded lookup."""
    bounded = min(1.0, max(0.05, float(timeout)))
    output = ""
    if sys.platform == "darwin" and shutil.which("dns-sd"):
        output = _run_bounded_command(["dns-sd", "-B", "_ssh._tcp", "local."], bounded)
    elif sys.platform.startswith("linux") and shutil.which("avahi-browse"):
        output = _run_bounded_command(["avahi-browse", "-rt", "-p", "_ssh._tcp"], bounded)
    return _parse_mdns_candidates(output)


def _resolve_ipv4_addresses(host: str, port: int) -> list[str]:
    """Resolve hostname to unique IPv4 addresses."""
    try:
        infos = socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)
    except OSError:
        return []
    addrs: list[str] = []
    seen: set[str] = set()
    for info in infos:
        sockaddr = info[4]
        if not sockaddr:
            continue
        ip = str(sockaddr[0])
        if ip not in seen:
            seen.add(ip)
            addrs.append(ip)
    return addrs


def _probe_tcp(host: str, port: int, timeout: float) -> bool:
    try:
        with socket.create_connection((host, port), timeout=timeout):
            return True
    except OSError:
        return False


def discover_host(
    port: int = DEFAULT_TCP_PORT,
    candidates: Sequence[str] | None = None,
    timeout: float = 0.5,
    mdns_timeout: float = DEFAULT_MDNS_TIMEOUT,
) -> str | None:
    """Probe USB-C NCM/RNDIS, mDNS maixcam2-*.local, and localhost candidates."""
    if candidates is not None:
        for host in candidates:
            if host.lower().endswith(".local"):
                for ip in _resolve_ipv4_addresses(host, port):
                    if _probe_tcp(ip, port, timeout):
                        return ip
            elif _probe_tcp(host, port, timeout):
                return host
        return None

    for usb_host in ("10.139.38.1", "10.139.37.1"):
        if _probe_tcp(usb_host, port, timeout):
            return usb_host

    for mdns_host in discover_mdns_hosts(timeout=mdns_timeout):
        for ip in _resolve_ipv4_addresses(mdns_host, port):
            if _probe_tcp(ip, port, timeout):
                return ip

    if _probe_tcp("127.0.0.1", port, timeout):
        return "127.0.0.1"
    return None


discover_pinea_host = discover_host


def resolve_display_target(
    *,
    host: str | None = None,
    port: int = DEFAULT_TCP_PORT,
    http_port: int = DEFAULT_HTTP_PORT,
    http_url: str | None = None,
    transport: str = "tcp",
    timeout: float = 0.5,
    probe_candidates: Sequence[str] | None = None,
) -> tuple[str, int, str]:
    """Resolve target (host, tcp_port, http_base_url) with USB/mDNS/local auto-discovery."""
    if http_url:
        parsed = urllib.parse.urlparse(http_url)
        resolved_host = parsed.hostname or host or "127.0.0.1"
        return resolved_host, port, http_url.rstrip("/")

    if host:
        if "://" in host:
            parsed = urllib.parse.urlparse(host)
            resolved_host = parsed.hostname or host
        else:
            resolved_host = host
        return resolved_host, port, f"http://{resolved_host}:{int(http_port)}"

    probe_port = int(http_port) if transport == "http" else port
    discovered = discover_host(
        port=probe_port, candidates=probe_candidates, timeout=timeout
    )
    if discovered:
        return discovered, port, f"http://{discovered}:{int(http_port)}"

    env_url = os.environ.get("PINEA_GATEWAY_URL")
    if env_url:
        parsed = urllib.parse.urlparse(env_url)
        if parsed.hostname:
            return parsed.hostname, port, env_url.rstrip("/")

    probed_desc = (
        ", ".join(probe_candidates)
        if probe_candidates is not None
        else "10.139.38.1, 10.139.37.1, mDNS maixcam2-*.local, 127.0.0.1"
    )
    raise PineaDisplayError(
        f"No reachable PineaCAM host found on port {probe_port} "
        f"(probed {probed_desc}). Pass --host or --http-url explicitly."
    )


class FrameDeduplicator:
    """Skip identical consecutive frames until keepalive interval elapses."""

    def __init__(self, keepalive_sec: float = DEFAULT_KEEPALIVE_SEC) -> None:
        self.keepalive_sec = max(0.0, float(keepalive_sec))
        self.last_hash: str | None = None
        self.last_sent_at: float | None = None

    def should_send(self, frame_hash: str, now: float | None = None) -> bool:
        """Return True if frame differs from previous or keepalive has expired."""
        ts = time.monotonic() if now is None else now
        if self.last_hash is None or frame_hash != self.last_hash:
            return True
        if self.keepalive_sec > 0.0 and self.last_sent_at is not None:
            return (ts - self.last_sent_at) >= self.keepalive_sec
        return False

    def mark_sent(self, frame_hash: str, now: float | None = None) -> None:
        """Record successful transmission of frame_hash."""
        ts = time.monotonic() if now is None else now
        self.last_hash = frame_hash
        self.last_sent_at = ts


class PNVDTcpTransport:
    """Persistent TCP client sending 20-byte PNVD frames with auto-reconnect."""

    def __init__(
        self,
        host: str,
        port: int = DEFAULT_TCP_PORT,
        timeout: float = 5.0,
        reconnect_attempts: int = 2,
    ) -> None:
        self.host = host
        self.port = int(port)
        self.timeout = float(timeout)
        self.reconnect_attempts = max(1, int(reconnect_attempts))
        self.connect_count = 0
        self._sock: socket.socket | None = None

    def connect(self) -> None:
        """Establish a TCP connection to the PNVD receiver."""
        self.close()
        sock = socket.create_connection((self.host, self.port), timeout=self.timeout)
        try:
            sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        except OSError:
            pass
        self._sock = sock
        self.connect_count += 1

    def close(self) -> None:
        """Close active TCP socket if open."""
        if self._sock is not None:
            try:
                self._sock.close()
            except OSError:
                pass
            self._sock = None

    def _socket_needs_reconnect(self) -> bool:
        if self._sock is None:
            return True
        try:
            sel = selectors.DefaultSelector()
            try:
                sel.register(self._sock, selectors.EVENT_READ)
                events = sel.select(timeout=0.0)
            finally:
                sel.close()
            if events:
                peek = self._sock.recv(1, socket.MSG_PEEK)
                if peek == b"":
                    return True
        except BlockingIOError:
            return False
        except OSError:
            return True
        return False

    def send_frame(
        self,
        jpeg_bytes: bytes,
        width: int,
        height: int,
        seq: int,
        *,
        virtual: bool = False,
    ) -> None:
        """Pack and transmit a PNVD frame, reconnecting once on socket error."""
        packet = encode_pnvd_frame(
            jpeg_bytes, width, height, seq, virtual=virtual, codec=PNVD_CODEC_JPEG
        )
        last_exc: OSError | None = None
        for attempt in range(self.reconnect_attempts):
            try:
                if self._socket_needs_reconnect():
                    self.connect()
                assert self._sock is not None
                self._sock.sendall(packet)
                return
            except OSError as exc:
                last_exc = exc
                self.close()
                if attempt + 1 < self.reconnect_attempts:
                    continue
        raise PineaDisplayError(
            f"PNVD TCP send failed to {self.host}:{self.port}: {last_exc}"
        ) from last_exc


class HTTPPushTransport:
    """HTTP fallback sender posting JPEG frames to POST /api/v1/video/push."""

    def __init__(
        self,
        base_url: str = DEFAULT_GATEWAY_URL,
        timeout: float = 5.0,
        token: str | None = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.timeout = float(timeout)
        self.token = token if token is not None else os.environ.get("PINEA_HOST_TOKEN")

    def close(self) -> None:
        """No persistent resources held."""
        return None

    def send_frame(
        self,
        jpeg_bytes: bytes,
        width: int,
        height: int,
        seq: int,
        *,
        virtual: bool = False,
    ) -> None:
        """POST JPEG bytes to /api/v1/video/push with frozen PineaCAM headers."""
        del seq  # HTTP endpoint is stateless and derives timing server-side.
        if len(jpeg_bytes) < 1 or len(jpeg_bytes) > PNVD_MAX_PAYLOAD:
            raise ValueError(
                f"JPEG payload length {len(jpeg_bytes)} outside valid range 1..{PNVD_MAX_PAYLOAD}"
            )
        headers = {
            "Content-Type": "image/jpeg",
            "X-Frame-Width": str(width),
            "X-Frame-Height": str(height),
            "X-Display-Virtual": "1" if virtual else "0",
        }
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"

        url = f"{self.base_url}/api/v1/video/push"
        req = urllib.request.Request(url, data=jpeg_bytes, headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                resp.read()
        except (urllib.error.HTTPError, urllib.error.URLError) as exc:
            raise PineaDisplayError(f"HTTP push failed for {url}: {exc}") from exc


def _try_import_mss() -> Any | None:
    try:
        import mss  # type: ignore[import-not-found]

        return mss
    except ImportError:
        return None


def _try_import_pil() -> tuple[Any | None, Any | None]:
    try:
        from PIL import Image, ImageGrab  # type: ignore[import-not-found]

        return Image, ImageGrab
    except ImportError:
        return None, None


class _CGRect(ctypes.Structure):
    class _CGPoint(ctypes.Structure):
        _fields_ = [("x", ctypes.c_double), ("y", ctypes.c_double)]

    class _CGSize(ctypes.Structure):
        _fields_ = [("width", ctypes.c_double), ("height", ctypes.c_double)]

    _fields_ = [("origin", _CGPoint), ("size", _CGSize)]


def _load_coregraphics() -> ctypes.CDLL | None:
    if sys.platform != "darwin":
        return None
    cg_path = "/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics"
    try:
        cg = ctypes.CDLL(cg_path)
    except OSError:
        return None
    cg.CGGetActiveDisplayList.argtypes = [
        ctypes.c_uint32,
        ctypes.POINTER(ctypes.c_uint32),
        ctypes.POINTER(ctypes.c_uint32),
    ]
    cg.CGGetActiveDisplayList.restype = ctypes.c_int32
    cg.CGDisplayBounds.argtypes = [ctypes.c_uint32]
    cg.CGDisplayBounds.restype = _CGRect
    cg.CGMainDisplayID.argtypes = []
    cg.CGMainDisplayID.restype = ctypes.c_uint32
    return cg


def _macos_system_profiler_displays() -> dict[int, tuple[str, bool]]:
    """Return {display_id: (name, is_virtual)} from system_profiler when available."""
    try:
        proc = subprocess.run(
            ["system_profiler", "SPDisplaysDataType", "-json"],
            capture_output=True,
            text=True,
            timeout=3.0,
            check=False,
        )
        if proc.returncode != 0 or not proc.stdout:
            return {}
        data = json.loads(proc.stdout)
    except (OSError, subprocess.SubprocessError, json.JSONDecodeError):
        return {}

    result: dict[int, tuple[str, bool]] = {}
    for gpu in data.get("SPDisplaysDataType") or []:
        for ndrv in gpu.get("spdisplays_ndrvs") or []:
            raw_id = ndrv.get("_spdisplays_displayID")
            if raw_id is None:
                continue
            try:
                did = int(str(raw_id), 0)
            except ValueError:
                continue
            name = str(ndrv.get("_name") or f"Display {did}")
            conn_type = str(ndrv.get("spdisplays_connection_type") or "").lower()
            is_virtual = "virtual" in name.lower() or "virtual" in conn_type
            result[did] = (name, is_virtual)
    return result


def _list_monitors_macos() -> list[MonitorInfo]:
    cg = _load_coregraphics()
    profiler_meta = _macos_system_profiler_displays()
    monitors: list[MonitorInfo] = []
    if cg is not None:
        max_displays = 16
        ids = (ctypes.c_uint32 * max_displays)()
        count = ctypes.c_uint32(0)
        if cg.CGGetActiveDisplayList(max_displays, ids, ctypes.byref(count)) == 0:
            main_id = int(cg.CGMainDisplayID())
            for idx in range(int(count.value)):
                did = int(ids[idx])
                rect = cg.CGDisplayBounds(did)
                name, is_virtual = profiler_meta.get(
                    did, (f"Display {idx + 1}", False)
                )
                monitors.append(
                    MonitorInfo(
                        index=idx,
                        name=name,
                        width=int(round(rect.size.width)),
                        height=int(round(rect.size.height)),
                        x=int(round(rect.origin.x)),
                        y=int(round(rect.origin.y)),
                        display_id=did,
                        is_primary=(did == main_id),
                        is_virtual=is_virtual,
                    )
                )
            if monitors:
                return monitors

    mss = _try_import_mss()
    if mss is not None:
        with mss.mss() as sct:
            for idx, mon in enumerate(sct.monitors[1:]):
                monitors.append(
                    MonitorInfo(
                        index=idx,
                        name=f"Display {idx + 1}",
                        width=int(mon["width"]),
                        height=int(mon["height"]),
                        x=int(mon["left"]),
                        y=int(mon["top"]),
                        is_primary=(idx == 0),
                    )
                )
    return monitors


WINDOWS_VIRTUAL_DISPLAY_KEYWORDS: tuple[str, ...] = (
    "virtual display",
    "iddsampledriver",
    "mtt",
    "indirect display",
    "sudovda",
    "parsec",
    "silicon motion",
    "instantview",
    "smi usb",
    "sm768",
    "sm770",
    "displaylink",
)


def _is_virtual_display(*names: str) -> bool:
    combined = " ".join(part for part in names if part).lower()
    if not combined:
        return False
    return "virtual" in combined or any(
        kw in combined for kw in WINDOWS_VIRTUAL_DISPLAY_KEYWORDS
    )


def _list_monitors_windows() -> list[MonitorInfo]:
    # Pure-stdlib Win32 EnumDisplayMonitors + EnumDisplayDevicesW (captures real adapter DeviceString).
    windll = getattr(ctypes, "windll", None)
    user32 = getattr(windll, "user32", None) if windll is not None else None
    if user32 is not None:
        class _RECT(ctypes.Structure):
            _fields_ = [
                ("left", ctypes.c_long),
                ("top", ctypes.c_long),
                ("right", ctypes.c_long),
                ("bottom", ctypes.c_long),
            ]

        class _MONITORINFOEXW(ctypes.Structure):
            _fields_ = [
                ("cbSize", ctypes.c_uint32),
                ("rcMonitor", _RECT),
                ("rcWork", _RECT),
                ("dwFlags", ctypes.c_uint32),
                ("szDevice", ctypes.c_wchar * 32),
            ]

        class _DISPLAY_DEVICEW(ctypes.Structure):
            _fields_ = [
                ("cb", ctypes.c_uint32),
                ("DeviceName", ctypes.c_wchar * 32),
                ("DeviceString", ctypes.c_wchar * 128),
                ("StateFlags", ctypes.c_uint32),
                ("DeviceID", ctypes.c_wchar * 128),
                ("DeviceKey", ctypes.c_wchar * 128),
            ]

        adapter_map: dict[str, tuple[str, str, str]] = {}
        enum_devices = getattr(user32, "EnumDisplayDevicesW", None)
        if callable(enum_devices):
            dev_idx = 0
            while dev_idx < 64:
                adapter = _DISPLAY_DEVICEW()
                adapter.cb = ctypes.sizeof(_DISPLAY_DEVICEW)
                if not enum_devices(None, dev_idx, ctypes.byref(adapter), 0):
                    break
                dev_idx += 1
                dev_name = str(adapter.DeviceName or "").strip()
                adapter_str = str(adapter.DeviceString or "").strip()
                adapter_id = str(adapter.DeviceID or "").strip()
                mon_str = ""
                mon_id = ""
                if dev_name:
                    mon_dev = _DISPLAY_DEVICEW()
                    mon_dev.cb = ctypes.sizeof(_DISPLAY_DEVICEW)
                    if enum_devices(dev_name, 0, ctypes.byref(mon_dev), 0):
                        mon_str = str(mon_dev.DeviceString or "").strip()
                        mon_id = str(mon_dev.DeviceID or "").strip()
                if dev_name:
                    adapter_map[dev_name.upper()] = (
                        adapter_str,
                        mon_str,
                        f"{adapter_id} {mon_id}".strip(),
                    )

        collected: list[MonitorInfo] = []
        cb_factory = getattr(ctypes, "WINFUNCTYPE", ctypes.CFUNCTYPE)
        cb_type = cb_factory(
            ctypes.c_int,
            ctypes.c_void_p,
            ctypes.c_void_p,
            ctypes.POINTER(_RECT),
            ctypes.c_ssize_t,
        )

        def _callback(
            hmonitor: int, _hdc: int, _rect: Any, _data: int
        ) -> int:
            info = _MONITORINFOEXW()
            info.cbSize = ctypes.sizeof(_MONITORINFOEXW)
            if user32.GetMonitorInfoW(hmonitor, ctypes.byref(info)):
                r = info.rcMonitor
                sz_device = str(info.szDevice or "").strip()
                adapter_str, mon_str, dev_id = adapter_map.get(
                    sz_device.upper(), ("", "", "")
                )
                name = (
                    adapter_str
                    or mon_str
                    or sz_device
                    or f"Display {len(collected) + 1}"
                )
                collected.append(
                    MonitorInfo(
                        index=len(collected),
                        name=name,
                        width=int(r.right - r.left),
                        height=int(r.bottom - r.top),
                        x=int(r.left),
                        y=int(r.top),
                        is_primary=bool(info.dwFlags & 1),
                        is_virtual=_is_virtual_display(
                            sz_device, adapter_str, mon_str, dev_id
                        ),
                    )
                )
            return 1

        user32.EnumDisplayMonitors(0, 0, cb_type(_callback), 0)
        if collected:
            # Ensure virtual desktop bounds are well-defined across multi-monitor offsets.
            _ = compute_virtual_desktop_bounds(collected)
            return collected

    mss = _try_import_mss()
    if mss is not None:
        monitors: list[MonitorInfo] = []
        with mss.mss() as sct:
            for idx, mon in enumerate(sct.monitors[1:]):
                monitors.append(
                    MonitorInfo(
                        index=idx,
                        name=f"Display {idx + 1}",
                        width=int(mon["width"]),
                        height=int(mon["height"]),
                        x=int(mon["left"]),
                        y=int(mon["top"]),
                        is_primary=(idx == 0),
                    )
                )
        if monitors:
            return monitors

    return []


def _list_monitors_linux() -> list[MonitorInfo]:
    mss = _try_import_mss()
    if mss is not None:
        monitors: list[MonitorInfo] = []
        with mss.mss() as sct:
            for idx, mon in enumerate(sct.monitors[1:]):
                monitors.append(
                    MonitorInfo(
                        index=idx,
                        name=f"Display {idx + 1}",
                        width=int(mon["width"]),
                        height=int(mon["height"]),
                        x=int(mon["left"]),
                        y=int(mon["top"]),
                        is_primary=(idx == 0),
                    )
                )
        if monitors:
            return monitors

    if shutil.which("xrandr"):
        try:
            proc = subprocess.run(
                ["xrandr", "--listmonitors"],
                capture_output=True,
                text=True,
                timeout=2.0,
                check=False,
            )
            if proc.returncode == 0:
                parsed: list[MonitorInfo] = []
                pattern = re.compile(
                    r"^\s*(\d+):\s+\+?(\*)?(\S+)\s+(\d+)/\d+x(\d+)/\d+\+(-?\d+)\+(-?\d+)"
                )
                for line in proc.stdout.splitlines():
                    m = pattern.match(line)
                    if m:
                        parsed.append(
                            MonitorInfo(
                                index=int(m.group(1)),
                                name=m.group(3),
                                width=int(m.group(4)),
                                height=int(m.group(5)),
                                x=int(m.group(6)),
                                y=int(m.group(7)),
                                is_primary=bool(m.group(2)),
                            )
                        )
                if parsed:
                    return parsed
        except (OSError, subprocess.SubprocessError):
            pass

    if shutil.which("wlr-randr"):
        try:
            proc = subprocess.run(
                ["wlr-randr", "--json"],
                capture_output=True,
                text=True,
                timeout=2.0,
                check=False,
            )
            if proc.returncode == 0 and proc.stdout:
                outputs = json.loads(proc.stdout)
                parsed = []
                for idx, out in enumerate(outputs):
                    if not out.get("enabled", True):
                        continue
                    mode = next(
                        (m for m in out.get("modes") or [] if m.get("current")),
                        {},
                    )
                    pos = out.get("position") or {}
                    parsed.append(
                        MonitorInfo(
                            index=len(parsed),
                            name=str(out.get("name") or f"Output-{idx}"),
                            width=int(mode.get("width") or 1280),
                            height=int(mode.get("height") or 720),
                            x=int(pos.get("x") or 0),
                            y=int(pos.get("y") or 0),
                            is_primary=(len(parsed) == 0),
                        )
                    )
                if parsed:
                    return parsed
        except (OSError, subprocess.SubprocessError, json.JSONDecodeError):
            pass

    return [MonitorInfo(index=0, name="Default Display", width=1280, height=720, is_primary=True)]


def list_monitors() -> list[MonitorInfo]:
    """Enumerate active physical and virtual displays on the current OS."""
    if sys.platform == "darwin":
        return _list_monitors_macos()
    if sys.platform == "win32":
        return _list_monitors_windows()
    return _list_monitors_linux()


def compute_virtual_desktop_bounds(
    monitors: Sequence[MonitorInfo],
) -> tuple[int, int, int, int]:
    """Return bounding rectangle (vx, vy, vw, vh) spanning all active monitors."""
    if not monitors:
        return (0, 0, 0, 0)
    min_x = min(m.x for m in monitors)
    min_y = min(m.y for m in monitors)
    max_x = max(m.x + max(0, m.width) for m in monitors)
    max_y = max(m.y + max(0, m.height) for m in monitors)
    return (min_x, min_y, max(0, max_x - min_x), max(0, max_y - min_y))


def select_monitor(
    monitors: Sequence[MonitorInfo],
    selector: int | str = 0,
) -> MonitorInfo | None:
    """Select a monitor by index or 'auto-virtual' (virtual > secondary > primary)."""
    if not monitors:
        return None
    if isinstance(selector, str):
        norm = selector.strip().lower()
        if norm == "auto-virtual":
            for mon in monitors:
                if mon.is_virtual:
                    return mon
            for mon in monitors:
                if not mon.is_primary:
                    return mon
            for mon in monitors:
                if mon.is_primary:
                    return mon
            return monitors[0]
        try:
            idx = int(norm)
        except ValueError:
            for mon in monitors:
                if norm in mon.name.lower():
                    return mon
            return monitors[0]
    else:
        idx = int(selector)

    if 0 <= idx < len(monitors):
        return monitors[idx]
    for mon in monitors:
        if mon.index == idx:
            return mon
    return monitors[0]


def compute_viewport(
    mon: MonitorInfo | None,
    monitors: Sequence[MonitorInfo],
) -> tuple[float, float, float, float]:
    """Return normalized (x, y, w, h) viewport within the virtual desktop."""
    if mon is None or len(monitors) <= 1:
        return (0.0, 0.0, 1.0, 1.0)
    vx, vy, vw, vh = compute_virtual_desktop_bounds(monitors)
    if vw <= 0 or vh <= 0 or mon.width <= 0 or mon.height <= 0:
        return (0.0, 0.0, 1.0, 1.0)
    nx = max(0.0, min(1.0, (mon.x - vx) / vw))
    ny = max(0.0, min(1.0, (mon.y - vy) / vh))
    nw = max(0.0, min(1.0 - nx, mon.width / vw))
    nh = max(0.0, min(1.0 - ny, mon.height / vh))
    return (nx, ny, nw, nh)


def _find_vdisplay_swift_source() -> Path:
    here = Path(__file__).resolve()
    candidates = [
        here.parents[2] / "macos" / "pinea-vdisplay.swift",
        here.parents[3] / "host-bridge" / "macos" / "pinea-vdisplay.swift",
    ]
    for path in candidates:
        if path.is_file():
            return path
    raise PineaDisplayError(
        "macOS virtual display source not found (expected host-bridge/macos/pinea-vdisplay.swift)"
    )


def _vdisplay_cache_dir() -> Path:
    home_cache = Path.home() / ".cache" / "pinea-host"
    try:
        home_cache.mkdir(parents=True, exist_ok=True)
        probe = home_cache / ".write_probe"
        probe.write_text("ok", encoding="utf-8")
        probe.unlink(missing_ok=True)
        return home_cache
    except OSError:
        tmp_cache = Path(tempfile.gettempdir()) / "pinea-host"
        tmp_cache.mkdir(parents=True, exist_ok=True)
        return tmp_cache


def compile_macos_vdisplay(force: bool = False) -> Path:
    """Compile pinea-vdisplay.swift into a cached native binary."""
    if sys.platform != "darwin":
        raise PineaDisplayError("CGVirtualDisplay helper is only supported on macOS")
    swiftc = shutil.which("swiftc")
    if not swiftc:
        raise PineaDisplayError("swiftc compiler not found; install Xcode Command Line Tools")
    src = _find_vdisplay_swift_source()
    out_bin = _vdisplay_cache_dir() / "pinea-vdisplay"
    needs_build = force or not out_bin.is_file()
    if not needs_build:
        needs_build = src.stat().st_mtime > out_bin.stat().st_mtime
    if needs_build:
        tmp_bin = out_bin.with_suffix(".tmp")
        proc = subprocess.run(
            [swiftc, "-O", str(src), "-o", str(tmp_bin)],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode != 0:
            tmp_bin.unlink(missing_ok=True)
            raise PineaDisplayError(
                f"Failed to compile pinea-vdisplay.swift: {proc.stderr.strip() or proc.stdout.strip()}"
            )
        tmp_bin.replace(out_bin)
    return out_bin


class MacOSVirtualDisplay:
    """Context manager managing a live macOS CGVirtualDisplay subprocess."""

    def __init__(
        self,
        width: int = 1280,
        height: int = 720,
        refresh: int = 60,
        name: str = "PineaCAM Virtual Display",
        hi_dpi: bool = False,
        startup_timeout: float = 5.0,
    ) -> None:
        self.width = int(width)
        self.height = int(height)
        self.refresh = int(refresh)
        self.name = name
        self.hi_dpi = hi_dpi
        self.startup_timeout = float(startup_timeout)
        self.display_id: int | None = None
        self.monitor_index: int | None = None
        self._proc: subprocess.Popen[str] | None = None

    def __enter__(self) -> MacOSVirtualDisplay:
        bin_path = compile_macos_vdisplay()
        cmd = [
            str(bin_path),
            "--width",
            str(self.width),
            "--height",
            str(self.height),
            "--refresh",
            str(self.refresh),
            "--name",
            self.name,
        ]
        if self.hi_dpi:
            cmd.append("--hi-dpi")

        proc = subprocess.Popen(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self._proc = proc
        assert proc.stdout is not None

        sel = selectors.DefaultSelector()
        sel.register(proc.stdout, selectors.EVENT_READ)
        line = ""
        try:
            events = sel.select(timeout=self.startup_timeout)
            if events:
                line = proc.stdout.readline().strip()
        finally:
            sel.close()

        if not line:
            stderr_msg = proc.stderr.read().strip() if proc.stderr else ""
            self.close()
            raise PineaDisplayError(
                f"pinea-vdisplay failed to initialize: {stderr_msg or 'timeout waiting for display_id'}"
            )

        try:
            payload = json.loads(line)
        except json.JSONDecodeError as exc:
            self.close()
            raise PineaDisplayError(f"Invalid JSON from pinea-vdisplay: {line!r}") from exc

        if not payload.get("ok"):
            self.close()
            raise PineaDisplayError(
                f"pinea-vdisplay error: {payload.get('error', 'unknown error')}"
            )

        self.display_id = int(payload["display_id"])
        deadline = time.monotonic() + 2.0
        while time.monotonic() < deadline:
            for mon in list_monitors():
                if mon.display_id == self.display_id:
                    self.monitor_index = mon.index
                    return self
            time.sleep(0.05)
        return self

    def __exit__(self, exc_type: Any, exc_val: Any, exc_tb: Any) -> None:
        self.close()

    def close(self) -> None:
        """Terminate the pinea-vdisplay helper cleanly."""
        proc = self._proc
        if proc is None:
            return
        self._proc = None
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=2.0)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=1.0)


def _clamp_max_dim(value: int, default: int) -> int:
    raw = default if value is None else int(value)
    if raw <= 0:
        raw = default
    return min(MAX_FRAME_DIMENSION, max(1, raw))


def _fit_dimensions(width: int, height: int, max_width: int, max_height: int) -> tuple[int, int]:
    """Scale (width, height) down proportionally to fit within (max_width, max_height)."""
    if width <= 0 or height <= 0:
        return width, height
    if width <= max_width and height <= max_height:
        return width, height
    scale = min(max_width / width, max_height / height)
    new_w = max(1, min(max_width, int(round(width * scale))))
    new_h = max(1, min(max_height, int(round(height * scale))))
    return new_w, new_h


def _encode_pil_jpeg(
    pil_image_cls: Any,
    img: Any,
    quality: int,
    target_width: int | None = None,
    target_height: int | None = None,
    max_width: int = DEFAULT_MAX_WIDTH,
    max_height: int = DEFAULT_MAX_HEIGHT,
) -> tuple[bytes, int, int]:
    if img.mode != "RGB":
        img = img.convert("RGB")
    resampling = getattr(pil_image_cls, "Resampling", pil_image_cls)
    if target_width and target_height and (img.width != target_width or img.height != target_height):
        img = img.resize((target_width, target_height), resampling.LANCZOS)

    fitted_w, fitted_h = _fit_dimensions(int(img.width), int(img.height), max_width, max_height)
    if fitted_w != img.width or fitted_h != img.height:
        img = img.resize((fitted_w, fitted_h), resampling.LANCZOS)

    q = max(10, min(95, int(quality)))
    while True:
        buf = io.BytesIO()
        img.save(buf, format="JPEG", quality=q)
        data = buf.getvalue()
        if len(data) <= PNVD_MAX_PAYLOAD or q <= 25:
            return data, int(img.width), int(img.height)
        q = max(25, q - 15)


class ScreenCapturer:
    """Cross-platform monitor screen capturer yielding JPEG frames."""

    def __init__(
        self,
        monitor_index: int | str = 0,
        quality: int = 75,
        target_width: int | None = None,
        target_height: int | None = None,
        display_id: int | None = None,
        max_width: int = DEFAULT_MAX_WIDTH,
        max_height: int = DEFAULT_MAX_HEIGHT,
    ) -> None:
        if isinstance(monitor_index, str) and monitor_index.strip().lower() == "auto-virtual":
            self.monitor_selector: int | str = "auto-virtual"
            self.monitor_index = 0
        else:
            self.monitor_index = int(monitor_index)
            self.monitor_selector = self.monitor_index
        self.quality = max(10, min(95, int(quality)))
        self.target_width = target_width
        self.target_height = target_height
        self.display_id = display_id
        self.max_width = _clamp_max_dim(max_width, DEFAULT_MAX_WIDTH)
        self.max_height = _clamp_max_dim(max_height, DEFAULT_MAX_HEIGHT)
        self._mss_module = _try_import_mss()
        self._pil_image, self._pil_grab = _try_import_pil()
        self._sct: Any | None = None
        self._cached_monitors: list[MonitorInfo] | None = None

    def close(self) -> None:
        """Release underlying mss handle if opened."""
        if self._sct is not None:
            try:
                self._sct.close()
            except Exception:
                pass
            self._sct = None

    def refresh_monitors(self) -> list[MonitorInfo]:
        """Re-enumerate displays and refresh the cached monitor list."""
        self._cached_monitors = list_monitors()
        return self._cached_monitors

    def _get_monitors(self) -> list[MonitorInfo]:
        if self._cached_monitors is None:
            return self.refresh_monitors()
        return self._cached_monitors

    def _resolve_monitor(self) -> MonitorInfo | None:
        monitors = self._get_monitors()
        if self.display_id is not None:
            for mon in monitors:
                if mon.display_id == self.display_id:
                    return mon
        return select_monitor(monitors, self.monitor_selector)

    def current_viewport(self) -> tuple[float, float, float, float] | None:
        """Compute normalized (x, y, w, h) for the active monitor if monitors exist."""
        monitors = self._get_monitors()
        if not monitors:
            return None
        mon = self._resolve_monitor()
        return compute_viewport(mon, monitors)

    def is_virtual_selected(self) -> bool:
        """Return True when the active target monitor is flagged as virtual."""
        mon = self._resolve_monitor()
        return bool(mon and mon.is_virtual)

    def capture(self) -> CapturedFrame:
        """Capture one JPEG frame from the configured monitor."""
        if self._mss_module is not None and self._pil_image is not None:
            try:
                return self._capture_mss()
            except Exception:
                pass

        if sys.platform == "darwin":
            return self._capture_macos_screencapture()
        if sys.platform == "win32":
            return self._capture_windows_fallback()
        return self._capture_linux_fallback()

    def _capture_mss(self) -> CapturedFrame:
        assert self._mss_module is not None
        assert self._pil_image is not None
        if self._sct is None:
            self._sct = self._mss_module.mss()
        sct_monitors = self._sct.monitors
        mon_info = self._resolve_monitor()
        if mon_info is not None and mon_info.width > 0 and mon_info.height > 0:
            region = {
                "left": mon_info.x,
                "top": mon_info.y,
                "width": mon_info.width,
                "height": mon_info.height,
            }
        else:
            idx = self.monitor_index + 1
            if idx < len(sct_monitors):
                region = sct_monitors[idx]
            else:
                region = sct_monitors[1] if len(sct_monitors) > 1 else sct_monitors[0]
        raw = self._sct.grab(region)
        img = self._pil_image.frombytes("RGB", raw.size, raw.bgra, "raw", "BGRX")
        jpeg_bytes, width, height = _encode_pil_jpeg(
            self._pil_image,
            img,
            self.quality,
            self.target_width,
            self.target_height,
            max_width=self.max_width,
            max_height=self.max_height,
        )
        return CapturedFrame(
            jpeg_bytes=jpeg_bytes,
            width=width,
            height=height,
            sha256=hashlib.sha256(jpeg_bytes).hexdigest(),
        )

    def _downscale_file_or_bytes(
        self,
        data: bytes,
        width: int,
        height: int,
        tmp_path: Path | None = None,
    ) -> tuple[bytes, int, int]:
        oversized = width > self.max_width or height > self.max_height
        wants_target = bool(
            self.target_width
            and self.target_height
            and (width != self.target_width or height != self.target_height)
        )
        if self._pil_image is not None and (
            len(data) > PNVD_MAX_PAYLOAD or oversized or wants_target
        ):
            img = self._pil_image.open(io.BytesIO(data))
            return _encode_pil_jpeg(
                self._pil_image,
                img,
                self.quality,
                self.target_width,
                self.target_height,
                max_width=self.max_width,
                max_height=self.max_height,
            )

        if tmp_path is not None and shutil.which("sips"):
            if oversized or wants_target:
                if width > 0 and height > 0:
                    fitted_w, fitted_h = _fit_dimensions(
                        width, height, self.max_width, self.max_height
                    )
                    max_dim = max(fitted_w, fitted_h)
                else:
                    max_dim = min(self.max_width, self.max_height)
                subprocess.run(
                    ["sips", "-Z", str(max_dim), str(tmp_path)],
                    capture_output=True,
                    check=False,
                )
                data = tmp_path.read_bytes()
                parsed_w, parsed_h = parse_jpeg_dimensions(data)
                if parsed_w > 0:
                    width, height = parsed_w, parsed_h

            if len(data) > PNVD_MAX_PAYLOAD:
                subprocess.run(
                    ["sips", "-s", "formatOptions", str(min(60, self.quality)), str(tmp_path)],
                    capture_output=True,
                    check=False,
                )
                data = tmp_path.read_bytes()
                parsed_w, parsed_h = parse_jpeg_dimensions(data)
                if parsed_w > 0:
                    width, height = parsed_w, parsed_h

        return data, width, height

    def _capture_macos_screencapture(self) -> CapturedFrame:
        mon = self._resolve_monitor()
        display_num = (mon.index + 1) if mon is not None else (self.monitor_index + 1)
        with tempfile.NamedTemporaryFile(suffix=".jpg", delete=False) as tmp:
            tmp_path = Path(tmp.name)
        try:
            cmd = ["screencapture", "-x", "-C", "-t", "jpg", "-D", str(display_num), str(tmp_path)]
            proc = subprocess.run(cmd, capture_output=True, text=True, check=False)
            if proc.returncode != 0 or not tmp_path.is_file():
                raise PineaDisplayError(
                    f"screencapture failed (code {proc.returncode}): {proc.stderr.strip()}"
                )
            data = tmp_path.read_bytes()
            width, height = parse_jpeg_dimensions(data)
            if width == 0 and mon is not None:
                width, height = mon.width, mon.height
            data, width, height = self._downscale_file_or_bytes(
                data, width, height, tmp_path=tmp_path
            )
            return CapturedFrame(
                jpeg_bytes=data,
                width=width,
                height=height,
                sha256=hashlib.sha256(data).hexdigest(),
            )
        finally:
            tmp_path.unlink(missing_ok=True)

    def _capture_windows_fallback(self) -> CapturedFrame:
        if self._pil_image is None or self._pil_grab is None:
            raise PineaDisplayError(
                "Windows capture requires mss or Pillow (pip install mss pillow)"
            )
        img = self._pil_grab.grab(all_screens=True)
        mon = self._resolve_monitor()
        if mon is not None and mon.width > 0 and mon.height > 0:
            monitors = self._get_monitors()
            min_x = min((m.x for m in monitors), default=0)
            min_y = min((m.y for m in monitors), default=0)
            left = mon.x - min_x
            top = mon.y - min_y
            img = img.crop((left, top, left + mon.width, top + mon.height))
        jpeg_bytes, width, height = _encode_pil_jpeg(
            self._pil_image,
            img,
            self.quality,
            self.target_width,
            self.target_height,
            max_width=self.max_width,
            max_height=self.max_height,
        )
        return CapturedFrame(
            jpeg_bytes=jpeg_bytes,
            width=width,
            height=height,
            sha256=hashlib.sha256(jpeg_bytes).hexdigest(),
        )

    def _capture_linux_fallback(self) -> CapturedFrame:
        mon = self._resolve_monitor()
        with tempfile.NamedTemporaryFile(suffix=".jpg", delete=False) as tmp:
            tmp_path = Path(tmp.name)
        try:
            if shutil.which("grim"):
                cmd = ["grim", "-t", "jpeg", "-q", str(self.quality)]
                if mon is not None and mon.name and not mon.name.startswith("Display "):
                    cmd.extend(["-o", mon.name])
                cmd.append(str(tmp_path))
                proc = subprocess.run(cmd, capture_output=True, text=True, check=False)
                if proc.returncode == 0 and tmp_path.is_file():
                    data = tmp_path.read_bytes()
                    w, h = parse_jpeg_dimensions(data)
                    data, w, h = self._downscale_file_or_bytes(data, w, h, tmp_path=tmp_path)
                    return CapturedFrame(data, w, h, hashlib.sha256(data).hexdigest())

            if shutil.which("scrot"):
                proc = subprocess.run(
                    ["scrot", "--overwrite", "--quality", str(self.quality), str(tmp_path)],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                if proc.returncode == 0 and tmp_path.is_file():
                    data = tmp_path.read_bytes()
                    if self._pil_image is not None and mon is not None and mon.width > 0:
                        img = self._pil_image.open(io.BytesIO(data))
                        img = img.crop((mon.x, mon.y, mon.x + mon.width, mon.y + mon.height))
                        data, w, h = _encode_pil_jpeg(
                            self._pil_image,
                            img,
                            self.quality,
                            self.target_width,
                            self.target_height,
                            max_width=self.max_width,
                            max_height=self.max_height,
                        )
                    else:
                        w, h = parse_jpeg_dimensions(data)
                        data, w, h = self._downscale_file_or_bytes(data, w, h, tmp_path=tmp_path)
                    return CapturedFrame(data, w, h, hashlib.sha256(data).hexdigest())

            if shutil.which("ffmpeg"):
                display = os.environ.get("DISPLAY", ":0.0")
                w_req = mon.width if mon and mon.width > 0 else (self.target_width or 1280)
                h_req = mon.height if mon and mon.height > 0 else (self.target_height or 720)
                ox = mon.x if mon else 0
                oy = mon.y if mon else 0
                proc = subprocess.run(
                    [
                        "ffmpeg",
                        "-y",
                        "-f",
                        "x11grab",
                        "-video_size",
                        f"{w_req}x{h_req}",
                        "-i",
                        f"{display}+{ox},{oy}",
                        "-vframes",
                        "1",
                        str(tmp_path),
                    ],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                if proc.returncode == 0 and tmp_path.is_file():
                    data = tmp_path.read_bytes()
                    w, h = parse_jpeg_dimensions(data)
                    data, w, h = self._downscale_file_or_bytes(data, w, h, tmp_path=tmp_path)
                    return CapturedFrame(data, w, h, hashlib.sha256(data).hexdigest())

            raise PineaDisplayError(
                "No Linux screen capture backend available (install mss+pillow, grim, scrot, or ffmpeg)"
            )
        finally:
            tmp_path.unlink(missing_ok=True)


class DisplaySender:
    """Capture-deduplicate-send loop pushing host frames to PineaCAM."""

    def __init__(
        self,
        transport: FrameTransport,
        capturer: ScreenCapturer,
        *,
        fps: float = 10.0,
        keepalive_sec: float = DEFAULT_KEEPALIVE_SEC,
        virtual: bool = False,
        max_frames: int = 0,
        auto_switch: bool = True,
        sync_viewport: bool = True,
        viewport: tuple[float, float, float, float] | None = None,
        watch: bool = False,
        start_waiting: bool = False,
        watch_interval_sec: float = 1.0,
        target_resolver: Callable[[], tuple[str, int, str]] | None = None,
        virtual_display_factory: Callable[[], Any] | None = None,
        http_base_url: str | None = None,
        token: str | None = None,
        error_log_interval_sec: float = DEFAULT_ERROR_LOG_INTERVAL_SEC,
        error_stream: Any = None,
        clock: Callable[[], float] = time.monotonic,
        sleep_fn: Callable[[float], None] = time.sleep,
    ) -> None:
        self.transport = transport
        self.capturer = capturer
        self.fps = max(0.1, float(fps))
        self.dedup = FrameDeduplicator(keepalive_sec=keepalive_sec)
        self.virtual = bool(virtual)
        self.max_frames = max(0, int(max_frames))
        self.auto_switch = bool(auto_switch)
        self.sync_viewport = bool(sync_viewport)
        self.viewport = viewport
        self.watch = bool(watch)
        self.start_waiting = bool(start_waiting)
        self.watch_interval_sec = max(0.0, float(watch_interval_sec))
        self.target_resolver = target_resolver
        self.virtual_display_factory = virtual_display_factory
        self._active_vdisp: Any | None = None
        self.http_base_url = self._resolve_http_base_url(transport, http_base_url)
        self.token = (
            token
            if token is not None
            else getattr(transport, "token", None) or os.environ.get("PINEA_HOST_TOKEN")
        )
        self.error_log_interval_sec = max(0.0, float(error_log_interval_sec))
        self.error_stream = error_stream
        self.clock = clock
        self.sleep_fn = sleep_fn

    @staticmethod
    def _resolve_http_base_url(
        transport: FrameTransport, explicit_url: str | None
    ) -> str | None:
        if explicit_url:
            return explicit_url.rstrip("/")
        base_url = getattr(transport, "base_url", None)
        if base_url:
            return str(base_url).rstrip("/")
        host = getattr(transport, "host", None)
        if host:
            return f"http://{host}:{DEFAULT_HTTP_PORT}"
        return None

    def _post_gateway_json(self, path: str, payload: dict[str, Any]) -> None:
        if not self.http_base_url:
            return
        url = f"{self.http_base_url}{path}"
        body = json.dumps(payload).encode("utf-8")
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        req = urllib.request.Request(url, data=body, headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=2.0) as resp:
                resp.read()
        except (urllib.error.HTTPError, urllib.error.URLError, OSError, ValueError):
            return

    def _activate_usb_display(self) -> None:
        if not self.auto_switch or not self.http_base_url:
            return
        self._post_gateway_json("/api/v1/mode", {"video_source": "usb_display"})

    def _sync_hid_viewport(self) -> None:
        if not self.sync_viewport or not self.http_base_url:
            return
        vp = self.viewport
        if vp is None:
            vp_fn = getattr(self.capturer, "current_viewport", None)
            if callable(vp_fn):
                vp = vp_fn()
        if vp is None:
            return
        x, y, w, h = vp
        self._post_gateway_json(
            "/api/v1/hid/viewport",
            {"x": float(x), "y": float(y), "w": float(w), "h": float(h)},
        )

    def _on_connect(self) -> None:
        self._activate_usb_display()
        self._sync_hid_viewport()

    def _effective_virtual(self) -> bool:
        if self.virtual:
            return True
        fn = getattr(self.capturer, "is_virtual_selected", None)
        if callable(fn):
            return bool(fn())
        return False

    def _reset_dedup(self) -> None:
        self.dedup.last_hash = None
        self.dedup.last_sent_at = None

    def _refresh_target(self) -> bool:
        if self.target_resolver is None:
            return True
        try:
            resolved_host, resolved_port, resolved_http = self.target_resolver()
        except PineaDisplayError:
            return False
        if hasattr(self.transport, "host"):
            self.transport.host = resolved_host  # type: ignore[attr-defined]
        if hasattr(self.transport, "port"):
            self.transport.port = int(resolved_port)  # type: ignore[attr-defined]
        if hasattr(self.transport, "base_url"):
            self.transport.base_url = resolved_http.rstrip("/")  # type: ignore[attr-defined]
        self.http_base_url = resolved_http.rstrip("/")
        return True

    def _open_virtual_display(self) -> None:
        if self.virtual_display_factory is None or self._active_vdisp is not None:
            return
        vdisp = self.virtual_display_factory()
        entered = vdisp.__enter__() if hasattr(vdisp, "__enter__") else vdisp
        self._active_vdisp = vdisp
        did = getattr(entered, "display_id", None)
        if did is not None and hasattr(self.capturer, "display_id"):
            self.capturer.display_id = did
        refresh_fn = getattr(self.capturer, "refresh_monitors", None)
        if callable(refresh_fn):
            refresh_fn()

    def _close_virtual_display(self) -> None:
        vdisp = self._active_vdisp
        if vdisp is None:
            return
        self._active_vdisp = None
        if hasattr(self.capturer, "display_id"):
            self.capturer.display_id = None
        try:
            if hasattr(vdisp, "__exit__"):
                vdisp.__exit__(None, None, None)
            elif hasattr(vdisp, "close"):
                vdisp.close()
        except Exception:
            pass

    def _log_error(
        self, kind: str, exc: Exception, now: float, last_log_at: float | None
    ) -> float | None:
        if last_log_at is None or (now - last_log_at) >= self.error_log_interval_sec:
            stream = self.error_stream if self.error_stream is not None else sys.stderr
            print(f"[pinea-display] {kind} error: {exc}", file=stream)
            return now
        return last_log_at

    def run(self) -> DisplayStats:
        """Stream frames until max_frames is reached or interrupted."""
        stats = DisplayStats()
        interval = 1.0 / self.fps
        seq = 0
        attempts = 0
        wait_retries = 0
        last_error_log_at: float | None = None
        has_connected = False
        need_reswitch = False
        waiting_reconnect = bool(self.start_waiting)
        last_connect_count: int | None = getattr(self.transport, "connect_count", None)
        connect_fn = getattr(self.transport, "connect", None)

        try:
            if not waiting_reconnect:
                self._open_virtual_display()
                if (self.auto_switch or self.sync_viewport) and self.http_base_url:
                    if callable(connect_fn):
                        try:
                            connect_fn()
                        except (PineaDisplayError, OSError):
                            pass
                    cur_count = getattr(self.transport, "connect_count", None)
                    if not callable(connect_fn) or (cur_count is not None and cur_count > 0):
                        self._on_connect()
                        has_connected = True
                        last_connect_count = cur_count

            while self.max_frames == 0 or attempts < self.max_frames:
                loop_start = self.clock()

                if waiting_reconnect:
                    ready = self._refresh_target()
                    if ready and self.target_resolver is None and callable(connect_fn):
                        try:
                            connect_fn()
                        except (PineaDisplayError, OSError):
                            ready = False
                    if not ready:
                        wait_retries += 1
                        if self.max_frames > 0 and wait_retries >= max(10, self.max_frames * 5):
                            break
                        if self.watch_interval_sec > 0:
                            self.sleep_fn(self.watch_interval_sec)
                        continue

                    wait_retries = 0
                    had_vdisp = self._active_vdisp is not None
                    self._open_virtual_display()
                    if not had_vdisp and self._active_vdisp is None:
                        refresh_fn = getattr(self.capturer, "refresh_monitors", None)
                        if callable(refresh_fn):
                            refresh_fn()
                    waiting_reconnect = False
                    need_reswitch = True
                    if self.target_resolver is not None and callable(connect_fn):
                        try:
                            connect_fn()
                        except (PineaDisplayError, OSError):
                            pass
                    cur_count = getattr(self.transport, "connect_count", None)
                    if not callable(connect_fn) or (
                        cur_count is not None and cur_count != last_connect_count
                    ):
                        self._on_connect()
                        has_connected = True
                        need_reswitch = False
                        last_connect_count = cur_count

                attempts += 1

                try:
                    frame = self.capturer.capture()
                except PineaDisplayError as exc:
                    stats.errors += 1
                    last_error_log_at = self._log_error(
                        "capture", exc, loop_start, last_error_log_at
                    )
                else:
                    stats.frames_captured += 1
                    if self.dedup.should_send(frame.sha256, now=loop_start):
                        try:
                            self.transport.send_frame(
                                frame.jpeg_bytes,
                                frame.width,
                                frame.height,
                                seq,
                                virtual=self._effective_virtual(),
                            )
                            self.dedup.mark_sent(frame.sha256, now=loop_start)
                            stats.frames_sent += 1
                            stats.bytes_sent += len(frame.jpeg_bytes)
                            seq += 1

                            cur_count = getattr(self.transport, "connect_count", None)
                            if (
                                not has_connected
                                or need_reswitch
                                or (cur_count is not None and cur_count != last_connect_count)
                            ):
                                self._on_connect()
                                has_connected = True
                                need_reswitch = False
                                last_connect_count = cur_count
                        except PineaDisplayError as exc:
                            stats.errors += 1
                            need_reswitch = True
                            has_connected = False
                            last_error_log_at = self._log_error(
                                "transport", exc, loop_start, last_error_log_at
                            )
                            if self.watch:
                                self.transport.close()
                                self._close_virtual_display()
                                self._reset_dedup()
                                waiting_reconnect = True
                                if self.max_frames > 0 and attempts >= self.max_frames:
                                    break
                                if self.watch_interval_sec > 0:
                                    self.sleep_fn(self.watch_interval_sec)
                                continue
                    else:
                        stats.frames_skipped += 1

                if self.max_frames > 0 and attempts >= self.max_frames:
                    break
                elapsed = self.clock() - loop_start
                delay = interval - elapsed
                if delay > 0:
                    self.sleep_fn(delay)
        except KeyboardInterrupt:
            pass
        finally:
            self._close_virtual_display()
            self.transport.close()
            self.capturer.close()
        return stats
