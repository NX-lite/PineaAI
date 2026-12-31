"""Synthetic JPEG video source for headless testing and macOS development."""

from __future__ import annotations

import io
import time

from PIL import Image, ImageDraw

from .base import VideoFrame, VideoSource


class MockVideoSource(VideoSource):
    """Generates clean synthetic JPEG frames without hardware or OpenCV dependencies."""

    name = "mock"

    def __init__(self, width: int = 1280, height: int = 720, jpeg_quality: int = 75) -> None:
        self._width = max(64, int(width))
        self._height = max(64, int(height))
        self._jpeg_quality = max(10, min(95, int(jpeg_quality)))
        self._opened = False
        self._counter = 0

    def is_available(self) -> bool:
        return True

    def open(self) -> None:
        self._opened = True

    def close(self) -> None:
        self._opened = False

    def read_frame(self) -> VideoFrame:
        self._counter += 1
        img = Image.new("RGB", (self._width, self._height), color=(22, 28, 38))
        draw = ImageDraw.Draw(img)

        step = 80
        for x in range(0, self._width, step):
            draw.line([(x, 0), (x, self._height)], fill=(36, 46, 62), width=1)
        for y in range(0, self._height, step):
            draw.line([(0, y), (self._width, y)], fill=(36, 46, 62), width=1)

        cx = (self._counter * 29) % max(1, self._width - 80) + 40
        cy = (self._counter * 17) % max(1, self._height - 80) + 40
        draw.ellipse([(cx - 14, cy - 14), (cx + 14, cy + 14)], outline=(64, 196, 148), width=2)
        draw.line([(cx - 20, cy), (cx + 20, cy)], fill=(64, 196, 148), width=1)
        draw.line([(cx, cy - 20), (cx, cy + 20)], fill=(64, 196, 148), width=1)

        ts = time.time()
        label = f"PineaCAM Mock {self._width}x{self._height} #{self._counter}"
        draw.rectangle([(16, 16), (420, 48)], fill=(14, 18, 26), outline=(64, 196, 148))
        draw.text((26, 26), label, fill=(228, 236, 245))

        buf = io.BytesIO()
        img.save(buf, format="JPEG", quality=self._jpeg_quality)
        return VideoFrame(
            jpeg=buf.getvalue(),
            width=self._width,
            height=self._height,
            timestamp=ts,
            source=self.name,
        )
