"""USB Display receiver implementing the PNVD TCP protocol and HTTP JPEG push."""

from __future__ import annotations

import io
import logging
import socket
import struct
import threading
import time
from typing import Callable, Optional

from PIL import Image, ImageDraw

from .base import VideoFrame, VideoSource

logger = logging.getLogger(__name__)

PNVD_MAGIC = b"PNVD"
PNVD_VERSION = 1
PNVD_CODEC_FULL_JPEG = 1
PNVD_CODEC_DIRTY_TILE = 2
PNVD_FLAG_VIRTUAL_DISPLAY = 0x01
PNVD_HEADER_STRUCT = struct.Struct("!4sBBHHHII")
PNVD_TILE_STRUCT = struct.Struct("!HHHH")
MAX_FRAME_DIMENSION = 4096
MAX_PAYLOAD_BYTES = 4 * 1024 * 1024


def pack_pnvd_header(
    codec: int,
    flags: int,
    width: int,
    height: int,
    seq: int,
    payload_len: int,
    *,
    version: int = PNVD_VERSION,
) -> bytes:
    """Pack a 20-byte big-endian PNVD frame header."""
    return PNVD_HEADER_STRUCT.pack(
        PNVD_MAGIC,
        version,
        codec,
        flags,
        width,
        height,
        seq,
        payload_len,
    )


def pack_pnvd_dirty_tile(x: int, y: int, w: int, h: int, jpeg_bytes: bytes) -> bytes:
    """Pack a PNVD codec=2 dirty-tile payload."""
    return PNVD_TILE_STRUCT.pack(x, y, w, h) + jpeg_bytes


class USBDisplaySource(VideoSource):
    """Receives host screen frames over PNVD TCP (:8081) or HTTP /api/v1/video/push."""

    name = "usb_display"

    def __init__(
        self,
        host: str = "0.0.0.0",
        port: int = 8081,
        timeout_s: float = 5.0,
        width: int = 1280,
        height: int = 720,
        jpeg_quality: int = 75,
        keep_listening: bool = False,
        on_frame_cb: Optional[Callable[[VideoFrame], None]] = None,
        on_disconnect_cb: Optional[Callable[[], None]] = None,
    ) -> None:
        self._host = host
        self._configured_port = int(port)
        self._bound_port = int(port)
        self._timeout_s = max(0.1, float(timeout_s))
        self._width = max(64, int(width))
        self._height = max(64, int(height))
        self._jpeg_quality = max(10, min(95, int(jpeg_quality)))
        self._keep_listening = keep_listening

        self._server_lock = threading.Lock()
        self._stop_event = threading.Event()
        self._server_sock: Optional[socket.socket] = None
        self._accept_thread: Optional[threading.Thread] = None
        self._client_socks: set[socket.socket] = set()
        self._client_threads: set[threading.Thread] = set()
        self._opened = False

        self._frame_lock = threading.Lock()
        self._latest_frame: Optional[VideoFrame] = None
        self._canvas: Optional[Image.Image] = None
        self._canvas_jpeg_seed: Optional[bytes] = None
        self._last_frame_mono: float = 0.0
        self._seq: int = 0
        self._frame_gen: int = 0
        self._virtual_display: bool = False
        self._on_frame_cb: Optional[Callable[[VideoFrame], None]] = on_frame_cb
        self._on_disconnect_cb: Optional[Callable[[], None]] = on_disconnect_cb
        self._was_connected: bool = False
        self._placeholder_frame: Optional[VideoFrame] = None
        self._placeholder_bytes: Optional[bytes] = None

    def set_on_frame_callback(self, cb: Optional[Callable[[VideoFrame], None]]) -> None:
        """Register or clear the callback invoked after each received frame."""
        with self._frame_lock:
            self._on_frame_cb = cb

    def set_on_disconnect_callback(self, cb: Optional[Callable[[], None]]) -> None:
        """Register or clear the callback invoked when USB display transitions to disconnected."""
        with self._frame_lock:
            self._on_disconnect_cb = cb

    @property
    def port(self) -> int:
        with self._server_lock:
            return self._bound_port

    @property
    def virtual_display(self) -> bool:
        with self._frame_lock:
            return self._virtual_display

    def is_available(self) -> bool:
        return True

    def is_connected(self) -> bool:
        disconnect_cb: Optional[Callable[[], None]] = None
        with self._frame_lock:
            connected = (
                self._last_frame_mono > 0.0
                and (time.monotonic() - self._last_frame_mono) <= self._timeout_s
            )
            if not connected and self._was_connected:
                self._was_connected = False
                disconnect_cb = self._on_disconnect_cb
        if disconnect_cb is not None:
            try:
                disconnect_cb()
            except Exception as exc:
                logger.debug("USBDisplaySource on_disconnect_cb error: %s", exc)
        return connected

    def start(self) -> None:
        """Start background PNVD TCP listener when port >= 0 and not already running."""
        if self._configured_port < 0:
            return
        # port == 0 means disabled when configured via VideoConfig(usb_display_port=0)
        # unless explicitly started with port=0 in tests? Wait: let's check Requirement 4:
        # "Keep USBDisplaySource's background receiver listening (when enabled/port != 0)"
        # Wait: in tests, someone might instantiate USBDisplaySource(port=0) directly to get an
        # ephemeral port! So VideoManager checks config.usb_display_port != 0, while
        # USBDisplaySource.start() itself binds any port >= 0 (including ephemeral 0)!
        with self._server_lock:
            if self._accept_thread is not None and self._accept_thread.is_alive():
                return
            self._stop_event.clear()
            srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            srv.bind((self._host, self._configured_port))
            srv.listen(8)
            srv.settimeout(0.5)
            self._server_sock = srv
            self._bound_port = int(srv.getsockname()[1])
            self._accept_thread = threading.Thread(
                target=self._accept_loop,
                name="pinea-usb-display",
                daemon=True,
            )
            self._accept_thread.start()

    def stop(self) -> None:
        """Stop background PNVD TCP listener and close active client connections."""
        with self._server_lock:
            self._stop_event.set()
            srv = self._server_sock
            self._server_sock = None
            accept_thread = self._accept_thread
            self._accept_thread = None
            clients = list(self._client_socks)
            threads = list(self._client_threads)

        if srv is not None:
            try:
                srv.close()
            except OSError:
                pass
        for sock in clients:
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                sock.close()
            except OSError:
                pass
        if accept_thread is not None and accept_thread.is_alive():
            accept_thread.join(timeout=2.0)
        for th in threads:
            if th.is_alive():
                th.join(timeout=1.5)
        with self._frame_lock:
            self._frame_gen += 1
            if self._canvas is not None:
                try:
                    self._canvas.close()
                except Exception:
                    pass
                self._canvas = None
            self._canvas_jpeg_seed = None

    def open(self) -> None:
        self._opened = True
        if self._configured_port > 0:
            self.start()

    def close(self) -> None:
        self._opened = False
        if not self._keep_listening:
            self.stop()

    def read_frame(self) -> VideoFrame:
        disconnect_cb: Optional[Callable[[], None]] = None
        with self._frame_lock:
            if self._latest_frame is not None:
                if self._last_frame_mono > 0.0 and (time.monotonic() - self._last_frame_mono) <= self._timeout_s:
                    return self._latest_frame
                # Discard stale host frame after disconnect timeout so preview reverts to placeholder.
                self._frame_gen += 1
                self._latest_frame = None
                self._virtual_display = False
                if self._canvas is not None:
                    try:
                        self._canvas.close()
                    except Exception:
                        pass
                    self._canvas = None
                self._canvas_jpeg_seed = None
            if self._was_connected and (
                self._last_frame_mono <= 0.0
                or (time.monotonic() - self._last_frame_mono) > self._timeout_s
            ):
                self._was_connected = False
                disconnect_cb = self._on_disconnect_cb
            cached = self._placeholder_frame
        if disconnect_cb is not None:
            try:
                disconnect_cb()
            except Exception as exc:
                logger.debug("USBDisplaySource on_disconnect_cb error: %s", exc)
        if cached is not None:
            return cached
        return self._build_placeholder_frame()

    def _build_placeholder_frame(self) -> VideoFrame:
        cached = self._placeholder_frame
        if cached is not None:
            return cached
        port = self.port
        pw, ph = 640, 360
        img = Image.new("RGB", (pw, ph), color=(16, 22, 31))
        draw = ImageDraw.Draw(img)
        msg = f"USB Display Ready (PNVD :{port} / HTTP /api/v1/video/push)"
        draw.rectangle([(16, 16), (pw - 16, 52)], fill=(12, 16, 24), outline=(58, 175, 169))
        draw.text((28, 28), msg, fill=(224, 232, 240))
        buf = io.BytesIO()
        img.save(buf, format="JPEG", quality=self._jpeg_quality)
        img.close()
        jpeg_bytes = buf.getvalue()
        frame = VideoFrame(
            jpeg=jpeg_bytes,
            width=pw,
            height=ph,
            timestamp=0.0,
            source=self.name,
        )
        with self._frame_lock:
            if self._placeholder_frame is None:
                self._placeholder_bytes = jpeg_bytes
                self._placeholder_frame = frame
            return self._placeholder_frame

    def ingest_jpeg(
        self,
        jpeg_bytes: bytes,
        *,
        width: int = 0,
        height: int = 0,
        virtual_display: bool = False,
        seq: Optional[int] = None,
    ) -> tuple[int, int, int]:
        """Validate and store a full JPEG frame pushed via HTTP or PNVD codec=1."""
        if not jpeg_bytes or len(jpeg_bytes) > MAX_PAYLOAD_BYTES:
            raise ValueError("JPEG payload must be between 1 and 4194304 bytes")
        if not jpeg_bytes.startswith(b"\xff\xd8"):
            raise ValueError("Payload is not a valid JPEG image")

        if width <= 0 or height <= 0:
            with Image.open(io.BytesIO(jpeg_bytes)) as img:
                width, height = img.size

        if not (1 <= width <= MAX_FRAME_DIMENSION and 1 <= height <= MAX_FRAME_DIMENSION):
            raise ValueError(f"Frame dimensions {width}x{height} out of bounds (1..{MAX_FRAME_DIMENSION})")

        now = time.time()
        mono = time.monotonic()
        frame = VideoFrame(
            jpeg=jpeg_bytes,
            width=int(width),
            height=int(height),
            timestamp=now,
            source=self.name,
        )
        with self._frame_lock:
            if seq is None:
                self._seq += 1
                eff_seq = self._seq
            else:
                eff_seq = int(seq)
                self._seq = max(self._seq, eff_seq)
            self._frame_gen += 1
            self._width = int(width)
            self._height = int(height)
            self._virtual_display = bool(virtual_display)
            self._last_frame_mono = mono
            self._was_connected = True
            if self._canvas is not None:
                try:
                    self._canvas.close()
                except Exception:
                    pass
                self._canvas = None
            self._canvas_jpeg_seed = jpeg_bytes
            self._latest_frame = frame
            cb = self._on_frame_cb
        if cb is not None:
            try:
                cb(frame)
            except Exception as exc:
                logger.debug("USBDisplaySource on_frame_cb error: %s", exc)
        return eff_seq, int(width), int(height)

    def ingest_dirty_tile(
        self,
        width: int,
        height: int,
        tile_x: int,
        tile_y: int,
        tile_w: int,
        tile_h: int,
        tile_jpeg: bytes,
        *,
        virtual_display: bool = False,
        seq: Optional[int] = None,
    ) -> tuple[int, int, int]:
        """Composite a dirty JPEG tile onto the retained RGB canvas and encode latest frame."""
        if not (1 <= width <= MAX_FRAME_DIMENSION and 1 <= height <= MAX_FRAME_DIMENSION):
            raise ValueError(f"Canvas dimensions {width}x{height} out of bounds")
        if tile_w <= 0 or tile_h <= 0 or tile_x + tile_w > width or tile_y + tile_h > height:
            raise ValueError(
                f"Dirty tile ({tile_x},{tile_y},{tile_w},{tile_h}) outside canvas {width}x{height}"
            )
        if not tile_jpeg or not tile_jpeg.startswith(b"\xff\xd8"):
            raise ValueError("Dirty tile payload is not a valid JPEG image")

        with Image.open(io.BytesIO(tile_jpeg)) as raw_tile:
            tile_rgb = raw_tile.convert("RGB")
            if tile_rgb.size != (tile_w, tile_h):
                resized = tile_rgb.resize((tile_w, tile_h), Image.Resampling.BILINEAR)
                tile_rgb.close()
                tile_rgb = resized

        canvas_copy: Optional[Image.Image] = None
        try:
            while True:
                with self._frame_lock:
                    if self._canvas is not None and self._canvas.size == (width, height):
                        self._canvas.paste(tile_rgb, (tile_x, tile_y))
                        canvas_copy = self._canvas.copy()
                        if seq is None:
                            self._seq += 1
                            eff_seq = self._seq
                        else:
                            eff_seq = int(seq)
                            self._seq = max(self._seq, eff_seq)
                        self._frame_gen += 1
                        encode_gen = self._frame_gen
                        self._last_frame_mono = time.monotonic()
                        self._was_connected = True
                        break
                    seed_bytes = self._canvas_jpeg_seed
                    seed_gen = self._frame_gen

                if seed_bytes is not None:
                    with Image.open(io.BytesIO(seed_bytes)) as seed_im:
                        candidate = seed_im.convert("RGB")
                        if candidate.size != (width, height):
                            resized_seed = candidate.resize((width, height), Image.Resampling.BILINEAR)
                            candidate.close()
                            candidate = resized_seed
                else:
                    candidate = Image.new("RGB", (width, height), color=(0, 0, 0))

                with self._frame_lock:
                    if (
                        self._frame_gen == seed_gen
                        and (self._canvas is None or self._canvas.size != (width, height))
                    ):
                        if self._canvas is not None:
                            try:
                                self._canvas.close()
                            except Exception:
                                pass
                        self._canvas = candidate
                        self._canvas_jpeg_seed = None
                        candidate = None
                if candidate is not None:
                    candidate.close()
        finally:
            tile_rgb.close()

        assert canvas_copy is not None
        try:
            out = io.BytesIO()
            canvas_copy.save(out, format="JPEG", quality=self._jpeg_quality)
            composited_jpeg = out.getvalue()
        finally:
            canvas_copy.close()

        cb: Optional[Callable[[VideoFrame], None]] = None
        frame: Optional[VideoFrame] = None
        with self._frame_lock:
            if self._frame_gen == encode_gen:
                self._width = width
                self._height = height
                self._virtual_display = bool(virtual_display)
                self._last_frame_mono = time.monotonic()
                self._was_connected = True
                frame = VideoFrame(
                    jpeg=composited_jpeg,
                    width=width,
                    height=height,
                    timestamp=time.time(),
                    source=self.name,
                )
                self._latest_frame = frame
                cb = self._on_frame_cb
        if cb is not None and frame is not None:
            try:
                cb(frame)
            except Exception as exc:
                logger.debug("USBDisplaySource on_frame_cb error: %s", exc)
        return eff_seq, width, height

    def _accept_loop(self) -> None:
        while not self._stop_event.is_set():
            srv = self._server_sock
            if srv is None:
                break
            try:
                conn, addr = srv.accept()
            except socket.timeout:
                continue
            except OSError:
                break

            with self._server_lock:
                if self._stop_event.is_set():
                    try:
                        conn.close()
                    except OSError:
                        pass
                    break
                self._client_socks.add(conn)
                th = threading.Thread(
                    target=self._handle_client,
                    args=(conn, addr),
                    name=f"pinea-pnvd-{addr[1]}",
                    daemon=True,
                )
                self._client_threads.add(th)
                th.start()

    def _read_header(self, conn: socket.socket) -> Optional[bytes]:
        buf = bytearray()
        conn.settimeout(0.5)
        partial_deadline: Optional[float] = None
        while len(buf) < PNVD_HEADER_STRUCT.size:
            if self._stop_event.is_set():
                return None
            try:
                chunk = conn.recv(PNVD_HEADER_STRUCT.size - len(buf))
            except socket.timeout:
                if not buf:
                    continue
                if partial_deadline is not None and time.monotonic() > partial_deadline:
                    raise TimeoutError("Timed out reading partial PNVD header")
                continue
            if not chunk:
                return None
            if not buf:
                partial_deadline = time.monotonic() + 5.0
            buf.extend(chunk)
        return bytes(buf)

    def _read_exact(self, conn: socket.socket, length: int) -> Optional[bytes]:
        chunks: list[bytes] = []
        remaining = length
        conn.settimeout(1.0)
        deadline = time.monotonic() + 10.0
        while remaining > 0:
            if self._stop_event.is_set():
                return None
            try:
                chunk = conn.recv(min(remaining, 65536))
            except socket.timeout:
                if time.monotonic() > deadline:
                    raise TimeoutError("Timed out reading PNVD payload")
                continue
            if not chunk:
                return None
            chunks.append(chunk)
            remaining -= len(chunk)
        return b"".join(chunks)

    def _handle_client(self, conn: socket.socket, addr: tuple[str, int]) -> None:
        try:
            try:
                conn.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
            except OSError:
                pass
            while not self._stop_event.is_set():
                hdr = self._read_header(conn)
                if hdr is None:
                    break
                magic, version, codec, flags, width, height, seq, payload_len = PNVD_HEADER_STRUCT.unpack(hdr)
                if magic != PNVD_MAGIC:
                    logger.warning("Rejecting PNVD client %s: invalid magic %r", addr, magic)
                    break
                if version != PNVD_VERSION:
                    logger.warning("Rejecting PNVD client %s: unsupported version %d", addr, version)
                    break
                if codec not in (PNVD_CODEC_FULL_JPEG, PNVD_CODEC_DIRTY_TILE):
                    logger.warning("Rejecting PNVD client %s: unsupported codec %d", addr, codec)
                    break
                if not (1 <= width <= MAX_FRAME_DIMENSION and 1 <= height <= MAX_FRAME_DIMENSION):
                    logger.warning("Rejecting PNVD client %s: invalid dimensions %dx%d", addr, width, height)
                    break
                if payload_len < 1 or payload_len > MAX_PAYLOAD_BYTES:
                    logger.warning("Rejecting PNVD client %s: invalid payload_len %d", addr, payload_len)
                    break

                payload = self._read_exact(conn, payload_len)
                if payload is None:
                    break

                virtual = bool(flags & PNVD_FLAG_VIRTUAL_DISPLAY)
                if codec == PNVD_CODEC_FULL_JPEG:
                    self.ingest_jpeg(
                        payload,
                        width=width,
                        height=height,
                        virtual_display=virtual,
                        seq=seq,
                    )
                else:
                    if len(payload) <= PNVD_TILE_STRUCT.size:
                        logger.warning("Rejecting PNVD dirty tile from %s: payload too short", addr)
                        break
                    tx, ty, tw, th = PNVD_TILE_STRUCT.unpack(payload[: PNVD_TILE_STRUCT.size])
                    tile_jpeg = payload[PNVD_TILE_STRUCT.size :]
                    self.ingest_dirty_tile(
                        width,
                        height,
                        tx,
                        ty,
                        tw,
                        th,
                        tile_jpeg,
                        virtual_display=virtual,
                        seq=seq,
                    )
        except Exception as exc:
            logger.debug("PNVD client %s disconnected: %s", addr, exc)
        finally:
            try:
                conn.close()
            except OSError:
                pass
            with self._server_lock:
                self._client_socks.discard(conn)
                self._client_threads.discard(threading.current_thread())
