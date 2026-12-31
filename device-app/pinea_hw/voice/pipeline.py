"""Voice interaction pipeline coordinating PTT/VAD capture, echo gate, ASR, and streaming TTS."""

from __future__ import annotations

from dataclasses import fields, replace
import gc
import logging
import queue
import threading
import time
from collections.abc import Callable
from typing import Any, Optional

from ..config import LLMConfig, VoiceConfig
from ..safety import EStopController
from .asr import ASRProvider, create_asr_provider
from .audio_io import AudioIO, VoiceActivityDetector, create_audio_io
from .tts import SentenceSplitter, TTSProvider, create_tts_provider, split_sentences

logger = logging.getLogger(__name__)


def _read_mem_available_mb(meminfo_path: str = "/proc/meminfo") -> Optional[float]:
    """Read OS MemAvailable in MiB from /proc/meminfo, returning None if unavailable."""
    try:
        with open(meminfo_path, "r", encoding="utf-8") as fh:
            for line in fh:
                if line.startswith("MemAvailable:"):
                    parts = line.split()
                    if len(parts) >= 2:
                        return float(int(parts[1])) / 1024.0
    except OSError:
        return None
    return None


class VoicePipeline:
    """Half-duplex voice pipeline with PTT, RMS VAD, 2-stage pipelined TTS, and barge-in."""

    def __init__(
        self,
        config: Optional[VoiceConfig] = None,
        llm_config: Optional[LLMConfig] = None,
        estop: Optional[EStopController] = None,
        audio_io: Optional[AudioIO] = None,
        asr: Optional[ASRProvider] = None,
        tts: Optional[TTSProvider] = None,
        on_transcript: Optional[Callable[[str], None]] = None,
        mock: bool = False,
        exclusive_npu: Optional[bool] = None,
        low_mem_unload_mb: float = 95.0,
    ) -> None:
        self._config = config or VoiceConfig()
        self._llm_config = llm_config
        self._estop = estop or EStopController()
        self._audio = audio_io or create_audio_io(
            sample_rate=self._config.sample_rate,
            echo_tail_ms=self._config.echo_tail_ms,
            mock=mock,
        )
        self._asr = asr or create_asr_provider(self._config, llm_cfg=self._llm_config)
        self._tts = tts or create_tts_provider(self._config, llm_cfg=self._llm_config)
        self._on_transcript = on_transcript
        self._exclusive_npu: Optional[bool] = None if exclusive_npu is None else bool(exclusive_npu)
        self._low_mem_unload_mb = max(0.0, float(low_mem_unload_mb))

        self._lock = threading.Lock()
        self._applied_asr_sig = self._asr_sig(self._config)
        self._applied_tts_sig = self._tts_sig(self._config)
        self._vad = VoiceActivityDetector(threshold=self._config.vad_rms_threshold)
        self._splitter = SentenceSplitter()
        self._tts_gen = 0
        self._tts_queue: queue.Queue[Optional[tuple[int, str]]] = queue.Queue()
        self._audio_queue: queue.Queue[Optional[tuple[int, bytes]]] = queue.Queue(maxsize=2)
        self._play_stop_event = threading.Event()
        self._capture_wakeup = threading.Event()
        self._warm_stop = threading.Event()
        self._capture_cond = threading.Condition()
        self._capturing_chunk = False
        self._running = False
        self._capture_thread: Optional[threading.Thread] = None
        self._warm_thread: Optional[threading.Thread] = None
        self._tts_synth_thread: Optional[threading.Thread] = None
        self._tts_play_thread: Optional[threading.Thread] = None

        self._ptt_active = False
        self._ptt_accepting_tail = False
        self._ptt_gen = 0
        self._ptt_buffer = bytearray()
        self._is_speaking = False
        self._last_transcript = ""

        self._estop.on_change(self._on_estop_change)

    def _on_estop_change(self, active: bool, _reason: str) -> None:
        if active:
            self.interrupt()

    @property
    def asr_provider_name(self) -> str:
        with self._lock:
            return self._asr.name

    @property
    def tts_provider_name(self) -> str:
        with self._lock:
            return self._tts.name

    @property
    def trigger_mode(self) -> str:
        with self._lock:
            return self._config.trigger

    @property
    def is_listening(self) -> bool:
        with self._lock:
            return self._ptt_active or (self._running and self._config.trigger == "vad")

    @property
    def is_speaking(self) -> bool:
        with self._lock:
            return self._is_speaking

    @property
    def last_transcript(self) -> str:
        with self._lock:
            return self._last_transcript

    def set_on_transcript(self, callback: Optional[Callable[[str], None]]) -> None:
        self._on_transcript = callback

    def set_trigger(self, trigger: str) -> None:
        if trigger not in ("ptt", "vad"):
            raise ValueError(f"Unsupported voice trigger mode: {trigger}")
        with self._lock:
            self._config.trigger = trigger
        self._vad.reset()
        self._capture_wakeup.set()

    def set_providers(
        self,
        asr_provider: Optional[str] = None,
        tts_provider: Optional[str] = None,
    ) -> None:
        old_asr = None
        old_tts = None
        if asr_provider:
            new_asr = create_asr_provider(
                replace(self._config, asr_provider=asr_provider),
                llm_cfg=self._llm_config,
            )
            with self._lock:
                self._config.asr_provider = asr_provider
                self._applied_asr_sig = self._asr_sig(self._config)
                if self._asr is not new_asr:
                    old_asr = self._asr
                    self._asr = new_asr
        if tts_provider:
            new_tts = create_tts_provider(
                replace(self._config, tts_provider=tts_provider),
                llm_cfg=self._llm_config,
            )
            with self._lock:
                self._config.tts_provider = tts_provider
                self._applied_tts_sig = self._tts_sig(self._config)
                if self._tts is not new_tts:
                    old_tts = self._tts
                    self._tts = new_tts
        # Close replaced providers outside self._lock so model teardown never blocks state queries.
        for old in (old_asr, old_tts):
            if old is not None:
                try:
                    old.close()
                except Exception:
                    pass

    @staticmethod
    def _asr_sig(cfg: VoiceConfig) -> tuple[Any, ...]:
        return (
            (cfg.asr_provider or "mock").strip().lower(),
            cfg.asr_base_url,
            cfg.asr_url,
            cfg.asr_api_key,
            cfg.asr_model,
            cfg.sensevoice_model,
        )

    @staticmethod
    def _tts_sig(cfg: VoiceConfig) -> tuple[Any, ...]:
        return (
            (cfg.tts_provider or "mock").strip().lower(),
            cfg.tts_base_url,
            cfg.tts_url,
            cfg.tts_api_key,
            cfg.tts_model,
            cfg.tts_voice,
            cfg.melotts_model,
            cfg.sample_rate,
        )

    def update_config(self, voice_cfg: VoiceConfig) -> None:
        """Hot-apply an updated VoiceConfig, rebuilding changed ASR/TTS providers outside locks."""
        if voice_cfg.trigger not in ("ptt", "vad"):
            raise ValueError(f"Unsupported voice trigger mode: {voice_cfg.trigger}")
        self.interrupt()
        cfg_copy = replace(voice_cfg)
        asr_sig = self._asr_sig(cfg_copy)
        tts_sig = self._tts_sig(cfg_copy)
        with self._lock:
            need_new_asr = asr_sig != self._applied_asr_sig or getattr(self._asr, "name", "") != asr_sig[0]
            need_new_tts = tts_sig != self._applied_tts_sig or getattr(self._tts, "name", "") != tts_sig[0]
        new_asr = create_asr_provider(cfg_copy, llm_cfg=self._llm_config) if need_new_asr else None
        new_tts = create_tts_provider(cfg_copy, llm_cfg=self._llm_config) if need_new_tts else None
        with self._lock:
            for f in fields(VoiceConfig):
                setattr(self._config, f.name, getattr(cfg_copy, f.name))
            old_asr = self._asr if new_asr is not None else None
            old_tts = self._tts if new_tts is not None else None
            if new_asr is not None:
                self._asr = new_asr
            if new_tts is not None:
                self._tts = new_tts
            self._applied_asr_sig = asr_sig
            self._applied_tts_sig = tts_sig
            self._vad.threshold = float(cfg_copy.vad_rms_threshold)
        self._vad.reset()
        self._capture_wakeup.set()

        closed_npu = False
        for old in (old_asr, old_tts):
            if old is not None:
                if "npu" in getattr(old, "name", ""):
                    closed_npu = True
                try:
                    old.close()
                except Exception:
                    pass
        if closed_npu:
            gc.collect()

    def _warmup_worker(self) -> None:
        if self._warm_stop.wait(0.35):
            return
        with self._lock:
            if not self._running:
                return
            asr = self._asr
            audio = self._audio
        if getattr(asr, "name", "") == "sensevoice_npu" and not getattr(asr, "is_loaded", False):
            ensure_fn = getattr(asr, "_ensure_engine", None)
            if callable(ensure_fn):
                try:
                    ensure_fn()
                except Exception as exc:
                    logger.debug("SenseVoice NPU pre-warm skipped: %s", exc)
        if self._warm_stop.is_set():
            return
        warm_audio = getattr(audio, "warmup", None)
        if callable(warm_audio):
            try:
                warm_audio()
            except Exception as exc:
                logger.debug("Audio pre-warm skipped: %s", exc)

    def start(self) -> None:
        with self._lock:
            if self._running:
                return
            self._running = True
            self._capture_wakeup.clear()
            self._warm_stop.clear()
            self._ensure_tts_workers_locked()
            self._capture_thread = threading.Thread(target=self._capture_loop, name="pinea-asr", daemon=True)
            self._capture_thread.start()
            if getattr(self._asr, "name", "") == "sensevoice_npu" and not getattr(self._asr, "is_loaded", False):
                self._warm_thread = threading.Thread(target=self._warmup_worker, name="pinea-npu-warm", daemon=True)
                self._warm_thread.start()

    def stop(self) -> None:
        with self._lock:
            running = self._running
            self._running = False
            capture_thread = self._capture_thread
            warm_thread = self._warm_thread
            synth_thread = self._tts_synth_thread
            play_thread = self._tts_play_thread
            asr = self._asr
            tts = self._tts
            audio = self._audio
        self._warm_stop.set()
        self._capture_wakeup.set()
        if running:
            self.interrupt()
            if synth_thread and synth_thread.is_alive():
                self._tts_queue.put(None)
            elif play_thread and play_thread.is_alive():
                self._audio_queue.put(None)
            if warm_thread and warm_thread.is_alive():
                warm_thread.join(timeout=2.0)
            if capture_thread and capture_thread.is_alive():
                capture_thread.join(timeout=2.0)
            if synth_thread and synth_thread.is_alive():
                synth_thread.join(timeout=2.0)
            if play_thread and play_thread.is_alive():
                play_thread.join(timeout=2.0)
        for resource in (asr, tts, audio):
            close_fn = getattr(resource, "close", None)
            if callable(close_fn):
                try:
                    close_fn()
                except Exception:
                    pass

    def start_ptt(self) -> None:
        """Begin hold-to-talk audio recording; interrupts active TTS for barge-in."""
        self.interrupt()
        with self._lock:
            self._ptt_gen += 1
            self._ptt_buffer.clear()
            self._ptt_active = True
            self._ptt_accepting_tail = True
        self._capture_wakeup.set()

    def cancel_ptt(self) -> None:
        """Discard any buffered hold-to-talk audio without running transcription."""
        with self._lock:
            self._ptt_gen += 1
            self._ptt_active = False
            self._ptt_accepting_tail = False
            self._ptt_buffer.clear()

    def _should_unload_idle_npu(self) -> bool:
        if self._exclusive_npu is True:
            return True
        if self._exclusive_npu is False:
            return False
        avail_mb = _read_mem_available_mb()
        if avail_mb is None:
            return False
        return avail_mb < self._low_mem_unload_mb

    def _run_asr(self, pcm: bytes) -> str:
        if not pcm:
            return ""
        with self._lock:
            asr = self._asr
            tts = self._tts
        if getattr(asr, "name", "") == "sensevoice_npu" and self._should_unload_idle_npu():
            if tts is not None and getattr(tts, "name", "") == "melotts_npu" and getattr(tts, "is_loaded", False):
                tts.close()
                gc.collect()
        return asr.transcribe(pcm, sample_rate=self._config.sample_rate).strip()

    def _transcribe_ptt_pcm(self, pcm: bytes) -> str:
        text = self._run_asr(pcm)
        if text:
            with self._lock:
                self._last_transcript = text
            if self._on_transcript:
                self._on_transcript(text)
        return text

    def stop_ptt(self) -> str:
        """Stop hold-to-talk recording and transcribe buffered audio."""
        with self._lock:
            self._ptt_active = False
            self._ptt_accepting_tail = False
            pcm = bytes(self._ptt_buffer)
            self._ptt_buffer.clear()
        return self._transcribe_ptt_pcm(pcm)

    def stop_ptt_async(
        self,
        on_complete: Optional[Callable[[str], None]] = None,
        on_error: Optional[Callable[[Exception], None]] = None,
    ) -> Optional[threading.Thread]:
        """Stop hold-to-talk recording and transcribe buffered audio on a worker thread."""
        with self._lock:
            self._ptt_active = False
            ptt_gen = self._ptt_gen
            has_buffered = bool(self._ptt_buffer)
        with self._capture_cond:
            in_flight = self._capturing_chunk
        if not has_buffered and not in_flight:
            with self._lock:
                if self._ptt_gen == ptt_gen:
                    self._ptt_accepting_tail = False
            if on_complete is not None:
                on_complete("")
            return None

        def _worker() -> None:
            try:
                # Wait briefly inside the background worker for an in-flight chunk to finish so the final syllable is preserved.
                deadline = time.monotonic() + 0.12
                with self._capture_cond:
                    while self._capturing_chunk:
                        with self._lock:
                            if self._ptt_gen != ptt_gen:
                                break
                        remaining = deadline - time.monotonic()
                        if remaining <= 0:
                            break
                        self._capture_cond.wait(timeout=remaining)
                with self._lock:
                    if self._ptt_gen != ptt_gen:
                        pcm = b""
                    else:
                        self._ptt_accepting_tail = False
                        pcm = bytes(self._ptt_buffer)
                        self._ptt_buffer.clear()
                text = self._transcribe_ptt_pcm(pcm) if pcm else ""
                if on_complete is not None:
                    on_complete(text)
            except Exception as exc:
                logger.warning("Async PTT transcription failed: %s", exc)
                if on_error is not None:
                    on_error(exc)

        thread = threading.Thread(target=_worker, name="pinea-ptt-asr", daemon=True)
        thread.start()
        return thread

    def process_audio_chunk(self, pcm_chunk: bytes) -> Optional[str]:
        """Process one PCM16 chunk synchronously (PTT buffering or RMS VAD)."""
        if not pcm_chunk:
            return None
        with self._lock:
            ptt = self._ptt_active
            if ptt:
                self._ptt_buffer.extend(pcm_chunk)
                return None
            trigger = self._config.trigger

        if trigger != "vad":
            return None

        utterance = self._vad.process_chunk(pcm_chunk)
        if utterance is None:
            return None

        text = self._run_asr(utterance)
        if text:
            with self._lock:
                self._last_transcript = text
            if self._on_transcript:
                self._on_transcript(text)
            return text
        return None

    def _capture_loop(self) -> None:
        consecutive_errors = 0
        vad_asr_errors = 0
        while self._running:
            was_ptt = False
            in_vad = False
            try:
                self._capture_wakeup.clear()
                with self._lock:
                    in_vad = self._config.trigger == "vad"
                    need_capture = self._ptt_active or in_vad
                    was_ptt = self._ptt_active
                    ptt_gen = self._ptt_gen
                if not need_capture:
                    consecutive_errors = 0
                    vad_asr_errors = 0
                    if self._running:
                        self._capture_wakeup.wait()
                    continue
                with self._capture_cond:
                    self._capturing_chunk = True
                try:
                    chunk = self._audio.record_chunk(duration_ms=100)
                    if chunk:
                        if was_ptt:
                            with self._lock:
                                if (self._ptt_active or self._ptt_accepting_tail) and self._ptt_gen == ptt_gen:
                                    self._ptt_buffer.extend(chunk)
                        else:
                            if self.process_audio_chunk(chunk):
                                vad_asr_errors = 0
                finally:
                    with self._capture_cond:
                        self._capturing_chunk = False
                        self._capture_cond.notify_all()
                consecutive_errors = 0
            except Exception as exc:
                consecutive_errors += 1
                if in_vad and not was_ptt:
                    vad_asr_errors += 1
                    err_count = vad_asr_errors
                    backoff = 0.8
                else:
                    err_count = consecutive_errors
                    backoff = 0.8 if consecutive_errors >= 2 else 0.2
                if err_count <= 2 or err_count % 10 == 0:
                    logger.warning("Voice capture loop error (%d): %s", err_count, exc)
                self._capture_wakeup.wait(backoff)
                self._capture_wakeup.clear()

    def _ensure_tts_workers_locked(self) -> None:
        self._running = True
        if self._tts_synth_thread is None or not self._tts_synth_thread.is_alive():
            self._tts_synth_thread = threading.Thread(
                target=self._tts_synth_worker,
                name="pinea-tts-synth",
                daemon=True,
            )
            self._tts_synth_thread.start()
        if self._tts_play_thread is None or not self._tts_play_thread.is_alive():
            self._tts_play_thread = threading.Thread(
                target=self._tts_play_worker,
                name="pinea-tts-play",
                daemon=True,
            )
            self._tts_play_thread.start()

    def _ensure_tts_worker(self) -> None:
        with self._lock:
            self._ensure_tts_workers_locked()

    def _synthesize_sentence(self, sentence: str) -> bytes:
        with self._lock:
            asr = self._asr
            tts = self._tts
        if getattr(tts, "name", "") == "melotts_npu" and self._should_unload_idle_npu():
            if asr is not None and getattr(asr, "name", "") == "sensevoice_npu" and getattr(asr, "is_loaded", False):
                asr.close()
                gc.collect()
        return tts.synthesize(sentence)

    def _tts_synth_worker(self) -> None:
        while True:
            item = self._tts_queue.get()
            if item is None:
                self._tts_queue.task_done()
                self._audio_queue.put(None)
                break
            gen, sentence = item
            try:
                with self._lock:
                    current_gen = self._tts_gen
                if gen != current_gen or self._play_stop_event.is_set() or self._estop.is_active():
                    continue
                wav_bytes = self._synthesize_sentence(sentence)
                if not wav_bytes:
                    continue
                while True:
                    with self._lock:
                        current_gen = self._tts_gen
                    if gen != current_gen or self._play_stop_event.is_set() or self._estop.is_active():
                        break
                    try:
                        self._audio_queue.put((gen, wav_bytes), timeout=0.05)
                        break
                    except queue.Full:
                        continue
            except Exception as exc:
                logger.warning("TTS synthesis failed: %s", exc)
            finally:
                self._tts_queue.task_done()

    def _tts_play_worker(self) -> None:
        while True:
            item = self._audio_queue.get()
            if item is None:
                self._audio_queue.task_done()
                break
            gen, wav_bytes = item
            try:
                with self._lock:
                    current_gen = self._tts_gen
                if gen != current_gen or self._play_stop_event.is_set() or self._estop.is_active():
                    continue
                with self._lock:
                    self._is_speaking = True
                self._audio.play_wav(wav_bytes, stop_event=self._play_stop_event)
            except Exception as exc:
                logger.warning("TTS playback failed: %s", exc)
            finally:
                with self._lock:
                    self._is_speaking = False
                self._audio_queue.task_done()

    @staticmethod
    def _drain_queue(q: queue.Queue[Any]) -> None:
        while True:
            try:
                item = q.get_nowait()
                q.task_done()
                if item is None:
                    try:
                        q.put_nowait(None)
                    except queue.Full:
                        pass
                    break
            except queue.Empty:
                break

    def interrupt(self) -> None:
        """Barge-in interrupt: advance generation, drain TTS queues, and halt playback."""
        with self._lock:
            self._tts_gen += 1
            self._is_speaking = False
        self._play_stop_event.set()
        self._splitter.clear()
        self._drain_queue(self._tts_queue)
        self._drain_queue(self._audio_queue)
        self._audio.stop_playback()
        with self._lock:
            self._is_speaking = False

    def _wait_tts_idle(self) -> None:
        self._tts_queue.join()
        self._audio_queue.join()

    def speak(self, text: str, interrupt: bool = True, *, block: bool = False) -> list[str]:
        """Split text into sentences and queue them for pipelined TTS playback."""
        if interrupt:
            self.interrupt()
        self._play_stop_event.clear()
        sentences = split_sentences(text)
        if not sentences:
            return []
        with self._lock:
            self._ensure_tts_workers_locked()
            gen = self._tts_gen
        for sent in sentences:
            self._tts_queue.put((gen, sent))
        if block:
            self._wait_tts_idle()
        return sentences

    def feed_stream_delta(self, delta: str) -> list[str]:
        """Feed streaming token delta; queues complete sentences immediately for TTS."""
        self._play_stop_event.clear()
        sentences = self._splitter.feed(delta)
        if sentences:
            with self._lock:
                self._ensure_tts_workers_locked()
                gen = self._tts_gen
            for sent in sentences:
                self._tts_queue.put((gen, sent))
        return sentences

    def finish_stream(self, *, block: bool = False) -> list[str]:
        """Flush trailing buffered text at end of LLM response."""
        sentences = self._splitter.flush()
        if sentences:
            with self._lock:
                self._ensure_tts_workers_locked()
                gen = self._tts_gen
            for sent in sentences:
                self._tts_queue.put((gen, sent))
        if block:
            self._wait_tts_idle()
        return sentences
