"""FastAPI gateway exposing video, HID, voice, safety, and core-go chat proxy endpoints."""

from __future__ import annotations

import asyncio
import base64
import gc
import json
import logging
import os
import re
import resource
import sys
import threading
import time
import urllib.parse
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any, Literal, Optional

import httpx
import uvicorn
from fastapi import FastAPI, HTTPException, Query, Request
from fastapi.responses import HTMLResponse, JSONResponse, RedirectResponse, Response, StreamingResponse
from pydantic import BaseModel, Field, StrictBool

from ..config import (
    Config,
    find_personal_openbmb_account,
    load_config,
    mask_secret_hint,
    save_voice_override,
)
from ..hid import HIDManager
from ..safety import EStopActiveError, EStopController
from ..video import VideoManager
from ..voice import VoicePipeline

logger = logging.getLogger(__name__)

_STATIC_INDEX = Path(__file__).resolve().parent / "static" / "index.html"
_MAX_REQUEST_BODY_BYTES = 4 * 1024 * 1024
_SAFE_SEGMENT_RE = re.compile(r"^[A-Za-z0-9._-]{1,64}$")


def _validate_path_segment(value: str, field_name: str = "id") -> Optional[JSONResponse]:
    """Ensure a dynamic path segment is safe against traversal before proxying."""
    if not _SAFE_SEGMENT_RE.fullmatch(value) or value in (".", ".."):
        return JSONResponse(
            status_code=400,
            content={"ok": False, "error": f"invalid_{field_name}"},
        )
    return None


async def _proxy_core_json(
    state: "GatewayState",
    method: str,
    core_path: str,
    request: Optional[Request] = None,
    *,
    timeout: float = 10.0,
) -> Response:
    """Forward a JSON control request to core-go with size, JSON, and error handling."""
    json_payload: Optional[dict[str, Any]] = None
    if method in ("POST", "PUT", "PATCH") and request is not None:
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(status_code=413, content={"ok": False, "error": "request_body_too_large"})
        try:
            parsed = json.loads(raw_body) if raw_body else {}
        except Exception as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_json: {exc}"})
        if not isinstance(parsed, dict):
            return JSONResponse(status_code=400, content={"ok": False, "error": "payload_must_be_object"})
        json_payload = parsed

    params = dict(request.query_params) if (request is not None and request.query_params) else None
    url = f"{state.config.core_url}{core_path}"
    try:
        resp = await asyncio.to_thread(
            lambda: state._get_core_client().request(
                method,
                url,
                json=json_payload,
                params=params,
                timeout=timeout,
            )
        )
        if resp.status_code == 204:
            return Response(status_code=204)
        try:
            content = resp.json() if resp.content else {}
        except Exception:
            content = {"ok": False, "error": resp.text}
        if resp.status_code >= 400 and isinstance(content, dict) and "ok" not in content:
            content = {"ok": False, **content}
        return JSONResponse(status_code=resp.status_code, content=content)
    except httpx.HTTPError as exc:
        return JSONResponse(status_code=503, content={"ok": False, "error": f"core_unreachable: {exc}"})
    except Exception as exc:
        return JSONResponse(status_code=500, content={"ok": False, "error": str(exc)})


class _BodyTooLargeError(BaseException):
    """Internal sentinel raised when a streamed HTTP request exceeds the body limit."""


class BodySizeLimitMiddleware:
    """Reject HTTP requests whose Content-Length or streamed body exceeds max_bytes."""

    def __init__(self, app: Any, max_bytes: int = _MAX_REQUEST_BODY_BYTES) -> None:
        self.app = app
        self.max_bytes = int(max_bytes)

    async def __call__(self, scope: dict[str, Any], receive: Any, send: Any) -> None:
        if scope.get("type") != "http":
            await self.app(scope, receive, send)
            return

        for key, val in scope.get("headers") or ():
            if key.lower() == b"content-length":
                try:
                    if int(val.decode("ascii")) > self.max_bytes:
                        resp = JSONResponse(
                            status_code=413,
                            content={"ok": False, "error": "request_body_too_large"},
                        )
                        await resp(scope, receive, send)
                        return
                except ValueError:
                    pass
                break

        total = 0

        async def limited_receive() -> dict[str, Any]:
            nonlocal total
            msg = await receive()
            if msg.get("type") == "http.request":
                total += len(msg.get("body", b""))
                if total > self.max_bytes:
                    raise _BodyTooLargeError()
            return msg

        try:
            await self.app(scope, limited_receive, send)
        except _BodyTooLargeError:
            resp = JSONResponse(
                status_code=413,
                content={"ok": False, "error": "request_body_too_large"},
            )
            await resp(scope, receive, send)


def read_memory_mb() -> dict[str, float]:
    """Return process RSS and system total/available memory in MiB."""
    total_mb = 0.0
    avail_mb = 0.0
    rss_mb = 0.0

    meminfo = Path("/proc/meminfo")
    if meminfo.is_file():
        try:
            values: dict[str, int] = {}
            for line in meminfo.read_text(encoding="utf-8").splitlines():
                parts = line.split(":", 1)
                if len(parts) != 2:
                    continue
                key = parts[0].strip()
                nums = parts[1].strip().split()
                if nums and nums[0].isdigit():
                    values[key] = int(nums[0])
            total_mb = values.get("MemTotal", 0) / 1024.0
            avail_mb = values.get("MemAvailable", values.get("MemFree", 0)) / 1024.0
        except Exception:
            pass

    proc_status = Path("/proc/self/status")
    if proc_status.is_file():
        try:
            for line in proc_status.read_text(encoding="utf-8").splitlines():
                if line.startswith("VmRSS:"):
                    nums = line.split(":", 1)[1].strip().split()
                    if nums and nums[0].isdigit():
                        rss_mb = int(nums[0]) / 1024.0
                    break
        except Exception:
            pass

    if rss_mb <= 0.0:
        usage = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
        # macOS reports ru_maxrss in bytes, Linux in KiB.
        divisor = (1024.0 * 1024.0) if sys.platform == "darwin" else 1024.0
        rss_mb = float(usage) / divisor

    return {
        "total": round(total_mb, 2),
        "available": round(avail_mb, 2),
        "rss": round(rss_mb, 2),
    }


class ModeUpdateRequest(BaseModel):
    mode: Optional[Literal["chat", "remote"]] = None
    video_source: Optional[str] = None
    hid_backend: Optional[str] = None


class EStopRequest(BaseModel):
    active: Optional[StrictBool] = None
    reason: str = ""


class VoiceSpeakRequest(BaseModel):
    text: str = Field(min_length=1)
    interrupt: bool = True


class ChatSendRequest(BaseModel):
    text: str = Field(min_length=1)
    session_id: str = ""
    source: Literal["web", "touch", "voice"] = "web"
    image_b64: str = ""


class PermissionDecisionRequest(BaseModel):
    approved: bool
    reason: str = ""


class VoiceConfigUpdateRequest(BaseModel):
    asr_provider: Optional[str] = None
    asr_base_url: Optional[str] = None
    asr_api_key: Optional[str] = None
    asr_model: Optional[str] = None
    clear_asr_key: bool = False
    tts_provider: Optional[str] = None
    tts_base_url: Optional[str] = None
    tts_api_key: Optional[str] = None
    tts_model: Optional[str] = None
    tts_voice: Optional[str] = None
    clear_tts_key: bool = False
    trigger: Optional[str] = None
    use_openbmb_key: bool = False


_OPENAI_DEFAULT_VOICES = frozenset(
    {"", "alloy", "echo", "fable", "onyx", "nova", "shimmer", "ash", "coral", "sage"}
)


def _validate_http_url(raw_url: str, field_name: str) -> Optional[JSONResponse]:
    """Validate optional http/https URL has no whitespace/control chars and has a valid host."""
    cleaned = raw_url.strip()
    if not cleaned:
        return None
    if any(ch.isspace() or ord(ch) < 32 for ch in cleaned):
        return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_{field_name}"})
    parsed = urllib.parse.urlparse(cleaned)
    if parsed.scheme not in ("http", "https") or not parsed.netloc or not parsed.hostname:
        return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_{field_name}"})
    return None


def _serialize_voice_config(state: "GatewayState") -> dict[str, Any]:
    """Return voice engine configuration with masked API key hints."""
    vcfg = state.config.voice
    asr_key = (vcfg.asr_api_key or "").strip()
    tts_key = (vcfg.tts_api_key or "").strip()
    sensevoice_ok = Path(vcfg.sensevoice_model).exists() or Path("/root/models/sensevoice-maixcam2/model.mud").is_file()
    melotts_ok = Path(vcfg.melotts_model).exists() or Path("/root/models/melotts/melotts-zh.mud").is_file()
    return {
        "ok": True,
        "asr_provider": str(vcfg.asr_provider or ""),
        "asr_base_url": str(vcfg.asr_base_url or ""),
        "asr_model": str(vcfg.asr_model or ""),
        "has_asr_key": bool(asr_key),
        "asr_key_hint": mask_secret_hint(asr_key),
        "tts_provider": str(vcfg.tts_provider or ""),
        "tts_base_url": str(vcfg.tts_base_url or ""),
        "tts_model": str(vcfg.tts_model or ""),
        "tts_voice": str(vcfg.tts_voice or ""),
        "has_tts_key": bool(tts_key),
        "tts_key_hint": mask_secret_hint(tts_key),
        "trigger": str(state.voice.trigger_mode or vcfg.trigger or "ptt"),
        "active_asr": str(state.voice.asr_provider_name or ""),
        "active_tts": str(state.voice.tts_provider_name or ""),
        "has_openbmb_key": find_personal_openbmb_account(state.config.core.data_dir) is not None,
        "sensevoice_available": bool(sensevoice_ok),
        "melotts_available": bool(melotts_ok),
    }


class GatewayState:
    """Shared runtime state injected into the FastAPI gateway."""

    def __init__(
        self,
        config: Optional[Config] = None,
        estop: Optional[EStopController] = None,
        video_manager: Optional[VideoManager] = None,
        hid_manager: Optional[HIDManager] = None,
        voice_pipeline: Optional[VoicePipeline] = None,
        core_transport: Optional[httpx.BaseTransport] = None,
        core_async_transport: Optional[httpx.AsyncBaseTransport] = None,
    ) -> None:
        self.config = config or load_config()
        if hasattr(self.config, "sync_adb_target"):
            self.config.sync_adb_target()
        self.estop = estop or EStopController(
            initial_active=self.config.safety.estop_default,
            core_url=self.config.core_url,
        )
        if not self.estop._core_url:
            self.estop.set_core_url(self.config.core_url)
        self.video = video_manager or VideoManager(
            self.config.video,
            allow_mock=bool(self.config.mock),
        )
        self.hid = hid_manager or HIDManager(
            self.config.hid,
            estop=self.estop,
            core_url=self.config.core_url,
            allow_mock=bool(self.config.mock),
        )
        self.voice = voice_pipeline or VoicePipeline(
            self.config.voice,
            llm_config=self.config.llm,
            estop=self.estop,
            mock=self.config.mock,
        )
        self.core_transport = core_transport
        self.core_async_transport = core_async_transport
        self._lock = threading.Lock()
        self._session_lock = threading.Lock()
        self._client_lock = threading.Lock()
        self._health_lock = threading.Lock()
        self._health_ttl_s: float = 1.5
        self._health_cached: Optional[dict[str, Any]] = None
        self._health_expires_at: float = 0.0
        self._http_client: Optional[httpx.Client] = None
        self._mode: str = "chat"
        self._default_session_id: str = ""

    @property
    def mode(self) -> str:
        with self._lock:
            return self._mode

    @mode.setter
    def mode(self, value: str) -> None:
        if value not in ("chat", "remote"):
            raise ValueError(f"Invalid mode: {value}")
        with self._lock:
            self._mode = value

    def _get_core_client(self) -> httpx.Client:
        with self._client_lock:
            if self._http_client is None:
                self._http_client = httpx.Client(timeout=5.0, transport=self.core_transport)
            return self._http_client

    def invalidate_health_cache(self) -> None:
        with self._health_lock:
            self._health_cached = None
            self._health_expires_at = 0.0

    def close(self) -> None:
        with self._client_lock:
            if self._http_client is not None:
                try:
                    self._http_client.close()
                finally:
                    self._http_client = None
        self.invalidate_health_cache()
        self.estop.close()

    def _probe_core_health(self, force: bool = False) -> dict[str, Any]:
        now = time.monotonic()
        with self._health_lock:
            if not force and self._health_cached is not None and now < self._health_expires_at:
                return dict(self._health_cached)
            fallback_provider = str(self.config.llm.provider or "openai")
            fallback_model = str(self.config.llm.model or "")
            try:
                resp = self._get_core_client().get(f"{self.config.core_url}/health", timeout=0.5)
                if resp.status_code != 200:
                    result = {
                        "core_online": False,
                        "llm_provider": fallback_provider,
                        "llm_model": fallback_model,
                        "llm_ready": False,
                        "agent_backend": "",
                        "crush_ready": False,
                    }
                else:
                    data = resp.json() if resp.content else {}
                    if not isinstance(data, dict):
                        data = {}
                    llm_ready = (
                        bool(data["llm_ready"])
                        if "llm_ready" in data
                        else bool((self.config.llm.api_key or "").strip())
                    )
                    result = {
                        "core_online": True,
                        "llm_provider": str(data.get("provider") or fallback_provider),
                        "llm_model": str(data.get("model") or fallback_model),
                        "llm_ready": llm_ready,
                        "agent_backend": str(data.get("agent_backend") or ""),
                        "crush_ready": bool(data.get("crush_ready", False)),
                    }
            except Exception:
                result = {
                    "core_online": False,
                    "llm_provider": fallback_provider,
                    "llm_model": fallback_model,
                    "llm_ready": False,
                    "agent_backend": "",
                    "crush_ready": False,
                }
            self._health_cached = result
            self._health_expires_at = time.monotonic() + self._health_ttl_s
            return dict(result)

    def check_core_online(self) -> bool:
        return bool(self._probe_core_health()["core_online"])

    def ensure_session(self, requested_id: str = "") -> str:
        if requested_id.strip():
            return requested_id.strip()
        with self._lock:
            cached = self._default_session_id
        if cached:
            return cached
        with self._session_lock:
            with self._lock:
                cached = self._default_session_id
            if cached:
                return cached
            resp = self._get_core_client().post(
                f"{self.config.core_url}/sessions",
                json={"title": "Pinea Web Session"},
                timeout=3.0,
            )
            resp.raise_for_status()
            sid = str(resp.json().get("id", "")).strip()
            if not sid:
                raise RuntimeError("core-go /sessions returned empty session id")
            with self._lock:
                self._default_session_id = sid
            return sid


def create_app(
    config: Optional[Config] = None,
    estop: Optional[EStopController] = None,
    video_manager: Optional[VideoManager] = None,
    hid_manager: Optional[HIDManager] = None,
    voice_pipeline: Optional[VoicePipeline] = None,
    core_transport: Optional[httpx.BaseTransport] = None,
    core_async_transport: Optional[httpx.AsyncBaseTransport] = None,
) -> FastAPI:
    """Create and configure the PineaCAM FastAPI gateway application."""
    state = GatewayState(
        config=config,
        estop=estop,
        video_manager=video_manager,
        hid_manager=hid_manager,
        voice_pipeline=voice_pipeline,
        core_transport=core_transport,
        core_async_transport=core_async_transport,
    )

    @asynccontextmanager
    async def lifespan(_app: FastAPI):
        try:
            yield
        finally:
            state.close()

    app = FastAPI(title="PineaCAM Hardware Gateway", version="0.1.0", lifespan=lifespan)
    app.add_middleware(BodySizeLimitMiddleware, max_bytes=_MAX_REQUEST_BODY_BYTES)
    app.state.pinea = state
    if hasattr(state.hid, "bind_video_manager"):
        state.hid.bind_video_manager(state.video)
    if hasattr(state.hid, "reset_viewport"):
        if hasattr(state.video, "add_on_disconnect_callback"):
            state.video.add_on_disconnect_callback(state.hid.reset_viewport)
        elif hasattr(state.video, "set_on_usb_disconnect_callback"):
            state.video.set_on_usb_disconnect_callback(state.hid.reset_viewport)

    @app.get("/", response_class=HTMLResponse)
    def index() -> HTMLResponse:
        if not _STATIC_INDEX.is_file():
            raise HTTPException(status_code=404, detail="Web Companion index.html missing")
        return HTMLResponse(content=_STATIC_INDEX.read_text(encoding="utf-8"))

    @app.get("/api/v1/status")
    def get_status() -> dict[str, Any]:
        hid_backends = state.hid.list_backends()
        bt_paired = False
        try:
            bt_backend = state.hid.get_backend("bt_hid")
            bt_paired = bool(getattr(bt_backend, "is_paired", False))
        except KeyError:
            pass
        if hasattr(state.video, "status_metadata"):
            vmeta = state.video.status_metadata()
            raw_sources = vmeta.get("video_sources")
            if isinstance(raw_sources, list):
                video_sources = [s for s in raw_sources if s != "builtin_cam"]
            else:
                video_sources = [s for s in state.video.list_sources() if s != "builtin_cam"]
        else:
            video_sources = [s for s in state.video.list_sources() if s != "builtin_cam"]
            gud_connected = state.video.is_gud_connected() if "gud" in video_sources else False
            usb_display_connected = state.video.is_usb_display_connected()
            vmeta = {
                "video_source": state.video.current_source(),
                "connected": gud_connected or usb_display_connected,
                "gud_connected": gud_connected,
                "usb_display_connected": usb_display_connected,
                "connection_epoch": int(getattr(state.video, "connection_epoch", 0)),
                "baseline_complete": bool(getattr(state.video, "baseline_complete", True)),
                "display_role": str(getattr(state.video, "display_role", "")),
                "protocol": str(getattr(state.video, "protocol", "")),
                "source_generation": int(getattr(state.video, "source_generation", 0)),
                "frozen": bool(getattr(state.video, "is_frozen", lambda: False)()),
                "native_usb_kvm": bool(getattr(state.config.video, "native_usb_kvm", True)),
            }
        hid_viewport = state.hid.get_viewport()
        pointer_mode = state.hid.get_pointer_mode() if hasattr(state.hid, "get_pointer_mode") else {"mode": "touchpad"}
        core_health = state._probe_core_health()
        return {
            "ok": True,
            "mode": state.mode,
            "estop": state.estop.is_active(),
            "video_source": vmeta["video_source"],
            "video_sources": video_sources,
            "video_connected": vmeta["connected"],
            "gud_connected": vmeta["gud_connected"],
            "usb_display_connected": vmeta["usb_display_connected"],
            "connection_epoch": vmeta["connection_epoch"],
            "baseline_complete": vmeta["baseline_complete"],
            "display_role": vmeta["display_role"],
            "video_protocol": vmeta["protocol"],
            "desired_topology": str(vmeta.get("desired_topology", getattr(state.video, "desired_topology", "clone")) or "clone"),
            "config_seq": int(vmeta.get("config_seq", 0) or 0),
            "display_config": vmeta.get("display_config") or {},
            "pointer_mode": pointer_mode,
            "source_generation": vmeta["source_generation"],
            "video_frozen": vmeta["frozen"],
            "native_usb_kvm": vmeta["native_usb_kvm"],
            "adb_serial": str(getattr(state.config.video, "adb_serial", "")),
            "adb_display_id": int(getattr(state.config.video, "adb_display_id", 0)),
            "hid_backend": state.hid.current_backend(),
            "hid_backends": hid_backends,
            "hid_viewport": hid_viewport,
            "bt_hid_paired": bt_paired,
            "core_online": core_health["core_online"],
            "llm_provider": core_health["llm_provider"],
            "llm_model": core_health["llm_model"],
            "llm_ready": core_health["llm_ready"],
            "agent_backend": core_health["agent_backend"],
            "crush_ready": core_health["crush_ready"],
            "voice_asr": state.voice.asr_provider_name,
            "voice_tts": state.voice.tts_provider_name,
            "voice_trigger": state.voice.trigger_mode,
            "memory_mb": read_memory_mb(),
            "width": state.video.width,
            "height": state.video.height,
        }

    @app.get("/api/v1/config/voice")
    def get_voice_config() -> dict[str, Any]:
        return _serialize_voice_config(state)

    @app.post("/api/v1/config/voice")
    async def post_voice_config(req: VoiceConfigUpdateRequest) -> JSONResponse:
        allowed_asr = {"sensevoice_npu", "openai"}
        allowed_tts = {"openbmb_voxcpm", "melotts_npu", "openai"}
        if state.config.mock:
            allowed_asr.add("mock")
            allowed_tts.add("mock")

        vcfg = state.config.voice
        next_asr_provider = vcfg.asr_provider
        if req.asr_provider is not None:
            cand = req.asr_provider.strip().lower()
            if cand == "openbmb":
                return JSONResponse(
                    status_code=400,
                    content={
                        "ok": False,
                        "error": "openbmb_asr_unsupported: OpenBMB has no /v1/audio/transcriptions endpoint; use sensevoice_npu or openai",
                    },
                )
            if cand not in allowed_asr:
                return JSONResponse(
                    status_code=400,
                    content={"ok": False, "error": f"unsupported_asr_provider: {cand}"},
                )
            next_asr_provider = cand

        next_tts_provider = vcfg.tts_provider
        if req.tts_provider is not None:
            cand = req.tts_provider.strip().lower()
            if cand not in allowed_tts:
                return JSONResponse(
                    status_code=400,
                    content={"ok": False, "error": f"unsupported_tts_provider: {cand}"},
                )
            next_tts_provider = cand

        next_trigger = vcfg.trigger
        if req.trigger is not None:
            cand = req.trigger.strip().lower()
            if cand not in ("ptt", "vad"):
                return JSONResponse(
                    status_code=400,
                    content={"ok": False, "error": f"unsupported_trigger: {cand}"},
                )
            next_trigger = cand

        next_asr_url = vcfg.asr_base_url
        if req.asr_base_url is not None:
            err_resp = _validate_http_url(req.asr_base_url, "asr_base_url")
            if err_resp is not None:
                return err_resp
            next_asr_url = req.asr_base_url.strip()

        next_tts_url = vcfg.tts_base_url
        if req.tts_base_url is not None:
            err_resp = _validate_http_url(req.tts_base_url, "tts_base_url")
            if err_resp is not None:
                return err_resp
            next_tts_url = req.tts_base_url.strip()

        next_asr_model = vcfg.asr_model if req.asr_model is None else req.asr_model.strip()
        next_tts_model = vcfg.tts_model if req.tts_model is None else req.tts_model.strip()
        next_tts_voice = vcfg.tts_voice if req.tts_voice is None else req.tts_voice.strip()

        next_asr_key = "" if req.clear_asr_key else vcfg.asr_api_key
        if not req.clear_asr_key and req.asr_api_key is not None and req.asr_api_key.strip():
            next_asr_key = req.asr_api_key.strip()

        next_tts_key = "" if req.clear_tts_key else vcfg.tts_api_key
        if not req.clear_tts_key and req.tts_api_key is not None and req.tts_api_key.strip():
            next_tts_key = req.tts_api_key.strip()

        if req.use_openbmb_key:
            acct = find_personal_openbmb_account(state.config.core.data_dir)
            if acct is None:
                return JSONResponse(
                    status_code=400,
                    content={"ok": False, "error": "openbmb_personal_key_not_found"},
                )
            next_tts_key = acct["api_key"]
            next_tts_url = acct["base_url"] or "https://api.modelbest.cn/v1"
            err_resp = _validate_http_url(next_tts_url, "tts_base_url")
            if err_resp is not None:
                return err_resp
            next_tts_model = "VoxCPM2"
            next_tts_provider = "openbmb_voxcpm"
        elif next_tts_provider == "openbmb_voxcpm":
            if not next_tts_url:
                next_tts_url = "https://api.modelbest.cn/v1"
            if next_tts_model in ("", "tts-1"):
                next_tts_model = "VoxCPM2"

        if next_tts_provider == "openbmb_voxcpm":
            if next_tts_voice.strip().lower() in _OPENAI_DEFAULT_VOICES:
                next_tts_voice = "default"
        elif next_tts_provider == "openai":
            explicit_custom = (
                req.tts_voice is not None
                and req.tts_voice.strip().lower() not in ("", "default")
            )
            if not explicit_custom and next_tts_voice.strip().lower() in ("", "default"):
                next_tts_voice = "alloy"

        prev_snapshot = {
            "asr_provider": vcfg.asr_provider,
            "asr_base_url": vcfg.asr_base_url,
            "asr_api_key": vcfg.asr_api_key,
            "asr_model": vcfg.asr_model,
            "tts_provider": vcfg.tts_provider,
            "tts_base_url": vcfg.tts_base_url,
            "tts_api_key": vcfg.tts_api_key,
            "tts_model": vcfg.tts_model,
            "tts_voice": vcfg.tts_voice,
            "trigger": vcfg.trigger,
        }

        vcfg.asr_provider = next_asr_provider
        vcfg.asr_base_url = next_asr_url
        vcfg.asr_api_key = next_asr_key
        vcfg.asr_model = next_asr_model
        vcfg.tts_provider = next_tts_provider
        vcfg.tts_base_url = next_tts_url
        vcfg.tts_api_key = next_tts_key
        vcfg.tts_model = next_tts_model
        vcfg.tts_voice = next_tts_voice
        vcfg.trigger = next_trigger

        try:
            if hasattr(state.voice, "update_config"):
                await asyncio.to_thread(state.voice.update_config, vcfg)
            else:
                await asyncio.to_thread(state.voice.set_providers, vcfg.asr_provider, vcfg.tts_provider)
                state.voice.set_trigger(vcfg.trigger)
        except ValueError as exc:
            for k, val in prev_snapshot.items():
                setattr(vcfg, k, val)
            return JSONResponse(status_code=400, content={"ok": False, "error": str(exc)})
        except Exception as exc:
            for k, val in prev_snapshot.items():
                setattr(vcfg, k, val)
            return JSONResponse(status_code=500, content={"ok": False, "error": str(exc)})

        if state.config.core.data_dir:
            save_voice_override(
                state.config.core.data_dir,
                {
                    "asr_provider": vcfg.asr_provider,
                    "asr_base_url": vcfg.asr_base_url,
                    "asr_api_key": vcfg.asr_api_key,
                    "asr_model": vcfg.asr_model,
                    "tts_provider": vcfg.tts_provider,
                    "tts_base_url": vcfg.tts_base_url,
                    "tts_api_key": vcfg.tts_api_key,
                    "tts_model": vcfg.tts_model,
                    "tts_voice": vcfg.tts_voice,
                    "trigger": vcfg.trigger,
                },
            )

        return JSONResponse(status_code=200, content=_serialize_voice_config(state))

    @app.get("/api/v1/config/provider")
    async def get_provider_config(request: Request) -> Response:
        return await _proxy_core_json(state, "GET", "/config/provider", request, timeout=5.0)

    @app.post("/api/v1/config/provider")
    async def post_provider_config(request: Request) -> Response:
        resp = await _proxy_core_json(state, "POST", "/config/provider", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.get("/api/v1/accounts")
    async def get_accounts(request: Request) -> Response:
        return await _proxy_core_json(state, "GET", "/accounts", request, timeout=5.0)

    @app.post("/api/v1/accounts")
    async def post_accounts(request: Request) -> Response:
        resp = await _proxy_core_json(state, "POST", "/accounts", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.post("/api/v1/accounts/import")
    async def post_accounts_import(request: Request) -> Response:
        resp = await _proxy_core_json(state, "POST", "/accounts/import", request, timeout=15.0)
        state.invalidate_health_cache()
        return resp

    @app.post("/api/v1/accounts/{account_id}/activate")
    async def post_account_activate(account_id: str, request: Request) -> Response:
        err_resp = _validate_path_segment(account_id, "account_id")
        if err_resp is not None:
            return err_resp
        resp = await _proxy_core_json(state, "POST", f"/accounts/{account_id}/activate", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.post("/api/v1/accounts/{account_id}/model")
    async def post_account_model(account_id: str, request: Request) -> Response:
        err_resp = _validate_path_segment(account_id, "account_id")
        if err_resp is not None:
            return err_resp
        resp = await _proxy_core_json(state, "POST", f"/accounts/{account_id}/model", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.patch("/api/v1/accounts/{account_id}/model")
    async def patch_account_model(account_id: str, request: Request) -> Response:
        err_resp = _validate_path_segment(account_id, "account_id")
        if err_resp is not None:
            return err_resp
        resp = await _proxy_core_json(state, "PATCH", f"/accounts/{account_id}/model", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.delete("/api/v1/accounts/{account_id}")
    async def delete_account(account_id: str, request: Request) -> Response:
        err_resp = _validate_path_segment(account_id, "account_id")
        if err_resp is not None:
            return err_resp
        resp = await _proxy_core_json(state, "DELETE", f"/accounts/{account_id}", request, timeout=5.0)
        state.invalidate_health_cache()
        return resp

    @app.post("/api/v1/auth/start")
    async def post_auth_start(request: Request) -> Response:
        return await _proxy_core_json(state, "POST", "/auth/start", request, timeout=15.0)

    @app.get("/api/v1/auth/status")
    async def get_auth_status(request: Request) -> Response:
        return await _proxy_core_json(state, "GET", "/auth/status", request, timeout=5.0)

    @app.post("/api/v1/auth/code")
    async def post_auth_code(request: Request) -> Response:
        resp = await _proxy_core_json(state, "POST", "/auth/code", request, timeout=15.0)
        state.invalidate_health_cache()
        return resp

    @app.post("/api/v1/auth/cancel")
    async def post_auth_cancel(request: Request) -> Response:
        return await _proxy_core_json(state, "POST", "/auth/cancel", request, timeout=5.0)

    @app.post("/api/v1/auth/logout")
    async def post_auth_logout(request: Request) -> Response:
        resp = await _proxy_core_json(state, "POST", "/auth/logout", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.get("/api/v1/config/proxy")
    async def get_proxy_config(request: Request) -> Response:
        return await _proxy_core_json(state, "GET", "/config/proxy", request, timeout=5.0)

    @app.post("/api/v1/config/proxy")
    async def post_proxy_config(request: Request) -> Response:
        resp = await _proxy_core_json(state, "POST", "/config/proxy", request, timeout=10.0)
        state.invalidate_health_cache()
        return resp

    @app.get("/api/v1/auth/network-check")
    async def get_auth_network_check(request: Request) -> Response:
        return await _proxy_core_json(state, "GET", "/auth/network-check", request, timeout=15.0)

    @app.get("/api/v1/auth/map-binding")
    async def get_auth_map_binding(request: Request) -> Response:
        return await _proxy_core_json(state, "GET", "/auth/map-binding", request, timeout=10.0)

    @app.post("/api/v1/auth/map-binding/claim")
    async def post_auth_map_binding_claim(request: Request) -> Response:
        return await _proxy_core_json(state, "POST", "/auth/map-binding/claim", request, timeout=15.0)

    @app.get("/auth/go/{session_id}")
    async def get_auth_redirect(session_id: str) -> Response:
        err_resp = _validate_path_segment(session_id, "session_id")
        if err_resp is not None:
            return err_resp
        try:
            resp = await asyncio.to_thread(
                lambda: state._get_core_client().get(
                    f"{state.config.core_url}/auth/status",
                    timeout=5.0,
                )
            )
        except httpx.HTTPError as exc:
            return JSONResponse(status_code=503, content={"ok": False, "error": f"core_unreachable: {exc}"})
        except Exception as exc:
            return JSONResponse(status_code=500, content={"ok": False, "error": str(exc)})

        if resp.status_code >= 400:
            return JSONResponse(status_code=resp.status_code, content={"ok": False, "error": "auth_status_error"})

        try:
            data = resp.json() if resp.content else {}
        except Exception:
            return JSONResponse(status_code=502, content={"ok": False, "error": "invalid_core_response"})

        session_obj = data.get("session") if isinstance(data, dict) else None
        if not isinstance(session_obj, dict):
            return JSONResponse(status_code=404, content={"ok": False, "error": "auth_session_not_found"})

        active_id = str(session_obj.get("id") or "").strip()
        if not active_id or active_id != session_id:
            return JSONResponse(status_code=404, content={"ok": False, "error": "auth_session_mismatch"})

        verification_url = str(
            session_obj.get("verification_url")
            or data.get("verification_url")
            or ""
        ).strip()
        if not verification_url:
            return JSONResponse(status_code=404, content={"ok": False, "error": "verification_url_missing"})

        if any(ch.isspace() or ord(ch) < 32 for ch in verification_url):
            return JSONResponse(status_code=400, content={"ok": False, "error": "invalid_verification_url"})

        parsed = urllib.parse.urlparse(verification_url)
        if parsed.scheme != "https" or not parsed.netloc or not parsed.hostname:
            return JSONResponse(status_code=400, content={"ok": False, "error": "unsafe_verification_url"})

        return RedirectResponse(url=verification_url, status_code=302)

    @app.get("/api/v1/video/snapshot")
    def get_video_snapshot(format: Optional[str] = Query(default=None)) -> Response:
        try:
            frame = state.video.get_snapshot()
        except Exception as exc:
            raise HTTPException(status_code=503, detail=f"Video capture unavailable: {exc}") from exc

        if format == "json":
            return JSONResponse(
                content={
                    "image_b64": base64.b64encode(frame.jpeg).decode("ascii"),
                    "width": frame.width,
                    "height": frame.height,
                    "timestamp": frame.timestamp,
                    "source": frame.source,
                    "connection_epoch": frame.connection_epoch,
                    "baseline_complete": frame.baseline_complete,
                    "display_role": frame.display_role,
                }
            )

        headers = {
            "X-Frame-Width": str(frame.width),
            "X-Frame-Height": str(frame.height),
            "X-Frame-Timestamp": f"{frame.timestamp:.6f}",
            "X-Video-Source": frame.source,
            "X-Connection-Epoch": str(frame.connection_epoch),
            "X-Baseline-Complete": "true" if frame.baseline_complete else "false",
            "X-Display-Role": frame.display_role,
            "Cache-Control": "no-store",
        }
        return Response(content=frame.jpeg, media_type="image/jpeg", headers=headers)

    @app.get("/api/v1/video/stream")
    async def get_video_stream(
        request: Request,
        fps: float = Query(default=10.0, ge=1.0, le=15.0),
        max_frames: int = Query(default=0, ge=0),
    ) -> StreamingResponse:
        target_fps = min(10.0, max(1.0, float(fps)))
        interval = 1.0 / target_fps

        async def mjpeg_stream():
            count = 0
            try:
                while max_frames <= 0 or count < max_frames:
                    if await request.is_disconnected():
                        break
                    t0 = time.monotonic()
                    frame = await asyncio.to_thread(state.video.get_latest_frame, not state.video._running)
                    part = state.video.format_mjpeg_part(frame)
                    frame = None
                    yield part
                    part = None
                    count += 1
                    if count % 100 == 0:
                        gc.collect(0)
                    if max_frames > 0 and count >= max_frames:
                        break
                    elapsed = time.monotonic() - t0
                    if elapsed < interval:
                        await asyncio.sleep(interval - elapsed)
            finally:
                gc.collect(0)

        return StreamingResponse(
            mjpeg_stream(),
            media_type="multipart/x-mixed-replace; boundary=frame",
            headers={"Cache-Control": "no-store"},
        )

    @app.get("/api/v1/video/display-config")
    def get_video_display_config() -> JSONResponse:
        try:
            cfg = (
                state.video.get_display_config()
                if hasattr(state.video, "get_display_config")
                else {}
            )
            ptr = state.hid.get_pointer_mode() if hasattr(state.hid, "get_pointer_mode") else {"mode": "touchpad"}
            topo = str(cfg.get("topology") or getattr(state.video, "desired_topology", "clone") or "clone")
            return JSONResponse(
                status_code=200,
                content={
                    "ok": True,
                    "topology": topo,
                    "desired_topology": topo,
                    "config_seq": int(cfg.get("config_seq", 0) or 0),
                    "display_config": cfg,
                    "pointer_mode": ptr,
                },
            )
        except Exception as exc:
            return JSONResponse(status_code=503, content={"ok": False, "error": str(exc)})

    def _apply_video_display_config(body: dict[str, Any], *, require_topology: bool = False) -> JSONResponse:
        def _opt_strict_int(key: str) -> Optional[int]:
            if key not in body or body[key] is None:
                return None
            val = body[key]
            if isinstance(val, bool) or not isinstance(val, int):
                raise ValueError(f"{key} must be an integer")
            return val

        try:
            topo_raw = body.get("topology")
            if require_topology and topo_raw is None:
                raise ValueError("topology is required ('clone', 'extend', or 'internal')")
            width = _opt_strict_int("width")
            height = _opt_strict_int("height")
            refresh_hz = _opt_strict_int("refresh_hz")
            smw = _opt_strict_int("stream_max_width")
            smh = _opt_strict_int("stream_max_height")
            mhz = _opt_strict_int("max_refresh_hz")

            if not hasattr(state.video, "set_display_config"):
                raise RuntimeError("video display_config negotiation not supported")
            cfg = state.video.set_display_config(
                width=width,
                height=height,
                refresh_hz=refresh_hz,
                topology=topo_raw,
                stream_max_width=smw,
                stream_max_height=smh,
                max_refresh_hz=mhz,
            )
            eff_topo = str(cfg.get("topology") or getattr(state.video, "desired_topology", "clone") or "clone")
            ptr = (
                state.hid.sync_topology(eff_topo, display_config=cfg)
                if hasattr(state.hid, "sync_topology")
                else (state.hid.get_pointer_mode() if hasattr(state.hid, "get_pointer_mode") else {"mode": "touchpad"})
            )
            return JSONResponse(
                status_code=200,
                content={
                    "ok": True,
                    "topology": eff_topo,
                    "desired_topology": eff_topo,
                    "config_seq": int(cfg.get("config_seq", 0) or 0),
                    "display_config": cfg,
                    "pointer_mode": ptr,
                },
            )
        except ValueError as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": str(exc)})
        except Exception as exc:
            return JSONResponse(status_code=503, content={"ok": False, "error": str(exc)})

    @app.post("/api/v1/video/display-config")
    async def post_video_display_config(request: Request) -> JSONResponse:
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(status_code=413, content={"ok": False, "error": "request_body_too_large"})
        try:
            body = json.loads(raw_body)
        except Exception as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_json: {exc}"})
        if not isinstance(body, dict):
            return JSONResponse(status_code=400, content={"ok": False, "error": "payload_must_be_object"})
        return _apply_video_display_config(body, require_topology=False)

    @app.post("/api/v1/video/topology")
    async def post_video_topology(request: Request) -> JSONResponse:
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(status_code=413, content={"ok": False, "error": "request_body_too_large"})
        try:
            body = json.loads(raw_body)
        except Exception as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_json: {exc}"})
        if not isinstance(body, dict):
            return JSONResponse(status_code=400, content={"ok": False, "error": "payload_must_be_object"})
        return _apply_video_display_config(body, require_topology=True)

    @app.post("/api/v1/video/push")
    async def post_video_push(request: Request) -> JSONResponse:
        if getattr(state.config.video, "native_usb_kvm", True):
            return JSONResponse(
                status_code=403,
                content={"ok": False, "error": "network_video_push_disabled_in_native_usb_kvm"},
            )
        content_type = request.headers.get("content-type", "").split(";", 1)[0].strip().lower()
        if content_type and content_type not in ("image/jpeg", "image/jpg"):
            return JSONResponse(
                status_code=415,
                content={"ok": False, "error": "unsupported_media_type"},
            )
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(
                status_code=413,
                content={"ok": False, "error": "request_body_too_large"},
            )
        if not raw_body:
            return JSONResponse(
                status_code=400,
                content={"ok": False, "error": "empty_frame"},
            )

        def _parse_dim(header_name: str) -> int:
            raw_val = request.headers.get(header_name, "").strip()
            if not raw_val:
                return 0
            val = int(raw_val)
            if val < 1 or val > 4096:
                raise ValueError(f"{header_name} out of range (1..4096)")
            return val

        try:
            width = _parse_dim("x-frame-width")
            height = _parse_dim("x-frame-height")
        except ValueError as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": str(exc)})

        virtual_raw = request.headers.get("x-display-virtual", "").strip().lower()
        virtual = virtual_raw in ("1", "true", "yes", "on")

        try:
            seq, w, h = state.video.push_usb_display_frame(
                raw_body,
                width=width,
                height=height,
                virtual_display=virtual,
            )
            return JSONResponse(
                status_code=200,
                content={"ok": True, "seq": seq, "width": w, "height": h},
            )
        except ValueError as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": str(exc)})
        except RuntimeError as exc:
            return JSONResponse(status_code=503, content={"ok": False, "error": str(exc)})

    @app.post("/api/v1/hid/action")
    async def post_hid_action(request: Request) -> JSONResponse:
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(status_code=413, content={"ok": False, "error": "request_body_too_large"})
        try:
            payload = json.loads(raw_body)
        except Exception as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_json: {exc}"})

        if not isinstance(payload, dict):
            return JSONResponse(status_code=400, content={"ok": False, "error": "payload_must_be_object"})

        action = str(payload.get("action", "")).strip().lower()
        if action == "mouse_button":
            if "down" not in payload or not isinstance(payload["down"], bool):
                return JSONResponse(
                    status_code=400,
                    content={"ok": False, "error": "mouse_button requires strict boolean 'down'"},
                )

        if action != "release_all":
            if state.estop.is_active():
                return JSONResponse(status_code=423, content={"ok": False, "error": "estop_active"})
            if hasattr(state.video, "hid_ready_check"):
                ready, reason = state.video.hid_ready_check()
                if not ready:
                    return JSONResponse(status_code=409, content={"ok": False, "error": reason})

        try:
            result = state.hid.execute(payload)
            return JSONResponse(status_code=200, content=result)
        except EStopActiveError:
            return JSONResponse(status_code=423, content={"ok": False, "error": "estop_active"})
        except (KeyError, ValueError, TypeError, NotImplementedError) as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": str(exc)})
        except Exception as exc:
            logger.warning("HID action error: %s", exc)
            return JSONResponse(status_code=500, content={"ok": False, "error": str(exc)})

    @app.post("/api/v1/hid/viewport")
    async def post_hid_viewport(request: Request) -> JSONResponse:
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(status_code=413, content={"ok": False, "error": "request_body_too_large"})
        try:
            payload = json.loads(raw_body)
        except Exception as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": f"invalid_json: {exc}"})

        if not isinstance(payload, dict):
            return JSONResponse(status_code=400, content={"ok": False, "error": "payload_must_be_object"})

        reset_val = payload.get("reset")
        if reset_val is True:
            viewport = state.hid.reset_viewport()
            return JSONResponse(status_code=200, content={"ok": True, "viewport": viewport})
        if reset_val is not None and not isinstance(reset_val, bool):
            return JSONResponse(status_code=400, content={"ok": False, "error": "reset must be a boolean"})

        for required_key in ("x", "y", "w", "h"):
            if required_key not in payload:
                return JSONResponse(
                    status_code=400,
                    content={"ok": False, "error": f"missing_field: {required_key}"},
                )

        try:
            viewport = state.hid.set_viewport(
                payload["x"],
                payload["y"],
                payload["w"],
                payload["h"],
                monitor_name=payload.get("monitor_name", ""),
            )
            return JSONResponse(status_code=200, content={"ok": True, "viewport": viewport})
        except (KeyError, ValueError, TypeError) as exc:
            return JSONResponse(status_code=400, content={"ok": False, "error": str(exc)})

    @app.post("/api/v1/mode")
    def post_mode(req: ModeUpdateRequest) -> dict[str, Any]:
        if req.mode is not None:
            state.mode = req.mode
        if req.video_source:
            if req.video_source == "builtin_cam":
                raise HTTPException(status_code=400, detail="Camera screen capture (builtin_cam) is disabled for KVM")
            if req.video_source == "usb_display" and getattr(state.config.video, "native_usb_kvm", True):
                raise HTTPException(status_code=400, detail="Network usb_display is disabled in native USB KVM mode")
            try:
                state.video.set_source(req.video_source)
            except ValueError as exc:
                raise HTTPException(status_code=400, detail=str(exc)) from exc
            except RuntimeError as exc:
                raise HTTPException(status_code=409, detail=str(exc)) from exc
        if req.hid_backend:
            try:
                state.hid.set_backend(req.hid_backend)
            except ValueError as exc:
                raise HTTPException(status_code=400, detail=str(exc)) from exc
            except RuntimeError as exc:
                raise HTTPException(status_code=409, detail=str(exc)) from exc
        return {
            "ok": True,
            "mode": state.mode,
            "video_source": state.video.current_source(),
            "hid_backend": state.hid.current_backend(),
        }

    @app.post("/api/v1/estop")
    def post_estop(req: EStopRequest) -> dict[str, Any]:
        target_active = True if req.active is None else bool(req.active)
        reason = req.reason or ("api_lock" if req.active is None else "")
        if state.core_transport is not None:
            state.estop.set_active(target_active, reason=reason, forward_to_core=False)
            try:
                state._get_core_client().post(
                    f"{state.config.core_url}/estop",
                    json={"active": target_active, "reason": reason},
                    timeout=1.0,
                )
            except Exception:
                pass
        else:
            state.estop.set_active(target_active, reason=reason, forward_to_core=True)
        return {"ok": True, "estop": state.estop.is_active()}

    @app.post("/api/v1/voice/speak")
    def post_voice_speak(req: VoiceSpeakRequest) -> dict[str, Any]:
        sentences = state.voice.speak(req.text, interrupt=req.interrupt)
        return {"ok": True, "sentences": len(sentences)}

    @app.post("/api/v1/chat/send")
    def post_chat_send(req: ChatSendRequest) -> JSONResponse:
        try:
            session_id = state.ensure_session(req.session_id)
            body: dict[str, Any] = {
                "content": req.text,
                "source": req.source,
            }
            if req.image_b64:
                body["image_b64"] = req.image_b64
            resp = state._get_core_client().post(
                f"{state.config.core_url}/sessions/{session_id}/messages",
                json=body,
                timeout=10.0,
            )
            if resp.status_code >= 400:
                return JSONResponse(
                    status_code=resp.status_code,
                    content={"ok": False, "error": resp.text, "session_id": session_id},
                )
            data = resp.json() if resp.content else {}
            return JSONResponse(
                status_code=200,
                content={
                    "ok": True,
                    "session_id": data.get("session_id", session_id),
                    "run_id": data.get("run_id", ""),
                },
            )
        except httpx.HTTPError as exc:
            return JSONResponse(status_code=503, content={"ok": False, "error": f"core_unreachable: {exc}"})
        except Exception as exc:
            return JSONResponse(status_code=500, content={"ok": False, "error": str(exc)})

    @app.post("/api/v1/permissions/{perm_id}")
    def post_permission(perm_id: str, req: PermissionDecisionRequest) -> JSONResponse:
        try:
            resp = state._get_core_client().post(
                f"{state.config.core_url}/permissions/{perm_id}",
                json={"approved": req.approved, "reason": req.reason},
                timeout=5.0,
            )
            if resp.status_code >= 400:
                return JSONResponse(status_code=resp.status_code, content={"ok": False, "error": resp.text})
            return JSONResponse(status_code=200, content={"ok": True})
        except httpx.HTTPError as exc:
            return JSONResponse(status_code=503, content={"ok": False, "error": f"core_unreachable: {exc}"})

    @app.get("/api/v1/chat/events")
    async def get_chat_events(request: Request) -> StreamingResponse:
        async def event_stream():
            url = f"{state.config.core_url}/events"
            try:
                async with httpx.AsyncClient(
                    timeout=httpx.Timeout(connect=3.0, read=None, write=5.0, pool=5.0),
                    transport=state.core_async_transport,
                ) as client:
                    async with client.stream("GET", url) as resp:
                        if resp.status_code != 200:
                            yield f"event: error\ndata: {{\"error\":\"core_status_{resp.status_code}\"}}\n\n"
                            return
                        async for chunk in resp.aiter_bytes():
                            if await request.is_disconnected():
                                break
                            if chunk:
                                yield chunk
            except asyncio.CancelledError:
                return
            except Exception as exc:
                yield f"event: core.offline\ndata: {{\"reason\":{json_escape(str(exc))}}}\n\n"

        return StreamingResponse(
            event_stream(),
            media_type="text/event-stream",
            headers={
                "Cache-Control": "no-cache",
                "Connection": "keep-alive",
                "X-Accel-Buffering": "no",
            },
        )

    @app.post("/mcp")
    async def post_mcp(request: Request) -> Response:
        try:
            raw_body = await request.body()
        except _BodyTooLargeError:
            raise
        if len(raw_body) > _MAX_REQUEST_BODY_BYTES:
            return JSONResponse(status_code=413, content={"ok": False, "error": "request_body_too_large"})

        try:
            payload = json.loads(raw_body) if raw_body else None
        except Exception as exc:
            return JSONResponse(
                status_code=200,
                content={"jsonrpc": "2.0", "id": None, "error": {"code": -32700, "message": f"Parse error: {exc}"}},
            )

        if not isinstance(payload, dict):
            return JSONResponse(
                status_code=200,
                content={"jsonrpc": "2.0", "id": None, "error": {"code": -32600, "message": "Invalid Request"}},
            )

        req_id = payload.get("id")
        method = payload.get("method")

        if method == "notifications/initialized" or (
            "id" not in payload and isinstance(method, str) and method.startswith("notifications/")
        ):
            return Response(status_code=202)

        if not isinstance(method, str) or not method:
            return _mcp_error(req_id, -32600, "Invalid Request: missing method")

        params = payload.get("params")
        if params is None:
            params = {}
        if not isinstance(params, dict):
            return _mcp_error(req_id, -32602, "Invalid params: expected object")

        if method == "initialize":
            proto = params.get("protocolVersion")
            version = proto.strip() if isinstance(proto, str) and proto.strip() else "2024-11-05"
            return _mcp_ok(
                req_id,
                {
                    "protocolVersion": version,
                    "capabilities": {"tools": {}},
                    "serverInfo": {"name": "pinea-hw", "version": "0.1.0"},
                },
            )

        if method == "tools/list":
            return _mcp_ok(req_id, {"tools": _MCP_TOOLS})

        if method == "tools/call":
            tool_name = params.get("name")
            if not isinstance(tool_name, str) or not tool_name.strip():
                return _mcp_error(req_id, -32602, "Invalid params: missing tool name")
            arguments = params.get("arguments")
            if arguments is None:
                arguments = {}
            if not isinstance(arguments, dict):
                return _mcp_error(req_id, -32602, "Invalid params: arguments must be an object")
            return await _handle_mcp_tool_call(state, req_id, tool_name.strip(), arguments)

        return _mcp_error(req_id, -32601, f"Method not found: {method}")

    return app


_MCP_TOOLS: list[dict[str, Any]] = [
    {
        "name": "capture_screen",
        "description": "Capture a JPEG frame from the active video source.",
        "inputSchema": {
            "type": "object",
            "properties": {},
        },
    },
    {
        "name": "hid_action",
        "description": (
            "Execute a keyboard or mouse HID action on the target host. "
            "Mouse coordinates x, y, x1, y1, x2, y2 are normalized 0..1000. "
            "action='type' is ASCII-only (never pass non-ASCII/Chinese text such as '微信'). "
            "Always call capture_screen first before hid_action and verify with capture_screen after typing or launching. "
            "If the target window/editor is already visible on screen, click directly inside it (wait_ms=250) and type; do not press meta+space to re-open it. "
            "To launch a macOS app not visible on screen: "
            "1) focus Finder globally with hotkey([\"meta\", \"alt\", \"space\"], wait_ms=500) (Cmd+Opt+Space) and do not type into the \"正在搜索\" / Finder Search bar; "
            "2) press hotkey([\"meta\", \"shift\", \"g\"], wait_ms=400) (Cmd+Shift+G), type the ASCII path (e.g., /Applications/WeChat.app or /Applications/<App>.app), press hotkey([\"enter\"], wait_ms=500), then hotkey([\"meta\", \"o\"], wait_ms=3000) (Cmd+O) and call capture_screen once; if the launched app window (such as 微信/WeChat), the top-left menu bar app name, or a bouncing/running-dot icon in the bottom Dock (with Finder unfocused) appears, stop immediately and report completion — never send meta+h after Cmd+O (it hides the newly launched app), never click inside WeChat, and never click or double-click Finder /Applications icons again after Cmd+O; "
            "3) only if the exact .app path is unknown, press hotkey([\"meta\", \"shift\", \"a\"], wait_ms=600) in Finder to browse /Applications, scroll (action=\"scroll\", dy=-10, wait_ms=350) + capture_screen until visible, then double_click (wait_ms=800). "
            "Never click Dock Messages/信息 or Mail/邮件 for WeChat/微信, never repeat the exact same click coordinates more than twice if the screen did not change, and note hotkey([\"meta\", \"space\"]) may open Siri instead of Spotlight on some Macs (check capture_screen after any shortcut). "
            "If capture_screen after typing shows a Chinese Pinyin IME candidate bar or wrong auto-committed word (such as pineapple), press hotkey([\"ctrl\", \"space\"], wait_ms=250) to switch to ABC English, clear (meta+a then backspace), and retype cleanly. "
            "For Windows Start menu, use hotkey([\"meta\"])."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "description": "HID action: move_abs, move_rel, click, double_click, drag, scroll, type, hotkey, mouse_button, release_all",
                },
                "x": {"type": "number", "description": "Normalized X coordinate (0-1000)"},
                "y": {"type": "number", "description": "Normalized Y coordinate (0-1000)"},
                "x1": {"type": "number", "description": "Drag start X (0-1000)"},
                "y1": {"type": "number", "description": "Drag start Y (0-1000)"},
                "x2": {"type": "number", "description": "Drag end X (0-1000)"},
                "y2": {"type": "number", "description": "Drag end Y (0-1000)"},
                "dx": {"type": "number", "description": "Relative X delta or horizontal scroll"},
                "dy": {"type": "number", "description": "Relative Y delta or vertical scroll"},
                "button": {"type": "string", "description": "Mouse button: left, right, middle"},
                "down": {"type": "boolean", "description": "Strict boolean press (true) or release (false) for mouse_button"},
                "text": {"type": "string", "description": "Text to type"},
                "keys": {"type": "array", "items": {"type": "string"}, "description": "Hotkey key sequence"},
                "actions": {"type": "array", "items": {"type": "object"}, "description": "Batch sequence of 1-10 HID/wait steps when action='sequence'"},
                "steps": {"type": "integer", "description": "Drag interpolation steps"},
                "wait_ms": {
                    "type": "integer",
                    "description": "Optional post-action wait in ms (0-3000), e.g. 400 after opening Spotlight",
                },
            },
            "required": ["action"],
        },
    },
    {
        "name": "speak",
        "description": "Speak text aloud via the device voice pipeline.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "text": {"type": "string", "description": "Text to speak"},
                "interrupt": {"type": "boolean", "description": "Interrupt ongoing playback"},
            },
            "required": ["text"],
        },
    },
    {
        "name": "estop",
        "description": "Engage or explicitly set hardware emergency stop (E-Stop) state. Omitting 'active' always engages E-Stop lock.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "active": {"type": "boolean", "description": "Set E-Stop active (true) or cleared (false); omit to engage E-Stop lock"},
                "reason": {"type": "string", "description": "Optional reason for E-Stop change"},
            },
        },
    },
]


def _mcp_ok(req_id: Any, result: dict[str, Any]) -> JSONResponse:
    return JSONResponse(status_code=200, content={"jsonrpc": "2.0", "id": req_id, "result": result})


def _mcp_error(req_id: Any, code: int, message: str) -> JSONResponse:
    return JSONResponse(
        status_code=200,
        content={"jsonrpc": "2.0", "id": req_id, "error": {"code": code, "message": message}},
    )


async def _handle_mcp_tool_call(
    state: GatewayState,
    req_id: Any,
    tool_name: str,
    arguments: dict[str, Any],
) -> JSONResponse:
    if tool_name == "capture_screen":
        try:
            frame = await asyncio.to_thread(state.video.get_snapshot)
        except Exception as exc:
            return _mcp_ok(
                req_id,
                {"content": [{"type": "text", "text": f"capture_screen failed: {exc}"}], "isError": True},
            )
        b64 = base64.b64encode(frame.jpeg).decode("ascii")
        return _mcp_ok(
            req_id,
            {
                "content": [
                    {"type": "text", "text": f"Captured {frame.width}x{frame.height} from {frame.source}"},
                    {"type": "image", "data": b64, "mimeType": "image/jpeg"},
                ],
                "isError": False,
            },
        )

    if tool_name == "hid_action":
        if state.estop.is_active():
            return _mcp_ok(
                req_id,
                {"content": [{"type": "text", "text": "HID action blocked: estop_active"}], "isError": True},
            )
        action = arguments.get("action")
        if not isinstance(action, str) or not action.strip():
            return _mcp_error(req_id, -32602, "Invalid params: hid_action requires non-empty action")
        action_name = action.strip()
        action_lower = action_name.lower()
        if action_lower == "mouse_button":
            if "down" not in arguments or not isinstance(arguments["down"], bool):
                return _mcp_error(
                    req_id,
                    -32602,
                    "Invalid hid_action params: mouse_button requires strict boolean 'down'",
                )
        if action_lower != "release_all" and hasattr(state.video, "hid_ready_check"):
            ready, reason = state.video.hid_ready_check()
            if not ready:
                return _mcp_ok(
                    req_id,
                    {"content": [{"type": "text", "text": f"HID action blocked: {reason}"}], "isError": True},
                )
        hid_payload: dict[str, Any] = {"action": action_name}
        for key in ("x", "y", "x1", "y1", "x2", "y2", "dx", "dy", "button", "down", "text", "keys", "steps", "wait_ms", "actions"):
            if key in arguments and arguments[key] is not None:
                hid_payload[key] = arguments[key]
        try:
            result = await asyncio.to_thread(state.hid.execute, hid_payload)
        except EStopActiveError:
            return _mcp_ok(
                req_id,
                {"content": [{"type": "text", "text": "HID action blocked: estop_active"}], "isError": True},
            )
        except (KeyError, ValueError, TypeError) as exc:
            msg_low = str(exc).lower()
            if "only supports ascii" in msg_low or "non-ascii" in msg_low:
                return _mcp_ok(
                    req_id,
                    {
                        "content": [
                            {
                                "type": "text",
                                "text": (
                                    f"HID type error: {exc}. "
                                    "Use ASCII/English/Pinyin (e.g. 'WeChat' or 'weixin') "
                                    "or click/double_click the visible icon on screen."
                                ),
                            }
                        ],
                        "isError": True,
                    },
                )
            if "out of range" in msg_low:
                return _mcp_ok(
                    req_id,
                    {
                        "content": [
                            {
                                "type": "text",
                                "text": (
                                    f"Invalid hid_action coordinate: {exc}. "
                                    "All x/y coordinates MUST be normalized 0..1000 "
                                    "(0=left/top, 1000=right/bottom), NOT raw pixels."
                                ),
                            }
                        ],
                        "isError": True,
                    },
                )
            return _mcp_error(req_id, -32602, f"Invalid hid_action params: {exc}")
        except NotImplementedError as exc:
            return _mcp_ok(
                req_id,
                {"content": [{"type": "text", "text": f"HID action unsupported: {exc}"}], "isError": True},
            )
        except Exception as exc:
            return _mcp_ok(
                req_id,
                {"content": [{"type": "text", "text": f"HID action failed: {exc}"}], "isError": True},
            )
        return _mcp_ok(
            req_id,
            {"content": [{"type": "text", "text": json.dumps(result)}], "isError": False},
        )

    if tool_name == "speak":
        text = arguments.get("text")
        if not isinstance(text, str) or not text.strip():
            return _mcp_error(req_id, -32602, "Invalid params: speak requires non-empty text")
        interrupt = arguments.get("interrupt", True)
        if not isinstance(interrupt, bool):
            return _mcp_error(req_id, -32602, "Invalid params: interrupt must be boolean")
        try:
            sentences = await asyncio.to_thread(state.voice.speak, text, interrupt)
        except Exception as exc:
            return _mcp_ok(
                req_id,
                {"content": [{"type": "text", "text": f"speak failed: {exc}"}], "isError": True},
            )
        return _mcp_ok(
            req_id,
            {"content": [{"type": "text", "text": f"Queued {len(sentences)} sentence(s)"}], "isError": False},
        )

    if tool_name == "estop":
        active_arg = arguments.get("active")
        if active_arg is not None and not isinstance(active_arg, bool):
            return _mcp_error(req_id, -32602, "Invalid params: active must be boolean")
        reason = str(arguments.get("reason") or ("mcp_set" if active_arg is not None else "mcp_lock"))
        target_active = True if active_arg is None else active_arg
        if state.core_transport is not None:
            new_active = state.estop.set_active(target_active, reason=reason, forward_to_core=False)
            try:
                await asyncio.to_thread(
                    lambda: state._get_core_client().post(
                        f"{state.config.core_url}/estop",
                        json={"active": new_active, "reason": reason},
                        timeout=1.0,
                    )
                )
            except Exception:
                pass
        else:
            new_active = await asyncio.to_thread(
                lambda: state.estop.set_active(target_active, reason=reason, forward_to_core=True)
            )
        return _mcp_ok(
            req_id,
            {"content": [{"type": "text", "text": json.dumps({"ok": True, "estop": new_active})}], "isError": False},
        )

    return _mcp_error(req_id, -32602, f"Unknown tool: {tool_name}")


def json_escape(val: str) -> str:
    import json

    return json.dumps(val)


class GatewayServer:
    """Background Uvicorn server wrapper for running FastAPI gateway inside device-app."""

    def __init__(
        self,
        app: FastAPI,
        host: str = "0.0.0.0",
        port: int = 8080,
        log_level: str = "warning",
    ) -> None:
        self.app = app
        self.host = host
        self.port = int(port)
        self._log_level = log_level
        self._server: Optional[uvicorn.Server] = None
        self._thread: Optional[threading.Thread] = None

    @property
    def url(self) -> str:
        host = "127.0.0.1" if self.host in ("0.0.0.0", "::", "") else self.host
        return f"http://{host}:{self.port}"

    def start(self) -> None:
        if self._thread is not None and self._thread.is_alive():
            return
        uv_config = uvicorn.Config(
            self.app,
            host=self.host,
            port=self.port,
            log_level=self._log_level,
            access_log=False,
        )
        self._server = uvicorn.Server(uv_config)
        self._thread = threading.Thread(target=self._server.run, name="pinea-gateway", daemon=True)
        self._thread.start()

    def stop(self, timeout: float = 3.0) -> None:
        if self._server is not None:
            self._server.should_exit = True
        if self._thread is not None and self._thread.is_alive():
            self._thread.join(timeout=timeout)
        self._thread = None
        pinea_state = getattr(self.app.state, "pinea", None)
        if pinea_state is not None and hasattr(pinea_state, "close"):
            pinea_state.close()
