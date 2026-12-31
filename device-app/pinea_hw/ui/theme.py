"""Theme constants, font loading, and Maix/PIL display & touch abstraction."""

from __future__ import annotations

import logging
import os
import threading
from dataclasses import dataclass
from typing import Optional, Tuple

from PIL import Image, ImageDraw, ImageFont

logger = logging.getLogger(__name__)

SCREEN_W = 640
SCREEN_H = 480
TOP_BAR_H = 48
BOTTOM_BAR_H = 52
CONTENT_Y = TOP_BAR_H
CONTENT_H = SCREEN_H - TOP_BAR_H - BOTTOM_BAR_H  # 380

# High-contrast dark palette tuned for 640x480 MIPI DSI capacitive panel.
BG_PRIMARY = (15, 23, 42)
BG_SURFACE = (30, 41, 59)
BG_ELEVATED = (51, 65, 85)
BG_INPUT = (20, 29, 47)
BG_HEADER = (11, 17, 32)
TEXT_PRIMARY = (248, 250, 252)
TEXT_SECONDARY = (148, 163, 184)
TEXT_MUTED = (100, 116, 139)

ACCENT_TEAL = (20, 184, 166)
ACCENT_TEAL_DARK = (15, 118, 110)
ACCENT_CYAN = (56, 189, 248)
ACCENT_BLUE = (59, 130, 246)
ACCENT_GREEN = (34, 197, 94)
ACCENT_AMBER = (245, 158, 11)
DANGER_RED = (239, 68, 68)
DANGER_DARK = (127, 29, 29)
BORDER_SUBTLE = (71, 85, 105)
WHITE = (255, 255, 255)
BLACK = (0, 0, 0)

FONT_CANDIDATES = (
    "/maixapp/share/font/SourceHanSansCN-Regular.otf",
    "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
    "/System/Library/Fonts/PingFang.ttc",
    "/System/Library/Fonts/STHeiti Light.ttc",
    "/System/Library/Fonts/Supplemental/Arial Unicode.ttf",
    "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
)


class FontCache:
    """Caches truetype fonts across sizes with graceful fallback on macOS/Linux."""

    def __init__(self, font_path: Optional[str] = None) -> None:
        self._font_path = font_path or self._detect_font_path()
        self._cache: dict[int, ImageFont.ImageFont | ImageFont.FreeTypeFont] = {}

    @staticmethod
    def _detect_font_path() -> Optional[str]:
        env_font = os.environ.get("PINEA_FONT_PATH", "").strip()
        if env_font and os.path.isfile(env_font):
            return env_font
        for path in FONT_CANDIDATES:
            if os.path.isfile(path):
                return path
        return None

    @property
    def font_path(self) -> Optional[str]:
        return self._font_path

    def get(self, size: int) -> ImageFont.ImageFont | ImageFont.FreeTypeFont:
        cached = self._cache.get(size)
        if cached is not None:
            return cached
        font: ImageFont.ImageFont | ImageFont.FreeTypeFont
        if self._font_path:
            try:
                font = ImageFont.truetype(self._font_path, size=size)
                self._cache[size] = font
                return font
            except Exception as exc:  # pragma: no cover - defensive fallback
                logger.warning("Failed to load font %s: %s", self._font_path, exc)
        try:
            font = ImageFont.load_default(size=size)
        except TypeError:
            font = ImageFont.load_default()
        self._cache[size] = font
        return font


@dataclass(frozen=True)
class TouchState:
    x: int
    y: int
    pressed: bool
    just_pressed: bool
    just_released: bool


class DisplayBackend:
    """Unified 640x480 display & touch driver wrapping MaixPy or mock surfaces."""

    def __init__(self, mock: bool = False, headless: bool = False) -> None:
        self.width = SCREEN_W
        self.height = SCREEN_H
        self.mock = mock
        self.headless = headless
        self._display = None
        self._touch = None
        self._maix_image = None
        self._maix_app = None
        self._prev_pressed = False
        self._last_x = 0
        self._last_y = 0
        self._lock = threading.Lock()
        self._injected_touch: Optional[Tuple[int, int, bool]] = None
        self._latest_frame: Optional[Image.Image] = None
        self._last_touch_was_hardware: bool = False

        if not mock and not headless:
            self._init_maix()

    def _init_maix(self) -> None:
        try:
            from maix import display, image, touchscreen  # type: ignore

            self._display = display.Display()
            self._touch = touchscreen.TouchScreen()
            self._maix_image = image
            try:
                from maix import app as maix_app  # type: ignore

                self._maix_app = maix_app
            except Exception:
                self._maix_app = None
            # Align logical dimensions if panel reports custom size.
            w_attr = getattr(self._display, "width", SCREEN_W)
            h_attr = getattr(self._display, "height", SCREEN_H)
            w = w_attr() if callable(w_attr) else w_attr
            h = h_attr() if callable(h_attr) else h_attr
            if isinstance(w, int) and isinstance(h, int) and w > 0 and h > 0:
                self.width = w
                self.height = h
            logger.info("Initialized Maix display %dx%d", self.width, self.height)
        except Exception as exc:
            logger.warning("Maix display unavailable, running mock surface: %s", exc)
            self._display = None
            self._touch = None
            self.mock = True

    @property
    def is_hardware(self) -> bool:
        return self._display is not None and not self.headless

    def new_canvas(self) -> Tuple[Image.Image, ImageDraw.ImageDraw]:
        img = Image.new("RGB", (SCREEN_W, SCREEN_H), BG_PRIMARY)
        return img, ImageDraw.Draw(img)

    def _fit_to_display(self, img: Image.Image) -> Image.Image:
        if img.mode != "RGB":
            img = img.convert("RGB")
        if img.size == (self.width, self.height):
            return img
        src_w, src_h = max(1, img.width), max(1, img.height)
        scale = min(self.width / src_w, self.height / src_h)
        target_w = max(1, min(self.width, int(round(src_w * scale))))
        target_h = max(1, min(self.height, int(round(src_h * scale))))
        resized = img.resize((target_w, target_h), Image.Resampling.BILINEAR)
        if (target_w, target_h) == (self.width, self.height):
            return resized
        canvas = Image.new("RGB", (self.width, self.height), BLACK)
        ox = (self.width - target_w) // 2
        oy = (self.height - target_h) // 2
        canvas.paste(resized, (ox, oy))
        resized.close()
        return canvas

    def _map_hardware_touch(self, tx: int, ty: int) -> Tuple[int, int]:
        if (self.width, self.height) == (SCREEN_W, SCREEN_H):
            return tx, ty
        scale = min(self.width / SCREEN_W, self.height / SCREEN_H)
        target_w = max(1, min(self.width, int(round(SCREEN_W * scale))))
        target_h = max(1, min(self.height, int(round(SCREEN_H * scale))))
        ox = (self.width - target_w) // 2
        oy = (self.height - target_h) // 2
        lx = max(0, min(SCREEN_W - 1, int(round((tx - ox) * SCREEN_W / target_w))))
        ly = max(0, min(SCREEN_H - 1, int(round((ty - oy) * SCREEN_H / target_h))))
        return lx, ly

    def show(self, img: Image.Image) -> None:
        fitted = self._fit_to_display(img)
        try:
            # Skip full-frame CPU copy on live MaixPy display hardware.
            if self.mock or self.headless or self._display is None or self._maix_image is None:
                with self._lock:
                    self._latest_frame = fitted.copy()

            if self.headless or self._display is None or self._maix_image is None:
                return

            raw = fitted.tobytes()
            maix_img = None
            try:
                maix_img = self._maix_image.from_bytes(
                    self.width,
                    self.height,
                    self._maix_image.Format.FMT_RGB888,
                    raw,
                )
            except Exception:
                try:
                    import numpy as np  # type: ignore

                    arr = np.frombuffer(raw, dtype=np.uint8).reshape((self.height, self.width, 3))
                    # Maix cv2image expects BGR order.
                    maix_img = self._maix_image.cv2image(arr[:, :, ::-1].copy())
                except Exception as exc:
                    logger.error("Failed converting PIL canvas to maix.image: %s", exc)
                    return

            if maix_img is not None:
                try:
                    self._display.show(maix_img)
                finally:
                    del maix_img
            del raw
        finally:
            if fitted is not img:
                fitted.close()

    def latest_frame(self) -> Optional[Image.Image]:
        with self._lock:
            return self._latest_frame.copy() if self._latest_frame is not None else None

    @property
    def last_touch_was_hardware(self) -> bool:
        return self._last_touch_was_hardware

    def inject_touch(self, x: int, y: int, pressed: bool) -> None:
        with self._lock:
            self._injected_touch = (int(x), int(y), bool(pressed))

    def read_touch(self) -> TouchState:
        x, y, pressed = self._last_x, self._last_y, False

        with self._lock:
            injected = self._injected_touch
            self._injected_touch = None

        if injected is not None:
            ix, iy, pressed = injected
            self._last_touch_was_hardware = False
            if pressed:
                x, y = ix, iy
        elif self._touch is not None and not self.headless:
            self._last_touch_was_hardware = True
            try:
                tx, ty, tp = self._touch.read()
                pressed = bool(tp)
                if pressed and tx >= 0 and ty >= 0:
                    x, y = self._map_hardware_touch(int(tx), int(ty))
            except Exception as exc:
                logger.debug("Touch read error: %s", exc)
        else:
            self._last_touch_was_hardware = False

        just_pressed = pressed and not self._prev_pressed
        just_released = (not pressed) and self._prev_pressed
        if pressed:
            self._last_x, self._last_y = x, y
        self._prev_pressed = pressed
        return TouchState(
            x=x,
            y=y,
            pressed=pressed,
            just_pressed=just_pressed,
            just_released=just_released,
        )

    def need_exit(self) -> bool:
        """Return True when the Maix runtime signals the app should exit to the launcher."""
        if self.mock or self.headless or self._maix_app is None:
            return False
        fn = getattr(self._maix_app, "need_exit", None)
        if not callable(fn):
            return False
        try:
            return bool(fn())
        except Exception:
            return False

    def close(self) -> None:
        if self._display is not None:
            close_fn = getattr(self._display, "close", None)
            if callable(close_fn):
                try:
                    close_fn()
                except Exception:
                    pass
            self._display = None
        self._touch = None
