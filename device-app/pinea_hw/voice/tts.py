"""Text-to-speech providers and streaming sentence splitter."""

from __future__ import annotations

import base64
import io
import json
import math
import os
import re
import struct
import threading
import wave
from abc import ABC, abstractmethod
from pathlib import Path
from typing import Any, Optional

import httpx

from ..config import LLMConfig, VoiceConfig
from .audio_io import pcm_to_wav

_STRONG_TERMINATORS = frozenset("。！？!?")
_CLAUSE_TERMINATORS = frozenset("，、；,;\n")
_TERMINATORS = _STRONG_TERMINATORS | _CLAUSE_TERMINATORS | frozenset(".")
_NUMBERED_HEADER_RE = re.compile(r"^\s*\d+\.$")


def split_sentences(text: str) -> list[str]:
    """Split text on Chinese and English sentence boundaries, coalescing short clauses."""
    splitter = SentenceSplitter()
    return splitter.feed(text) + splitter.flush()


class SentenceSplitter:
    """Incremental streaming sentence splitter with short-clause coalescing."""

    def __init__(self, min_clause_chars: int = 12) -> None:
        self._min_clause_chars = max(0, int(min_clause_chars))
        self._buf = ""
        self._lock = threading.Lock()

    @staticmethod
    def _is_non_breaking_dot(buf: str, idx: int, seg: str) -> bool:
        if _NUMBERED_HEADER_RE.match(seg):
            return True
        if idx > 0 and buf[idx - 1].isdigit() and idx + 1 < len(buf) and buf[idx + 1].isdigit():
            return True
        if idx + 1 < len(buf) and buf[idx + 1] == ".":
            return True
        return False

    def feed(self, delta: str) -> list[str]:
        """Append token delta and return any newly completed sentences."""
        if not delta:
            return []
        with self._lock:
            self._buf += delta
            completed: list[str] = []
            last_cut = 0
            buf_len = len(self._buf)
            for idx, ch in enumerate(self._buf):
                if ch not in _TERMINATORS:
                    continue
                seg = self._buf[last_cut : idx + 1].strip()
                if not seg:
                    last_cut = idx + 1
                    continue
                if ch == "." and self._is_non_breaking_dot(self._buf, idx, seg):
                    continue
                if ch in _CLAUSE_TERMINATORS and len(seg) < self._min_clause_chars:
                    continue
                completed.append(seg)
                last_cut = idx + 1
            if last_cut > 0:
                self._buf = self._buf[last_cut:]
            return completed

    def flush(self) -> list[str]:
        """Flush any trailing partial sentence at stream completion."""
        with self._lock:
            tail = self._buf.strip()
            self._buf = ""
            return [tail] if tail else []

    def clear(self) -> None:
        with self._lock:
            self._buf = ""


class TTSProvider(ABC):
    """Abstract text-to-speech synthesizer returning WAV bytes."""

    name: str = "base"

    @abstractmethod
    def synthesize(self, text: str) -> bytes:
        """Synthesize text into RIFF WAV bytes."""

    def close(self) -> None:
        """Release underlying TTS resources."""


class OpenAITTS(TTSProvider):
    """OpenAI-compatible /audio/speech client via httpx."""

    name = "openai"

    def __init__(
        self,
        base_url: str,
        api_key: str = "",
        model: str = "tts-1",
        voice: str = "alloy",
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self.model = model
        self.voice = voice
        self._transport = transport
        self._client_lock = threading.Lock()
        self._client: Optional[httpx.Client] = None

    def _get_client(self) -> httpx.Client:
        with self._client_lock:
            if self._client is None:
                self._client = httpx.Client(timeout=30.0, transport=self._transport)
            return self._client

    def close(self) -> None:
        with self._client_lock:
            if self._client is not None:
                try:
                    self._client.close()
                finally:
                    self._client = None

    def synthesize(self, text: str) -> bytes:
        if not text.strip():
            return b""
        headers = {}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        url = f"{self.base_url}/audio/speech"
        resp = self._get_client().post(
            url,
            headers=headers,
            json={
                "model": self.model,
                "input": text,
                "voice": self.voice,
                "response_format": "wav",
            },
        )
        resp.raise_for_status()
        return resp.content


def _normalize_speech_url(base_url: str, default_base: str = "https://api.modelbest.cn/v1") -> str:
    """Build /v1/audio/speech URL without duplicating /v1 when base_url already ends with /v1."""
    base = (base_url or default_base).strip().rstrip("/")
    if base.endswith("/audio/speech"):
        return base
    if base.endswith("/v1"):
        return f"{base}/audio/speech"
    return f"{base}/v1/audio/speech"


def _stitch_wav_chunks(chunks: list[bytes]) -> bytes:
    """Combine RIFF WAV and/or raw PCM16 chunks into a single valid RIFF WAV payload."""
    non_empty = [c for c in chunks if c]
    if not non_empty:
        return b""
    if len(non_empty) == 1 and non_empty[0][:4] == b"RIFF":
        return non_empty[0]

    pcm_parts: list[bytes] = []
    channels = 1
    sampwidth = 2
    framerate = 16000
    params_set = False

    for chunk in non_empty:
        if chunk[:4] == b"RIFF":
            with wave.open(io.BytesIO(chunk), "rb") as wf:
                if not params_set:
                    channels = wf.getnchannels()
                    sampwidth = wf.getsampwidth()
                    framerate = wf.getframerate()
                    params_set = True
                pcm_parts.append(wf.readframes(wf.getnframes()))
        else:
            pcm_parts.append(chunk)

    combined_pcm = b"".join(pcm_parts)
    if not combined_pcm and non_empty[0][:4] == b"RIFF":
        return non_empty[0]

    out = io.BytesIO()
    with wave.open(out, "wb") as wf:
        wf.setnchannels(channels)
        wf.setsampwidth(sampwidth)
        wf.setframerate(framerate)
        wf.writeframes(combined_pcm)
    return out.getvalue()


def _parse_voxcpm_sse_audio(raw_text: str) -> bytes:
    """Parse MAP VoxCPM2 SSE frames and stitch decoded audio chunks into RIFF WAV."""
    chunks: list[bytes] = []
    for line in raw_text.splitlines():
        stripped = line.strip()
        if not stripped or not stripped.startswith("data:"):
            continue
        payload_str = stripped[5:].strip()
        if not payload_str or payload_str == "[DONE]":
            continue
        try:
            event = json.loads(payload_str)
        except json.JSONDecodeError:
            continue
        if not isinstance(event, dict):
            continue
        ev_type = str(event.get("type") or "").strip()
        if ev_type == "error":
            raise RuntimeError(f"VoxCPM SSE error: {event.get('error') or event}")
        if ev_type in ("speech.audio.delta", "speech.audio.done", ""):
            b64_audio = event.get("audio") or event.get("delta") or ""
            if isinstance(b64_audio, str) and b64_audio.strip():
                chunks.append(base64.b64decode(b64_audio))
            if ev_type == "speech.audio.done":
                break
    return _stitch_wav_chunks(chunks)


_OPENAI_DEFAULT_VOICES = frozenset(
    {"", "alloy", "echo", "fable", "onyx", "nova", "shimmer", "ash", "coral", "sage"}
)


def normalize_openbmb_voice(voice: str) -> str:
    """Coerce empty or OpenAI default voice names to OpenBMB VoxCPM2's `default` voice."""
    cleaned = (voice or "").strip()
    if cleaned.lower() in _OPENAI_DEFAULT_VOICES:
        return "default"
    return cleaned


class OpenBMBVoxCPMTTS(TTSProvider):
    """OpenBMB MAP / VoxCPM2 HTTP TTS client via httpx."""

    name = "openbmb_voxcpm"
    DEFAULT_BASE_URL = "https://api.modelbest.cn/v1"
    DEFAULT_MODEL = "VoxCPM2"

    def __init__(
        self,
        base_url: str = DEFAULT_BASE_URL,
        api_key: str = "",
        voice: str = "default",
        transport: Optional[httpx.BaseTransport] = None,
        model: str = DEFAULT_MODEL,
    ) -> None:
        self.base_url = (base_url or self.DEFAULT_BASE_URL).strip().rstrip("/")
        self.api_key = api_key
        self.model = (model or self.DEFAULT_MODEL).strip()
        self.voice = normalize_openbmb_voice(voice)
        self._transport = transport
        self._client_lock = threading.Lock()
        self._client: Optional[httpx.Client] = None

    def _get_client(self) -> httpx.Client:
        with self._client_lock:
            if self._client is None:
                self._client = httpx.Client(timeout=30.0, transport=self._transport)
            return self._client

    def close(self) -> None:
        with self._client_lock:
            if self._client is not None:
                try:
                    self._client.close()
                finally:
                    self._client = None

    def synthesize(self, text: str) -> bytes:
        if not text.strip():
            return b""
        headers = {}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        url = _normalize_speech_url(self.base_url, self.DEFAULT_BASE_URL)
        resp = self._get_client().post(
            url,
            headers=headers,
            json={
                "model": self.model,
                "input": text,
                "voice": self.voice,
                "response_format": "wav",
            },
        )
        resp.raise_for_status()
        raw = resp.content
        if raw[:4] == b"RIFF":
            return raw
        content_type = resp.headers.get("content-type", "").lower()
        if "text/event-stream" in content_type or b"data:" in raw[:512]:
            return _parse_voxcpm_sse_audio(resp.text)
        return raw


class MeloTTSNPU(TTSProvider):
    """Offline AX630C NPU MeloTTS provider via maix.nn.MeloTTS."""

    name = "melotts_npu"
    DEFAULT_MODEL_PATH = "/root/models/melotts/melotts-zh.mud"

    def __init__(
        self,
        model_path: Optional[str] = None,
        *,
        model_dir: Optional[str] = None,
        language: str = "zh",
        engine: Any = None,
        melotts_cls: Any = None,
    ) -> None:
        self.model_path = self._resolve_model_path(model_path or model_dir or self.DEFAULT_MODEL_PATH)
        self.language = language
        self._engine = engine
        self._melotts_cls = melotts_cls
        self._lock = threading.Lock()

    @property
    def is_loaded(self) -> bool:
        with self._lock:
            return self._engine is not None

    @classmethod
    def _resolve_model_path(cls, raw_path: str) -> str:
        path = Path(raw_path)
        if path.is_dir():
            for candidate_name in ("melotts-zh.mud", "model.mud"):
                candidate = path / candidate_name
                if candidate.is_file():
                    return str(candidate)
            muds = sorted(path.glob("*.mud"))
            if muds:
                return str(muds[0])
            return str(path / "melotts-zh.mud")
        if raw_path.rstrip("/") == "/root/models/melotts":
            return cls.DEFAULT_MODEL_PATH
        return raw_path

    def _ensure_engine_locked(self) -> Any:
        if self._engine is None:
            if self._melotts_cls is not None:
                cls = self._melotts_cls
            else:
                try:
                    from maix import nn  # type: ignore

                    cls = nn.MeloTTS
                except (ImportError, AttributeError) as exc:
                    raise RuntimeError(f"MeloTTS NPU runtime unavailable: {exc}") from exc
            self._engine = cls(self.model_path, language=self.language)
        return self._engine

    def _ensure_engine(self) -> Any:
        with self._lock:
            return self._ensure_engine_locked()

    def synthesize(self, text: str) -> bytes:
        if not text.strip():
            return b""
        with self._lock:
            engine = self._ensure_engine_locked()
            data = engine.infer(text, output_pcm=True) if hasattr(engine, "infer") else engine.synthesize(text)
            raw = bytes(data) if not isinstance(data, bytes) else data
            if raw[:4] == b"RIFF":
                return raw
            raw_sr = getattr(engine, "samplerate", 44100)
            if callable(raw_sr):
                raw_sr = raw_sr()
        sample_rate = int(raw_sr or 44100)
        return pcm_to_wav(raw, sample_rate=sample_rate)

    def close(self) -> None:
        with self._lock:
            engine = self._engine
            self._engine = None
            if engine is not None:
                for method_name in ("stop", "close"):
                    fn = getattr(engine, method_name, None)
                    if callable(fn):
                        try:
                            fn()
                        except Exception:
                            pass
                        break


class MockTTS(TTSProvider):
    """Deterministic tone-burst WAV generator for local tests."""

    name = "mock"

    def __init__(self, sample_rate: int = 16000) -> None:
        self.sample_rate = sample_rate
        self.synthesized_texts: list[str] = []

    def synthesize(self, text: str) -> bytes:
        if not text.strip():
            return b""
        self.synthesized_texts.append(text)
        samples = int(self.sample_rate * 0.05)
        pcm = bytearray()
        for i in range(samples):
            val = int(1200 * math.sin(2.0 * math.pi * 440.0 * i / self.sample_rate))
            pcm.extend(struct.pack("<h", val))
        return pcm_to_wav(bytes(pcm), sample_rate=self.sample_rate)


def create_tts_provider(voice_cfg: VoiceConfig, llm_cfg: Optional[LLMConfig] = None) -> TTSProvider:
    """Instantiate configured TTS provider."""
    provider = (voice_cfg.tts_provider or "mock").strip().lower()
    base_url = voice_cfg.effective_tts_url or (llm_cfg.base_url if llm_cfg else "https://api.openai.com/v1")
    api_key = voice_cfg.tts_api_key or (llm_cfg.api_key if llm_cfg else "")
    if provider == "openai":
        return OpenAITTS(
            base_url=base_url,
            api_key=api_key,
            model=voice_cfg.tts_model,
            voice=voice_cfg.tts_voice,
        )
    if provider == "openbmb_voxcpm":
        tts_base = voice_cfg.effective_tts_url or (
            llm_cfg.base_url if (llm_cfg and llm_cfg.provider == "openbmb") else OpenBMBVoxCPMTTS.DEFAULT_BASE_URL
        )
        tts_model = (
            voice_cfg.tts_model
            if (voice_cfg.tts_model and voice_cfg.tts_model != "tts-1")
            else OpenBMBVoxCPMTTS.DEFAULT_MODEL
        )
        return OpenBMBVoxCPMTTS(
            base_url=tts_base,
            api_key=api_key,
            voice=normalize_openbmb_voice(voice_cfg.tts_voice),
            model=tts_model,
        )
    if provider == "melotts_npu":
        return MeloTTSNPU(model_path=voice_cfg.melotts_model)
    return MockTTS(sample_rate=voice_cfg.sample_rate)
