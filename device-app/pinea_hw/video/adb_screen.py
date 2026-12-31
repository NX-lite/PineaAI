"""Wired USB ADB screen capture source using `adb exec-out screencap -p`."""

from __future__ import annotations

import io
import shutil
import subprocess
import threading
import time
from typing import Optional

from PIL import Image

from .base import VideoFrame, VideoSource


def is_wireless_adb_serial(serial: str) -> bool:
    """Return True if the ADB serial looks like a wireless/TCP endpoint."""
    s = (serial or "").strip()
    if not s:
        return False
    return ":" in s or "_adb-tls-connect" in s.lower()


def validate_wired_adb_serial(serial: str) -> str:
    """Validate an ADB serial is wired USB (rejecting wireless/TCP serials)."""
    s = (serial or "").strip()
    if is_wireless_adb_serial(s):
        raise ValueError(f"Wireless/TCP ADB serial is not allowed (wired USB only): {s}")
    return s


class ADBScreenSource(VideoSource):
    """Captures Android device screens via wired USB ADB screencap and converts PNG to JPEG."""

    name = "adb"

    def __init__(
        self,
        serial: str = "",
        display_id: int = 0,
        jpeg_quality: int = 75,
        max_width: int = 1280,
        avail_ttl_s: float = 3.0,
    ) -> None:
        self._serial = validate_wired_adb_serial(serial)
        if isinstance(display_id, bool) or int(display_id) < 0:
            raise ValueError(f"adb_display_id must be >= 0, got {display_id!r}")
        self._display_id = int(display_id)
        self._resolved_serial: str = ""
        self._jpeg_quality = jpeg_quality
        self._max_width = max_width
        self._opened = False
        self._avail_ttl_s = max(0.0, float(avail_ttl_s))
        self._avail_lock = threading.Lock()
        self._avail_cached: Optional[bool] = None
        self._avail_expires_at: float = 0.0

    @property
    def serial(self) -> str:
        return self._serial

    @property
    def display_id(self) -> int:
        return self._display_id

    @property
    def baseline_complete(self) -> bool:
        return self.is_available()

    def _effective_serial(self) -> str:
        if self._serial:
            return validate_wired_adb_serial(self._serial)
        if self._resolved_serial:
            return validate_wired_adb_serial(self._resolved_serial)
        return ""

    def _adb_cmd(self, *args: str) -> list[str]:
        cmd = ["adb"]
        eff_serial = self._effective_serial()
        if eff_serial:
            cmd.extend(["-s", eff_serial])
        cmd.extend(args)
        return cmd

    def is_available(self, force: bool = False) -> bool:
        """Check wired authorized ADB device availability with thread-safe TTL caching."""
        now = time.monotonic()
        with self._avail_lock:
            if not force and self._avail_cached is not None and now < self._avail_expires_at:
                return self._avail_cached
            if not shutil.which("adb"):
                avail = False
            elif self._serial:
                if is_wireless_adb_serial(self._serial):
                    avail = False
                else:
                    try:
                        proc = subprocess.run(
                            ["adb", "-s", self._serial, "get-state"],
                            capture_output=True,
                            text=True,
                            timeout=2.0,
                        )
                        avail = proc.returncode == 0 and "device" in proc.stdout.split()
                    except Exception:
                        avail = False
            else:
                try:
                    proc = subprocess.run(
                        ["adb", "devices"],
                        capture_output=True,
                        text=True,
                        timeout=2.0,
                    )
                    if proc.returncode != 0:
                        avail = False
                    elif "List of devices attached" in proc.stdout:
                        wired: list[str] = []
                        for line in proc.stdout.splitlines():
                            parts = line.strip().split()
                            if len(parts) >= 2 and parts[1] == "device" and not is_wireless_adb_serial(parts[0]):
                                wired.append(parts[0])
                        if wired:
                            self._resolved_serial = wired[0]
                            avail = True
                        else:
                            self._resolved_serial = ""
                            avail = False
                    else:
                        avail = "device" in proc.stdout.split()
                except Exception:
                    avail = False
            self._avail_cached = avail
            self._avail_expires_at = time.monotonic() + self._avail_ttl_s
            return avail

    def open(self) -> None:
        self._opened = True

    def close(self) -> None:
        self._opened = False

    def read_frame(self) -> VideoFrame:
        if self._serial and is_wireless_adb_serial(self._serial):
            raise ValueError(f"Wireless/TCP ADB serial is not allowed: {self._serial}")
        if self._display_id > 0:
            cmd = self._adb_cmd("exec-out", "screencap", "-d", str(self._display_id), "-p")
        else:
            cmd = self._adb_cmd("exec-out", "screencap", "-p")
        proc = subprocess.run(
            cmd,
            capture_output=True,
            timeout=5.0,
        )
        if proc.returncode != 0 or not proc.stdout:
            with self._avail_lock:
                self._avail_cached = False
                self._avail_expires_at = 0.0
            raise RuntimeError(f"ADB screencap failed: {proc.stderr.decode(errors='replace')}")
        with Image.open(io.BytesIO(proc.stdout)) as img:
            rgb = img.convert("RGB")
            w, h = rgb.size
            if self._max_width > 0 and w > self._max_width:
                scale = self._max_width / float(w)
                rgb = rgb.resize((self._max_width, max(1, int(h * scale))), Image.Resampling.BILINEAR)
                w, h = rgb.size
            out = io.BytesIO()
            rgb.save(out, format="JPEG", quality=self._jpeg_quality)
            jpeg = out.getvalue()
        return VideoFrame(
            jpeg=jpeg,
            width=w,
            height=h,
            timestamp=time.time(),
            source=self.name,
            connection_epoch=1,
            baseline_complete=True,
            display_role="wired_adb_screen",
        )
