"""Speech recognition providers: Cloud OpenAI-compatible, OpenBMB, and NPU SenseVoice."""

from __future__ import annotations

import os
import tempfile
import threading
from abc import ABC, abstractmethod
from typing import Any, Optional

import httpx

from ..config import LLMConfig, VoiceConfig
from .audio_io import pcm_to_wav


class ASRProvider(ABC):
    """Abstract speech-to-text provider."""

    name: str = "base"

    @abstractmethod
    def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
        """Transcribe raw PCM16 mono audio into text."""

    def close(self) -> None:
        """Release underlying ASR resources."""


class OpenAIASR(ASRProvider):
    """OpenAI-compatible /audio/transcriptions client via httpx."""

    name = "openai"

    def __init__(
        self,
        base_url: str,
        api_key: str = "",
        model: str = "whisper-1",
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self.model = model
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

    def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
        if not pcm16_bytes:
            return ""
        wav_bytes = pcm_to_wav(pcm16_bytes, sample_rate=sample_rate)
        headers = {}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        url = f"{self.base_url}/audio/transcriptions"
        resp = self._get_client().post(
            url,
            headers=headers,
            data={"model": self.model},
            files={"file": ("audio.wav", wav_bytes, "audio/wav")},
        )
        resp.raise_for_status()
        payload = resp.json()
        return str(payload.get("text", "")).strip()


class OpenBMBASR(ASRProvider):
    """OpenBMB HTTP ASR client via httpx."""

    name = "openbmb"

    def __init__(
        self,
        base_url: str,
        api_key: str = "",
        model: str = "minicpm-asr",
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self.model = model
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

    def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
        if not pcm16_bytes:
            return ""
        wav_bytes = pcm_to_wav(pcm16_bytes, sample_rate=sample_rate)
        headers = {}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        url = f"{self.base_url}/audio/transcriptions"
        resp = self._get_client().post(
            url,
            headers=headers,
            data={"model": self.model},
            files={"file": ("audio.wav", wav_bytes, "audio/wav")},
        )
        resp.raise_for_status()
        payload = resp.json()
        return str(payload.get("text", "")).strip()


class SenseVoiceNPUASR(ASRProvider):
    """Offline AX630C NPU ASR using maix.sensevoice.Sensevoice."""

    name = "sensevoice_npu"

    def __init__(
        self,
        model_path: str = "/root/models/sensevoice-maixcam2/model.mud",
        sensevoice_cls: Any = None,
    ) -> None:
        self.model_path = model_path
        self._sensevoice_cls = sensevoice_cls
        self._engine: Any = None
        self._lock = threading.Lock()

    @property
    def is_loaded(self) -> bool:
        with self._lock:
            return self._engine is not None

    def _ensure_engine_locked(self) -> Any:
        if self._engine is None:
            if self._sensevoice_cls is not None:
                cls = self._sensevoice_cls
            else:
                from maix import sensevoice

                cls = sensevoice.Sensevoice
            engine = cls(self.model_path, stream=False)
            try:
                if hasattr(engine, "start"):
                    engine.start()
                if hasattr(engine, "is_ready"):
                    ready = engine.is_ready(block=True)
                    if ready is False:
                        raise RuntimeError("SenseVoice NPU engine failed to become ready")
            except Exception:
                if hasattr(engine, "stop"):
                    try:
                        engine.stop()
                    except Exception:
                        pass
                raise
            self._engine = engine
        return self._engine

    def _ensure_engine(self) -> Any:
        with self._lock:
            return self._ensure_engine_locked()

    def close(self) -> None:
        with self._lock:
            engine = self._engine
            self._engine = None
            if engine is not None and hasattr(engine, "stop"):
                try:
                    engine.stop()
                except Exception:
                    pass

    def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
        if not pcm16_bytes:
            return ""
        wav_bytes = pcm_to_wav(pcm16_bytes, sample_rate=sample_rate)
        fd, tmp_path = tempfile.mkstemp(prefix="pinea_sv_", suffix=".wav", dir="/tmp")
        try:
            with os.fdopen(fd, "wb") as f:
                f.write(wav_bytes)
            with self._lock:
                engine = self._ensure_engine_locked()
                if hasattr(engine, "refer"):
                    res = engine.refer(tmp_path)
                elif hasattr(engine, "recognize"):
                    res = engine.recognize(tmp_path)
                else:
                    res = engine(tmp_path)
            return str(res or "").strip()
        finally:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass


class MockASR(ASRProvider):
    """Deterministic mock ASR provider for local tests."""

    name = "mock"

    def __init__(self, responses: Optional[list[str]] = None) -> None:
        self._responses = list(responses or [])
        self.calls: list[bytes] = []

    def queue_response(self, text: str) -> None:
        self._responses.append(text)

    def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
        self.calls.append(pcm16_bytes)
        if self._responses:
            return self._responses.pop(0)
        return "mock transcript" if pcm16_bytes else ""


def create_asr_provider(voice_cfg: VoiceConfig, llm_cfg: Optional[LLMConfig] = None) -> ASRProvider:
    """Instantiate configured ASR provider with graceful fallback."""
    provider = (voice_cfg.asr_provider or "mock").strip().lower()
    base_url = voice_cfg.effective_asr_url or (llm_cfg.base_url if llm_cfg else "https://api.openai.com/v1")
    api_key = voice_cfg.asr_api_key or (llm_cfg.api_key if llm_cfg else "")
    if provider == "openai":
        return OpenAIASR(base_url=base_url, api_key=api_key, model=voice_cfg.asr_model)
    if provider == "openbmb":
        return OpenBMBASR(base_url=base_url, api_key=api_key, model=voice_cfg.asr_model)
    if provider == "sensevoice_npu":
        return SenseVoiceNPUASR(model_path=voice_cfg.sensevoice_model)
    return MockASR()
