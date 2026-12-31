"""PineaCAM Second-PC Computer Use host bridge package."""

from pinea_host.client import (
    AsyncPineaClient,
    DeviceStatus,
    HIDResult,
    PineaClient,
    PineaEStopError,
    PineaError,
    PineaHTTPError,
    Snapshot,
)
from pinea_host.display_sender import (
    DisplaySender,
    DisplayStats,
    FrameDeduplicator,
    HTTPPushTransport,
    MonitorInfo,
    PNVDTcpTransport,
    PineaDisplayError,
    ScreenCapturer,
    encode_pnvd_frame,
    list_monitors,
)
from pinea_host.plan_bridge import (
    DEFAULT_OPENCODE_URL,
    DEFAULT_PLAN_BRIDGE_PORT,
    PlanBridgeError,
    PlanBridgeServer,
    PlanStatus,
    auto_register_with_pinea,
    detect_plans,
    register_with_pinea,
    resolve_default_plan,
)

__version__ = "0.1.0"

__all__ = [
    "__version__",
    "AsyncPineaClient",
    "DEFAULT_OPENCODE_URL",
    "DEFAULT_PLAN_BRIDGE_PORT",
    "DeviceStatus",
    "DisplaySender",
    "DisplayStats",
    "FrameDeduplicator",
    "HIDResult",
    "HTTPPushTransport",
    "MonitorInfo",
    "PNVDTcpTransport",
    "PineaClient",
    "PineaDisplayError",
    "PineaEStopError",
    "PineaError",
    "PineaHTTPError",
    "PlanBridgeError",
    "PlanBridgeServer",
    "PlanStatus",
    "ScreenCapturer",
    "Snapshot",
    "auto_register_with_pinea",
    "detect_plans",
    "encode_pnvd_frame",
    "list_monitors",
    "register_with_pinea",
    "resolve_default_plan",
]
