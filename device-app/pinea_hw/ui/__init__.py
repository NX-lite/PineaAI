"""PineaCAM 640x480 MaixPy touchscreen UI and physical keyboard module."""

from .app_ui import PineaUI, detect_local_ip
from .evdev_kbd import EvdevKeyboardListener, KeyEvent
from .keyboard import TouchKeyboard
from .theme import DisplayBackend, FontCache, TouchState
from .widgets import HitRegion, Rect, draw_qr_code, encode_qr_matrix

__all__ = [
    "DisplayBackend",
    "EvdevKeyboardListener",
    "FontCache",
    "HitRegion",
    "KeyEvent",
    "PineaUI",
    "Rect",
    "TouchKeyboard",
    "TouchState",
    "detect_local_ip",
    "draw_qr_code",
    "encode_qr_matrix",
]
