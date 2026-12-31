"""Built-in MaixCAM2 camera capture source via maix.camera."""

from __future__ import annotations

import logging
import threading
import time
from typing import Any, Optional

from .base import VideoFrame, VideoSource

logger = logging.getLogger(__name__)


class BuiltinCamSource(VideoSource):
    """Captures JPEG frames from the on-device MIPI camera via maix.camera.Camera."""

    name = "builtin_cam"

    def __init__(
        self,
        width: int = 640,
        height: int = 480,
        jpeg_quality: int = 75,
        reopen_threshold: int = 100,
        reopen_backoff_s: float = 0.5,
    ) -> None:
        self._width = width
        self._height = height
        self._jpeg_quality = jpeg_quality
        self._reopen_threshold = max(1, int(reopen_threshold))
        self._reopen_backoff_s = max(0.0, float(reopen_backoff_s))
        self._lock = threading.RLock()
        self._cam: Any = None
        self._consecutive_none: int = 0
        self._next_open_at: float = 0.0

    def is_available(self) -> bool:
        try:
            from maix import camera  # noqa: F401
        except ImportError:
            return False
        return True

    def open(self) -> None:
        with self._lock:
            if self._cam is not None:
                return
            from maix import camera

            self._cam = camera.Camera(self._width, self._height)
            self._consecutive_none = 0

    def close(self) -> None:
        with self._lock:
            self._consecutive_none = 0
            if self._cam is not None:
                try:
                    if hasattr(self._cam, "close"):
                        self._cam.close()
                finally:
                    self._cam = None

    def read_frame(self) -> Optional[VideoFrame]:
        with self._lock:
            if self._cam is None:
                if time.monotonic() < self._next_open_at:
                    return None
                self.open()
                self._next_open_at = 0.0

            from maix import image

            img = self._cam.read(block=False)
            if img is None:
                self._consecutive_none += 1
                if self._consecutive_none > self._reopen_threshold:
                    logger.warning(
                        "Builtin camera returned %d consecutive empty frames; reopening",
                        self._consecutive_none,
                    )
                    self.close()
                    self._next_open_at = time.monotonic() + self._reopen_backoff_s
                return None

            self._consecutive_none = 0
            jpeg_img = None
            try:
                w = int(img.width()) if callable(getattr(img, "width", None)) else int(getattr(img, "width", self._width))
                h = int(img.height()) if callable(getattr(img, "height", None)) else int(getattr(img, "height", self._height))
                if hasattr(img, "to_jpeg"):
                    quality = max(51, min(100, int(self._jpeg_quality)))
                    jpeg_img = img.to_jpeg(quality=quality)
                elif hasattr(img, "to_format"):
                    jpeg_img = img.to_format(image.Format.FMT_JPEG)
                else:
                    jpeg_img = img
                jpeg_bytes = jpeg_img.to_bytes() if hasattr(jpeg_img, "to_bytes") else bytes(jpeg_img)
            finally:
                del jpeg_img
                del img
            return VideoFrame(
                jpeg=jpeg_bytes,
                width=w,
                height=h,
                timestamp=time.time(),
                source=self.name,
            )
