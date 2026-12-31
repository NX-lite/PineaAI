"""640x480 MaixPy touchscreen UI application for PineaCAM."""

from __future__ import annotations

import base64
import io
import json
import logging
import re
import socket
import threading
import time
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, List, Optional, Tuple

import httpx
from PIL import Image, ImageDraw

from ..config import Config, find_personal_openbmb_account, save_voice_override
from ..gateway import read_memory_mb
from ..hid import HIDManager
from ..safety import EStopController
from ..video import VideoManager
from ..voice import VoicePipeline
from .evdev_kbd import EvdevKeyboardListener, KeyEvent
from .keyboard import TouchKeyboard
from .theme import (
    ACCENT_AMBER,
    ACCENT_BLUE,
    ACCENT_CYAN,
    ACCENT_GREEN,
    ACCENT_TEAL,
    ACCENT_TEAL_DARK,
    BG_ELEVATED,
    BG_INPUT,
    BG_PRIMARY,
    BG_SURFACE,
    BLACK,
    BORDER_SUBTLE,
    CONTENT_H,
    CONTENT_Y,
    DANGER_DARK,
    DANGER_RED,
    SCREEN_H,
    SCREEN_W,
    TEXT_MUTED,
    TEXT_PRIMARY,
    TEXT_SECONDARY,
    WHITE,
    DisplayBackend,
    FontCache,
    TouchState,
)
from .widgets import (
    HitRegion,
    Rect,
    draw_badge,
    draw_bottom_tabs,
    draw_button,
    draw_centered_text,
    draw_qr_code,
    draw_top_bar,
    measure_text,
    wrap_text,
)

logger = logging.getLogger(__name__)

_DISPLAY_PRESETS: Tuple[Tuple[int, int, int, str], ...] = (
    (1920, 1080, 60, "1080p@60"),
    (1280, 720, 60, "720p@60"),
    (1920, 1080, 30, "1080p@30"),
    (1280, 720, 30, "720p@30"),
)
TAB_NAMES = ("语音对话", "远控预览", "软键盘", "账号设置")
_TAB4_SUBTABS = (
    ("accounts", "账号切换"),
    ("login", "扫码登录"),
    ("system", "代理/系统"),
)
_AUTH_BRANDS: Tuple[Tuple[str, str, str], ...] = (
    ("openbmb", "OpenBMB MAP", "松果CAM"),
    ("codex", "Codex [路由]", "路由"),
    ("opencode", "OpenCode", "Go/Zen"),
    ("antigravity", "Antigravity", ""),
    ("claude_code", "Claude Code [路由]", "路由"),
    ("github_copilot", "Copilot", "设备码"),
    ("workbuddy", "WorkBuddy", "腾讯云"),
    ("codebuddy", "CodeBuddy", "腾讯云"),
    ("zcode", "ZCode", "GLM"),
    ("qoder", "Qoder", "PAT/BYOK"),
    ("hermes", "Hermes [Ultra]", "Ultra"),
)
_BRAND_GRID_PAGE_SIZE = 8
_BRAND_NAMES = {
    "openbmb": "OpenBMB MAP",
    "codex": "Codex",
    "opencode": "OpenCode",
    "antigravity": "Antigravity",
    "claude_code": "Claude Code",
    "github_copilot": "Copilot",
    "workbuddy": "WorkBuddy",
    "codebuddy": "CodeBuddy",
    "zcode": "ZCode",
    "qoder": "Qoder",
    "hermes": "Hermes",
}
_BRAND_BADGES = {pid: badge for pid, _, badge in _AUTH_BRANDS if badge}
_PROVIDER_LABELS = {
    **_BRAND_NAMES,
    "chatgpt_plan": "ChatGPT Plan",
    "gemini_plan": "Gemini Plan",
    "claude_plan": "Claude Plan",
    "gemini_api": "Gemini API",
    "openai": "OpenAI",
    "openrouter": "OpenRouter",
}
_FALLBACK_PROVIDER_MODELS: Dict[str, Tuple[str, ...]] = {
    "openbmb": (
        "MiniCPM-V-4.7-35B-A3B",
        "MiniCPM-V-4.7-1B",
        "MiniCPM-o-5.5",
        "MiniCPM5-15B-A2.5B",
        "MiniCPM5-2B",
        "MiniCPM-OCR-1.0",
    ),
    "codex": (
        "gpt-5.2-codex",
        "gpt-5.3-codex",
        "gpt-5.1-codex",
        "gpt-5.1-codex-mini",
        "codex-plan",
        "gpt-4.1",
    ),
    "opencode": (
        "glm-5",
        "kimi-k2.5",
        "minimax-m2.5",
        "claude-sonnet-4-5",
        "gpt-5.2",
    ),
    "antigravity": (
        "gemini-2.5-flash",
        "gemini-2.5-pro",
        "gemini-2.0-flash",
        "claude-sonnet-4-5",
    ),
    "claude_code": (
        "claude-sonnet-4-5",
        "claude-opus-4-5",
        "claude-haiku-4-5",
        "claude-sonnet-4-20250514",
    ),
    "github_copilot": (
        "openai/gpt-4.1-mini",
        "openai/gpt-4.1",
        "anthropic/claude-sonnet-4",
        "google/gemini-2.5-flash",
    ),
    "workbuddy": (
        "hunyuan-turbos-latest",
        "hunyuan-t1-latest",
        "deepseek-v3",
        "glm-4.7",
    ),
    "codebuddy": (
        "hunyuan-turbos-latest",
        "hunyuan-t1-latest",
        "deepseek-v3",
        "glm-4.7",
    ),
    "zcode": (
        "glm-4.7",
        "glm-4.5",
        "glm-4.5-air",
        "glm-5",
    ),
    "qoder": (
        "qwen3-coder-plus",
        "claude-sonnet-4-5",
        "gpt-4.1",
        "deepseek-v3",
    ),
    "hermes": (
        "gemini-4-hydrogen",
        "gemini-2.5-pro",
        "gemini-2.5-flash",
        "gpt-5.2-codex",
        "claude-sonnet-4-5",
    ),
    "openai": (
        "gpt-4o-mini",
        "gpt-4.1",
        "gpt-4.1-mini",
        "o4-mini",
    ),
    "gemini_api": (
        "gemini-2.5-flash",
        "gemini-2.5-pro",
        "gemini-2.0-flash",
    ),
}


_COMPLETE_XML_PATTERNS = (
    re.compile(r"<tool_call\b[^>]*>.*?</tool_call>", re.IGNORECASE | re.DOTALL),
    re.compile(r"<pinea_tool_call\b[^>]*>.*?</pinea_tool_call>", re.IGNORECASE | re.DOTALL),
    re.compile(r"<\|tool_call_start\|>.*?<\|tool_call_end\|>", re.DOTALL),
    re.compile(r"<think\b[^>]*>.*?</think>", re.IGNORECASE | re.DOTALL),
    re.compile(r"<function\s*=[^>]*>.*?</function>", re.IGNORECASE | re.DOTALL),
    re.compile(r"<parameter\s*=[^>]*>.*?</parameter>", re.IGNORECASE | re.DOTALL),
)
_ORPHAN_XML_PATTERNS = (
    re.compile(r"</?(?:tool_call|pinea_tool_call|think|function|parameter)\b[^>]*>", re.IGNORECASE),
    re.compile(r"<\|tool_call_(?:start|end)\|>"),
)
_UNCLOSED_TAIL_PATTERN = re.compile(
    r"(?:<(?:tool_call|pinea_tool_call|think)\b|<\|tool_call_start\|>|<(?:function|parameter)\s*=).*$",
    re.IGNORECASE | re.DOTALL,
)
_STREAM_TAG_PREFIXES = (
    "<tool_call",
    "<pinea_tool_call",
    "<|tool_call_start|>",
    "<think",
    "<function=",
    "<parameter=",
)
_TOOL_STATUS_MAP = {
    "capture_screen": "正在查看画面...",
    "list_files": "正在查看文件...",
    "ls": "正在查看文件...",
    "view": "正在查看文件...",
    "read_file": "正在查看文件...",
    "bash": "正在执行命令...",
    "hid_action": "正在操作键鼠...",
}


def sanitize_assistant_text(text: str, streaming: bool = False) -> str:
    """Strip XML tool-call and reasoning blocks from assistant output."""
    if not text:
        return ""
    cleaned = text
    for pat in _COMPLETE_XML_PATTERNS:
        cleaned = pat.sub("", cleaned)
    cleaned = _UNCLOSED_TAIL_PATTERN.sub("", cleaned)
    for pat in _ORPHAN_XML_PATTERNS:
        cleaned = pat.sub("", cleaned)
    if streaming:
        idx = cleaned.rfind("<")
        if idx != -1:
            tail = cleaned[idx:].lower()
            if any(prefix.startswith(tail) for prefix in _STREAM_TAG_PREFIXES):
                cleaned = cleaned[:idx]
        return cleaned
    return cleaned.strip()


def _friendly_tool_status(tool_name: str) -> str:
    norm = (tool_name or "").strip().lower()
    if norm in _TOOL_STATUS_MAP:
        return _TOOL_STATUS_MAP[norm]
    for key, label in _TOOL_STATUS_MAP.items():
        if norm.endswith(f"_{key}") or norm.endswith(f":{key}"):
            return label
    return "正在执行操作..."


def detect_local_ip() -> str:
    """Return best-effort LAN/USB IPv4 address for Web Companion URL display."""
    try:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.settimeout(0.2)
            s.connect(("10.255.255.255", 1))
            ip = s.getsockname()[0]
            if ip and not ip.startswith("127."):
                return ip
    except OSError:
        pass
    try:
        ip = socket.gethostbyname(socket.gethostname())
        if ip and not ip.startswith("127."):
            return ip
    except OSError:
        pass
    return "127.0.0.1"


@dataclass
class ChatMessage:
    role: str  # user | assistant | tool | system
    text: str


@dataclass
class PendingPermission:
    perm_id: str
    tool: str
    summary: str


class PineaUI:
    """640x480 touchscreen interface with 4 tabs, SSE chat/permission sync, and evdev input."""

    _DEFAULT_PTT_RELEASE_DEBOUNCE_S = 0.15
    _STREAM_RENDER_INTERVAL_S = 0.28

    def __init__(
        self,
        config: Config,
        estop: EStopController,
        video: VideoManager,
        hid: HIDManager,
        voice: VoicePipeline,
        *,
        display: Optional[DisplayBackend] = None,
        keyboard_listener: Optional[EvdevKeyboardListener] = None,
        gateway_state: Any = None,
        core_transport: Optional[httpx.BaseTransport] = None,
        ptt_release_debounce_s: Optional[float] = None,
        mock: bool = False,
        headless: bool = False,
    ) -> None:
        self.config = config
        self.estop = estop
        self.video = video
        self.hid = hid
        self.voice = voice
        self.gateway_state = gateway_state
        self._core_transport = core_transport
        self.display = display or DisplayBackend(mock=mock or config.mock, headless=headless)
        self.fonts = FontCache()

        self._lock = threading.Lock()
        self._session_lock = threading.Lock()
        self._http_lock = threading.Lock()
        self._http_client: Optional[httpx.Client] = None
        self.active_tab: int = 0
        self.messages: List[ChatMessage] = [
            ChatMessage("system", "按住下方圆形按钮开始语音对话，或切换软键盘/扫码输入。")
        ]
        self._streaming_text: str = ""
        self._raw_streaming_text: str = ""
        self._active_session_id: str = ""
        self._pending_perm: Optional[PendingPermission] = None
        self._core_online: bool = False
        self._core_provider: str = str(getattr(config.llm, "provider", "") or "openai")
        self._core_model: str = str(getattr(config.llm, "model", "") or "")
        self._core_llm_ready: bool = False
        self._cached_gud_ok: bool = False
        self._cached_baseline_ok: bool = bool(getattr(video, "_baseline_complete", False))
        self._cached_epoch: int = int(getattr(video, "_connection_epoch", 0))
        self._cached_video_proto: str = str(getattr(video, "_protocol", "") or "")
        self._prev_gud_display_ready: bool = False
        self._probing_health: bool = False
        now_init = time.monotonic()
        self._last_core_check: float = 0.0
        self._last_ip_check: float = now_init
        self._ip_addr: str = detect_local_ip()
        self._memory_info: Dict[str, float] = read_memory_mb()
        self._last_mem_check: float = now_init
        self._preview_rect: Optional[Rect] = None
        self._preview_cache_key: Optional[Tuple[str, float, int]] = None
        self._preview_cache_img: Optional[Image.Image] = None
        self._ptt_rect: Optional[Rect] = None
        self._exit_rect: Optional[Rect] = None
        self._ptt_holding: bool = False
        self._pressed_handled: bool = False
        self._ptt_release_pending_ts: float = 0.0
        self._ptt_debounce_forced: bool = ptt_release_debounce_s is not None
        self._ptt_release_debounce_s: float = (
            self._DEFAULT_PTT_RELEASE_DEBOUNCE_S
            if ptt_release_debounce_s is None
            else max(0.0, float(ptt_release_debounce_s))
        )
        self._status_banner: str = ""
        self._tool_status_active: bool = False
        self._tts_voice_reply: bool = True

        # Tab 4 multi-account, auth session, and proxy state (updated off UI thread).
        self._tab4_subtab: str = "accounts"
        self._tab4_accounts_page: int = 0
        self._brand_grid_page: int = 0
        self._accounts_active_id: str = ""
        self._accounts_list: List[Dict[str, Any]] = []
        self._accounts_clis: Dict[str, Any] = {}
        self._account_presets: Dict[str, Dict[str, Any]] = {}
        self._model_picker_open: bool = False
        self._model_picker_account_id: str = ""
        self._model_picker_provider: str = ""
        self._model_picker_page: int = 0
        self._auth_session: Optional[Dict[str, Any]] = None
        self._auth_session_ts: float = 0.0
        self._auth_phone_companion_qr: bool = False
        self._auth_view_hidden: bool = False
        self._dismissed_auth_ids: set[str] = set()
        self._auth_start_seq: int = 0
        self._auth_cancelled_seq: int = 0
        self._proxy_url: str = ""
        self._network_check_summary: str = ""
        self._network_checking: bool = False
        self._tab4_initial_loaded: bool = False
        self._fetching_accounts: bool = False
        self._fetching_auth: bool = False
        self._fetching_proxy: bool = False
        self._last_tab4_auth_poll: float = 0.0

        self.touch_keyboard = TouchKeyboard(on_submit=self._on_keyboard_submit)
        self.kbd_listener = keyboard_listener or EvdevKeyboardListener(
            on_key=self._on_physical_key,
            mock=mock or config.mock,
        )

        self._hit_regions: List[HitRegion] = []
        self._running = False
        self._sse_thread: Optional[threading.Thread] = None
        self._stop_event = threading.Event()
        self._last_render_key: Optional[Tuple[Any, ...]] = None
        self._last_base_render_key: Optional[Tuple[Any, ...]] = None
        self._last_render_ts: float = 0.0
        self._last_stream_render_ts: float = -1e9

        # Wire voice transcript callback to send recognized speech to core-go.
        self.voice.set_on_transcript(self._on_voice_transcript)

    @property
    def mode(self) -> str:
        if self.gateway_state is not None:
            return str(self.gateway_state.mode)
        return "chat"

    def _set_mode(self, mode: str) -> None:
        if self.gateway_state is not None:
            self.gateway_state.mode = mode
        self._status_banner = f"已切换至{'对话' if mode == 'chat' else '远控'}模式"

    def start_background_services(self) -> None:
        self._stop_event.clear()
        self.kbd_listener.start()
        if self._sse_thread is None or not self._sse_thread.is_alive():
            self._sse_thread = threading.Thread(target=self._sse_loop, name="ui-sse", daemon=True)
            self._sse_thread.start()

    def stop(self) -> None:
        self._running = False
        self._stop_event.set()
        self.kbd_listener.stop()
        if self._sse_thread is not None and self._sse_thread.is_alive():
            self._sse_thread.join(timeout=1.5)
        with self._http_lock:
            client = self._http_client
            self._http_client = None
        if client is not None:
            try:
                client.close()
            except Exception:
                pass
        if self._preview_cache_img is not None:
            try:
                self._preview_cache_img.close()
            except Exception:
                pass
            self._preview_cache_img = None
        self._preview_cache_key = None
        self.display.close()

    def request_exit(self) -> None:
        """Request clean shutdown of the UI loop to return to the launcher."""
        self._status_banner = "正在退出..."
        self._running = False
        self._stop_event.set()

    def _need_exit(self) -> bool:
        fn = getattr(self.display, "need_exit", None)
        if not callable(fn):
            return False
        try:
            return bool(fn())
        except Exception:
            return False

    def run_forever(self, stop_event: Optional[threading.Event] = None) -> None:
        self._running = True
        self.start_background_services()
        try:
            while self._running and not self._stop_event.is_set():
                if stop_event is not None and stop_event.is_set():
                    break
                if self._need_exit():
                    logger.info("Maix app exit requested; stopping UI loop")
                    break
                t0 = time.monotonic()
                try:
                    img = self.step(force_render=False)
                except Exception as exc:
                    logger.exception("PineaUI step error: %s", exc)
                    self._status_banner = f"界面异常恢复: {exc}"
                    time.sleep(0.2)
                    continue
                rendered = img is not None
                if img is not None:
                    img.close()
                if self._need_exit():
                    logger.info("Maix app exit requested; stopping UI loop")
                    break
                if not rendered:
                    time.sleep(0.04)
                else:
                    # Higher refresh on video preview tab, guarantee GIL yield for Uvicorn/workers.
                    target_dt = 0.08 if self.active_tab == 1 else 0.12
                    elapsed = time.monotonic() - t0
                    time.sleep(max(0.04, target_dt - elapsed))
        finally:
            self.stop()

    def _compute_render_key_parts(self) -> Tuple[Tuple[Any, ...], str]:
        """Return (base_key, streaming_text) so step() can coalesce delta-only redraws."""
        with self._lock:
            msg_count = len(self.messages)
            last_msg = (self.messages[-1].role, self.messages[-1].text) if msg_count else None
            stream_text = self._streaming_text
            perm = self._pending_perm
            perm_key = (perm.perm_id, perm.tool, perm.summary) if perm is not None else None
            gud_ok = self._cached_gud_ok
            cached_baseline = self._cached_baseline_ok
            cached_epoch = self._cached_epoch
            status_banner = self._status_banner
            subtab = self._tab4_subtab
            accounts_page = self._tab4_accounts_page
            brand_grid_page = self._brand_grid_page
            auth_view_hidden = self._auth_view_hidden
            companion_qr = self._auth_phone_companion_qr
            accounts_active_id = self._accounts_active_id
            accounts_list = list(self._accounts_list)
            picker_sig = (
                self._model_picker_open,
                self._model_picker_account_id,
                self._model_picker_provider,
                self._model_picker_page,
                tuple(sorted(self._account_presets.keys())),
            )
            sess = dict(self._auth_session) if isinstance(self._auth_session, dict) else None
            proxy_sig = (self._proxy_url, self._network_check_summary, self._network_checking)

        tab = self.active_tab
        cur_source = self.video.current_source()
        if tab == 1:
            vmeta = (
                self.video.status_metadata()
                if hasattr(self.video, "status_metadata")
                else {
                    "connected": cur_source == "mock",
                    "gud_connected": gud_ok,
                    "baseline_complete": True,
                    "connection_epoch": cached_epoch,
                }
            )
            vid_connected = bool(vmeta.get("connected", False))
            baseline_ok = bool(vmeta.get("baseline_complete", False))
            epoch = int(vmeta.get("connection_epoch", 0))
            gud_ok = bool(vmeta.get("gud_connected", gud_ok))
        else:
            vid_connected = gud_ok
            baseline_ok = cached_baseline
            epoch = cached_epoch

        preview_key: Optional[Tuple[Any, ...]] = None
        if tab == 1:
            dims = (self.video.width, self.video.height)
            if cur_source != "mock" and (not vid_connected or not baseline_ok):
                preview_key = ("native_usb_waiting", cur_source, vid_connected, baseline_ok, epoch, dims)
            else:
                try:
                    frame = self.video.get_latest_frame(refresh=False, timeout_s=0.0)
                    preview_key = (frame.source, frame.timestamp, len(frame.jpeg), dims)
                except Exception:
                    preview_key = ("no_frame", dims)

        kbd_key: Optional[Tuple[Any, ...]] = None
        if tab == 2:
            kbd_key = (
                self.touch_keyboard.custom_active,
                self.touch_keyboard.custom_title,
                self.touch_keyboard.custom_placeholder,
                self.touch_keyboard.custom_masked,
                self.touch_keyboard.text,
                self.touch_keyboard.status_hint,
                self.touch_keyboard.mode,
                self.touch_keyboard.target,
                tuple(self.touch_keyboard.phrases) if self.touch_keyboard.mode == "phrases" else (),
            )

        settings_key: Optional[Tuple[Any, ...]] = None
        if tab == 3:
            accounts_sig = (
                accounts_active_id,
                tuple(
                    (
                        str(a.get("id") or ""),
                        str(a.get("provider") or ""),
                        str(a.get("sub_provider") or ""),
                        str(a.get("name") or a.get("account_name") or ""),
                        str(a.get("model") or ""),
                        bool(a.get("logged_in") or a.get("ready") or a.get("has_secret")),
                        str(a.get("status") or ""),
                    )
                    for a in accounts_list
                ),
            )
            if isinstance(sess, dict) and self._is_auth_session_active(sess):
                auth_sig: Optional[Tuple[Any, ...]] = (
                    str(sess.get("id") or ""),
                    str(sess.get("provider") or ""),
                    str(sess.get("sub_provider") or ""),
                    str(sess.get("flow") or ""),
                    str(sess.get("state") or ""),
                    str(sess.get("user_code") or ""),
                    str(sess.get("verification_url") or ""),
                    str(sess.get("prompt_hint") or ""),
                    str(sess.get("error") or ""),
                    self._live_remaining_sec(sess),
                    companion_qr,
                    auth_view_hidden,
                )
            else:
                auth_sig = (auth_view_hidden,)
            settings_key = (
                subtab,
                accounts_page,
                brand_grid_page,
                accounts_sig,
                auth_sig,
                proxy_sig,
                round(self._memory_info.get("rss", 0.0), 1),
                round(self._memory_info.get("available", 0.0), 0),
                round(self._memory_info.get("total", 0.0), 0),
                len(self.kbd_listener.active_devices),
                self.voice.trigger_mode,
                bool((self.config.voice.asr_api_key or self.config.voice.tts_api_key or "").strip()),
                self._has_llm_api_key(),
                self._core_provider,
                self._core_model,
                self._core_llm_ready,
                gud_ok,
                baseline_ok,
                epoch,
            )

        base_key = (
            tab,
            self.estop.is_active(),
            self.mode,
            self._core_online,
            self._core_provider,
            self._core_model,
            self._core_llm_ready,
            self._ip_addr,
            status_banner,
            bool(self._ptt_holding or self.voice.is_listening),
            bool(self.voice.is_speaking),
            self.voice.asr_provider_name,
            self.voice.tts_provider_name,
            msg_count,
            last_msg,
            perm_key,
            cur_source,
            vid_connected,
            gud_ok,
            baseline_ok,
            epoch,
            self.hid.current_backend(),
            preview_key,
            kbd_key,
            settings_key,
            picker_sig,
        )
        return base_key, stream_text

    def _compute_render_key(self) -> Tuple[Any, ...]:
        """Return a lightweight tuple of all visible UI state for dirty-frame skipping."""
        base_key, stream_text = self._compute_render_key_parts()
        return base_key + (stream_text,)

    def _is_gud_display_ready(self) -> bool:
        try:
            cur_fn = getattr(self.video, "current_source", None)
            if callable(cur_fn) and cur_fn() != "gud":
                return False
            status_meta_fn = getattr(self.video, "status_metadata", None)
            if callable(status_meta_fn):
                vmeta = status_meta_fn()
                if isinstance(vmeta, dict):
                    if not bool(vmeta.get("baseline_complete", False)):
                        return False
                    if "gud_connected" in vmeta:
                        return bool(vmeta["gud_connected"])
                    is_gud_fn = getattr(self.video, "is_gud_connected", None)
                    if callable(is_gud_fn):
                        return bool(is_gud_fn())
                    return bool(vmeta.get("hid_ready", True))
            conn_fn = getattr(self.video, "is_gud_connected", None) or getattr(self.video, "is_connected", None)
            if not (callable(conn_fn) and conn_fn()):
                return False
            baseline_attr = getattr(self.video, "is_baseline_complete", None)
            if baseline_attr is not None:
                return bool(baseline_attr() if callable(baseline_attr) else baseline_attr)
            full_attr = getattr(self.video, "has_full_frame", None)
            if full_attr is not None:
                return bool(full_attr() if callable(full_attr) else full_attr)
            return True
        except Exception:
            return False

    def _maybe_auto_switch_to_usb_display(self) -> None:
        ready_now = self._is_gud_display_ready()
        rising_edge = ready_now and not self._prev_gud_display_ready
        self._prev_gud_display_ready = ready_now
        if not rising_edge:
            return
        if self.active_tab != 0:
            return
        with self._lock:
            has_modal = self._pending_perm is not None
        if has_modal or self.touch_keyboard.custom_active or self._ptt_holding:
            return
        self.active_tab = 1

    def step(self, force_render: bool = True) -> Optional[Image.Image]:
        """Process one touch + render cycle and push frame to DisplayBackend."""
        if self._need_exit():
            self._running = False
            self._stop_event.set()
        if not self._ptt_holding:
            self._refresh_periodic_metrics()
        touch = self.display.read_touch()
        self._handle_touch(touch)
        self._maybe_auto_switch_to_usb_display()
        if self.active_tab == 1:
            mark_fn = getattr(self.video, "mark_active", None)
            if callable(mark_fn):
                mark_fn(2.0)

        now = time.monotonic()
        base_key, stream_text = self._compute_render_key_parts()
        render_key = base_key + (stream_text,)
        touch_edge = bool(touch.just_pressed or touch.just_released)
        if not force_render and self._last_render_key is not None:
            if self._ptt_holding and self.active_tab == 0 and render_key == self._last_render_key:
                return None
            if not touch_edge:
                if render_key == self._last_render_key:
                    if (now - self._last_render_ts) < 5.0:
                        return None
                elif (
                    base_key == self._last_base_render_key
                    and bool(stream_text)
                    and (now - self._last_stream_render_ts) < self._STREAM_RENDER_INTERVAL_S
                ):
                    return None

        img = self.render()
        self.display.show(img)
        rendered_at = time.monotonic()
        self._last_render_key = render_key
        self._last_base_render_key = base_key
        self._last_render_ts = rendered_at
        self._last_stream_render_ts = rendered_at if stream_text else -1e9
        return img

    def _refresh_periodic_metrics(self) -> None:
        now = time.monotonic()
        need_core = (now - self._last_core_check) >= 2.0
        need_ip = (now - self._last_ip_check) >= 10.0
        need_mem = (now - self._last_mem_check) >= 2.0
        if need_core or need_ip or need_mem:
            if need_core:
                self._last_core_check = now
            if need_ip:
                self._last_ip_check = now
            if need_mem:
                self._last_mem_check = now
            self._probe_core_health_async(check_core=need_core, check_ip=need_ip, check_mem=need_mem)
        if self.active_tab == 3:
            if not self._tab4_initial_loaded:
                self._tab4_initial_loaded = True
                self._refresh_tab4_async()
            else:
                with self._lock:
                    subtab = self._tab4_subtab
                    in_progress = self._is_session_in_progress_dict(self._auth_session)
                if subtab == "login" and in_progress and (now - self._last_tab4_auth_poll) >= 2.5:
                    self._last_tab4_auth_poll = now
                    self._refresh_auth_status_async()

    def _probe_core_health_async(
        self,
        *,
        check_core: bool = True,
        check_ip: bool = False,
        check_mem: bool = False,
    ) -> None:
        with self._lock:
            if self._probing_health:
                return
            self._probing_health = True

        def _worker() -> None:
            try:
                online = None
                gud_ok = None
                baseline_ok = None
                epoch = None
                video_proto = None
                ip_addr = None
                mem_info = None
                if check_core:
                    online = self._probe_core_health()
                    if hasattr(self.video, "status_metadata"):
                        vmeta = self.video.status_metadata()
                        gud_ok = bool(vmeta.get("gud_connected", False))
                        baseline_ok = bool(vmeta.get("baseline_complete", False))
                        epoch = int(vmeta.get("connection_epoch", 0))
                        video_proto = str(vmeta.get("protocol", "") or "")
                    else:
                        gud_ok = bool(getattr(self.video, "is_gud_connected", lambda: False)())
                        baseline_ok = bool(getattr(self.video, "is_baseline_complete", lambda: False)())
                        epoch = int(getattr(self.video, "connection_epoch", 0))
                        video_proto = str(getattr(self.video, "protocol", "") or "")
                if check_ip:
                    ip_addr = detect_local_ip()
                if check_mem:
                    mem_info = read_memory_mb()
                with self._lock:
                    if self._ptt_holding:
                        return
                    if online is not None:
                        self._core_online = online
                    if gud_ok is not None:
                        self._cached_gud_ok = gud_ok
                    if baseline_ok is not None:
                        self._cached_baseline_ok = baseline_ok
                    if epoch is not None:
                        self._cached_epoch = epoch
                    if video_proto is not None:
                        self._cached_video_proto = video_proto
                    if ip_addr is not None:
                        self._ip_addr = ip_addr
                    if mem_info is not None:
                        self._memory_info = mem_info
            except Exception:
                pass
            finally:
                with self._lock:
                    self._probing_health = False

        threading.Thread(target=_worker, name="ui-health", daemon=True).start()

    def _get_http_client(self) -> httpx.Client:
        with self._http_lock:
            if self._http_client is None:
                self._http_client = httpx.Client(
                    timeout=5.0,
                    limits=httpx.Limits(max_connections=8, max_keepalive_connections=4),
                    transport=self._core_transport,
                )
            return self._http_client

    def _probe_core_health(self) -> bool:
        try:
            r = self._get_http_client().get(f"{self.config.core_url}/health", timeout=0.4)
            if r.status_code != 200:
                with self._lock:
                    self._core_llm_ready = False
                return False
            try:
                data = r.json()
            except Exception:
                data = {}
            if isinstance(data, dict):
                with self._lock:
                    if data.get("provider"):
                        self._core_provider = str(data["provider"])
                    if data.get("model"):
                        self._core_model = str(data["model"])
                    if "llm_ready" in data:
                        self._core_llm_ready = bool(data["llm_ready"])
                    else:
                        self._core_llm_ready = bool((self.config.llm.api_key or "").strip())
            return True
        except Exception:
            with self._lock:
                self._core_llm_ready = False
            return False

    # ------------------------------------------------------------------
    # Touch & Physical Keyboard Handling
    # ------------------------------------------------------------------

    def _format_provider_label(self) -> str:
        provider = (self._core_provider or getattr(self.config.llm, "provider", "") or "openai").strip()
        return _PROVIDER_LABELS.get(provider, provider or "OpenAI")

    def _is_llm_ready(self) -> bool:
        if self._core_llm_ready:
            return True
        return bool((self.config.llm.api_key or "").strip())

    def _has_llm_api_key(self) -> bool:
        return self._is_llm_ready()

    def _has_cloud_asr_key(self) -> bool:
        return bool((self.config.voice.asr_api_key or self.config.llm.api_key or "").strip())

    def _has_cloud_tts_key(self) -> bool:
        return bool((self.config.voice.tts_api_key or self.config.llm.api_key or "").strip())

    def _effective_ptt_debounce_s(self) -> float:
        if self._ptt_debounce_forced:
            return self._ptt_release_debounce_s
        if self._running or getattr(self.display, "last_touch_was_hardware", False):
            return self._ptt_release_debounce_s
        return 0.0

    def _finalize_ptt_release(self) -> None:
        self._ptt_holding = False
        self._ptt_release_pending_ts = 0.0
        if (
            not self.config.mock
            and self.voice.asr_provider_name in ("openai", "openbmb")
            and not self._has_cloud_asr_key()
        ):
            self.voice.cancel_ptt()
            self._status_banner = "云端语音缺少密钥，请到「代理/系统」点设置语音Key"
            return
        self._status_banner = "正在识别语音..."
        self.voice.stop_ptt_async(
            on_complete=self._on_ptt_complete,
            on_error=self._on_ptt_error,
        )

    def _handle_touch(self, touch: TouchState) -> None:
        if self._ptt_holding:
            if touch.pressed:
                if self._ptt_release_pending_ts > 0.0:
                    self._ptt_release_pending_ts = 0.0
                return
            if touch.just_released:
                debounce_s = self._effective_ptt_debounce_s()
                if debounce_s <= 0.0:
                    self._finalize_ptt_release()
                else:
                    self._ptt_release_pending_ts = time.monotonic()
                return
            if self._ptt_release_pending_ts > 0.0:
                if (time.monotonic() - self._ptt_release_pending_ts) >= self._effective_ptt_debounce_s():
                    self._finalize_ptt_release()
            return

        if touch.just_pressed:
            self._pressed_handled = False
            # Handle Hold-to-Talk circle press immediately.
            if (
                self.active_tab == 0
                and self._pending_perm is None
                and self._ptt_rect is not None
                and self._ptt_rect.contains(touch.x, touch.y)
            ):
                self._ptt_holding = True
                self._ptt_release_pending_ts = 0.0
                self.voice.start_ptt()
                return

            # Dispatch critical low-latency buttons immediately on press.
            for region in reversed(self._hit_regions):
                if region.rect.contains(touch.x, touch.y):
                    if region.label in ("barge_in", "estop_toggle"):
                        self._pressed_handled = True
                        try:
                            region.action()
                        except Exception as exc:
                            logger.warning("UI action %s failed: %s", region.label, exc)
                            with self._lock:
                                self._status_banner = f"操作失败: {exc}"
                        return
                    break

        if touch.just_released:
            if self._pressed_handled:
                self._pressed_handled = False
                return
            for region in reversed(self._hit_regions):
                if region.rect.contains(touch.x, touch.y):
                    try:
                        region.action()
                    except Exception as exc:
                        logger.warning("UI action %s failed: %s", region.label, exc)
                        with self._lock:
                            self._status_banner = f"操作失败: {exc}"
                    break

    def _on_physical_key(self, evt: KeyEvent) -> None:
        if not evt.pressed:
            return
        if evt.key_name in ("esc", "f12"):
            self.estop.toggle("physical_keyboard")
            return
        if self.active_tab == 2 and (self.touch_keyboard.custom_active or self.touch_keyboard.target == "ai"):
            if evt.key_name == "backspace":
                self.touch_keyboard.backspace()
            elif evt.key_name == "enter":
                self.touch_keyboard.submit()
            elif evt.char:
                self.touch_keyboard.append_char(evt.char)
            return
        if self.mode == "remote" or (self.active_tab == 2 and self.touch_keyboard.target == "hid"):
            self._send_physical_key_to_hid(evt)

    def _send_physical_key_to_hid(self, evt: KeyEvent) -> None:
        try:
            if evt.ctrl or evt.alt:
                keys: List[str] = []
                if evt.ctrl:
                    keys.append("ctrl")
                if evt.alt:
                    keys.append("alt")
                if evt.shift:
                    keys.append("shift")
                keys.append(evt.key_name)
                self.hid.execute({"action": "hotkey", "keys": keys})
            elif evt.char:
                self.hid.execute({"action": "type", "text": evt.char})
            elif evt.key_name in ("enter", "backspace", "tab", "up", "down", "left", "right", "delete"):
                self.hid.execute({"action": "hotkey", "keys": [evt.key_name]})
        except Exception as exc:
            logger.debug("Physical key HID forward skipped: %s", exc)

    # ------------------------------------------------------------------
    # Actions & Core-Go Integration
    # ------------------------------------------------------------------

    def _on_ptt_complete(self, text: str) -> None:
        if not text:
            self._status_banner = "未识别到语音内容"
        elif self._status_banner == "正在识别语音...":
            self._status_banner = ""

    def _on_ptt_error(self, exc: Exception) -> None:
        if (
            not self.config.mock
            and self.voice.asr_provider_name in ("openai", "openbmb")
            and not self._has_cloud_asr_key()
        ):
            self._status_banner = "云端语音缺少密钥，请到「代理/系统」点设置语音Key"
            return
        self._status_banner = f"语音识别失败: {exc}"

    def _on_voice_transcript(self, text: str) -> None:
        self.send_chat_message(text, source="voice")

    def _on_keyboard_submit(self, text: str, target: str) -> None:
        if target == "hid":
            try:
                self.hid.execute({"action": "type", "text": text})
                self._status_banner = "已发送文本到目标主机"
            except Exception as exc:
                self._status_banner = f"HID发送失败: {exc}"
        else:
            self.send_chat_message(text, source="touch")
            self.active_tab = 0

    def send_chat_message(self, text: str, source: str = "touch", with_screenshot: bool = False) -> None:
        cleaned = text.strip()
        if not cleaned:
            return
        with self._lock:
            self.messages.append(ChatMessage("user", cleaned))
            if len(self.messages) > 40:
                self.messages = self.messages[-40:]

        if with_screenshot:
            threading.Thread(
                target=self._capture_and_post_chat_async,
                args=(cleaned, source),
                daemon=True,
            ).start()
        else:
            threading.Thread(
                target=self._post_chat_async,
                args=(cleaned, source, ""),
                daemon=True,
            ).start()

    def _capture_and_post_chat_async(self, text: str, source: str) -> None:
        image_b64 = ""
        try:
            frame = self.video.get_snapshot()
            image_b64 = base64.b64encode(frame.jpeg).decode("ascii")
        except Exception as exc:
            logger.warning("Failed capturing frame for chat: %s", exc)
        self._post_chat_async(text, source, image_b64)

    def _ensure_session(self, client: httpx.Client) -> str:
        with self._lock:
            if self._active_session_id:
                return self._active_session_id
        with self._session_lock:
            with self._lock:
                if self._active_session_id:
                    return self._active_session_id
            resp = client.post(
                f"{self.config.core_url}/sessions",
                json={"title": "PineaTouch"},
                timeout=5.0,
            )
            resp.raise_for_status()
            sid = str(resp.json().get("id", "")).strip()
            if not sid:
                raise RuntimeError("core-go /sessions returned empty session id")
            with self._lock:
                self._active_session_id = sid
            return sid

    def _post_chat_async(self, text: str, source: str, image_b64: str) -> None:
        try:
            client = self._get_http_client()
            sid = self._ensure_session(client)
            body: Dict[str, Any] = {"content": text, "source": source}
            if image_b64:
                body["image_b64"] = image_b64
            resp = client.post(
                f"{self.config.core_url}/sessions/{sid}/messages",
                json=body,
                timeout=8.0,
            )
            resp.raise_for_status()
            self._core_online = True
        except Exception as exc:
            with self._lock:
                self.messages.append(ChatMessage("system", f"发送失败: core 未连接 ({exc})"))

    def _resolve_permission(self, approved: bool, scope: str = "once") -> None:
        with self._lock:
            perm = self._pending_perm
            self._pending_perm = None
        if perm is None:
            return
        threading.Thread(
            target=self._post_permission_async,
            args=(perm.perm_id, approved, scope),
            daemon=True,
        ).start()

    def _post_permission_async(self, perm_id: str, approved: bool, scope: str = "once") -> None:
        payload: Dict[str, Any] = {"approved": approved, "reason": "touchscreen"}
        if scope and scope != "once":
            payload["scope"] = scope
        try:
            self._get_http_client().post(
                f"{self.config.core_url}/permissions/{perm_id}",
                json=payload,
                timeout=5.0,
            )
        except Exception as exc:
            logger.warning("Failed posting permission decision: %s", exc)

    def _sse_loop(self) -> None:
        """Listen to core-go /events SSE stream for replies, tools, and permission prompts."""
        while not self._stop_event.is_set():
            try:
                url = f"{self.config.core_url}/events"
                with httpx.Client(
                    timeout=httpx.Timeout(connect=2.0, read=30.0, write=5.0, pool=5.0)
                ) as client:
                    with client.stream("GET", url) as resp:
                        if resp.status_code != 200:
                            self._stop_event.wait(1.5)
                            continue
                        self._core_online = True
                        ev_type = "message"
                        data_lines: List[str] = []
                        for line in resp.iter_lines():
                            if self._stop_event.is_set():
                                break
                            if line == "":
                                if data_lines:
                                    self._dispatch_sse_event(ev_type, "\n".join(data_lines))
                                ev_type = "message"
                                data_lines.clear()
                                continue
                            if line.startswith(":"):
                                continue
                            if line.startswith("event:"):
                                ev_type = line[6:].strip()
                            elif line.startswith("data:"):
                                data_lines.append(line[5:].strip())
            except Exception:
                self._stop_event.wait(1.5)

    def _dispatch_sse_event(self, ev_type: str, raw_data: str) -> None:
        try:
            payload = json.loads(raw_data)
        except Exception:
            return
        if not isinstance(payload, dict):
            return

        if ev_type == "message.delta":
            delta = str(payload.get("delta", ""))
            if delta:
                tts_delta = ""
                with self._lock:
                    prev_clean = self._streaming_text
                    self._raw_streaming_text += delta
                    clean_full = sanitize_assistant_text(self._raw_streaming_text, streaming=True)
                    self._streaming_text = clean_full
                    if clean_full.startswith(prev_clean):
                        tts_delta = clean_full[len(prev_clean) :]
                    elif len(clean_full) > len(prev_clean):
                        tts_delta = clean_full
                if tts_delta and self._tts_voice_reply and not self.estop.is_active():
                    if (
                        not self.config.mock
                        and self.voice.tts_provider_name in ("openai", "openbmb_voxcpm")
                        and not self._has_cloud_tts_key()
                    ):
                        self._status_banner = "云端语音缺少密钥，请到「代理/系统」点设置语音Key"
                    else:
                        self.voice.feed_stream_delta(tts_delta)

        elif ev_type == "message.done":
            final_text = sanitize_assistant_text(str(payload.get("text", "")), streaming=False).strip()
            with self._lock:
                raw_buf = self._raw_streaming_text
                self._raw_streaming_text = ""
                self._streaming_text = ""
                text = final_text or sanitize_assistant_text(raw_buf, streaming=False).strip()
                if self._tool_status_active:
                    self._status_banner = ""
                    self._tool_status_active = False
                if text:
                    self.messages.append(ChatMessage("assistant", text))
                    if len(self.messages) > 40:
                        self.messages = self.messages[-40:]
            if self._tts_voice_reply and not self.estop.is_active():
                if (
                    not self.config.mock
                    and self.voice.tts_provider_name in ("openai", "openbmb_voxcpm")
                    and not self._has_cloud_tts_key()
                ):
                    self._status_banner = "云端语音缺少密钥，请到「代理/系统」点设置语音Key"
                else:
                    self.voice.finish_stream()

        elif ev_type == "tool.start":
            tool_name = str(payload.get("tool", "tool"))
            with self._lock:
                self._status_banner = _friendly_tool_status(tool_name)
                self._tool_status_active = True

        elif ev_type == "tool.end":
            ok = bool(payload.get("ok", True))
            with self._lock:
                self._status_banner = "操作完成" if ok else "操作失败"
                self._tool_status_active = True

        elif ev_type == "permission.asked":
            perm_id = str(payload.get("id", ""))
            tool_name = str(payload.get("tool", "unknown"))
            summary = str(payload.get("summary", ""))
            if perm_id:
                with self._lock:
                    self._pending_perm = PendingPermission(perm_id, tool_name, summary)

        elif ev_type == "permission.resolved":
            perm_id = str(payload.get("id", ""))
            with self._lock:
                if self._pending_perm is not None and self._pending_perm.perm_id == perm_id:
                    self._pending_perm = None

        elif ev_type == "estop.triggered":
            active = bool(payload.get("active", False))
            reason = str(payload.get("reason", "core_event"))
            self.estop.set_active(active, reason=reason, forward_to_core=False)

        elif ev_type == "provider.updated":
            with self._lock:
                if payload.get("provider"):
                    self._core_provider = str(payload["provider"])
                if payload.get("model"):
                    self._core_model = str(payload["model"])
                if "ready" in payload:
                    self._core_llm_ready = bool(payload["ready"])
                elif "llm_ready" in payload:
                    self._core_llm_ready = bool(payload["llm_ready"])
                self._core_online = True
                prov_label = self._format_provider_label()
                model_str = self._core_model
                self._status_banner = (
                    f"模型已切换: {prov_label} / {model_str}" if model_str else f"模型已切换: {prov_label}"
                )
            if "ready" not in payload and "llm_ready" not in payload:
                threading.Thread(target=self._probe_core_health, daemon=True).start()
            self._refresh_accounts_async()

        elif ev_type == "accounts.updated":
            if isinstance(payload.get("accounts"), list):
                self._apply_accounts_payload(payload)
            else:
                self._refresh_accounts_async()
            self._core_online = True

        elif ev_type == "auth.updated":
            sess = payload.get("session") if isinstance(payload.get("session"), dict) else payload
            if isinstance(sess, dict) and ("state" in sess or "id" in sess):
                self._apply_auth_session(sess)
                state = str(sess.get("state") or "").lower()
                if state == "succeeded":
                    self._refresh_accounts_async()
                    threading.Thread(target=self._probe_core_health, daemon=True).start()
            else:
                self._refresh_auth_status_async()
            self._core_online = True

        elif ev_type == "proxy.updated":
            if "proxy_url" in payload:
                with self._lock:
                    self._proxy_url = str(payload.get("proxy_url") or "")
            else:
                self._refresh_proxy_async()
            self._core_online = True

    # ------------------------------------------------------------------
    # Rendering (640x480)
    # ------------------------------------------------------------------

    def render(self) -> Image.Image:
        img, draw = self.display.new_canvas()
        hits: List[HitRegion] = []

        # 1. Persistent 48px Top Bar.
        estop_rect = draw_top_bar(
            draw,
            self.fonts,
            ip_text=self._ip_addr,
            mode=self.mode,
            hid_backend=self.hid.current_backend(),
            estop_active=self.estop.is_active(),
            core_online=self._core_online,
        )
        hits.append(HitRegion(estop_rect, lambda: self.estop.toggle("ui_top_bar"), "estop_toggle"))

        # 2. Active Tab Content.
        self._ptt_rect = None
        self._preview_rect = None
        self._exit_rect = None
        if self.active_tab == 0:
            self._render_voice_tab(draw, hits)
        elif self.active_tab == 1:
            self._render_remote_tab(img, draw, hits)
        elif self.active_tab == 2:
            hits.extend(self.touch_keyboard.render(draw, self.fonts))
        elif self.active_tab == 3:
            self._render_settings_tab(draw, hits)

        # 3. Bottom 4-Tab Bar.
        tab_rects = draw_bottom_tabs(draw, self.fonts, self.active_tab, TAB_NAMES)
        for idx, rect in enumerate(tab_rects):
            hits.append(HitRegion(rect, lambda i=idx: self._switch_tab(i), f"tab:{idx}"))

        # 4. Global Overlays (override underlying hits when active).
        with self._lock:
            perm = self._pending_perm
            picker_open = self._model_picker_open
        if perm is not None:
            hits = self._render_permission_modal(draw, perm)
        elif picker_open:
            hits = self._render_model_picker_modal(draw)

        self._hit_regions = hits
        return img

    def _render_permission_modal(
        self,
        draw: ImageDraw.ImageDraw,
        perm: PendingPermission,
    ) -> List[HitRegion]:
        card = Rect(56, 86, SCREEN_W - 112, 308)
        draw.rounded_rectangle(
            (card.x - 4, card.y - 4, card.x + card.w + 4, card.y + card.h + 4),
            radius=16,
            fill=BG_PRIMARY,
            outline=ACCENT_AMBER,
            width=2,
        )
        draw.rounded_rectangle(card.box, radius=14, fill=BG_SURFACE, outline=ACCENT_AMBER, width=2)

        header = Rect(card.x, card.y, card.w, 46)
        draw.rounded_rectangle(header.box, radius=12, fill=(120, 53, 15))
        draw.text((card.x + 18, card.y + 12), "安全确认请求", font=self.fonts.get(18), fill=WHITE)

        draw.text(
            (card.x + 18, card.y + 60),
            f"工具: {perm.tool}",
            font=self.fonts.get(16),
            fill=ACCENT_CYAN,
        )

        body_font = self.fonts.get(15)
        lines = wrap_text(draw, perm.summary or "请求执行高风险操作", body_font, card.w - 36)[:5]
        ty = card.y + 92
        for line in lines:
            draw.text((card.x + 18, ty), line, font=body_font, fill=TEXT_PRIMARY)
            ty += 24

        btn_y = card.y + card.h - 68
        gap = 12
        inner_w = card.w - 36
        btn_w = (inner_w - gap * 2) // 3
        deny_rect = Rect(card.x + 18, btn_y, btn_w, 48)
        allow_rect = Rect(deny_rect.x + btn_w + gap, btn_y, btn_w, 48)
        session_x = allow_rect.x + btn_w + gap
        session_rect = Rect(session_x, btn_y, card.x + card.w - 18 - session_x, 48)

        draw_button(draw, deny_rect, "拒绝", self.fonts, font_size=14, bg=DANGER_RED, fg=WHITE, outline=WHITE)
        draw_button(draw, allow_rect, "允许", self.fonts, font_size=14, bg=ACCENT_GREEN, fg=BLACK, outline=WHITE)
        draw_button(
            draw,
            session_rect,
            "本次会话允许",
            self.fonts,
            font_size=14,
            bg=ACCENT_BLUE,
            fg=WHITE,
            outline=WHITE,
        )
        return [
            HitRegion(deny_rect, lambda: self._resolve_permission(False), "perm_deny"),
            HitRegion(allow_rect, lambda: self._resolve_permission(True, scope="once"), "perm_allow"),
            HitRegion(session_rect, lambda: self._resolve_permission(True, scope="session"), "perm_allow_session"),
        ]

    def _switch_tab(self, idx: int) -> None:
        self.active_tab = idx
        if idx == 3:
            self._tab4_initial_loaded = True
            self._refresh_tab4_async()

    def _render_voice_tab(self, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        pad = 10
        left_w = 398
        chat_rect = Rect(pad, CONTENT_Y + 8, left_w, CONTENT_H - 16)
        draw.rounded_rectangle(chat_rect.box, radius=10, fill=BG_SURFACE, outline=BORDER_SUBTLE, width=1)

        with self._lock:
            msgs = list(self.messages[-8:])
            stream = self._streaming_text
        if stream:
            msgs.append(ChatMessage("assistant", stream + " ..."))

        font_msg = self.fonts.get(15)
        rendered_lines: List[Tuple[str, Tuple[int, int, int]]] = []
        for m in msgs:
            prefix = "我: " if m.role == "user" else ("AI: " if m.role == "assistant" else "")
            color = (
                ACCENT_CYAN
                if m.role == "user"
                else (TEXT_PRIMARY if m.role == "assistant" else TEXT_SECONDARY)
            )
            for line in wrap_text(draw, prefix + m.text, font_msg, left_w - 20):
                rendered_lines.append((line, color))

        voice_hint = self._status_banner
        if not voice_hint and not self.config.mock and not self._has_llm_api_key():
            voice_hint = "未配置模型账号，请到「账号设置」登录"

        reserved_h = 30 if voice_hint else 0
        max_lines = (chat_rect.h - 20 - reserved_h) // 22
        ty = chat_rect.y + 10
        for line, color in rendered_lines[-max_lines:]:
            draw.text((chat_rect.x + 10, ty), line, font=font_msg, fill=color)
            ty += 22

        if voice_hint:
            hint_rect = Rect(chat_rect.x + 8, chat_rect.y + chat_rect.h - 30, chat_rect.w - 16, 24)
            is_err = "缺少" in voice_hint or "未配置" in voice_hint or "失败" in voice_hint
            draw.rounded_rectangle(
                hint_rect.box,
                radius=6,
                fill=DANGER_DARK if is_err else BG_ELEVATED,
                outline=BORDER_SUBTLE,
            )
            draw.text(
                (hint_rect.x + 8, hint_rect.y + 4),
                voice_hint[:34],
                font=self.fonts.get(12),
                fill=ACCENT_AMBER if is_err else TEXT_PRIMARY,
            )

        # Right panel: Hold-to-Talk circle + Barge-in + Quick actions.
        rx = chat_rect.x + left_w + 12
        rw = SCREEN_W - rx - pad
        cy = CONTENT_Y + 96
        cx = rx + rw // 2
        radius = 66
        ptt_rect = Rect(cx - radius, cy - radius, radius * 2, radius * 2)
        self._ptt_rect = ptt_rect

        active_ptt = self._ptt_holding or self.voice.is_listening
        fill_col = DANGER_RED if active_ptt else ACCENT_TEAL_DARK
        out_col = WHITE if active_ptt else ACCENT_TEAL
        draw.ellipse(ptt_rect.box, fill=fill_col, outline=out_col, width=3)
        draw_centered_text(
            draw,
            ptt_rect,
            "松开发送" if self._ptt_holding else "按住说话",
            self.fonts.get(18),
            color=WHITE,
        )

        btn_y = cy + radius + 16
        barge_rect = Rect(rx, btn_y, rw, 40)
        draw_button(
            draw,
            barge_rect,
            "打断播报" if self.voice.is_speaking else "静音打断",
            self.fonts,
            font_size=15,
            bg=DANGER_DARK if self.voice.is_speaking else BG_ELEVATED,
            fg=WHITE,
        )
        hits.append(HitRegion(barge_rect, self.voice.interrupt, "barge_in"))

        snap_rect = Rect(rx, btn_y + 48, rw, 40)
        draw_button(
            draw,
            snap_rect,
            "看图分析",
            self.fonts,
            font_size=15,
            bg=ACCENT_BLUE,
            fg=WHITE,
        )
        hits.append(
            HitRegion(
                snap_rect,
                lambda: self.send_chat_message("请截取当前画面并分析界面内容", source="touch", with_screenshot=True),
                "quick_vision",
            )
        )

        kbd_rect = Rect(rx, btn_y + 96, rw, 40)
        draw_button(draw, kbd_rect, "切换软键盘", self.fonts, font_size=15, bg=BG_SURFACE)
        hits.append(HitRegion(kbd_rect, lambda: self._switch_tab(2), "goto_kbd"))

    def _draw_native_usb_waiting_panel(
        self,
        draw: ImageDraw.ImageDraw,
        preview_rect: Rect,
        *,
        cur_source: str,
        connected: bool,
        baseline_ok: bool,
        epoch: int,
        protocol: str,
    ) -> None:
        draw.rounded_rectangle(preview_rect.box, radius=8, fill=BG_INPUT, outline=ACCENT_TEAL_DARK, width=1)
        x0 = preview_rect.x + 24
        y0 = preview_rect.y + 24
        title = "等待原生 USB 虚拟屏连接" if not connected else "等待原生 USB 全帧基线"
        draw.text((x0, y0), title, font=self.fonts.get(18), fill=ACCENT_CYAN)
        draw.line(
            [(x0, y0 + 36), (preview_rect.x + preview_rect.w - 24, y0 + 36)],
            fill=BORDER_SUBTLE,
            width=1,
        )
        draw.text(
            (x0, y0 + 52),
            "支持: Windows IDD Bulk | macOS DriverKit | Linux GUD",
            font=self.fonts.get(14),
            fill=TEXT_PRIMARY,
        )
        draw.text(
            (x0, y0 + 82),
            "Android: 有线 USB (ADB 读屏 + 输入)",
            font=self.fonts.get(14),
            fill=TEXT_PRIMARY,
        )
        proto_str = protocol or cur_source
        status_rect = Rect(x0, y0 + 122, preview_rect.w - 48, 56)
        draw.rounded_rectangle(status_rect.box, radius=6, fill=BG_ELEVATED, outline=ACCENT_TEAL_DARK, width=1)
        draw.text(
            (status_rect.x + 12, status_rect.y + 8),
            f"源: {proto_str} | Epoch: {epoch} | 基线: {'完整' if baseline_ok else '未完成'}",
            font=self.fonts.get(14),
            fill=ACCENT_GREEN if baseline_ok else ACCENT_AMBER,
        )
        draw.text(
            (status_rect.x + 12, status_rect.y + 30),
            f"HID: {self.hid.current_backend()} ({'急停锁定' if self.estop.is_active() else '就绪'})",
            font=self.fonts.get(13),
            fill=TEXT_PRIMARY,
        )
        draw.text(
            (x0, y0 + 198),
            "连接原生 USB 并完成首帧后将自动显示实时画面",
            font=self.fonts.get(13),
            fill=TEXT_SECONDARY,
        )

    def _render_remote_tab(self, img: Image.Image, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        pad = 10
        preview_w = 420
        preview_h = 280
        preview_rect = Rect(pad, CONTENT_Y + 10, preview_w, preview_h)
        self._preview_rect = preview_rect
        draw.rounded_rectangle(preview_rect.box, radius=8, fill=BLACK, outline=BORDER_SUBTLE, width=1)

        cur_source = self.video.current_source()
        if hasattr(self.video, "status_metadata"):
            vmeta = self.video.status_metadata()
            vid_connected = bool(vmeta.get("connected", False))
            gud_ok = bool(vmeta.get("gud_connected", False))
            baseline_ok = bool(vmeta.get("baseline_complete", False))
            epoch = int(vmeta.get("connection_epoch", 0))
            proto = str(vmeta.get("protocol", "") or "")
        else:
            gud_ok = bool(getattr(self.video, "is_gud_connected", lambda: False)())
            vid_connected = cur_source == "mock" or gud_ok
            baseline_ok = bool(getattr(self.video, "is_baseline_complete", lambda: True)())
            epoch = int(getattr(self.video, "connection_epoch", 0))
            proto = str(getattr(self.video, "protocol", "") or "")

        if cur_source != "mock" and (not vid_connected or not baseline_ok):
            self._draw_native_usb_waiting_panel(
                draw,
                preview_rect,
                cur_source=cur_source,
                connected=vid_connected,
                baseline_ok=baseline_ok,
                epoch=epoch,
                protocol=proto,
            )
        else:
            try:
                frame = self.video.get_latest_frame(refresh=False, timeout_s=0.0)
                cache_key = (frame.source, frame.timestamp, len(frame.jpeg))
                if self._preview_cache_img is None or self._preview_cache_key != cache_key:
                    with Image.open(io.BytesIO(frame.jpeg)) as src_im:
                        scaled = src_im.convert("RGB").resize(
                            (preview_w - 4, preview_h - 4),
                            Image.Resampling.BILINEAR,
                        )
                    if self._preview_cache_img is not None:
                        try:
                            self._preview_cache_img.close()
                        except Exception:
                            pass
                    self._preview_cache_img = scaled
                    self._preview_cache_key = cache_key
                img.paste(self._preview_cache_img, (preview_rect.x + 2, preview_rect.y + 2))
            except Exception as exc:
                draw_centered_text(draw, preview_rect, f"无视频信号: {exc}", self.fonts.get(14), color=TEXT_MUTED)

        # Right side controls.
        rx = preview_rect.x + preview_w + 10
        rw = SCREEN_W - rx - pad
        ry = CONTENT_Y + 10

        dc = vmeta.get("display_config") if isinstance(locals().get("vmeta"), dict) and isinstance(vmeta.get("display_config"), dict) else {}
        disp_w = int(dc.get("width") or 1920)
        disp_h = int(dc.get("height") or 1080)
        disp_hz = int(dc.get("refresh_hz") or 60)
        topo = str((vmeta.get("desired_topology") if isinstance(locals().get("vmeta"), dict) else None) or getattr(self.video, "desired_topology", "clone") or "clone").lower()
        topo_lbl = "副屏" if topo == "extend" else ("仅主机" if topo == "internal" else "同屏")
        ptr_info = self.hid.get_pointer_mode() if hasattr(self.hid, "get_pointer_mode") else {"mode": "touchpad"}
        ptr_mode = str(ptr_info.get("mode") or "touchpad")

        draw.rounded_rectangle((rx, ry, rx + rw, ry + 78), radius=8, fill=BG_SURFACE, outline=BORDER_SUBTLE)
        draw.text((rx + 8, ry + 6), f"源:{cur_source} {disp_w}x{disp_h}@{disp_hz}", font=self.fonts.get(12), fill=ACCENT_CYAN)
        draw.text((rx + 8, ry + 28), f"键鼠:{self.hid.current_backend()}({ptr_mode[:6]})", font=self.fonts.get(12), fill=ACCENT_GREEN)
        draw.text(
            (rx + 8, ry + 52),
            f"{self.video.width}x{self.video.height} | {topo_lbl}",
            font=self.fonts.get(12),
            fill=TEXT_SECONDARY,
        )
        auto_vid_rect = Rect(rx + rw - 52, ry + 48, 44, 24)
        draw_button(draw, auto_vid_rect, "自动", self.fonts, font_size=12, bg=BG_ELEVATED)
        hits.append(HitRegion(auto_vid_rect, self._select_auto_video_source, "auto_video"))

        btn_y = ry + 86
        hw = (rw - 6) // 2
        hw2 = rw - hw - 6
        cyc_vid = Rect(rx, btn_y, hw, 48)
        cyc_hid = Rect(rx + hw + 6, btn_y, hw2, 48)
        draw_button(draw, cyc_vid, "切换视频源", self.fonts, font_size=13, bg=BG_ELEVATED)
        draw_button(draw, cyc_hid, "切换键鼠", self.fonts, font_size=13, bg=BG_ELEVATED)
        hits.append(HitRegion(cyc_vid, self._cycle_video_source, "cycle_video"))
        hits.append(HitRegion(cyc_hid, self._cycle_hid_backend, "cycle_hid"))

        topo_y = btn_y + 56
        topo_btn = Rect(rx, topo_y, hw, 48)
        preset_btn = Rect(rx + hw + 6, topo_y, hw2, 48)
        draw_button(
            draw,
            topo_btn,
            "副屏->同屏" if topo == "extend" else "同屏->副屏",
            self.fonts,
            font_size=12,
            bg=ACCENT_TEAL_DARK if topo == "extend" else BG_ELEVATED,
            fg=WHITE,
        )
        draw_button(draw, preset_btn, f"{disp_h}p@{disp_hz}", self.fonts, font_size=13, bg=BG_ELEVATED)
        hits.append(HitRegion(topo_btn, self._toggle_usb_topology, "toggle_usb_topology"))
        hits.append(HitRegion(preset_btn, self._cycle_display_preset, "cycle_display_preset"))

        reset_rect = Rect(rx, topo_y + 56, rw, 48)
        reset_label = "解除急停" if self.estop.is_active() else "释放全部按键"
        reset_bg = ACCENT_GREEN if self.estop.is_active() else BG_SURFACE
        reset_fg = BLACK if self.estop.is_active() else TEXT_PRIMARY
        draw_button(draw, reset_rect, reset_label, self.fonts, font_size=15, bg=reset_bg, fg=reset_fg)
        hits.append(HitRegion(reset_rect, self._reset_or_release, "reset_hid"))

        # Bottom status strip inside Remote tab.
        bar_rect = Rect(pad, preview_rect.y + preview_h + 10, preview_w, 66)
        draw.rounded_rectangle(bar_rect.box, radius=8, fill=BG_SURFACE, outline=BORDER_SUBTLE)
        hint = self._status_banner or "点击右侧按钮切换原生 USB 视频源或键鼠后端"
        draw.text((bar_rect.x + 10, bar_rect.y + 10), hint[:34], font=self.fonts.get(14), fill=TEXT_PRIMARY)
        status_parts = [
            f"急停:{'触发' if self.estop.is_active() else '正常'}",
            f"E{epoch}",
            f"基线:{'完整' if baseline_ok else '未完成'}",
            f"USB屏:{'连' if (gud_ok or vid_connected) else '断'}",
        ]
        draw.text(
            (bar_rect.x + 10, bar_rect.y + 36),
            " | ".join(status_parts),
            font=self.fonts.get(13),
            fill=DANGER_RED if self.estop.is_active() else (ACCENT_GREEN if baseline_ok else ACCENT_AMBER),
        )

    def _run_hw_action(self, label: str, fn: Callable[[], None]) -> None:
        def _worker() -> None:
            try:
                fn()
            except Exception as exc:
                logger.warning("UI async hw action %s failed: %s", label, exc)
                with self._lock:
                    self._status_banner = f"操作失败: {exc}"

        threading.Thread(target=_worker, name=f"ui-{label}", daemon=True).start()

    def _select_auto_video_source(self) -> None:
        with self._lock:
            self._status_banner = "正在切换自动视频源..."

        def _work() -> None:
            chosen = self.video.set_source("auto")
            with self._lock:
                self._status_banner = f"自动视频源: {chosen}"

        self._run_hw_action("auto_video", _work)

    def _cycle_video_source(self) -> None:
        sources = self.video.list_sources()
        if not sources:
            return
        cur = self.video.current_source()
        nxt = sources[(sources.index(cur) + 1) % len(sources)] if cur in sources else sources[0]
        with self._lock:
            self._status_banner = f"正在切换视频源: {nxt}..."

        def _work() -> None:
            self.video.set_source(nxt)
            with self._lock:
                self._status_banner = f"视频源: {nxt}"

        self._run_hw_action("cycle_video", _work)

    def _cycle_hid_backend(self) -> None:
        backends = self.hid.list_backends()
        if not backends:
            return
        cur = self.hid.current_backend()
        nxt = backends[(backends.index(cur) + 1) % len(backends)] if cur in backends else backends[0]
        with self._lock:
            self._status_banner = f"正在切换键鼠: {nxt}..."

        def _work() -> None:
            self.hid.set_backend(nxt)
            with self._lock:
                self._status_banner = f"键鼠后端: {nxt}"

        self._run_hw_action("cycle_hid", _work)

    def _toggle_usb_topology(self) -> None:
        vmeta = self.video.status_metadata() if hasattr(self.video, "status_metadata") else {}
        cur = str(vmeta.get("desired_topology") or getattr(self.video, "desired_topology", "clone") or "clone").lower()
        target = "clone" if cur == "extend" else "extend"
        with self._lock:
            self._status_banner = f"正在切换 USB 拓扑: {'副屏' if target == 'extend' else '同屏'}..."

        def _work() -> None:
            if not hasattr(self.video, "set_display_config"):
                raise RuntimeError("video.set_display_config unavailable")
            cfg = self.video.set_display_config(topology=target)
            if hasattr(self.hid, "sync_topology"):
                self.hid.sync_topology(target, display_config=cfg)
            with self._lock:
                self._status_banner = f"USB 拓扑: {'虚拟副屏 (Extend)' if target == 'extend' else '同屏 (Clone)'}"

        self._run_hw_action("usb_topology", _work)

    def _cycle_display_preset(self) -> None:
        vmeta = self.video.status_metadata() if hasattr(self.video, "status_metadata") else {}
        dc = vmeta.get("display_config") if isinstance(vmeta.get("display_config"), dict) else {}
        cur_tuple = (
            int(dc.get("width") or 1920),
            int(dc.get("height") or 1080),
            int(dc.get("refresh_hz") or 60),
        )
        idx = 0
        for i, (pw, ph, phz, _lbl) in enumerate(_DISPLAY_PRESETS):
            if (pw, ph, phz) == cur_tuple:
                idx = (i + 1) % len(_DISPLAY_PRESETS)
                break
        nw, nh, nhz, nlbl = _DISPLAY_PRESETS[idx]
        with self._lock:
            self._status_banner = f"正在协商分辨率: {nlbl}..."

        def _work() -> None:
            if not hasattr(self.video, "set_display_config"):
                raise RuntimeError("video.set_display_config unavailable")
            cfg = self.video.set_display_config(width=nw, height=nh, refresh_hz=nhz)
            eff_topo = str(cfg.get("topology") or vmeta.get("desired_topology", "clone") or "clone")
            if hasattr(self.hid, "sync_topology"):
                self.hid.sync_topology(eff_topo, display_config=cfg)
            with self._lock:
                self._status_banner = f"USB 分辨率: {nlbl}"

        self._run_hw_action("display_preset", _work)

    def _reset_or_release(self) -> None:
        if self.estop.is_active():
            def _work() -> None:
                self.estop.set_active(False, reason="ui_reset")
                with self._lock:
                    self._status_banner = "急停已解除"

            self._run_hw_action("reset_estop", _work)
        else:
            def _work() -> None:
                self.hid.release_all()
                with self._lock:
                    self._status_banner = "已释放全部按键"

            self._run_hw_action("release_hid", _work)

    @staticmethod
    def _extract_http_error(resp: httpx.Response) -> str:
        try:
            data = resp.json()
            if isinstance(data, dict) and data.get("error"):
                return str(data["error"])
        except Exception:
            pass
        return f"HTTP {resp.status_code}"

    @staticmethod
    def _is_auth_session_active(sess: Optional[Dict[str, Any]]) -> bool:
        if not isinstance(sess, dict) or not sess:
            return False
        state = str(sess.get("state") or "").strip().lower()
        return state not in ("", "idle")

    @staticmethod
    def _is_session_in_progress_dict(sess: Optional[Dict[str, Any]]) -> bool:
        if not isinstance(sess, dict):
            return False
        state = str(sess.get("state") or "").strip().lower()
        return state in ("starting", "awaiting_user", "awaiting_code", "polling")

    def _is_auth_session_in_progress(self) -> bool:
        with self._lock:
            return self._is_session_in_progress_dict(self._auth_session)

    def _live_remaining_sec(self, sess: Dict[str, Any]) -> int:
        try:
            base = int(sess.get("remaining_sec") or 0)
        except (TypeError, ValueError):
            base = 0
        if base <= 0:
            return 0
        state = str(sess.get("state") or "").strip().lower()
        if state in ("succeeded", "failed", "expired", "cancelled"):
            return base
        elapsed = max(0, int(time.monotonic() - self._auth_session_ts))
        rem = max(0, base - elapsed)
        if rem > 60:
            rem = (rem // 5) * 5
        return rem

    def _apply_accounts_payload(self, data: Dict[str, Any]) -> None:
        accounts = data.get("accounts")
        if not isinstance(accounts, list):
            return
        cleaned = [dict(a) for a in accounts if isinstance(a, dict)]
        active_id = str(data.get("active_id") or "")
        clis = data.get("detected_clis")
        presets = data.get("presets")
        parsed_presets: Optional[Dict[str, Dict[str, Any]]] = None
        if isinstance(presets, list):
            parsed_presets = {}
            for item in presets:
                if isinstance(item, dict):
                    pid = str(item.get("id") or item.get("provider") or "").strip().lower()
                    if pid:
                        parsed_presets[pid] = dict(item)
        elif isinstance(presets, dict):
            parsed_presets = {
                str(k).strip().lower(): dict(v)
                for k, v in presets.items()
                if str(k).strip() and isinstance(v, dict)
            }
        with self._lock:
            self._accounts_active_id = active_id
            self._accounts_list = cleaned
            if isinstance(clis, dict):
                self._accounts_clis = dict(clis)
            if parsed_presets is not None:
                self._account_presets = parsed_presets
            max_page = max(0, (len(cleaned) - 1) // 4)
            if self._tab4_accounts_page > max_page:
                self._tab4_accounts_page = max_page

    def _mark_auth_dismissed_locked(self, sid: str) -> None:
        if not sid:
            return
        if len(self._dismissed_auth_ids) >= 16:
            self._dismissed_auth_ids.clear()
        self._dismissed_auth_ids.add(sid)

    def _apply_auth_session(self, sess: Optional[Dict[str, Any]], *, force_show: bool = False) -> None:
        now = time.monotonic()
        with self._lock:
            if not self._is_auth_session_active(sess):
                self._auth_session = None
                self._auth_phone_companion_qr = False
                self._auth_view_hidden = False
                return
            assert sess is not None
            new_id = str(sess.get("id") or "")
            state = str(sess.get("state") or "").strip().lower()
            if force_show and new_id:
                self._dismissed_auth_ids.discard(new_id)
            elif not force_show:
                if new_id and new_id in self._dismissed_auth_ids and state in ("cancelled", "expired", "failed", "succeeded"):
                    return
                if state == "cancelled" and self._auth_session is None:
                    if new_id:
                        self._mark_auth_dismissed_locked(new_id)
                    self._auth_view_hidden = True
                    return
            prev_id = str(self._auth_session.get("id") or "") if isinstance(self._auth_session, dict) else ""
            if force_show or (prev_id != new_id and state != "cancelled"):
                self._auth_phone_companion_qr = False
                self._auth_view_hidden = False
            self._auth_session = dict(sess)
            self._auth_session_ts = now

    def _refresh_tab4_async(self) -> None:
        self._refresh_accounts_async()
        self._refresh_auth_status_async()
        self._refresh_proxy_async()

    def _refresh_accounts_async(self) -> None:
        with self._lock:
            if self._fetching_accounts:
                return
            self._fetching_accounts = True

        def _worker() -> None:
            try:
                r = self._get_http_client().get(f"{self.config.core_url}/accounts", timeout=2.0)
                if r.status_code == 200:
                    data = r.json()
                    if isinstance(data, dict):
                        self._apply_accounts_payload(data)
                        self._core_online = True
            except Exception:
                pass
            finally:
                with self._lock:
                    self._fetching_accounts = False

        threading.Thread(target=_worker, name="ui-accounts", daemon=True).start()

    def _refresh_auth_status_async(self) -> None:
        with self._lock:
            if self._fetching_auth:
                return
            self._fetching_auth = True
            start_seq = self._auth_start_seq
            cancelled_seq = self._auth_cancelled_seq

        def _worker() -> None:
            try:
                r = self._get_http_client().get(f"{self.config.core_url}/auth/status", timeout=2.0)
                if r.status_code == 200:
                    data = r.json()
                    if isinstance(data, dict):
                        sess = data.get("session") if isinstance(data.get("session"), dict) else data
                        with self._lock:
                            if self._auth_start_seq != start_seq or self._auth_cancelled_seq != cancelled_seq:
                                return
                        self._apply_auth_session(sess if isinstance(sess, dict) else None)
                        self._core_online = True
            except Exception:
                pass
            finally:
                with self._lock:
                    self._fetching_auth = False

        threading.Thread(target=_worker, name="ui-auth-status", daemon=True).start()

    def _refresh_proxy_async(self) -> None:
        with self._lock:
            if self._fetching_proxy:
                return
            self._fetching_proxy = True

        def _worker() -> None:
            try:
                r = self._get_http_client().get(f"{self.config.core_url}/config/proxy", timeout=2.0)
                if r.status_code == 200:
                    data = r.json()
                    if isinstance(data, dict) and "proxy_url" in data:
                        with self._lock:
                            self._proxy_url = str(data.get("proxy_url") or "")
                        self._core_online = True
            except Exception:
                pass
            finally:
                with self._lock:
                    self._fetching_proxy = False

        threading.Thread(target=_worker, name="ui-proxy", daemon=True).start()

    def _activate_account_async(self, account_id: str) -> None:
        if not account_id:
            return
        with self._lock:
            self._status_banner = "正在切换账号..."

        def _worker() -> None:
            try:
                r = self._get_http_client().post(
                    f"{self.config.core_url}/accounts/{account_id}/activate",
                    json={},
                    timeout=4.0,
                )
                if r.status_code >= 400:
                    with self._lock:
                        self._status_banner = f"切换失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                with self._lock:
                    if isinstance(data, dict):
                        status_obj = data.get("status") if isinstance(data.get("status"), dict) else {}
                        if status_obj.get("provider"):
                            self._core_provider = str(status_obj["provider"])
                        if status_obj.get("model"):
                            self._core_model = str(status_obj["model"])
                        if "ready" in status_obj:
                            self._core_llm_ready = bool(status_obj["ready"])
                    self._status_banner = "账号已切换"
                self._probe_core_health()
                self._refresh_accounts_async()
            except Exception as exc:
                with self._lock:
                    self._status_banner = f"切换失败: {exc}"

        threading.Thread(target=_worker, name="ui-activate", daemon=True).start()

    def _update_account_model_async(self, account_id: str, model_name: str) -> None:
        target_model = model_name.strip()
        if not target_model:
            return
        with self._lock:
            self._model_picker_open = False
            fallback_provider = self._model_picker_provider or self._core_provider or getattr(self.config.llm, "provider", "")
            self._status_banner = f"正在切换模型: {target_model}..."

        def _worker() -> None:
            try:
                if account_id:
                    r = self._get_http_client().post(
                        f"{self.config.core_url}/accounts/{account_id}/model",
                        json={"model": target_model},
                        timeout=6.0,
                    )
                else:
                    r = self._get_http_client().post(
                        f"{self.config.core_url}/config/provider",
                        json={"provider": fallback_provider, "model": target_model},
                        timeout=6.0,
                    )
                if r.status_code >= 400:
                    with self._lock:
                        self._status_banner = f"切换模型失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                with self._lock:
                    next_model = target_model
                    if isinstance(data, dict):
                        upd_acc = data.get("account") if isinstance(data.get("account"), dict) else None
                        status_obj = data.get("status") if isinstance(data.get("status"), dict) else data
                        if upd_acc and upd_acc.get("model"):
                            next_model = str(upd_acc["model"])
                        elif status_obj.get("model"):
                            next_model = str(status_obj["model"])
                        if status_obj.get("provider"):
                            self._core_provider = str(status_obj["provider"])
                        if "ready" in status_obj:
                            self._core_llm_ready = bool(status_obj["ready"])
                        elif "llm_ready" in status_obj:
                            self._core_llm_ready = bool(status_obj["llm_ready"])
                        if account_id:
                            for idx, acc in enumerate(self._accounts_list):
                                if str(acc.get("id") or "") == account_id:
                                    if upd_acc:
                                        merged = dict(acc)
                                        merged.update(upd_acc)
                                        self._accounts_list[idx] = merged
                                    else:
                                        acc["model"] = next_model
                                    break
                    self._core_model = next_model
                    self._status_banner = f"模型已切换: {next_model}"
                self._probe_core_health()
                self._refresh_accounts_async()
            except Exception as exc:
                with self._lock:
                    self._status_banner = f"切换模型失败: {exc}"

        threading.Thread(target=_worker, name="ui-model-switch", daemon=True).start()

    def _logout_account_async(self, account_id: str) -> None:
        with self._lock:
            self._status_banner = "正在登出..."

        def _worker() -> None:
            try:
                r = self._get_http_client().post(
                    f"{self.config.core_url}/auth/logout",
                    json={"account_id": account_id},
                    timeout=7.0,
                )
                if r.status_code >= 400:
                    with self._lock:
                        self._status_banner = f"登出失败: {self._extract_http_error(r)}"
                    return
                with self._lock:
                    self._status_banner = "已登出账号"
                self._probe_core_health()
                self._refresh_accounts_async()
                self._refresh_auth_status_async()
            except Exception as exc:
                with self._lock:
                    self._status_banner = f"登出失败: {exc}"

        threading.Thread(target=_worker, name="ui-logout", daemon=True).start()

    def _import_accounts_async(self) -> None:
        self._status_banner = "正在扫描导入本机配置..."

        def _worker() -> None:
            try:
                r = self._get_http_client().post(
                    f"{self.config.core_url}/accounts/import",
                    json={},
                    timeout=5.0,
                )
                if r.status_code >= 400:
                    self._status_banner = f"导入失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                if isinstance(data, dict) and isinstance(data.get("accounts"), list):
                    self._apply_accounts_payload(data)
                else:
                    self._refresh_accounts_async()
                imported = data.get("imported", 0) if isinstance(data, dict) else 0
                self._status_banner = f"导入完成 ({imported} 条)" if imported else "已完成本机配置扫描"
                self._tab4_subtab = "accounts"
            except Exception as exc:
                self._status_banner = f"导入失败: {exc}"

        threading.Thread(target=_worker, name="ui-import", daemon=True).start()

    def _start_auth_async(self, provider: str, sub_provider: str = "") -> None:
        brand = _BRAND_NAMES.get(provider, provider)
        with self._lock:
            self._auth_start_seq += 1
            seq = self._auth_start_seq
            self._auth_session = None
            self._auth_phone_companion_qr = False
            self._auth_view_hidden = False
            self._status_banner = f"正在启动 {brand} 登录..."
            self._tab4_subtab = "login"

        def _worker() -> None:
            try:
                body: Dict[str, Any] = {"provider": provider}
                if sub_provider:
                    body["sub_provider"] = sub_provider
                elif provider == "hermes":
                    body["sub_provider"] = "google-ai-ultra"
                r = self._get_http_client().post(
                    f"{self.config.core_url}/auth/start",
                    json=body,
                    timeout=8.0,
                )
                if r.status_code >= 400:
                    with self._lock:
                        if seq > self._auth_cancelled_seq and seq == self._auth_start_seq:
                            self._status_banner = f"启动登录失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                sess = data.get("session") if isinstance(data, dict) and isinstance(data.get("session"), dict) else data
                stale = False
                stale_sid = ""
                with self._lock:
                    if seq <= self._auth_cancelled_seq or seq != self._auth_start_seq:
                        stale = True
                        if isinstance(sess, dict):
                            stale_sid = str(sess.get("id") or "")
                            self._mark_auth_dismissed_locked(stale_sid)
                if stale:
                    if stale_sid:
                        try:
                            self._get_http_client().post(
                                f"{self.config.core_url}/auth/cancel",
                                json={"session_id": stale_sid},
                                timeout=4.0,
                            )
                        except Exception:
                            pass
                    return
                if isinstance(sess, dict):
                    self._apply_auth_session(sess, force_show=True)
                with self._lock:
                    self._status_banner = f"{brand} 登录会话已就绪"
            except Exception as exc:
                with self._lock:
                    if seq > self._auth_cancelled_seq and seq == self._auth_start_seq:
                        self._status_banner = f"启动登录失败: {exc}"

        threading.Thread(target=_worker, name="ui-auth-start", daemon=True).start()

    def _submit_auth_code_async(self, session_id: str, code: str) -> None:
        def _worker() -> None:
            try:
                r = self._get_http_client().post(
                    f"{self.config.core_url}/auth/code",
                    json={"session_id": session_id, "code": code},
                    timeout=8.0,
                )
                if r.status_code >= 400:
                    self._status_banner = f"提交失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                sess = data.get("session") if isinstance(data, dict) and isinstance(data.get("session"), dict) else None
                if isinstance(sess, dict):
                    self._apply_auth_session(sess)
                self._status_banner = "验证码已提交"
                self._refresh_auth_status_async()
                self._refresh_accounts_async()
                self._probe_core_health()
            except Exception as exc:
                self._status_banner = f"提交失败: {exc}"

        threading.Thread(target=_worker, name="ui-auth-code", daemon=True).start()

    def _cancel_auth_async(self, session_id: str) -> None:
        with self._lock:
            self._auth_cancelled_seq = max(self._auth_cancelled_seq, self._auth_start_seq)
            self._mark_auth_dismissed_locked(session_id)
            if isinstance(self._auth_session, dict):
                cur_id = str(self._auth_session.get("id") or "")
                if not session_id or cur_id == session_id:
                    self._auth_session = None
            self._auth_phone_companion_qr = False
            self._auth_view_hidden = True
            self._status_banner = "已取消登录"

        def _worker() -> None:
            try:
                self._get_http_client().post(
                    f"{self.config.core_url}/auth/cancel",
                    json={"session_id": session_id},
                    timeout=4.0,
                )
            except Exception:
                pass

        threading.Thread(target=_worker, name="ui-auth-cancel", daemon=True).start()

    def _set_proxy_async(self, proxy_url: str) -> None:
        def _worker() -> None:
            try:
                r = self._get_http_client().post(
                    f"{self.config.core_url}/config/proxy",
                    json={"proxy_url": proxy_url},
                    timeout=4.0,
                )
                if r.status_code >= 400:
                    self._status_banner = f"代理设置失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                with self._lock:
                    if isinstance(data, dict) and "proxy_url" in data:
                        self._proxy_url = str(data.get("proxy_url") or "")
                    else:
                        self._proxy_url = proxy_url
                self._status_banner = "代理已更新" if self._proxy_url else "已切换为直连模式"
            except Exception as exc:
                self._status_banner = f"代理设置失败: {exc}"

        threading.Thread(target=_worker, name="ui-set-proxy", daemon=True).start()

    def _run_network_check_async(self) -> None:
        with self._lock:
            if self._network_checking:
                return
            self._network_checking = True
            self._network_check_summary = "正在检测连通性..."

        def _worker() -> None:
            try:
                r = self._get_http_client().get(f"{self.config.core_url}/auth/network-check", timeout=8.0)
                if r.status_code >= 400:
                    with self._lock:
                        self._network_check_summary = f"检测失败: {self._extract_http_error(r)}"
                    return
                data = r.json() if r.content else {}
                summary = self._format_network_check_summary(data)
                with self._lock:
                    self._network_check_summary = summary
            except Exception as exc:
                with self._lock:
                    self._network_check_summary = f"检测异常: {str(exc)[:22]}"
            finally:
                with self._lock:
                    self._network_checking = False

        threading.Thread(target=_worker, name="ui-net-check", daemon=True).start()

    @staticmethod
    def _format_network_check_summary(data: Any) -> str:
        items: List[Tuple[str, bool]] = []
        if isinstance(data, dict):
            raw_list = data.get("results") or data.get("checks") or data.get("endpoints")
            if isinstance(raw_list, list):
                for entry in raw_list:
                    if isinstance(entry, dict):
                        name = str(entry.get("name") or entry.get("provider") or entry.get("host") or "?")
                        ok = bool(entry.get("ok") or entry.get("reachable"))
                        items.append((name, ok))
            elif isinstance(raw_list, dict):
                for k, v in raw_list.items():
                    ok = bool(v.get("ok") or v.get("reachable")) if isinstance(v, dict) else bool(v)
                    items.append((str(k), ok))
        if not items:
            return "检测完成 (无详情)"
        ok_cnt = sum(1 for _, ok in items if ok)
        failed = [name for name, ok in items if not ok]
        if not failed:
            return f"可达 {ok_cnt}/{len(items)} (全部正常)"
        return f"可达 {ok_cnt}/{len(items)} | 失败: {','.join(failed[:2])}"

    def _resolve_auth_qr_url(self, sess: Dict[str, Any]) -> str:
        port = self.config.core.gateway_port
        companion_url = f"http://{self._ip_addr}:{port}/#auth"
        if self._auth_phone_companion_qr:
            return companion_url
        flow = str(sess.get("flow") or "").strip().lower()
        vurl = str(sess.get("verification_url") or "").strip()
        sid = str(sess.get("id") or "").strip()
        if flow == "device_code" and vurl and len(vurl) <= 80:
            return vurl
        if flow == "oauth_code" and vurl and sid:
            return f"http://{self._ip_addr}:{port}/auth/go/{sid}"
        return companion_url

    def _open_auth_code_keyboard(self) -> None:
        with self._lock:
            sess = dict(self._auth_session) if isinstance(self._auth_session, dict) else {}
        sid = str(sess.get("id") or "")
        flow = str(sess.get("flow") or "").strip().lower()
        provider = str(sess.get("provider") or "")
        brand = _BRAND_NAMES.get(provider, provider or "账号")
        masked = flow == "api_key"
        title = f"{brand} 验证码/密钥输入"
        placeholder = str(sess.get("prompt_hint") or "输入验证码、回调 URL 或 API Key...")

        def _on_submit(val: str) -> None:
            self.active_tab = 3
            self._tab4_subtab = "login"
            if not val:
                self._status_banner = "输入不能为空"
                return
            self._status_banner = "正在提交验证码..."
            self._submit_auth_code_async(sid, val)

        def _on_cancel() -> None:
            self.active_tab = 3
            self._tab4_subtab = "login"

        self.touch_keyboard.start_custom_input(
            title=title,
            placeholder=placeholder,
            initial_text="",
            on_submit=_on_submit,
            on_cancel=_on_cancel,
            masked=masked,
        )
        self.active_tab = 2

    def _open_proxy_keyboard(self) -> None:
        with self._lock:
            cur_proxy = self._proxy_url

        def _on_submit(val: str) -> None:
            self.active_tab = 3
            self._tab4_subtab = "system"
            self._status_banner = "正在更新代理..."
            self._set_proxy_async(val)

        def _on_cancel() -> None:
            self.active_tab = 3
            self._tab4_subtab = "system"

        self.touch_keyboard.start_custom_input(
            title="设置本地代理 (HTTP/SOCKS5)",
            placeholder="例: http://127.0.0.1:7890 (留空直连)",
            initial_text=cur_proxy,
            on_submit=_on_submit,
            on_cancel=_on_cancel,
            masked=False,
        )
        self.active_tab = 2

    def _render_settings_tab(self, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        pad = 10
        sub_y = CONTENT_Y + 6
        sub_h = 32
        show_top_exit = self._tab4_subtab != "system"

        if show_top_exit:
            sub_w = 176
            gap = 6
            sx = pad
            for sub_id, sub_label in _TAB4_SUBTABS:
                rect = Rect(sx, sub_y, sub_w, sub_h)
                active = self._tab4_subtab == sub_id
                draw_button(
                    draw,
                    rect,
                    sub_label,
                    self.fonts,
                    font_size=15,
                    bg=ACCENT_TEAL_DARK if active else BG_SURFACE,
                    fg=WHITE if active else TEXT_SECONDARY,
                    outline=ACCENT_TEAL if active else BORDER_SUBTLE,
                    radius=7,
                )
                hits.append(HitRegion(rect, lambda sid=sub_id: self._switch_tab4_subtab(sid), f"subtab:{sub_id}"))
                sx += sub_w + gap
            exit_rect = Rect(sx, sub_y, SCREEN_W - pad - sx, sub_h)
            self._exit_rect = exit_rect
            draw_button(
                draw,
                exit_rect,
                "退出",
                self.fonts,
                font_size=14,
                bg=DANGER_DARK,
                fg=WHITE,
                outline=DANGER_RED,
                radius=7,
            )
            hits.append(HitRegion(exit_rect, self.request_exit, "exit_app"))
        else:
            gap = 6
            usable_w = SCREEN_W - pad * 2 - gap * 2
            sub_w = usable_w // 3
            sx = pad
            for idx, (sub_id, sub_label) in enumerate(_TAB4_SUBTABS):
                w = sub_w if idx < 2 else (SCREEN_W - pad - sx)
                rect = Rect(sx, sub_y, w, sub_h)
                active = self._tab4_subtab == sub_id
                draw_button(
                    draw,
                    rect,
                    sub_label,
                    self.fonts,
                    font_size=15,
                    bg=ACCENT_TEAL_DARK if active else BG_SURFACE,
                    fg=WHITE if active else TEXT_SECONDARY,
                    outline=ACCENT_TEAL if active else BORDER_SUBTLE,
                    radius=7,
                )
                hits.append(HitRegion(rect, lambda sid=sub_id: self._switch_tab4_subtab(sid), f"subtab:{sub_id}"))
                sx += w + gap

        if self._tab4_subtab == "accounts":
            self._render_tab4_accounts(draw, hits)
        elif self._tab4_subtab == "login":
            self._render_tab4_login(draw, hits)
        else:
            self._render_tab4_system(draw, hits)

    def _switch_tab4_subtab(self, sub_id: str) -> None:
        with self._lock:
            self._tab4_subtab = sub_id
        if sub_id == "accounts":
            self._refresh_accounts_async()
        elif sub_id == "login":
            self._refresh_auth_status_async()
        else:
            self._refresh_proxy_async()

    @staticmethod
    def _fit_text_width(draw: ImageDraw.ImageDraw, text: str, font: Any, max_width: int) -> str:
        if not text or max_width <= 0:
            return ""
        full_w, _ = measure_text(draw, text, font)
        if full_w <= max_width:
            return text
        ellipsis = ".."
        lo, hi = 0, len(text)
        best = ""
        while lo <= hi:
            mid = (lo + hi) // 2
            candidate = text[:mid] + ellipsis
            w, _ = measure_text(draw, candidate, font)
            if w <= max_width:
                best = candidate
                lo = mid + 1
            else:
                hi = mid - 1
        return best or ellipsis

    def _open_model_picker(self) -> None:
        with self._lock:
            active_id = self._accounts_active_id
            accounts = list(self._accounts_list)
            active_acc = next((a for a in accounts if str(a.get("id") or "") == active_id), None)
            if active_acc is None:
                active_acc = next((a for a in accounts if bool(a.get("active"))), None)
            if active_acc is not None:
                self._model_picker_account_id = str(active_acc.get("id") or "")
                self._model_picker_provider = str(
                    active_acc.get("provider") or self._core_provider or ""
                ).strip().lower()
            else:
                self._model_picker_account_id = ""
                self._model_picker_provider = str(
                    self._core_provider or getattr(self.config.llm, "provider", "") or "openbmb"
                ).strip().lower()
            self._model_picker_page = 0
            self._model_picker_open = True

    def _close_model_picker(self) -> None:
        with self._lock:
            self._model_picker_open = False

    def _prev_model_picker_page(self) -> None:
        with self._lock:
            if self._model_picker_page > 0:
                self._model_picker_page -= 1

    def _next_model_picker_page(self) -> None:
        with self._lock:
            models = self._resolve_picker_models_locked()
            total_pages = max(1, (len(models) + 5) // 6)
            if self._model_picker_page + 1 < total_pages:
                self._model_picker_page += 1

    def _resolve_picker_models_locked(self) -> List[str]:
        provider = (self._model_picker_provider or self._core_provider or "").strip().lower()
        models: List[str] = []
        preset = self._account_presets.get(provider)
        if isinstance(preset, dict) and isinstance(preset.get("models"), list):
            models = [str(m).strip() for m in preset["models"] if str(m).strip()]
        if not models:
            models = list(_FALLBACK_PROVIDER_MODELS.get(provider, ()))
        cur_model = self._current_picker_model_locked()
        if cur_model and cur_model not in models:
            models.append(cur_model)
        return models

    def _current_picker_model_locked(self) -> str:
        acc_id = self._model_picker_account_id
        if acc_id:
            for acc in self._accounts_list:
                if str(acc.get("id") or "") == acc_id and acc.get("model"):
                    return str(acc["model"]).strip()
        return str(self._core_model or "").strip()

    def _open_custom_model_keyboard(self) -> None:
        with self._lock:
            acc_id = self._model_picker_account_id
            provider = self._model_picker_provider or self._core_provider or "default"
            cur_model = self._current_picker_model_locked()
            self._model_picker_open = False

        def _on_submit(val: str) -> None:
            model_name = val.strip()
            self.active_tab = 3
            with self._lock:
                self._tab4_subtab = "accounts"
            if not model_name:
                with self._lock:
                    self._status_banner = "模型名称不能为空"
                return
            self._update_account_model_async(acc_id, model_name)

        def _on_cancel() -> None:
            self.active_tab = 3
            with self._lock:
                self._tab4_subtab = "accounts"

        self.touch_keyboard.start_custom_input(
            title=f"自定义模型 ({provider})",
            placeholder="输入模型名称 (如 MiniCPM-o-5.5)",
            initial_text=cur_model,
            on_submit=_on_submit,
            on_cancel=_on_cancel,
            masked=False,
        )
        self.active_tab = 2

    def _render_model_picker_modal(self, draw: ImageDraw.ImageDraw) -> List[HitRegion]:
        with self._lock:
            acc_id = self._model_picker_account_id
            provider = self._model_picker_provider or self._core_provider or "default"
            cur_model = self._current_picker_model_locked()
            models = self._resolve_picker_models_locked()
            total_pages = max(1, (len(models) + 5) // 6)
            page = max(0, min(self._model_picker_page, total_pages - 1))
            self._model_picker_page = page

        card = Rect(40, 56, SCREEN_W - 80, 368)
        draw.rounded_rectangle(
            (card.x - 4, card.y - 4, card.x + card.w + 4, card.y + card.h + 4),
            radius=16,
            fill=BG_PRIMARY,
            outline=ACCENT_TEAL,
            width=2,
        )
        draw.rounded_rectangle(card.box, radius=14, fill=BG_SURFACE, outline=ACCENT_TEAL, width=2)

        header = Rect(card.x, card.y, card.w, 44)
        draw.rounded_rectangle(header.box, radius=12, fill=ACCENT_TEAL_DARK)
        draw.text((card.x + 16, card.y + 11), f"选择模型 ({provider})", font=self.fonts.get(17), fill=WHITE)
        if cur_model:
            cur_txt = self._fit_text_width(draw, f"当前: {cur_model}", self.fonts.get(13), 240)
            cw, _ = measure_text(draw, cur_txt, self.fonts.get(13))
            draw.text((card.x + card.w - cw - 16, card.y + 14), cur_txt, font=self.fonts.get(13), fill=ACCENT_CYAN)

        hits: List[HitRegion] = []
        page_items = models[page * 6 : (page + 1) * 6]
        grid_x = card.x + 16
        grid_y = card.y + 56
        cols = 2
        gap_x = 12
        gap_y = 10
        btn_w = (card.w - 32 - gap_x) // cols
        btn_h = 56

        if not page_items:
            empty_rect = Rect(grid_x, grid_y, card.w - 32, btn_h * 3 + gap_y * 2)
            draw.rounded_rectangle(empty_rect.box, radius=8, fill=BG_PRIMARY, outline=BORDER_SUBTLE, width=1)
            draw_centered_text(
                draw,
                empty_rect,
                "暂无预设模型，请点击下方「自定义输入」",
                self.fonts.get(15),
                color=TEXT_SECONDARY,
            )
        else:
            btn_font = self.fonts.get(14)
            for idx, model_name in enumerate(page_items):
                r = idx // cols
                c = idx % cols
                bx = grid_x + c * (btn_w + gap_x)
                by = grid_y + r * (btn_h + gap_y)
                rect = Rect(bx, by, btn_w, btn_h)
                is_cur = model_name == cur_model
                label = self._fit_text_width(draw, model_name, btn_font, btn_w - 16)
                draw_button(
                    draw,
                    rect,
                    label,
                    self.fonts,
                    font_size=14,
                    bg=ACCENT_TEAL_DARK if is_cur else BG_ELEVATED,
                    fg=WHITE,
                    outline=ACCENT_TEAL if is_cur else BORDER_SUBTLE,
                    radius=8,
                )
                hits.append(
                    HitRegion(
                        rect,
                        lambda aid=acc_id, m=model_name: self._update_account_model_async(aid, m),
                        f"pick_model:{model_name}",
                    )
                )

        bot_y = card.y + card.h - 56
        if total_pages > 1:
            prev_rect = Rect(card.x + 16, bot_y, 76, 42)
            page_rect = Rect(prev_rect.x + prev_rect.w + 4, bot_y, 48, 42)
            next_rect = Rect(page_rect.x + page_rect.w + 4, bot_y, 76, 42)
            custom_rect = Rect(next_rect.x + next_rect.w + 12, bot_y, 172, 42)
            close_rect = Rect(
                custom_rect.x + custom_rect.w + 10,
                bot_y,
                card.x + card.w - 16 - (custom_rect.x + custom_rect.w + 10),
                42,
            )
            draw_button(draw, prev_rect, "< 上页", self.fonts, font_size=14, bg=BG_ELEVATED if page > 0 else BG_SURFACE)
            draw_centered_text(draw, page_rect, f"{page + 1}/{total_pages}", self.fonts.get(14), color=TEXT_SECONDARY)
            draw_button(
                draw,
                next_rect,
                "下页 >",
                self.fonts,
                font_size=14,
                bg=BG_ELEVATED if page + 1 < total_pages else BG_SURFACE,
            )
            hits.append(HitRegion(prev_rect, self._prev_model_picker_page, "model_picker_prev"))
            hits.append(HitRegion(next_rect, self._next_model_picker_page, "model_picker_next"))
        else:
            custom_rect = Rect(card.x + 16, bot_y, btn_w, 42)
            close_rect = Rect(card.x + 16 + btn_w + gap_x, bot_y, btn_w, 42)

        draw_button(draw, custom_rect, "自定义输入", self.fonts, font_size=14, bg=ACCENT_BLUE, fg=WHITE, radius=8)
        draw_button(draw, close_rect, "关闭", self.fonts, font_size=14, bg=BG_ELEVATED, fg=TEXT_PRIMARY, radius=8)
        hits.append(HitRegion(custom_rect, self._open_custom_model_keyboard, "model_picker_custom"))
        hits.append(HitRegion(close_rect, self._close_model_picker, "model_picker_close"))
        return hits

    def _render_tab4_accounts(self, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        pad = 10
        full_w = SCREEN_W - pad * 2
        with self._lock:
            active_id = self._accounts_active_id
            accounts = list(self._accounts_list)
            page = self._tab4_accounts_page
            status_banner = self._status_banner
            core_provider = self._core_provider
            core_model = self._core_model

        # Active account header.
        hdr = Rect(pad, CONTENT_Y + 44, full_w, 42)
        draw.rounded_rectangle(hdr.box, radius=8, fill=BG_SURFACE, outline=ACCENT_TEAL_DARK, width=1)
        active_acc = next((a for a in accounts if str(a.get("id") or "") == active_id), None)
        if active_acc is None:
            active_acc = next((a for a in accounts if bool(a.get("active"))), None)
        fallback_provider = (core_provider or getattr(self.config.llm, "provider", "") or "").strip()
        has_switch_target = (active_acc is not None) or bool(fallback_provider)

        if has_switch_target:
            switch_rect = Rect(hdr.x + hdr.w - 92, hdr.y + 5, 84, 32)
            draw_button(
                draw,
                switch_rect,
                "切模型",
                self.fonts,
                font_size=14,
                bg=ACCENT_BLUE,
                fg=WHITE,
                radius=6,
            )
            hits.append(HitRegion(switch_rect, self._open_model_picker, "switch_model"))
            right_limit = switch_rect.x - 8
        else:
            right_limit = hdr.x + hdr.w - 10

        hdr_font = self.fonts.get(15)
        if active_acc is not None:
            prov = str(active_acc.get("provider") or "")
            prov_name = _PROVIDER_LABELS.get(prov, prov or "未知")
            acc_model = str(active_acc.get("model") or core_model or "")
            acc_name = str(active_acc.get("name") or active_acc.get("account_name") or "")
            label = f"当前启用: {prov_name}"
            if acc_name and acc_name.lower() != prov_name.lower():
                label += f" ({acc_name[:12]})"
            if acc_model:
                label += f" | {acc_model}"
            badge = str(active_acc.get("badge") or _BRAND_BADGES.get(prov) or "")
            if badge:
                btw, _ = measure_text(draw, badge, self.fonts.get(12))
                bw = btw + 12
                bx = right_limit - bw
                if bx >= hdr.x + 220:
                    draw_badge(
                        draw,
                        bx,
                        hdr.y + 9,
                        badge,
                        self.fonts,
                        bg=BG_ELEVATED,
                        fg=ACCENT_CYAN,
                        font_size=12,
                        pad_x=6,
                        height=24,
                    )
                    right_limit = bx - 8
            fitted_lbl = self._fit_text_width(draw, label, hdr_font, max(60, right_limit - (hdr.x + 12)))
            draw.text((hdr.x + 12, hdr.y + 11), fitted_lbl, font=hdr_font, fill=ACCENT_GREEN)
        else:
            prov_label = _PROVIDER_LABELS.get(fallback_provider, fallback_provider or "OpenAI")
            fallback_lbl = f"当前模型: {prov_label}"
            if core_model:
                fallback_lbl += f" | {core_model}"
            fitted_lbl = self._fit_text_width(draw, fallback_lbl, hdr_font, max(60, right_limit - (hdr.x + 12)))
            draw.text((hdr.x + 12, hdr.y + 11), fitted_lbl, font=hdr_font, fill=ACCENT_CYAN)

        # Optional status banner strip between header and account rows.
        if status_banner:
            banner_rect = Rect(pad, hdr.y + hdr.h + 3, full_w, 20)
            draw.rounded_rectangle(banner_rect.box, radius=6, fill=BG_ELEVATED, outline=BORDER_SUBTLE, width=1)
            b_font = self.fonts.get(13)
            b_txt = self._fit_text_width(draw, status_banner, b_font, banner_rect.w - 16)
            b_col = ACCENT_AMBER if ("失败" in status_banner or "错误" in status_banner or "不能" in status_banner) else ACCENT_CYAN
            draw.text((banner_rect.x + 8, banner_rect.y + 2), b_txt, font=b_font, fill=b_col)
            list_y = banner_rect.y + banner_rect.h + 4
            row_h = 49
            row_gap = 4
        else:
            list_y = hdr.y + hdr.h + 6
            row_h = 52
            row_gap = 5

        # Paginated list (4 rows/page).
        total_pages = max(1, (len(accounts) + 3) // 4)
        page = max(0, min(page, total_pages - 1))
        with self._lock:
            self._tab4_accounts_page = page
        page_items = accounts[page * 4 : (page + 1) * 4]

        if not page_items:
            empty_rect = Rect(pad, list_y, full_w, row_h * 4 + row_gap * 3)
            draw.rounded_rectangle(empty_rect.box, radius=8, fill=BG_SURFACE, outline=BORDER_SUBTLE, width=1)
            draw_centered_text(
                draw,
                empty_rect,
                "暂无已保存账号，请点击「+ 扫码/新增登录」",
                self.fonts.get(15),
                color=TEXT_SECONDARY,
            )
        else:
            for idx, acc in enumerate(page_items):
                ry = list_y + idx * (row_h + row_gap)
                row_rect = Rect(pad, ry, full_w, row_h)
                acc_id = str(acc.get("id") or "")
                is_active = bool(acc_id and acc_id == active_id) or bool(acc.get("active"))
                draw.rounded_rectangle(
                    row_rect.box,
                    radius=8,
                    fill=BG_SURFACE,
                    outline=ACCENT_TEAL if is_active else BORDER_SUBTLE,
                    width=1,
                )
                # Right 1-tap Activate and Logout buttons.
                btn_h = row_h - 14
                logout_rect = Rect(row_rect.x + row_rect.w - 76, ry + 7, 68, btn_h)
                act_rect = Rect(logout_rect.x - 74, ry + 7, 68, btn_h)

                prov = str(acc.get("provider") or "")
                brand_label = _PROVIDER_LABELS.get(prov, prov or "账号")
                badge = str(acc.get("badge") or _BRAND_BADGES.get(prov) or "")
                tx = row_rect.x + 10
                title_y = ry + (6 if row_h < 52 else 7)
                draw.text((tx, title_y), brand_label, font=self.fonts.get(15), fill=TEXT_PRIMARY)
                bl_w, _ = measure_text(draw, brand_label, self.fonts.get(15))
                tx += bl_w + 10
                if badge and tx + 44 < act_rect.x - 8:
                    draw_badge(
                        draw,
                        tx,
                        ry + 4,
                        badge,
                        self.fonts,
                        bg=BG_ELEVATED,
                        fg=ACCENT_CYAN,
                        font_size=12,
                        pad_x=6,
                        height=21,
                    )

                logged_in = bool(acc.get("logged_in") or acc.get("ready") or acc.get("has_secret"))
                status_str = "当前" if is_active else ("已登录" if logged_in else "未登录")
                status_col = ACCENT_GREEN if (is_active or logged_in) else ACCENT_AMBER
                sub_parts = [status_str]
                acc_name = str(acc.get("name") or acc.get("account_name") or "")
                if acc_name:
                    sub_parts.append(acc_name[:18])
                acc_model = str(acc.get("model") or "")
                if acc_model:
                    sub_parts.append(acc_model)
                else:
                    hint = str(acc.get("secret_hint") or "")
                    if hint:
                        sub_parts.append(hint[:16])
                sub_font = self.fonts.get(13)
                sub_text = self._fit_text_width(
                    draw,
                    " | ".join(sub_parts),
                    sub_font,
                    max(60, act_rect.x - (row_rect.x + 10) - 8),
                )
                draw.text((row_rect.x + 10, ry + (27 if row_h < 52 else 29)), sub_text, font=sub_font, fill=status_col)

                draw_button(
                    draw,
                    act_rect,
                    "已启用" if is_active else "切换",
                    self.fonts,
                    font_size=14,
                    bg=ACCENT_TEAL_DARK if is_active else ACCENT_BLUE,
                    fg=WHITE,
                )
                draw_button(
                    draw,
                    logout_rect,
                    "登出",
                    self.fonts,
                    font_size=14,
                    bg=DANGER_DARK,
                    fg=WHITE,
                )
                hits.append(HitRegion(act_rect, lambda aid=acc_id: self._activate_account_async(aid), f"activate:{acc_id}"))
                hits.append(HitRegion(logout_rect, lambda aid=acc_id: self._logout_account_async(aid), f"logout:{acc_id}"))

        # Bottom pagination + add button.
        bot_y = CONTENT_Y + CONTENT_H - 52
        prev_rect = Rect(pad, bot_y, 92, 44)
        page_rect = Rect(prev_rect.x + prev_rect.w + 6, bot_y, 68, 44)
        next_rect = Rect(page_rect.x + page_rect.w + 6, bot_y, 92, 44)
        add_rect = Rect(next_rect.x + next_rect.w + 10, bot_y, SCREEN_W - pad - (next_rect.x + next_rect.w + 10), 44)

        draw_button(draw, prev_rect, "< 上页", self.fonts, font_size=14, bg=BG_ELEVATED if page > 0 else BG_SURFACE)
        draw_centered_text(draw, page_rect, f"{page + 1}/{total_pages}", self.fonts.get(14), color=TEXT_SECONDARY)
        draw_button(draw, next_rect, "下页 >", self.fonts, font_size=14, bg=BG_ELEVATED if page + 1 < total_pages else BG_SURFACE)
        draw_button(draw, add_rect, "+ 扫码/新增登录", self.fonts, font_size=15, bg=ACCENT_BLUE, fg=WHITE)

        hits.append(HitRegion(prev_rect, self._prev_accounts_page, "accounts_prev"))
        hits.append(HitRegion(next_rect, self._next_accounts_page, "accounts_next"))
        hits.append(HitRegion(add_rect, self._goto_add_login, "accounts_add_login"))

    def _prev_accounts_page(self) -> None:
        with self._lock:
            if self._tab4_accounts_page > 0:
                self._tab4_accounts_page -= 1

    def _next_accounts_page(self) -> None:
        with self._lock:
            total_pages = max(1, (len(self._accounts_list) + 3) // 4)
            if self._tab4_accounts_page + 1 < total_pages:
                self._tab4_accounts_page += 1

    def _goto_add_login(self) -> None:
        with self._lock:
            if self._auth_session and not self._is_session_in_progress_dict(self._auth_session):
                self._auth_session = None
            self._auth_view_hidden = False
            self._tab4_subtab = "login"
        self._refresh_auth_status_async()

    def _hide_auth_session_view(self) -> None:
        with self._lock:
            self._auth_cancelled_seq = max(self._auth_cancelled_seq, self._auth_start_seq)
            if isinstance(self._auth_session, dict):
                sid = str(self._auth_session.get("id") or "")
                if not self._is_session_in_progress_dict(self._auth_session):
                    self._mark_auth_dismissed_locked(sid)
                    self._auth_session = None
            self._auth_view_hidden = True

    def _render_tab4_login(self, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        with self._lock:
            sess = dict(self._auth_session) if isinstance(self._auth_session, dict) else None
            view_hidden = self._auth_view_hidden
        if self._is_auth_session_active(sess) and not view_hidden:
            assert sess is not None
            self._render_tab4_auth_session(draw, hits, sess)
        else:
            self._render_tab4_brand_grid(draw, hits)

    def _prev_brand_page(self) -> None:
        with self._lock:
            if self._brand_grid_page > 0:
                self._brand_grid_page -= 1

    def _next_brand_page(self) -> None:
        with self._lock:
            total_pages = max(1, (len(_AUTH_BRANDS) + _BRAND_GRID_PAGE_SIZE - 1) // _BRAND_GRID_PAGE_SIZE)
            if self._brand_grid_page + 1 < total_pages:
                self._brand_grid_page += 1

    def _render_tab4_brand_grid(self, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        pad = 10
        title_y = CONTENT_Y + 44
        draw.text((pad, title_y), "选择品牌扫码 / 授权登录", font=self.fonts.get(15), fill=ACCENT_CYAN)
        if self._status_banner:
            draw.text((230, title_y + 1), self._status_banner[:28], font=self.fonts.get(13), fill=ACCENT_AMBER)

        total_pages = max(1, (len(_AUTH_BRANDS) + _BRAND_GRID_PAGE_SIZE - 1) // _BRAND_GRID_PAGE_SIZE)
        with self._lock:
            page = max(0, min(self._brand_grid_page, total_pages - 1))
            self._brand_grid_page = page
        page_items = _AUTH_BRANDS[page * _BRAND_GRID_PAGE_SIZE : (page + 1) * _BRAND_GRID_PAGE_SIZE]

        cols = 2
        gap_x = 10
        gap_y = 8
        btn_w = (SCREEN_W - pad * 2 - gap_x) // cols
        btn_h = 54
        grid_y = CONTENT_Y + 70

        for idx, (provider_id, label, _badge) in enumerate(page_items):
            r = idx // cols
            c = idx % cols
            bx = pad + c * (btn_w + gap_x)
            by = grid_y + r * (btn_h + gap_y)
            rect = Rect(bx, by, btn_w, btn_h)
            draw_button(
                draw,
                rect,
                label,
                self.fonts,
                font_size=15,
                bg=BG_SURFACE,
                fg=TEXT_PRIMARY,
                outline=BORDER_SUBTLE,
                radius=8,
            )
            hits.append(HitRegion(rect, lambda pid=provider_id: self._start_auth_async(pid), f"brand:{provider_id}"))

        bot_y = CONTENT_Y + CONTENT_H - 52
        prev_rect = Rect(pad, bot_y, 92, 44)
        page_rect = Rect(prev_rect.x + prev_rect.w + 6, bot_y, 58, 44)
        next_rect = Rect(page_rect.x + page_rect.w + 6, bot_y, 92, 44)
        import_rect = Rect(next_rect.x + next_rect.w + 10, bot_y, 160, 44)
        hint_rect = Rect(
            import_rect.x + import_rect.w + 8,
            bot_y,
            SCREEN_W - pad - (import_rect.x + import_rect.w + 8),
            44,
        )

        draw_button(draw, prev_rect, "< 上页", self.fonts, font_size=14, bg=BG_ELEVATED if page > 0 else BG_SURFACE)
        draw_centered_text(draw, page_rect, f"{page + 1}/{total_pages}", self.fonts.get(14), color=TEXT_SECONDARY)
        draw_button(draw, next_rect, "下页 >", self.fonts, font_size=14, bg=BG_ELEVATED if page + 1 < total_pages else BG_SURFACE)
        draw_button(draw, import_rect, "导入本机配置", self.fonts, font_size=15, bg=ACCENT_TEAL_DARK, fg=WHITE)

        draw.rounded_rectangle(hint_rect.box, radius=8, fill=BG_SURFACE, outline=BORDER_SUBTLE, width=1)
        cli_count = sum(1 for v in self._accounts_clis.values() if v)
        hint_text = f"本机 CLI: {cli_count} 个" if cli_count else "扫码 / OAuth / 密钥"
        draw_centered_text(draw, hint_rect, hint_text, self.fonts.get(13), color=TEXT_SECONDARY)

        hits.append(HitRegion(prev_rect, self._prev_brand_page, "brands_prev"))
        hits.append(HitRegion(next_rect, self._next_brand_page, "brands_next"))
        hits.append(HitRegion(import_rect, self._import_accounts_async, "import_local_configs"))

    def _render_tab4_auth_session(
        self,
        draw: ImageDraw.ImageDraw,
        hits: List[HitRegion],
        sess: Dict[str, Any],
    ) -> None:
        pad = 10
        top_y = CONTENT_Y + 46
        qr_card = Rect(pad, top_y, 200, 322)
        draw.rounded_rectangle(qr_card.box, radius=10, fill=BG_SURFACE, outline=BORDER_SUBTLE, width=1)

        qr_url = self._resolve_auth_qr_url(sess)
        draw_qr_code(draw, qr_url, qr_card.x + 10, qr_card.y + 10, 180)

        flow = str(sess.get("flow") or "").strip().lower()
        if self._auth_phone_companion_qr:
            qr_mode_label = "手机伴侣回填地址"
        elif flow == "device_code" and qr_url == str(sess.get("verification_url") or "").strip():
            qr_mode_label = "扫码直达官方设备验证"
        elif flow == "oauth_code":
            qr_mode_label = "扫码跳转 OAuth 授权"
        else:
            qr_mode_label = "手机伴侣网页输入"
        draw.text((qr_card.x + 10, qr_card.y + 198), qr_mode_label, font=self.fonts.get(13), fill=ACCENT_CYAN)
        url_lines = wrap_text(draw, qr_url, self.fonts.get(12), qr_card.w - 20)[:3]
        uy = qr_card.y + 218
        for line in url_lines:
            draw.text((qr_card.x + 10, uy), line, font=self.fonts.get(12), fill=TEXT_SECONDARY)
            uy += 17
        back_rect = Rect(qr_card.x + 10, qr_card.y + 276, 180, 38)
        draw_button(draw, back_rect, "返回品牌列表", self.fonts, font_size=14, bg=BG_ELEVATED)
        hits.append(HitRegion(back_rect, self._hide_auth_session_view, "auth_back_brands"))

        # Right side: brand + sub_provider, user_code, countdown, status, action buttons.
        rx = qr_card.x + qr_card.w + 12
        rw = SCREEN_W - rx - pad
        info_card = Rect(rx, top_y, rw, 214)
        draw.rounded_rectangle(info_card.box, radius=10, fill=BG_SURFACE, outline=BORDER_SUBTLE, width=1)

        provider = str(sess.get("provider") or "")
        sub_provider = str(sess.get("sub_provider") or "")
        brand_title = _BRAND_NAMES.get(provider, provider or "登录会话")
        if sub_provider:
            brand_title = f"{brand_title} / {sub_provider}"
        draw.text((info_card.x + 12, info_card.y + 10), brand_title[:24], font=self.fonts.get(16), fill=TEXT_PRIMARY)

        state = str(sess.get("state") or "").strip().lower()
        state_map = {
            "starting": ("启动中", ACCENT_CYAN),
            "awaiting_user": ("等待扫码", ACCENT_CYAN),
            "awaiting_code": ("等待输入", ACCENT_AMBER),
            "polling": ("验证中", ACCENT_CYAN),
            "succeeded": ("已成功", ACCENT_GREEN),
            "failed": ("失败", DANGER_RED),
            "expired": ("已超时", DANGER_RED),
            "cancelled": ("已取消", TEXT_MUTED),
        }
        st_lbl, st_col = state_map.get(state, (state or "进行中", ACCENT_CYAN))
        draw_badge(draw, info_card.x + info_card.w - 92, info_card.y + 8, st_lbl, self.fonts, bg=BG_ELEVATED, fg=st_col)

        user_code = str(sess.get("user_code") or "").strip()
        code_box = Rect(info_card.x + 12, info_card.y + 42, info_card.w - 24, 52)
        draw.rounded_rectangle(code_box.box, radius=8, fill=BG_INPUT, outline=ACCENT_TEAL_DARK, width=1)
        if user_code:
            draw_centered_text(draw, code_box, user_code, self.fonts.get(24), color=ACCENT_GREEN)
        else:
            draw_centered_text(draw, code_box, "请点击「键盘输验证码」或扫码", self.fonts.get(14), color=TEXT_SECONDARY)

        rem_sec = self._live_remaining_sec(sess)
        rem_text = f"剩余 {rem_sec // 60:02d}:{rem_sec % 60:02d}"
        draw.text(
            (info_card.x + 12, info_card.y + 102),
            rem_text,
            font=self.fonts.get(15),
            fill=ACCENT_AMBER if rem_sec < 60 else ACCENT_CYAN,
        )

        err_msg = str(sess.get("error") or "").strip()
        hint_msg = err_msg or str(sess.get("prompt_hint") or self._status_banner or "扫码完成授权，或用触屏键盘输入验证码。")
        hint_col = DANGER_RED if err_msg else TEXT_SECONDARY
        hint_lines = wrap_text(draw, hint_msg, self.fonts.get(13), info_card.w - 24)[:3]
        hy = info_card.y + 128
        for line in hint_lines:
            draw.text((info_card.x + 12, hy), line, font=self.fonts.get(13), fill=hint_col)
            hy += 22

        # Action buttons (2x2 grid below info_card).
        btn_y1 = info_card.y + info_card.h + 10
        btn_y2 = btn_y1 + 52
        btn_gap = 10
        bw = (rw - btn_gap) // 2
        bw2 = rw - bw - btn_gap

        kbd_rect = Rect(rx, btn_y1, bw, 44)
        phone_rect = Rect(rx + bw + btn_gap, btn_y1, bw2, 44)
        refresh_rect = Rect(rx, btn_y2, bw, 44)
        cancel_rect = Rect(rx + bw + btn_gap, btn_y2, bw2, 44)

        draw_button(draw, kbd_rect, "键盘输验证码", self.fonts, font_size=15, bg=ACCENT_BLUE, fg=WHITE)
        draw_button(
            draw,
            phone_rect,
            "手机扫码回填",
            self.fonts,
            font_size=15,
            bg=ACCENT_TEAL_DARK if self._auth_phone_companion_qr else BG_ELEVATED,
            fg=WHITE,
            outline=ACCENT_TEAL if self._auth_phone_companion_qr else BORDER_SUBTLE,
        )
        draw_button(draw, refresh_rect, "刷新", self.fonts, font_size=15, bg=BG_ELEVATED)
        draw_button(draw, cancel_rect, "取消", self.fonts, font_size=15, bg=DANGER_DARK, fg=WHITE)

        sid = str(sess.get("id") or "")
        hits.append(HitRegion(kbd_rect, self._open_auth_code_keyboard, "auth_kbd_code"))
        hits.append(HitRegion(phone_rect, self._toggle_phone_companion_qr, "auth_phone_qr"))
        hits.append(HitRegion(refresh_rect, lambda p=provider, sp=sub_provider: self._start_auth_async(p, sp), "auth_refresh"))
        hits.append(HitRegion(cancel_rect, lambda s=sid: self._cancel_auth_async(s), "auth_cancel"))

    def _toggle_phone_companion_qr(self) -> None:
        with self._lock:
            self._auth_phone_companion_qr = not self._auth_phone_companion_qr

    def _render_tab4_system(self, draw: ImageDraw.ImageDraw, hits: List[HitRegion]) -> None:
        pad = 10
        top_y = CONTENT_Y + 44
        url = f"http://{self._ip_addr}:{self.config.core.gateway_port}"

        # Left column: Web Companion QR card + Proxy/Connectivity card.
        left_w = 244
        qr_card = Rect(pad, top_y, left_w, 214)
        draw.rounded_rectangle(qr_card.box, radius=10, fill=BG_SURFACE, outline=BORDER_SUBTLE)
        draw.text((qr_card.x + 12, qr_card.y + 8), "扫码打开手机网页伴侣", font=self.fonts.get(15), fill=ACCENT_CYAN)
        draw_qr_code(draw, url, qr_card.x + 54, qr_card.y + 34, 136)
        draw.text((qr_card.x + 12, qr_card.y + 174), url, font=self.fonts.get(13), fill=TEXT_PRIMARY)

        kb_count = len(self.kbd_listener.active_devices)
        with self._lock:
            gud_ok = self._cached_gud_ok
            baseline_ok = self._cached_baseline_ok
            epoch = self._cached_epoch
        draw.text(
            (qr_card.x + 12, qr_card.y + 193),
            f"键盘:{kb_count} | GUD:{'开' if gud_ok else '关'} | 基线:{'全' if baseline_ok else '缺'}",
            font=self.fonts.get(12),
            fill=ACCENT_GREEN if (kb_count > 0 or (gud_ok and baseline_ok)) else TEXT_MUTED,
        )

        # Proxy & Connectivity card.
        proxy_card = Rect(pad, qr_card.y + qr_card.h + 6, left_w, 108)
        draw.rounded_rectangle(proxy_card.box, radius=10, fill=BG_SURFACE, outline=BORDER_SUBTLE)
        with self._lock:
            proxy_url = self._proxy_url
            net_summary = self._network_check_summary
        proxy_text = f"代理: {proxy_url}" if proxy_url else "代理: 直连 (未配置)"
        draw.text((proxy_card.x + 10, proxy_card.y + 8), proxy_text[:28], font=self.fonts.get(13), fill=TEXT_PRIMARY)

        set_proxy_rect = Rect(proxy_card.x + 10, proxy_card.y + 32, 108, 36)
        net_check_rect = Rect(proxy_card.x + 126, proxy_card.y + 32, 108, 36)
        draw_button(draw, set_proxy_rect, "设置代理", self.fonts, font_size=14, bg=BG_ELEVATED)
        draw_button(draw, net_check_rect, "连通性检测", self.fonts, font_size=14, bg=ACCENT_BLUE, fg=WHITE)
        hits.append(HitRegion(set_proxy_rect, self._open_proxy_keyboard, "set_proxy"))
        hits.append(HitRegion(net_check_rect, self._run_network_check_async, "network_check"))

        net_txt = net_summary or "点击检测各上游接口可达性"
        net_col = ACCENT_GREEN if "全部正常" in net_txt else (ACCENT_AMBER if "失败" in net_txt or "异常" in net_txt else TEXT_SECONDARY)
        draw.text((proxy_card.x + 10, proxy_card.y + 76), net_txt[:28], font=self.fonts.get(12), fill=net_col)

        # Right column: Voice Engine, Voice Key, PTT/VAD Trigger, Memory/RSS, and Exit.
        rx = qr_card.x + left_w + 10
        rw = SCREEN_W - rx - pad
        ry = top_y

        asr_name = self.voice.asr_provider_name
        tts_name = self.voice.tts_provider_name
        if asr_name == "sensevoice_npu" and tts_name == "openbmb_voxcpm":
            voice_lbl = "语音: 板载ASR + VoxCPM2"
        elif asr_name == "sensevoice_npu" and tts_name == "melotts_npu":
            voice_lbl = "语音: 全板载 NPU"
        elif asr_name == "openai" and tts_name == "openai":
            voice_lbl = "语音: 云端 OpenAI"
        elif asr_name == "mock" or tts_name == "mock":
            voice_lbl = "语音: 本地测试"
        else:
            voice_lbl = f"语音: {asr_name}/{tts_name}"
        voice_rect = Rect(rx, ry, rw, 38)
        draw_button(draw, voice_rect, voice_lbl, self.fonts, font_size=15, bg=ACCENT_TEAL_DARK, fg=WHITE)
        hits.append(HitRegion(voice_rect, self._toggle_voice_engine, "toggle_voice_engine"))

        has_voice_key = bool((self.config.voice.asr_api_key or self.config.voice.tts_api_key or "").strip())
        voice_key_rect = Rect(rx, ry + 44, rw, 38)
        voice_key_lbl = "设置语音Key (已配)" if has_voice_key else "设置语音Key (去输入)"
        draw_button(
            draw,
            voice_key_rect,
            voice_key_lbl,
            self.fonts,
            font_size=15,
            bg=BG_ELEVATED,
            fg=ACCENT_GREEN if has_voice_key else TEXT_PRIMARY,
        )
        hits.append(HitRegion(voice_key_rect, self._open_voice_key_keyboard, "set_voice_key"))

        trig_rect = Rect(rx, ry + 88, rw, 38)
        trig_lbl = f"语音触发: {'按住说话 PTT' if self.voice.trigger_mode == 'ptt' else '自动检测 VAD'}"
        draw_button(draw, trig_rect, trig_lbl, self.fonts, font_size=15, bg=BG_ELEVATED)
        hits.append(
            HitRegion(
                trig_rect,
                self._toggle_voice_trigger,
                "toggle_trigger",
            )
        )

        # System & Memory card.
        mem_card = Rect(rx, ry + 132, rw, 140)
        draw.rounded_rectangle(mem_card.box, radius=10, fill=BG_SURFACE, outline=BORDER_SUBTLE)
        rss = self._memory_info.get("rss", 0.0)
        avail = self._memory_info.get("available", 0.0)
        total = self._memory_info.get("total", 0.0)
        provider_label = self._format_provider_label()
        model_line = f"模型: {provider_label}"
        if self._core_model:
            with_model = f"{model_line} ({self._core_model})"
            model_line = with_model if len(with_model) <= 34 else f"{model_line} ({self._core_model[:15]}..)"
        draw.text(
            (mem_card.x + 12, mem_card.y + 8),
            model_line,
            font=self.fonts.get(14),
            fill=ACCENT_GREEN if self._is_llm_ready() else (ACCENT_AMBER if not self.config.mock else TEXT_PRIMARY),
        )
        draw.text((mem_card.x + 12, mem_card.y + 32), f"语音: {asr_name} / {tts_name}", font=self.fonts.get(14), fill=TEXT_PRIMARY)
        draw.text(
            (mem_card.x + 12, mem_card.y + 56),
            f"内存: RSS {rss:.1f} | 可用 {avail:.0f}/{total:.0f} MiB",
            font=self.fonts.get(14),
            fill=ACCENT_CYAN,
        )
        draw.text(
            (mem_card.x + 12, mem_card.y + 80),
            f"Core: {'在线' if self._core_online else '离线'} | 视频源: {self.video.current_source()}",
            font=self.fonts.get(14),
            fill=ACCENT_GREEN if self._core_online else ACCENT_AMBER,
        )
        if not self.config.mock and not self._has_llm_api_key():
            bottom_txt = "未配置模型账号，请到「账号设置」登录"
            bottom_col = ACCENT_AMBER
        elif self._status_banner:
            bottom_txt = self._status_banner[:34]
            bottom_col = ACCENT_CYAN
        else:
            bottom_txt = f"GUD:{'连' if gud_ok else '断'} E{epoch} | 基线:{'完整' if baseline_ok else '未完成'}"
            bottom_col = ACCENT_GREEN if (gud_ok and baseline_ok) else TEXT_MUTED
        draw.text(
            (mem_card.x + 12, mem_card.y + 104),
            bottom_txt,
            font=self.fonts.get(13),
            fill=bottom_col,
        )

        exit_rect = Rect(rx, ry + 280, rw, 48)
        self._exit_rect = exit_rect
        draw_button(
            draw,
            exit_rect,
            "退出",
            self.fonts,
            font_size=16,
            bg=DANGER_DARK,
            fg=WHITE,
            outline=DANGER_RED,
        )
        hits.append(HitRegion(exit_rect, self.request_exit, "exit_app"))

    def _open_voice_key_keyboard(self) -> None:
        def _on_submit(val: str) -> None:
            self.active_tab = 3
            with self._lock:
                self._tab4_subtab = "system"
            key_val = val.strip()
            if not key_val:
                with self._lock:
                    self._status_banner = "语音密钥不能为空"
                return
            with self._lock:
                self._status_banner = "正在保存语音密钥..."

            def _work() -> None:
                vcfg = self.config.voice
                cur_tts = (vcfg.tts_provider or "").strip().lower()
                cur_asr = (vcfg.asr_provider or "").strip().lower()
                is_openbmb = (
                    key_val.startswith("sk-live-")
                    or cur_tts == "openbmb_voxcpm"
                    or "modelbest" in (vcfg.effective_tts_url or "").lower()
                )
                openbmb_default_voices = {"", "alloy", "echo", "fable", "onyx", "nova", "shimmer", "ash", "coral", "sage"}
                updates: Dict[str, Any]
                if is_openbmb:
                    vcfg.tts_api_key = key_val
                    vcfg.tts_provider = "openbmb_voxcpm"
                    if not (vcfg.tts_base_url or "").strip():
                        vcfg.tts_base_url = "https://api.modelbest.cn/v1"
                    if (vcfg.tts_model or "").strip() in ("", "tts-1"):
                        vcfg.tts_model = "VoxCPM2"
                    if (vcfg.tts_voice or "").strip().lower() in openbmb_default_voices:
                        vcfg.tts_voice = "default"
                    if cur_asr in ("", "auto", "mock", "openbmb"):
                        vcfg.asr_provider = "sensevoice_npu"
                    updates = {
                        "asr_provider": vcfg.asr_provider,
                        "tts_provider": vcfg.tts_provider,
                        "tts_api_key": vcfg.tts_api_key,
                        "tts_base_url": vcfg.tts_base_url,
                        "tts_model": vcfg.tts_model,
                        "tts_voice": vcfg.tts_voice,
                    }
                else:
                    vcfg.asr_api_key = key_val
                    vcfg.tts_api_key = key_val
                    if cur_asr in ("", "auto", "mock", "openbmb"):
                        vcfg.asr_provider = "openai"
                    if cur_tts in ("", "auto", "mock"):
                        vcfg.tts_provider = "openai"
                    if vcfg.tts_provider == "openai" and (vcfg.tts_voice or "").strip().lower() in ("", "default"):
                        vcfg.tts_voice = "alloy"
                    elif vcfg.tts_provider == "openbmb_voxcpm" and (vcfg.tts_voice or "").strip().lower() in openbmb_default_voices:
                        vcfg.tts_voice = "default"
                    updates = {
                        "asr_provider": vcfg.asr_provider,
                        "asr_api_key": vcfg.asr_api_key,
                        "tts_provider": vcfg.tts_provider,
                        "tts_api_key": vcfg.tts_api_key,
                        "tts_voice": vcfg.tts_voice,
                    }
                if not self.config.mock:
                    save_voice_override(self.config.core.data_dir, updates)
                update_fn = getattr(self.voice, "update_config", None)
                if callable(update_fn):
                    update_fn(vcfg)
                else:
                    self.voice.set_providers(asr_provider=vcfg.asr_provider, tts_provider=vcfg.tts_provider)
                with self._lock:
                    self._status_banner = "语音密钥已保存并生效"

            self._run_hw_action("save_voice_key", _work)

        def _on_cancel() -> None:
            self.active_tab = 3
            with self._lock:
                self._tab4_subtab = "system"

        self.touch_keyboard.start_custom_input(
            title="设置语音 API Key",
            placeholder="输入 OpenAI / OpenBMB 密钥...",
            initial_text="",
            on_submit=_on_submit,
            on_cancel=_on_cancel,
            masked=True,
        )
        self.active_tab = 2

    def _toggle_voice_trigger(self) -> None:
        target = "vad" if self.voice.trigger_mode == "ptt" else "ptt"

        def _work() -> None:
            self.config.voice.trigger = target
            self.voice.set_trigger(target)
            if not self.config.mock:
                save_voice_override(self.config.core.data_dir, {"trigger": target})

        self._run_hw_action("toggle_trigger", _work)

    def _toggle_voice_engine(self) -> None:
        cur_asr = (self.voice.asr_provider_name or "").strip().lower()
        cur_tts = (self.voice.tts_provider_name or "").strip().lower()
        has_cloud_asr = bool((self.config.voice.asr_api_key or self.config.llm.api_key or "").strip())

        if cur_asr == "sensevoice_npu" and cur_tts == "melotts_npu":
            next_asr, next_tts = "sensevoice_npu", "openbmb_voxcpm"
        elif cur_asr == "sensevoice_npu" and cur_tts == "openbmb_voxcpm":
            if has_cloud_asr:
                next_asr, next_tts = "openai", "openai"
            else:
                next_asr, next_tts = "sensevoice_npu", "melotts_npu"
        else:
            next_asr, next_tts = "sensevoice_npu", "melotts_npu"

        with self._lock:
            self._status_banner = "正在切换语音引擎..."

        def _work() -> None:
            vcfg = self.config.voice
            openbmb_default_voices = {"", "alloy", "echo", "fable", "onyx", "nova", "shimmer", "ash", "coral", "sage"}
            if next_tts == "openbmb_voxcpm":
                openbmb_acct = find_personal_openbmb_account(self.config.core.data_dir)
                if openbmb_acct is not None:
                    if not (vcfg.tts_api_key or "").strip():
                        vcfg.tts_api_key = openbmb_acct["api_key"]
                    if not (vcfg.effective_tts_url or "").strip():
                        vcfg.tts_base_url = openbmb_acct["base_url"] or "https://api.modelbest.cn/v1"
                    if (vcfg.tts_model or "").strip() in ("", "tts-1"):
                        vcfg.tts_model = "VoxCPM2"
                if (vcfg.tts_voice or "").strip().lower() in openbmb_default_voices:
                    vcfg.tts_voice = "default"
            elif next_tts == "openai" and (vcfg.tts_voice or "").strip().lower() in ("", "default"):
                vcfg.tts_voice = "alloy"

            vcfg.asr_provider = next_asr
            vcfg.tts_provider = next_tts
            if not self.config.mock:
                updates: Dict[str, Any] = {
                    "asr_provider": next_asr,
                    "tts_provider": next_tts,
                    "tts_voice": vcfg.tts_voice,
                }
                if next_tts == "openbmb_voxcpm" and (vcfg.tts_api_key or "").strip():
                    updates.update(
                        {
                            "tts_api_key": vcfg.tts_api_key,
                            "tts_base_url": vcfg.tts_base_url,
                            "tts_model": vcfg.tts_model,
                        }
                    )
                save_voice_override(self.config.core.data_dir, updates)

            update_fn = getattr(self.voice, "update_config", None)
            if callable(update_fn):
                update_fn(vcfg)
            else:
                self.voice.set_providers(asr_provider=next_asr, tts_provider=next_tts)

            with self._lock:
                if next_tts == "openbmb_voxcpm":
                    if not self.config.mock and not self._has_cloud_tts_key():
                        self._status_banner = "云端语音缺少密钥，请到「代理/系统」点设置语音Key"
                    else:
                        self._status_banner = "语音切换为云端 OpenBMB VoxCPM2"
                elif next_asr == "openai":
                    if not self.config.mock and not (self._has_cloud_asr_key() and self._has_cloud_tts_key()):
                        self._status_banner = "云端语音缺少密钥，请到「代理/系统」点设置语音Key"
                    else:
                        self._status_banner = "语音切换为云端 OpenAI"
                else:
                    self._status_banner = "语音切换为全板载 NPU"

        self._run_hw_action("voice_cycle", _work)
