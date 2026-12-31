"""Configuration schema and YAML loader for PineaCAM device runtime."""

from __future__ import annotations

import json
import os
import re
import tempfile
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

_ENV_PATTERN = re.compile(r"\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-(.*?))?\}")


def expand_env_vars(value: Any) -> Any:
    """Recursively expand ${VAR} and ${VAR:-default} placeholders in strings."""
    if isinstance(value, str):
        def _replace(match: re.Match[str]) -> str:
            var_name = match.group(1)
            default = match.group(2)
            env_val = os.environ.get(var_name)
            if env_val is not None and env_val != "":
                return env_val
            return default if default is not None else ""

        return _ENV_PATTERN.sub(_replace, value)
    if isinstance(value, dict):
        return {k: expand_env_vars(v) for k, v in value.items()}
    if isinstance(value, list):
        return [expand_env_vars(v) for v in value]
    return value


@dataclass
class LLMConfig:
    provider: str = "openai"
    base_url: str = "https://api.openai.com/v1"
    api_key: str = ""
    model: str = "gpt-4o-mini"
    max_context_messages: int = 24


@dataclass
class VoiceConfig:
    asr_provider: str = "sensevoice_npu"
    asr_base_url: str = ""
    asr_url: str = ""
    asr_api_key: str = ""
    asr_model: str = "whisper-1"
    tts_provider: str = "melotts_npu"
    tts_base_url: str = ""
    tts_url: str = ""
    tts_api_key: str = ""
    tts_model: str = "tts-1"
    tts_voice: str = "alloy"
    trigger: str = "ptt"
    echo_tail_ms: int = 250
    vad_rms_threshold: float = 500.0
    sample_rate: int = 16000
    sensevoice_model: str = "/root/models/sensevoice-maixcam2/model.mud"
    melotts_model: str = "/root/models/melotts/melotts-zh.mud"

    @property
    def effective_asr_url(self) -> str:
        return self.asr_base_url or self.asr_url

    @property
    def effective_tts_url(self) -> str:
        return self.tts_base_url or self.tts_url


@dataclass
class VideoConfig:
    preferred_source: str = "auto"
    native_usb_kvm: bool = True
    width: int = 1280
    height: int = 720
    jpeg_quality: int = 75
    fps: int = 10
    uvc_device: str = ""
    gud_url: str = "http://127.0.0.1:4097"
    usb_display_port: int = 8081
    usb_display_timeout_s: float = 5.0
    adb_serial: str = ""
    adb_display_id: int = 0


@dataclass
class HIDConfig:
    preferred_backend: str = "auto"
    serial_ports: list[str] = field(default_factory=lambda: ["/dev/ttyACM0", "/dev/ttyUSB0"])
    baudrate: int = 115200
    uart_protocol: str = "auto"
    watchdog_ms: int = 1500
    adb_serial: str = ""
    adb_display_id: int = 0


@dataclass
class SafetyConfig:
    estop_default: bool = False
    blocked_bash_patterns: list[str] = field(
        default_factory=lambda: [
            r"rm\s+-rf\s+/\*",
            r"rm\s+-rf\s+/",
            r"mkfs",
            r"dd\s+if=",
            r":\(\)\s*\{",
            r"shutdown",
            r"reboot",
        ]
    )
    confirm_high_risk: bool = True


@dataclass
class CoreConfig:
    listen: str = "127.0.0.1:4096"
    data_dir: str = "/tmp/pinea_agent_data"
    hw_url: str = "http://127.0.0.1:8080"
    gateway_host: str = "0.0.0.0"
    gateway_port: int = 8080


@dataclass
class Config:
    llm: LLMConfig = field(default_factory=LLMConfig)
    voice: VoiceConfig = field(default_factory=VoiceConfig)
    video: VideoConfig = field(default_factory=VideoConfig)
    hid: HIDConfig = field(default_factory=HIDConfig)
    safety: SafetyConfig = field(default_factory=SafetyConfig)
    core: CoreConfig = field(default_factory=CoreConfig)
    adb_serial: str = ""
    adb_display_id: int = 0
    mock: bool = False
    loaded_path: str | None = None

    def sync_adb_target(self) -> tuple[str, int]:
        """Synchronize shared wired adb_serial and adb_display_id across video and HID configs."""
        candidates = [
            s.strip()
            for s in (self.adb_serial, self.video.adb_serial, self.hid.adb_serial)
            if isinstance(s, str) and s.strip()
        ]
        unique_serials = list(dict.fromkeys(candidates))
        if len(unique_serials) > 1:
            raise ValueError(f"Conflicting adb_serial across video/hid config: {unique_serials}")
        serial = unique_serials[0] if unique_serials else ""

        raw_ids = [int(self.adb_display_id), int(self.video.adb_display_id), int(self.hid.adb_display_id)]
        for did in raw_ids:
            if did < 0:
                raise ValueError(f"adb_display_id must be >= 0, got {did}")
        nonzero_ids = list(dict.fromkeys(d for d in raw_ids if d != 0))
        if len(nonzero_ids) > 1:
            raise ValueError(f"Conflicting adb_display_id across video/hid config: {nonzero_ids}")
        display_id = nonzero_ids[0] if nonzero_ids else 0

        self.adb_serial = serial
        self.video.adb_serial = serial
        self.hid.adb_serial = serial
        self.adb_display_id = display_id
        self.video.adb_display_id = display_id
        self.hid.adb_display_id = display_id
        return serial, display_id

    @property
    def core_url(self) -> str:
        listen = self.core.listen.strip()
        if listen.startswith("http://") or listen.startswith("https://"):
            return listen.rstrip("/")
        if listen.startswith(":"):
            return f"http://127.0.0.1{listen}"
        host, _, port = listen.partition(":")
        if host in ("", "0.0.0.0", "::"):
            host = "127.0.0.1"
        return f"http://{host}:{port or '4096'}"


def _merge_dataclass(instance: Any, data: dict[str, Any] | None) -> None:
    if not isinstance(data, dict):
        return
    for key, val in data.items():
        if hasattr(instance, key) and val is not None:
            setattr(instance, key, val)


def load_config(path: str | Path | None = None, *, mock: bool = False) -> Config:
    """Load configuration from YAML file with ${ENV} expansion and defaults."""
    cfg = Config(mock=mock)
    candidate_paths: list[Path] = []
    if path is not None:
        candidate_paths.append(Path(path))
    else:
        env_path = os.environ.get("PINEA_CONFIG")
        if env_path:
            candidate_paths.append(Path(env_path))
        candidate_paths.extend(
            [
                Path("/maixapp/apps/pinea_agent/pinea-agent.yaml"),
                Path(os.path.expanduser("~/.pinea/pinea-agent.yaml")),
                Path("/root/.pinea/pinea-agent.yaml"),
                Path("configs/pinea-agent.yaml"),
                Path("configs/pinea-agent.example.yaml"),
            ]
        )

    raw: dict[str, Any] = {}
    for p in candidate_paths:
        try:
            exists = p.is_file()
        except OSError:
            exists = False
        if exists:
            cfg.loaded_path = str(p.resolve())
            loaded = yaml.safe_load(p.read_text(encoding="utf-8"))
            if isinstance(loaded, dict):
                raw = expand_env_vars(loaded)
            break

    _merge_dataclass(cfg.llm, raw.get("llm"))
    _merge_dataclass(cfg.voice, raw.get("voice"))
    _merge_dataclass(cfg.video, raw.get("video"))
    _merge_dataclass(cfg.hid, raw.get("hid"))
    _merge_dataclass(cfg.safety, raw.get("safety"))
    _merge_dataclass(cfg.core, raw.get("core"))

    if "adb_serial" in raw and raw["adb_serial"] is not None:
        cfg.adb_serial = str(raw["adb_serial"]).strip()
    if "adb_display_id" in raw and raw["adb_display_id"] is not None:
        cfg.adb_display_id = int(raw["adb_display_id"])
    adb_section = raw.get("adb")
    if isinstance(adb_section, dict):
        if adb_section.get("serial") is not None and not cfg.adb_serial:
            cfg.adb_serial = str(adb_section["serial"]).strip()
        if adb_section.get("adb_serial") is not None and not cfg.adb_serial:
            cfg.adb_serial = str(adb_section["adb_serial"]).strip()
        if adb_section.get("display_id") is not None and cfg.adb_display_id == 0:
            cfg.adb_display_id = int(adb_section["display_id"])
        if adb_section.get("adb_display_id") is not None and cfg.adb_display_id == 0:
            cfg.adb_display_id = int(adb_section["adb_display_id"])
    cfg.sync_adb_target()

    if mock:
        cfg.mock = True
        if cfg.video.preferred_source == "auto":
            cfg.video.preferred_source = "mock"
        if cfg.hid.preferred_backend == "auto":
            cfg.hid.preferred_backend = "mock"
        cfg.voice.asr_provider = "mock"
        cfg.voice.tts_provider = "mock"

    return cfg


def find_personal_openbmb_account(data_dir: str) -> dict[str, str] | None:
    """Find a personal OpenBMB account with a non-map_device API key in accounts.json."""
    if not data_dir:
        return None
    accounts_path = Path(data_dir) / "accounts.json"
    try:
        if not accounts_path.is_file():
            return None
        raw = json.loads(accounts_path.read_text(encoding="utf-8"))
    except Exception:
        return None
    if not isinstance(raw, dict):
        return None
    accounts = raw.get("accounts")
    if not isinstance(accounts, list):
        return None

    active_id = str(raw.get("active_id") or "").strip()
    candidates: list[dict[str, Any]] = []
    for entry in accounts:
        if not isinstance(entry, dict):
            continue
        provider = str(entry.get("provider") or "").strip().lower()
        auth_mode = str(entry.get("auth_mode") or "").strip().lower()
        api_key = str(entry.get("api_key") or "").strip()
        if provider == "openbmb" and auth_mode != "map_device" and api_key:
            candidates.append(entry)

    if not candidates:
        return None

    chosen = next((c for c in candidates if str(c.get("id") or "").strip() == "openbmb_live"), None)
    if chosen is None and active_id:
        chosen = next((c for c in candidates if str(c.get("id") or "").strip() == active_id), None)
    if chosen is None:
        chosen = candidates[0]

    return {
        "id": str(chosen.get("id") or "").strip(),
        "api_key": str(chosen.get("api_key") or "").strip(),
        "base_url": str(chosen.get("base_url") or "").strip(),
    }


_VOICE_OVERRIDE_FIELDS: tuple[str, ...] = (
    "asr_provider",
    "asr_base_url",
    "asr_api_key",
    "asr_model",
    "tts_provider",
    "tts_base_url",
    "tts_api_key",
    "tts_model",
    "tts_voice",
    "trigger",
)
_OPENAI_DEFAULT_VOICES = frozenset(
    {"", "alloy", "echo", "fable", "onyx", "nova", "shimmer", "ash", "coral", "sage"}
)


def _normalize_openbmb_voice(voice: str) -> str:
    cleaned = (voice or "").strip()
    if cleaned.lower() in _OPENAI_DEFAULT_VOICES:
        return "default"
    return cleaned


def voice_config_path(data_dir: str) -> Path:
    """Return the path to the persistent `<data_dir>/voice.json` override file."""
    return Path(data_dir) / "voice.json"


def mask_secret_hint(secret: str) -> str:
    """Return a redacted hint for an API key or secret without exposing the raw value."""
    val = (secret or "").strip()
    if not val:
        return ""
    if len(val) <= 8:
        return "***"
    return f"{val[:4]}...{val[-4:]}"


def load_voice_override(data_dir: str) -> dict[str, Any]:
    """Load persisted voice overrides from `<data_dir>/voice.json`, or `{}` if missing/invalid."""
    if not data_dir:
        return {}
    path = voice_config_path(data_dir)
    try:
        if not path.is_file():
            return {}
        raw = json.loads(path.read_text(encoding="utf-8"))
    except Exception:
        return {}
    if not isinstance(raw, dict):
        return {}
    return {
        k: raw[k]
        for k in _VOICE_OVERRIDE_FIELDS
        if k in raw and raw[k] is not None
    }


def save_voice_override(data_dir: str, updates: dict[str, Any]) -> Path:
    """Merge allowed voice override fields and write `<data_dir>/voice.json` atomically (`0600`)."""
    dir_path = Path(data_dir)
    existed = dir_path.exists()
    dir_path.mkdir(parents=True, exist_ok=True)
    if not existed:
        try:
            os.chmod(dir_path, 0o700)
        except OSError:
            pass

    merged = load_voice_override(data_dir)
    if isinstance(updates, dict):
        for key in _VOICE_OVERRIDE_FIELDS:
            if key in updates and updates[key] is not None:
                merged[key] = updates[key]

    target = voice_config_path(data_dir)
    fd, tmp_name = tempfile.mkstemp(prefix=".voice_", suffix=".tmp", dir=str(dir_path))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            json.dump(merged, fh, ensure_ascii=False, indent=2)
            fh.write("\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp_name, 0o600)
        os.replace(tmp_name, target)
    except Exception:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise
    return target


def auto_configure_openbmb_tts(cfg: Config, data_dir: str) -> bool:
    """Switch default/NPU or keyless OpenAI TTS to OpenBMB VoxCPM2 when a personal OpenBMB API key exists."""
    if cfg.mock:
        return False
    tts_provider = (cfg.voice.tts_provider or "").strip().lower()
    has_tts_key = bool((cfg.voice.tts_api_key or cfg.llm.api_key or "").strip())
    if tts_provider not in ("", "auto", "melotts_npu") and not (tts_provider == "openai" and not has_tts_key):
        return False
    acct = find_personal_openbmb_account(data_dir)
    if acct is None:
        return False
    cfg.voice.tts_provider = "openbmb_voxcpm"
    cfg.voice.tts_api_key = acct["api_key"]
    cfg.voice.tts_base_url = acct["base_url"] or "https://api.modelbest.cn/v1"
    cfg.voice.tts_model = "VoxCPM2"
    cfg.voice.tts_voice = _normalize_openbmb_voice(cfg.voice.tts_voice)
    return True


def auto_configure_production_voice(cfg: Config, data_dir: str) -> dict[str, Any]:
    """Load persistent `voice.json` overrides and recover keyless/broken voice providers for production."""
    if cfg.mock:
        return {
            "override_loaded": False,
            "asr_changed": False,
            "tts_changed": False,
            "asr_provider": cfg.voice.asr_provider,
            "tts_provider": cfg.voice.tts_provider,
        }

    before_asr = (cfg.voice.asr_provider or "").strip().lower()
    before_tts = (cfg.voice.tts_provider or "").strip().lower()

    override = load_voice_override(data_dir)
    override_loaded = bool(override)
    if override_loaded:
        _merge_dataclass(cfg.voice, override)

    asr_provider = (cfg.voice.asr_provider or "").strip().lower()
    has_asr_key = bool((cfg.voice.asr_api_key or cfg.llm.api_key or "").strip())
    if asr_provider in ("", "auto", "mock", "openbmb") or (asr_provider == "openai" and not has_asr_key):
        if Path(cfg.voice.sensevoice_model).exists() or Path("/root/models/sensevoice-maixcam2/model.mud").is_file():
            cfg.voice.asr_provider = "sensevoice_npu"

    tts_provider = (cfg.voice.tts_provider or "").strip().lower()
    explicit_tts = str(override.get("tts_provider") or "").strip().lower()
    has_tts_key = bool((cfg.voice.tts_api_key or cfg.llm.api_key or "").strip())
    if tts_provider in ("", "auto", "mock", "melotts_npu") or (
        tts_provider in ("openai", "openbmb_voxcpm") and not has_tts_key
    ):
        acct = find_personal_openbmb_account(data_dir)
        if acct is not None and explicit_tts != "melotts_npu":
            cfg.voice.tts_provider = "openbmb_voxcpm"
            cfg.voice.tts_api_key = acct["api_key"]
            cfg.voice.tts_base_url = acct["base_url"] or "https://api.modelbest.cn/v1"
            cfg.voice.tts_model = "VoxCPM2"
        elif (
            tts_provider in ("", "auto", "mock", "openai", "openbmb_voxcpm")
            and not has_tts_key
            and (Path(cfg.voice.melotts_model).exists() or Path("/root/models/melotts/melotts-zh.mud").is_file())
        ):
            cfg.voice.tts_provider = "melotts_npu"

    if (cfg.voice.tts_provider or "").strip().lower() == "openbmb_voxcpm":
        cfg.voice.tts_voice = _normalize_openbmb_voice(cfg.voice.tts_voice)

    return {
        "override_loaded": override_loaded,
        "asr_changed": (cfg.voice.asr_provider or "").strip().lower() != before_asr,
        "tts_changed": (cfg.voice.tts_provider or "").strip().lower() != before_tts,
        "asr_provider": cfg.voice.asr_provider,
        "tts_provider": cfg.voice.tts_provider,
    }
