"""Video capture sources and single-frame buffered manager."""

from .adb_screen import ADBScreenSource
from .base import VideoFrame, VideoSource
from .builtin_cam import BuiltinCamSource
from .gud_display import GUDVideoSource
from .manager import VideoManager
from .mock_video import MockVideoSource
from .usb_display import USBDisplaySource
from .uvc_v4l2 import UVCV4L2Source

__all__ = [
    "ADBScreenSource",
    "BuiltinCamSource",
    "GUDVideoSource",
    "MockVideoSource",
    "USBDisplaySource",
    "UVCV4L2Source",
    "VideoFrame",
    "VideoManager",
    "VideoSource",
]
