"""Unit and wire-level tests for pinea_host.display_sender and display CLI."""

from __future__ import annotations

import ctypes
import hashlib
import io
import json
import socket
import struct
import subprocess
import threading
import unittest
from contextlib import redirect_stderr, redirect_stdout
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any
from unittest.mock import MagicMock, patch

from pinea_host.cli import _build_parser, main as cli_main
from pinea_host.display_sender import (
    MAX_FRAME_DIMENSION,
    PNVD_FLAG_VIRTUAL,
    PNVD_HEADER_STRUCT,
    PNVD_MAX_PAYLOAD,
    WINDOWS_VIRTUAL_DISPLAY_KEYWORDS,
    CapturedFrame,
    DisplaySender,
    FrameDeduplicator,
    HTTPPushTransport,
    MonitorInfo,
    PNVDTcpTransport,
    PineaDisplayError,
    ScreenCapturer,
    _encode_pil_jpeg,
    _fit_dimensions,
    _list_monitors_windows,
    _parse_mdns_candidates,
    _run_bounded_command,
    compute_viewport,
    compute_virtual_desktop_bounds,
    decode_pnvd_header,
    discover_host,
    discover_pinea_host,
    encode_pnvd_frame,
    parse_jpeg_dimensions,
    select_monitor,
)


FAKE_JPEG_A = (
    b"\xff\xd8\xff\xc0\x00\x11\x08\x02\xd0\x05\x00\x03\x01\x11\x00\x02\x11\x00\x03\x11\x00\xff\xd9"
)
FAKE_JPEG_B = (
    b"\xff\xd8\xff\xc0\x00\x11\x08\x04\x38\x07\x80\x03\x01\x11\x00\x02\x11\x00\x03\x11\x00\xff\xd9"
)


def _recv_exact(conn: socket.socket, n: int) -> bytes:
    buf = bytearray()
    while len(buf) < n:
        chunk = conn.recv(n - len(buf))
        if not chunk:
            raise EOFError(f"Expected {n} bytes, got {len(buf)}")
        buf.extend(chunk)
    return bytes(buf)


class _FakeClock:
    def __init__(self, start: float = 100.0) -> None:
        self.now = start

    def __call__(self) -> float:
        return self.now

    def sleep(self, seconds: float) -> None:
        self.now += seconds


class _SequenceCapturer:
    def __init__(self, frames: list[CapturedFrame]) -> None:
        self._frames = frames
        self._idx = 0
        self.closed = False

    def capture(self) -> CapturedFrame:
        frame = self._frames[min(self._idx, len(self._frames) - 1)]
        self._idx += 1
        return frame

    def close(self) -> None:
        self.closed = True


class _RecordingTransport:
    def __init__(self) -> None:
        self.sent: list[tuple[bytes, int, int, int, bool]] = []
        self.closed = False

    def send_frame(
        self,
        jpeg_bytes: bytes,
        width: int,
        height: int,
        seq: int,
        *,
        virtual: bool = False,
    ) -> None:
        self.sent.append((jpeg_bytes, width, height, seq, virtual))

    def close(self) -> None:
        self.closed = True


class PNVDProtocolTests(unittest.TestCase):
    def test_encode_and_decode_header(self) -> None:
        self.assertEqual(PNVD_HEADER_STRUCT.size, 20)
        pkt = encode_pnvd_frame(FAKE_JPEG_A, 1280, 720, 42, virtual=True)
        self.assertEqual(len(pkt), 20 + len(FAKE_JPEG_A))
        header = decode_pnvd_header(pkt[:20])
        self.assertEqual(header["version"], 1)
        self.assertEqual(header["codec"], 1)
        self.assertEqual(header["flags"], PNVD_FLAG_VIRTUAL)
        self.assertTrue(header["virtual"])
        self.assertEqual(header["width"], 1280)
        self.assertEqual(header["height"], 720)
        self.assertEqual(header["seq"], 42)
        self.assertEqual(header["payload_len"], len(FAKE_JPEG_A))
        self.assertEqual(pkt[20:], FAKE_JPEG_A)

    def test_validation_bounds(self) -> None:
        with self.assertRaises(ValueError):
            encode_pnvd_frame(b"", 1280, 720, 0)
        with self.assertRaises(ValueError):
            encode_pnvd_frame(b"x" * (PNVD_MAX_PAYLOAD + 1), 1280, 720, 0)
        with self.assertRaises(ValueError):
            encode_pnvd_frame(FAKE_JPEG_A, 70000, 720, 0)
        with self.assertRaises(ValueError):
            decode_pnvd_header(b"BAD!" + b"\x00" * 16)

    def test_parse_jpeg_dimensions(self) -> None:
        self.assertEqual(parse_jpeg_dimensions(FAKE_JPEG_A), (1280, 720))
        self.assertEqual(parse_jpeg_dimensions(FAKE_JPEG_B), (1920, 1080))
        self.assertEqual(parse_jpeg_dimensions(b"not-jpeg"), (0, 0))


class DeduplicationTests(unittest.TestCase):
    def test_sha256_dedup_and_keepalive(self) -> None:
        dedup = FrameDeduplicator(keepalive_sec=2.0)
        h_a = hashlib.sha256(FAKE_JPEG_A).hexdigest()
        h_b = hashlib.sha256(FAKE_JPEG_B).hexdigest()

        self.assertTrue(dedup.should_send(h_a, now=10.0))
        dedup.mark_sent(h_a, now=10.0)

        self.assertFalse(dedup.should_send(h_a, now=10.5))
        self.assertFalse(dedup.should_send(h_a, now=11.99))
        self.assertTrue(dedup.should_send(h_a, now=12.0))

        self.assertTrue(dedup.should_send(h_b, now=10.2))

    def test_sender_loop_skips_duplicates_and_sends_keepalive(self) -> None:
        frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        frame_b = CapturedFrame(
            FAKE_JPEG_B, 1920, 1080, hashlib.sha256(FAKE_JPEG_B).hexdigest()
        )
        # At fps=1.0: t=100(A,send), 101(A,skip), 102(A,keepalive send), 103(B,send)
        clock = _FakeClock(start=100.0)
        capturer = _SequenceCapturer([frame_a, frame_a, frame_a, frame_b])
        transport = _RecordingTransport()

        sender = DisplaySender(
            transport=transport,
            capturer=capturer,
            fps=1.0,
            keepalive_sec=2.0,
            virtual=True,
            max_frames=4,
            clock=clock,
            sleep_fn=clock.sleep,
        )
        stats = sender.run()

        self.assertEqual(stats.frames_captured, 4)
        self.assertEqual(stats.frames_sent, 3)
        self.assertEqual(stats.frames_skipped, 1)
        self.assertEqual([item[3] for item in transport.sent], [0, 1, 2])
        self.assertTrue(all(item[4] for item in transport.sent))
        self.assertTrue(transport.closed)
        self.assertTrue(capturer.closed)


class TcpTransportTests(unittest.TestCase):
    def test_tcp_reconnect_with_two_frames(self) -> None:
        received: list[tuple[dict[str, Any], bytes]] = []
        ready = threading.Event()
        conn1_closed = threading.Event()
        srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        srv.bind(("127.0.0.1", 0))
        srv.listen(4)
        port = srv.getsockname()[1]

        def server_loop() -> None:
            ready.set()
            conn1, _ = srv.accept()
            with conn1:
                hdr1 = _recv_exact(conn1, 20)
                meta1 = decode_pnvd_header(hdr1)
                body1 = _recv_exact(conn1, meta1["payload_len"])
                received.append((meta1, body1))
            conn1_closed.set()

            conn2, _ = srv.accept()
            with conn2:
                hdr2 = _recv_exact(conn2, 20)
                meta2 = decode_pnvd_header(hdr2)
                body2 = _recv_exact(conn2, meta2["payload_len"])
                received.append((meta2, body2))

        t = threading.Thread(target=server_loop, daemon=True)
        t.start()
        ready.wait(timeout=2.0)

        transport = PNVDTcpTransport("127.0.0.1", port=port, timeout=2.0, reconnect_attempts=3)
        try:
            transport.send_frame(FAKE_JPEG_A, 1280, 720, 0, virtual=False)
            self.assertTrue(conn1_closed.wait(timeout=2.0))
            threading.Event().wait(0.02)
            transport.send_frame(FAKE_JPEG_B, 1920, 1080, 1, virtual=True)
        finally:
            transport.close()
            t.join(timeout=2.0)
            srv.close()

        self.assertEqual(len(received), 2)
        self.assertEqual(received[0][0]["seq"], 0)
        self.assertFalse(received[0][0]["virtual"])
        self.assertEqual(received[0][1], FAKE_JPEG_A)
        self.assertEqual(received[1][0]["seq"], 1)
        self.assertTrue(received[1][0]["virtual"])
        self.assertEqual(received[1][0]["width"], 1920)
        self.assertEqual(received[1][0]["height"], 1080)
        self.assertEqual(received[1][1], FAKE_JPEG_B)

    def test_discover_pinea_host_probe_order(self) -> None:
        srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        srv.bind(("127.0.0.1", 0))
        srv.listen(2)
        port = srv.getsockname()[1]

        def accept_one() -> None:
            conn, _ = srv.accept()
            conn.close()

        t = threading.Thread(target=accept_one, daemon=True)
        t.start()
        try:
            found = discover_pinea_host(
                port=port,
                candidates=("127.0.0.2", "127.0.0.1"),
                timeout=0.1,
            )
            self.assertEqual(found, "127.0.0.1")
        finally:
            t.join(timeout=1.0)
            srv.close()


class HttpPushTransportTests(unittest.TestCase):
    def test_http_push_transport(self) -> None:
        pushed: list[dict[str, Any]] = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or 0)
                body = self.rfile.read(length)
                if self.path == "/api/v1/video/push":
                    pushed.append(
                        {
                            "content_type": self.headers.get("Content-Type"),
                            "width": self.headers.get("X-Frame-Width"),
                            "height": self.headers.get("X-Frame-Height"),
                            "virtual": self.headers.get("X-Display-Virtual"),
                            "body": body,
                        }
                    )
                    resp = json.dumps({"ok": True}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(resp)))
                    self.end_headers()
                    self.wfile.write(resp)
                    return
                self.send_response(404)
                self.end_headers()

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            transport = HTTPPushTransport(base_url=f"http://127.0.0.1:{port}", timeout=2.0)
            transport.send_frame(FAKE_JPEG_A, 1280, 720, 7, virtual=True)
            self.assertEqual(len(pushed), 1)
            self.assertEqual(pushed[0]["content_type"], "image/jpeg")
            self.assertEqual(pushed[0]["width"], "1280")
            self.assertEqual(pushed[0]["height"], "720")
            self.assertEqual(pushed[0]["virtual"], "1")
            self.assertEqual(pushed[0]["body"], FAKE_JPEG_A)

            bad_transport = HTTPPushTransport(base_url="http://127.0.0.1:1", timeout=0.2)
            with self.assertRaises(PineaDisplayError):
                bad_transport.send_frame(FAKE_JPEG_A, 1280, 720, 0)
        finally:
            server.shutdown()
            server.server_close()


class DisplayCLITests(unittest.TestCase):
    def test_cli_display_parser_defaults_and_flags(self) -> None:
        parser = _build_parser()
        args = parser.parse_args(["display"])
        self.assertEqual(args.command, "display")
        self.assertIsNone(args.host)
        self.assertEqual(args.port, 8081)
        self.assertIsNone(args.http_url)
        self.assertEqual(args.transport, "tcp")
        self.assertEqual(args.monitor, 0)
        self.assertFalse(args.list_monitors)
        self.assertEqual(args.fps, 10.0)
        self.assertEqual(args.quality, 75)
        self.assertFalse(args.virtual)
        self.assertEqual(args.width, 1280)
        self.assertEqual(args.height, 720)
        self.assertEqual(args.max_width, 1920)
        self.assertEqual(args.max_height, 1080)
        self.assertFalse(args.no_auto_switch)
        self.assertEqual(args.http_port, 8080)
        self.assertEqual(args.max_frames, 0)

        custom = parser.parse_args(
            [
                "display",
                "--host",
                "10.139.38.1",
                "--port",
                "9001",
                "--http-port",
                "8880",
                "--http-url",
                "http://10.139.38.1:8080",
                "--transport",
                "http",
                "--monitor",
                "1",
                "--fps",
                "15",
                "--quality",
                "80",
                "--virtual",
                "--width",
                "1920",
                "--height",
                "1080",
                "--max-width",
                "1600",
                "--max-height",
                "900",
                "--no-auto-switch",
                "--max-frames",
                "5",
            ]
        )
        self.assertEqual(custom.host, "10.139.38.1")
        self.assertEqual(custom.port, 9001)
        self.assertEqual(custom.http_port, 8880)
        self.assertEqual(custom.http_url, "http://10.139.38.1:8080")
        self.assertEqual(custom.transport, "http")
        self.assertEqual(custom.monitor, 1)
        self.assertEqual(custom.fps, 15.0)
        self.assertEqual(custom.quality, 80)
        self.assertTrue(custom.virtual)
        self.assertEqual(custom.width, 1920)
        self.assertEqual(custom.height, 1080)
        self.assertEqual(custom.max_width, 1600)
        self.assertEqual(custom.max_height, 900)
        self.assertTrue(custom.no_auto_switch)
        self.assertEqual(custom.max_frames, 5)

    def test_cli_list_monitors_json(self) -> None:
        fake_mons = [
            MonitorInfo(
                index=0,
                name="Built-in Display",
                width=1440,
                height=900,
                is_primary=True,
                is_virtual=False,
            ),
            MonitorInfo(
                index=1,
                name="PineaCAM Virtual Display",
                width=1280,
                height=720,
                x=1440,
                is_primary=False,
                is_virtual=True,
            ),
        ]
        buf = io.StringIO()
        with patch("pinea_host.cli.list_monitors", return_value=fake_mons):
            with redirect_stdout(buf):
                rc = cli_main(["display", "--list-monitors", "--json"])
        self.assertEqual(rc, 0)
        parsed = json.loads(buf.getvalue())
        self.assertEqual(len(parsed), 2)
        self.assertEqual(parsed[1]["name"], "PineaCAM Virtual Display")
        self.assertTrue(parsed[1]["is_virtual"])

    def test_cli_display_http_stream_e2e(self) -> None:
        pushed: list[bytes] = []
        mode_calls: list[dict[str, Any]] = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or 0)
                raw = self.rfile.read(length)
                if self.path == "/api/v1/mode":
                    mode_calls.append(json.loads(raw.decode("utf-8")))
                elif self.path == "/api/v1/video/push":
                    pushed.append(raw)
                body = json.dumps({"ok": True}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()

        fake_frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        fake_frame_b = CapturedFrame(
            FAKE_JPEG_B, 1920, 1080, hashlib.sha256(FAKE_JPEG_B).hexdigest()
        )
        capturer = _SequenceCapturer([fake_frame_a, fake_frame_b])
        buf = io.StringIO()
        try:
            with patch("pinea_host.cli.ScreenCapturer", return_value=capturer):
                with redirect_stdout(buf):
                    rc = cli_main(
                        [
                            "display",
                            "--transport",
                            "http",
                            "--http-url",
                            f"http://127.0.0.1:{port}",
                            "--fps",
                            "100",
                            "--max-frames",
                            "2",
                            "--json",
                        ]
                    )
        finally:
            server.shutdown()
            server.server_close()

        self.assertEqual(rc, 0)
        summary = json.loads(buf.getvalue())
        self.assertTrue(summary["ok"])
        self.assertEqual(summary["frames_captured"], 2)
        self.assertEqual(summary["frames_sent"], 2)
        self.assertEqual(mode_calls, [{"video_source": "usb_display"}])
        self.assertEqual(pushed, [FAKE_JPEG_A, FAKE_JPEG_B])


class CapturerCacheAndDownscaleTests(unittest.TestCase):
    def test_monitor_enumeration_cached_across_captures(self) -> None:
        fake_monitors = [
            MonitorInfo(index=0, name="Built-in", width=1920, height=1080, is_primary=True)
        ]

        def fake_screencapture(cmd: list[str], **_kwargs: Any) -> MagicMock:
            Path(cmd[-1]).write_bytes(FAKE_JPEG_B)
            return MagicMock(returncode=0, stderr="")

        with (
            patch("pinea_host.display_sender.sys.platform", "darwin"),
            patch("pinea_host.display_sender._try_import_mss", return_value=None),
            patch("pinea_host.display_sender._try_import_pil", return_value=(None, None)),
            patch("pinea_host.display_sender.list_monitors", return_value=fake_monitors) as mock_list,
            patch("pinea_host.display_sender.subprocess.run", side_effect=fake_screencapture),
        ):
            capturer = ScreenCapturer(monitor_index=0)
            for _ in range(5):
                frame = capturer.capture()
                self.assertEqual(frame.width, 1920)
                self.assertEqual(frame.height, 1080)
            self.assertEqual(mock_list.call_count, 1)

            capturer.refresh_monitors()
            self.assertEqual(mock_list.call_count, 2)

    def test_downscale_oversized_dimensions_and_clamping(self) -> None:
        self.assertEqual(_fit_dimensions(5120, 2880, 1920, 1080), (1920, 1080))
        self.assertEqual(_fit_dimensions(6000, 3000, 4096, 4096), (4096, 2048))
        self.assertEqual(_fit_dimensions(1280, 720, 1920, 1080), (1280, 720))

        capturer = ScreenCapturer(max_width=8192, max_height=6000)
        self.assertEqual(capturer.max_width, MAX_FRAME_DIMENSION)
        self.assertEqual(capturer.max_height, MAX_FRAME_DIMENSION)

    def test_downscale_via_pil_and_sips_fallback(self) -> None:
        # 1) PIL path
        fake_resampling = MagicMock()
        fake_resampling.LANCZOS = "LANCZOS"
        fake_pil_cls = MagicMock()
        fake_pil_cls.Resampling = fake_resampling

        resized_img = MagicMock()
        resized_img.mode = "RGB"
        resized_img.width = 1920
        resized_img.height = 1080

        def fake_save(buf: io.BytesIO, format: str, quality: int) -> None:
            buf.write(FAKE_JPEG_B)

        resized_img.save.side_effect = fake_save

        big_img = MagicMock()
        big_img.mode = "RGB"
        big_img.width = 5120
        big_img.height = 2880
        big_img.resize.return_value = resized_img

        data, w, h = _encode_pil_jpeg(
            fake_pil_cls, big_img, 75, max_width=1920, max_height=1080
        )
        big_img.resize.assert_called_once_with((1920, 1080), "LANCZOS")
        self.assertEqual((w, h), (1920, 1080))
        self.assertEqual(data, FAKE_JPEG_B)

        # 2) sips -Z fallback when PIL is unavailable
        huge_jpeg = (
            b"\xff\xd8\xff\xc0\x00\x11\x08\x0b\x40\x14\x00"  # 5120x2880 SOF0
            b"\x03\x01\x11\x00\x02\x11\x00\x03\x11\x00\xff\xd9"
        )
        sips_cmds: list[list[str]] = []

        def fake_run(cmd: list[str], **_kwargs: Any) -> MagicMock:
            sips_cmds.append(cmd)
            if cmd[0] == "screencapture":
                Path(cmd[-1]).write_bytes(huge_jpeg)
            elif cmd[0] == "sips" and "-Z" in cmd:
                Path(cmd[-1]).write_bytes(FAKE_JPEG_B)
            return MagicMock(returncode=0, stderr="")

        with (
            patch("pinea_host.display_sender.sys.platform", "darwin"),
            patch("pinea_host.display_sender._try_import_mss", return_value=None),
            patch("pinea_host.display_sender._try_import_pil", return_value=(None, None)),
            patch("pinea_host.display_sender.list_monitors", return_value=[]),
            patch("pinea_host.display_sender.shutil.which", side_effect=lambda n: "/usr/bin/sips" if n == "sips" else None),
            patch("pinea_host.display_sender.subprocess.run", side_effect=fake_run),
        ):
            cap_no_pil = ScreenCapturer(max_width=1920, max_height=1080)
            frame = cap_no_pil.capture()
            self.assertEqual((frame.width, frame.height), (1920, 1080))
            self.assertTrue(
                any(c[0] == "sips" and c[1] == "-Z" and c[2] == "1920" for c in sips_cmds)
            )


class SenderErrorAndAutoSwitchTests(unittest.TestCase):
    def test_rate_limited_stderr_error_logging(self) -> None:
        class _FailingTransport:
            def send_frame(
                self,
                jpeg_bytes: bytes,
                width: int,
                height: int,
                seq: int,
                *,
                virtual: bool = False,
            ) -> None:
                raise PineaDisplayError("socket closed")

            def close(self) -> None:
                return None

        frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        # 6 frames at fps=2.0 -> timestamps 100.0, 100.5, 101.0, 101.5, 102.0, 102.5
        clock = _FakeClock(start=100.0)
        capturer = _SequenceCapturer([frame_a])
        err_buf = io.StringIO()

        sender = DisplaySender(
            transport=_FailingTransport(),
            capturer=capturer,
            fps=2.0,
            max_frames=6,
            auto_switch=False,
            error_log_interval_sec=2.0,
            clock=clock,
            sleep_fn=clock.sleep,
        )
        with redirect_stderr(err_buf):
            stats = sender.run()

        self.assertEqual(stats.errors, 6)
        lines = [line for line in err_buf.getvalue().splitlines() if line.strip()]
        self.assertEqual(len(lines), 2)
        self.assertIn("transport error: socket closed", lines[0])

    def test_auto_switch_posts_usb_display_once_on_connect(self) -> None:
        mode_requests: list[tuple[str, dict[str, Any]]] = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or 0)
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                mode_requests.append((self.path, payload))
                resp = json.dumps({"ok": True}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(resp)))
                self.end_headers()
                self.wfile.write(resp)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()

        frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        frame_b = CapturedFrame(
            FAKE_JPEG_B, 1920, 1080, hashlib.sha256(FAKE_JPEG_B).hexdigest()
        )
        try:
            clock = _FakeClock(start=100.0)
            sender = DisplaySender(
                transport=_RecordingTransport(),
                capturer=_SequenceCapturer([frame_a, frame_b]),
                fps=10.0,
                max_frames=2,
                auto_switch=True,
                http_base_url=f"http://127.0.0.1:{port}",
                clock=clock,
                sleep_fn=clock.sleep,
            )
            sender.run()
            self.assertEqual(
                mode_requests, [("/api/v1/mode", {"video_source": "usb_display"})]
            )

            mode_requests.clear()
            sender_off = DisplaySender(
                transport=_RecordingTransport(),
                capturer=_SequenceCapturer([frame_a]),
                fps=10.0,
                max_frames=1,
                auto_switch=False,
                http_base_url=f"http://127.0.0.1:{port}",
                clock=clock,
                sleep_fn=clock.sleep,
            )
            sender_off.run()
            self.assertEqual(mode_requests, [])
        finally:
            server.shutdown()
            server.server_close()


class MdnsDiscoveryTests(unittest.TestCase):
    def test_parse_mdns_candidates_for_macos_and_linux(self) -> None:
        dns_sd_out = (
            "Browsing for _ssh._tcp.local.\n"
            " 0:31:31.661  Add        2   5 local.               _ssh._tcp.           maixcam2-943c SSH\n"
            " 0:31:31.662  Rmv        2   5 local.               _ssh._tcp.           maixcam2-dead SSH\n"
        )
        self.assertEqual(
            _parse_mdns_candidates(dns_sd_out),
            ["maixcam2-943c.local", "maixcam2.local"],
        )

        avahi_out = (
            "=;eth0;IPv4;maixcam2-ab12\\032SSH;_ssh._tcp;local;maixcam2-ab12.local;10.0.0.5;22;\n"
        )
        self.assertEqual(
            _parse_mdns_candidates(avahi_out),
            ["maixcam2-ab12.local", "maixcam2.local"],
        )

    def test_discover_host_probes_mdns_after_usb_miss(self) -> None:
        probed: list[tuple[str, int]] = []

        def fake_connect(addr: tuple[str, int], timeout: float = 0.5) -> MagicMock:
            probed.append(addr)
            if addr[0] == "192.0.2.10":
                conn = MagicMock()
                conn.__enter__.return_value = conn
                conn.__exit__.return_value = False
                return conn
            raise OSError("unreachable")

        def fake_getaddrinfo(
            host: str, port: int, family: int = 0, socktype: int = 0
        ) -> list[tuple[Any, ...]]:
            if host == "maixcam2-943c.local":
                return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", ("192.0.2.10", port))]
            raise socket.gaierror("not found")

        with (
            patch(
                "pinea_host.display_sender.discover_mdns_hosts",
                return_value=["maixcam2-943c.local", "maixcam2.local"],
            ),
            patch("pinea_host.display_sender.socket.getaddrinfo", side_effect=fake_getaddrinfo),
            patch("pinea_host.display_sender.socket.create_connection", side_effect=fake_connect),
        ):
            found = discover_host(port=8081, timeout=0.1)

        self.assertEqual(found, "192.0.2.10")
        self.assertEqual(
            probed,
            [("10.139.38.1", 8081), ("10.139.37.1", 8081), ("192.0.2.10", 8081)],
        )

    def test_bounded_command_terminates_hanging_process(self) -> None:
        import subprocess as sp

        fake_proc = MagicMock()
        fake_proc.communicate.side_effect = [
            sp.TimeoutExpired(cmd=["dns-sd"], timeout=0.5, output=b"Add local. maixcam2-9999 SSH\n"),
            ("Add local. maixcam2-9999 SSH\n", ""),
        ]
        with patch("pinea_host.display_sender.subprocess.Popen", return_value=fake_proc):
            out = _run_bounded_command(["dns-sd", "-B", "_ssh._tcp", "local."], timeout=5.0)

        self.assertIn("maixcam2-9999", out)
        # Strict <= 1.0s clamping
        first_call_timeout = fake_proc.communicate.call_args_list[0].kwargs["timeout"]
        self.assertLessEqual(first_call_timeout, 1.0)
        fake_proc.terminate.assert_called_once()


class MonitorSelectionAndViewportTests(unittest.TestCase):
    def test_select_monitor_auto_virtual_priority(self) -> None:
        primary = MonitorInfo(0, "Primary", 1920, 1080, is_primary=True, is_virtual=False)
        secondary = MonitorInfo(1, "HDMI Secondary", 1920, 1080, x=1920, is_primary=False, is_virtual=False)
        virtual = MonitorInfo(2, "IddSampleDriver Device", 1280, 720, x=3840, is_primary=False, is_virtual=True)

        # Priority 1: virtual monitor wins over secondary and primary.
        self.assertEqual(select_monitor([primary, secondary, virtual], "auto-virtual"), virtual)
        # Priority 2: non-primary secondary wins when no virtual monitor exists.
        self.assertEqual(select_monitor([primary, secondary], "auto-virtual"), secondary)
        # Priority 3: primary wins when it is the only monitor.
        self.assertEqual(select_monitor([primary], "auto-virtual"), primary)
        # Empty list returns None; integer index works and clamps gracefully.
        self.assertIsNone(select_monitor([], "auto-virtual"))
        self.assertEqual(select_monitor([primary, secondary], 1), secondary)
        self.assertEqual(select_monitor([primary, secondary], 9), primary)

    def test_compute_viewport_single_and_negative_multimonitor(self) -> None:
        primary = MonitorInfo(0, "Built-in", 1920, 1080, x=0, y=0, is_primary=True)
        self.assertEqual(compute_viewport(primary, [primary]), (0.0, 0.0, 1.0, 1.0))

        # Side-by-side positive offset: virtual display to the right of primary.
        right_virt = MonitorInfo(1, "Virtual", 1280, 720, x=1920, y=0, is_virtual=True)
        vx, vy, vw, vh = compute_virtual_desktop_bounds([primary, right_virt])
        self.assertEqual((vx, vy, vw, vh), (0, 0, 3200, 1080))
        x, y, w, h = compute_viewport(right_virt, [primary, right_virt])
        self.assertAlmostEqual(x, 1920 / 3200)
        self.assertAlmostEqual(y, 0.0)
        self.assertAlmostEqual(w, 1280 / 3200)
        self.assertAlmostEqual(h, 720 / 1080)

        # Negative x and y coordinates on macOS/Windows arranged above/left of primary.
        neg_virt = MonitorInfo(
            1,
            "PineaCAM Virtual Display",
            1280,
            720,
            x=-1280,
            y=-360,
            is_virtual=True,
        )
        monitors = [primary, neg_virt]
        vx2, vy2, vw2, vh2 = compute_virtual_desktop_bounds(monitors)
        self.assertEqual((vx2, vy2, vw2, vh2), (-1280, -360, 3200, 1440))
        nx, ny, nw, nh = compute_viewport(neg_virt, monitors)
        self.assertAlmostEqual(nx, 0.0)
        self.assertAlmostEqual(ny, 0.0)
        self.assertAlmostEqual(nw, 1280 / 3200)
        self.assertAlmostEqual(nh, 720 / 1440)
        px, py, pw, ph = compute_viewport(primary, monitors)
        self.assertAlmostEqual(px, 1280 / 3200)
        self.assertAlmostEqual(py, 360 / 1440)
        self.assertAlmostEqual(pw, 1920 / 3200)
        self.assertAlmostEqual(ph, 1080 / 1440)

    def test_windows_monitor_enumeration_enum_display_devices(self) -> None:
        adapters = [
            (r"\\.\DISPLAY1", "NVIDIA GeForce RTX 4070", "PCI\\VEN_10DE", "Generic PnP Monitor"),
            (r"\\.\DISPLAY2", "Silicon Motion InstantView USB", "USB\\VID_090C", "SM768 Display"),
            (r"\\.\DISPLAY3", "IddSampleDriver Device", "ROOT\\DISPLAY", "Virtual Display"),
        ]
        monitor_rects = [
            (0, 0, 1920, 1080, 1, r"\\.\DISPLAY1"),
            (1920, 0, 3200, 720, 0, r"\\.\DISPLAY2"),
            (-1280, 0, 0, 720, 0, r"\\.\DISPLAY3"),
        ]

        class _FakeUser32:
            def EnumDisplayDevicesW(
                self, device: Any, idx: int, dev_ptr: Any, _flags: int
            ) -> int:
                obj = ctypes.cast(dev_ptr, ctypes.POINTER(type(dev_ptr._obj))).contents
                if device is None:
                    if idx >= len(adapters):
                        return 0
                    obj.DeviceName = adapters[idx][0]
                    obj.DeviceString = adapters[idx][1]
                    obj.DeviceID = adapters[idx][2]
                    return 1
                if idx != 0:
                    return 0
                for dname, _astr, _did, mstr in adapters:
                    if dname == str(device):
                        obj.DeviceString = mstr
                        return 1
                return 0

            def EnumDisplayMonitors(
                self, _hdc: Any, _clip: Any, callback: Any, _data: int
            ) -> int:
                for hmon in range(1, len(monitor_rects) + 1):
                    callback(hmon, 0, None, 0)
                return 1

            def GetMonitorInfoW(self, hmonitor: int, info_ptr: Any) -> int:
                info = ctypes.cast(info_ptr, ctypes.POINTER(type(info_ptr._obj))).contents
                left, top, right, bottom, flags, sz_dev = monitor_rects[hmonitor - 1]
                info.rcMonitor.left = left
                info.rcMonitor.top = top
                info.rcMonitor.right = right
                info.rcMonitor.bottom = bottom
                info.dwFlags = flags
                info.szDevice = sz_dev
                return 1

        fake_windll = MagicMock()
        fake_windll.user32 = _FakeUser32()
        with patch.object(ctypes, "windll", fake_windll, create=True):
            mons = _list_monitors_windows()

        self.assertEqual(len(mons), 3)
        self.assertEqual(mons[0].name, "NVIDIA GeForce RTX 4070")
        self.assertTrue(mons[0].is_primary)
        self.assertFalse(mons[0].is_virtual)

        self.assertEqual(mons[1].name, "Silicon Motion InstantView USB")
        self.assertFalse(mons[1].is_primary)
        self.assertTrue(mons[1].is_virtual)

        self.assertEqual(mons[2].name, "IddSampleDriver Device")
        self.assertTrue(mons[2].is_virtual)
        self.assertEqual(mons[2].x, -1280)
        self.assertEqual(compute_virtual_desktop_bounds(mons), (-1280, 0, 4480, 1080))
        self.assertIn("iddsampledriver", WINDOWS_VIRTUAL_DISPLAY_KEYWORDS)
        self.assertIn("instantview", WINDOWS_VIRTUAL_DISPLAY_KEYWORDS)


class ViewportWatchAndMacOSLifecycleTests(unittest.TestCase):
    def test_cli_new_flags_parsing(self) -> None:
        parser = _build_parser()
        args = parser.parse_args(
            ["display", "--monitor", "auto-virtual", "--watch", "--no-viewport"]
        )
        self.assertEqual(args.monitor, "auto-virtual")
        self.assertFalse(args.auto_virtual)
        self.assertTrue(args.watch)
        self.assertTrue(args.no_viewport)

        args2 = parser.parse_args(["display", "--auto-virtual", "--watch"])
        self.assertTrue(args2.auto_virtual)
        self.assertTrue(args2.watch)
        self.assertFalse(args2.no_viewport)

    def test_viewport_posted_on_connect_and_skipped_with_no_viewport(self) -> None:
        posts: list[tuple[str, dict[str, Any]]] = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or 0)
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                posts.append((self.path, payload))
                resp = json.dumps({"ok": True}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(resp)))
                self.end_headers()
                self.wfile.write(resp)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()

        frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        mons = [
            MonitorInfo(0, "Primary", 1920, 1080, x=0, y=0, is_primary=True),
            MonitorInfo(1, "Virtual", 1280, 720, x=1920, y=0, is_virtual=True),
        ]

        class _ViewportCapturer(_SequenceCapturer):
            def current_viewport(self) -> tuple[float, float, float, float]:
                return compute_viewport(mons[1], mons)

            def is_virtual_selected(self) -> bool:
                return True

        try:
            clock = _FakeClock(start=10.0)
            sender = DisplaySender(
                transport=_RecordingTransport(),
                capturer=_ViewportCapturer([frame_a]),
                fps=10.0,
                max_frames=1,
                auto_switch=True,
                sync_viewport=True,
                http_base_url=f"http://127.0.0.1:{port}",
                clock=clock,
                sleep_fn=clock.sleep,
            )
            sender.run()
            self.assertEqual(posts[0], ("/api/v1/mode", {"video_source": "usb_display"}))
            self.assertEqual(posts[1][0], "/api/v1/hid/viewport")
            self.assertAlmostEqual(posts[1][1]["x"], 0.6)
            self.assertAlmostEqual(posts[1][1]["y"], 0.0)
            self.assertAlmostEqual(posts[1][1]["w"], 0.4)
            self.assertAlmostEqual(posts[1][1]["h"], 720 / 1080)

            posts.clear()
            sender_no_vp = DisplaySender(
                transport=_RecordingTransport(),
                capturer=_ViewportCapturer([frame_a]),
                fps=10.0,
                max_frames=1,
                auto_switch=True,
                sync_viewport=False,
                http_base_url=f"http://127.0.0.1:{port}",
                clock=clock,
                sleep_fn=clock.sleep,
            )
            sender_no_vp.run()
            self.assertEqual(posts, [("/api/v1/mode", {"video_source": "usb_display"})])
        finally:
            server.shutdown()
            server.server_close()

    def test_macos_watch_virtual_connect_unplug_lifecycle(self) -> None:
        events: list[str] = []
        posts: list[tuple[str, dict[str, Any]]] = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or 0)
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                posts.append((self.path, payload))
                resp = json.dumps({"ok": True}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(resp)))
                self.end_headers()
                self.wfile.write(resp)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        base_url = f"http://127.0.0.1:{port}"
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()

        # Sequence of target_resolver outcomes:
        # Probe 1: disconnected (vdisp must remain closed)
        # Probe 2: connected -> opens vdisp, syncs viewport, sends frame 1, then frame 2 fails (unplug) -> closes vdisp
        # Probe 3: disconnected while waiting -> vdisp remains closed
        # Probe 4: reconnected -> respawns vdisp, resyncs viewport, sends frame 3
        resolve_calls = 0

        def fake_resolver() -> tuple[str, int, str]:
            nonlocal resolve_calls
            resolve_calls += 1
            if resolve_calls in (1, 3):
                raise PineaDisplayError("device unplugged")
            return ("127.0.0.1", 8081, base_url)

        class _FakeVDisp:
            def __init__(self) -> None:
                self.display_id = 77

            def __enter__(self) -> _FakeVDisp:
                events.append("vdisp_enter")
                return self

            def __exit__(self, *_args: Any) -> None:
                events.append("vdisp_exit")

        class _FlakyTransport:
            def __init__(self) -> None:
                self.host = ""
                self.port = 8081
                self.connect_count = 0
                self._send_idx = 0

            def connect(self) -> None:
                self.connect_count += 1
                events.append(f"connect_{self.connect_count}")

            def send_frame(
                self,
                jpeg_bytes: bytes,
                width: int,
                height: int,
                seq: int,
                *,
                virtual: bool = False,
            ) -> None:
                self._send_idx += 1
                if self._send_idx == 2:
                    raise PineaDisplayError("usb unplugged")
                events.append(f"send_{seq}_virtual={virtual}")

            def close(self) -> None:
                events.append("transport_close")

        mons_with_virt = [
            MonitorInfo(0, "Built-in", 1440, 900, x=0, y=0, display_id=1, is_primary=True),
            MonitorInfo(1, "PineaCAM Virtual Display", 1280, 720, x=-1280, y=0, display_id=77, is_virtual=True),
        ]
        frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        frame_b = CapturedFrame(
            FAKE_JPEG_B, 1920, 1080, hashlib.sha256(FAKE_JPEG_B).hexdigest()
        )

        class _MockCapturer(_SequenceCapturer):
            def __init__(self, frames: list[CapturedFrame]) -> None:
                super().__init__(frames)
                self.display_id: int | None = None

            def refresh_monitors(self) -> list[MonitorInfo]:
                events.append(f"refresh_monitors_did={self.display_id}")
                return mons_with_virt

            def current_viewport(self) -> tuple[float, float, float, float]:
                mon = next(m for m in mons_with_virt if m.display_id == self.display_id)
                return compute_viewport(mon, mons_with_virt)

            def is_virtual_selected(self) -> bool:
                return self.display_id == 77

        try:
            clock = _FakeClock(start=50.0)
            sender = DisplaySender(
                transport=_FlakyTransport(),
                capturer=_MockCapturer([frame_a, frame_b, frame_b]),
                fps=10.0,
                virtual=True,
                max_frames=3,
                watch=True,
                start_waiting=True,
                watch_interval_sec=0.5,
                target_resolver=fake_resolver,
                virtual_display_factory=_FakeVDisp,
                clock=clock,
                sleep_fn=clock.sleep,
                error_stream=io.StringIO(),
            )
            stats = sender.run()
        finally:
            server.shutdown()
            server.server_close()

        self.assertEqual(stats.frames_sent, 2)
        self.assertEqual(stats.errors, 1)
        # Virtual display spawned only twice (initial connect + reconnect), torn down on unplug and exit.
        self.assertEqual(events.count("vdisp_enter"), 2)
        self.assertEqual(events.count("vdisp_exit"), 2)
        self.assertIn("refresh_monitors_did=77", events)
        # Verify vdisp_exit occurred before second vdisp_enter.
        first_exit = events.index("vdisp_exit")
        second_enter = events.index("vdisp_enter", first_exit)
        self.assertLess(first_exit, second_enter)
        # Verify viewport posted on both connects with negative-x virtual monitor normalized to (0.0, 0.0, ...).
        vp_posts = [p for path, p in posts if path == "/api/v1/hid/viewport"]
        self.assertEqual(len(vp_posts), 2)
        self.assertAlmostEqual(vp_posts[0]["x"], 0.0)
        self.assertAlmostEqual(vp_posts[0]["w"], 1280 / 2720)
        self.assertAlmostEqual(vp_posts[0]["h"], 720 / 900)

    def test_cli_watch_waits_for_target_and_streams(self) -> None:
        pushed: list[bytes] = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or 0)
                raw = self.rfile.read(length)
                if self.path == "/api/v1/video/push":
                    pushed.append(raw)
                body = json.dumps({"ok": True}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()

        attempts = 0

        def fake_resolve(**_kwargs: Any) -> tuple[str, int, str]:
            nonlocal attempts
            attempts += 1
            if attempts < 3:
                raise PineaDisplayError("not plugged in yet")
            return ("127.0.0.1", 8081, f"http://127.0.0.1:{port}")

        frame_a = CapturedFrame(
            FAKE_JPEG_A, 1280, 720, hashlib.sha256(FAKE_JPEG_A).hexdigest()
        )
        capturer = _SequenceCapturer([frame_a])
        buf = io.StringIO()
        try:
            with (
                patch("pinea_host.cli.resolve_display_target", side_effect=fake_resolve),
                patch("pinea_host.cli.ScreenCapturer", return_value=capturer),
                patch("pinea_host.display_sender.time.sleep", return_value=None),
                redirect_stdout(buf),
            ):
                rc = cli_main(
                    [
                        "display",
                        "--transport",
                        "http",
                        "--watch",
                        "--auto-virtual",
                        "--max-frames",
                        "1",
                        "--json",
                    ]
                )
        finally:
            server.shutdown()
            server.server_close()

        self.assertEqual(rc, 0)
        summary = json.loads(buf.getvalue())
        self.assertTrue(summary["ok"])
        self.assertEqual(summary["frames_sent"], 1)
        self.assertEqual(attempts, 3)
        self.assertEqual(pushed, [FAKE_JPEG_A])

    def test_macos_installer_syntax_and_dry_run(self) -> None:
        repo_root = Path(__file__).resolve().parents[2]
        install_sh = repo_root / "host-bridge" / "macos" / "install-macos.sh"
        uninstall_sh = repo_root / "host-bridge" / "macos" / "uninstall-macos.sh"

        for script in (install_sh, uninstall_sh):
            syntax = subprocess.run(
                ["bash", "-n", str(script)],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(syntax.returncode, 0, msg=syntax.stderr)

        dry = subprocess.run(
            ["bash", str(install_sh), "--dry-run"],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(dry.returncode, 0, msg=dry.stderr)
        self.assertIn("com.pinea.display", dry.stdout)
        self.assertIn("--watch", dry.stdout)
        self.assertIn("--virtual", dry.stdout)
        self.assertIn("launchctl bootstrap", dry.stdout)


if __name__ == "__main__":
    unittest.main()
