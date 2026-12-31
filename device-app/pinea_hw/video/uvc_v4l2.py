"""UVC / V4L2 video capture source for HDMI-to-USB capture dongles."""

from __future__ import annotations

import glob
import time
from typing import Any, Optional

from .base import VideoFrame, VideoSource


class UVCV4L2Source(VideoSource):
    """Captures MJPG frames from /dev/video* using OpenCV V4L2 backend."""

    name = "uvc"

    def __init__(
        self,
        device: str = "",
        width: int = 1280,
        height: int = 720,
        jpeg_quality: int = 75,
    ) -> None:
        self._device = device
        self._width = width
        self._height = height
        self._jpeg_quality = jpeg_quality
        self._cap: Any = None
        self._active_device: str = ""

    def _find_devices(self) -> list[str]:
        if self._device:
            return [self._device]
        return sorted(glob.glob("/dev/video*"))

    def is_available(self) -> bool:
        try:
            import cv2  # noqa: F401
        except ImportError:
            return False
        return len(self._find_devices()) > 0

    def open(self) -> None:
        if self._cap is not None:
            return
        import cv2

        last_err: Optional[Exception] = None
        for dev in self._find_devices():
            try:
                cap = cv2.VideoCapture(dev, cv2.CAP_V4L2)
                if not cap or not cap.isOpened():
                    if cap:
                        cap.release()
                    continue
                cap.set(cv2.CAP_PROP_FOURCC, cv2.VideoWriter_fourcc(*"MJPG"))
                cap.set(cv2.CAP_PROP_FRAME_WIDTH, float(self._width))
                cap.set(cv2.CAP_PROP_FRAME_HEIGHT, float(self._height))
                cap.set(cv2.CAP_PROP_BUFFERSIZE, 1)
                self._cap = cap
                self._active_device = dev
                return
            except Exception as exc:
                last_err = exc
        raise RuntimeError(f"No usable UVC V4L2 device found: {last_err}")

    def close(self) -> None:
        if self._cap is not None:
            try:
                self._cap.release()
            finally:
                self._cap = None
                self._active_device = ""

    def read_frame(self) -> VideoFrame:
        if self._cap is None:
            self.open()
        import cv2

        ok, frame = self._cap.read()
        if not ok or frame is None:
            raise RuntimeError(f"Failed to read frame from UVC device {self._active_device}")
        h, w = frame.shape[:2]
        ok_enc, buf = cv2.imencode(
            ".jpg",
            frame,
            [int(cv2.IMWRITE_JPEG_QUALITY), int(self._jpeg_quality)],
        )
        if not ok_enc:
            raise RuntimeError("Failed to JPEG-encode UVC frame")
        return VideoFrame(
            jpeg=buf.tobytes(),
            width=int(w),
            height=int(h),
            timestamp=time.time(),
            source=self.name,
        )
