"""HID backends, precision coordinate mapping, and safety-guarded manager."""

from .adb_hid import ADBHIDBackend
from .base import (
    MOD_ALT,
    MOD_CTRL,
    MOD_META,
    MOD_SHIFT,
    HIDBackend,
    button_to_mask,
    char_to_hid,
    keys_to_hid,
    norm_to_abs_u16,
    norm_to_ch9329_u16,
    norm_to_pixels,
)
from .bt_hid import BTHIDBackend
from .hurra_uart import (
    BinaryV1Protocol,
    CH9329Protocol,
    HurraUartBackend,
    KMBoxBProtocol,
    MakcuProtocol,
    TermiosSerialTransport,
)
from .manager import HIDManager
from .mock_hid import MockHIDBackend
from .usb_gadget import USBGadgetBackend

__all__ = [
    "ADBHIDBackend",
    "BTHIDBackend",
    "BinaryV1Protocol",
    "CH9329Protocol",
    "HIDBackend",
    "HIDManager",
    "HurraUartBackend",
    "KMBoxBProtocol",
    "MOD_ALT",
    "MOD_CTRL",
    "MOD_META",
    "MOD_SHIFT",
    "MakcuProtocol",
    "MockHIDBackend",
    "TermiosSerialTransport",
    "USBGadgetBackend",
    "button_to_mask",
    "char_to_hid",
    "keys_to_hid",
    "norm_to_abs_u16",
    "norm_to_ch9329_u16",
    "norm_to_pixels",
]
