"""Audio I/O backends with half-duplex echo gating and pure-Python RMS VAD."""

from __future__ import annotations

import array
import io
import logging
import math
import os
import re
import shutil
import subprocess
import sys
import threading
import time
import wave
from abc import ABC, abstractmethod
from typing import Any, Optional


try:
    import numpy as np
except ImportError:  # pragma: no cover - optional runtime speedup
    np = None  # type: ignore[assignment]

logger = logging.getLogger(__name__)

_APLAY_CARD_RE = re.compile(r"^\s*card\s+(\d+)\s*:[^,\n]*,\s*device\s+(\d+)\s*:\s*(.*)$", re.IGNORECASE)
_APLAY_DEVICE_UNSET = object()
_aplay_device_cache: Any = _APLAY_DEVICE_UNSET
_aplay_cache_lock = threading.Lock()
_ORIG_SUBPROCESS_RUN = subprocess.run
_ORIG_SUBPROCESS_POPEN = subprocess.Popen


def _parse_aplay_device(aplay_list_output: str) -> Optional[str]:
    """Parse `aplay -l` output and return `plughw:<card>,<dev>`, preferring non-HDMI."""
    fallback: Optional[str] = None
    for line in aplay_list_output.splitlines():
        match = _APLAY_CARD_RE.match(line)
        if not match:
            continue
        card, dev, desc = match.group(1), match.group(2), match.group(3)
        candidate = f"plughw:{card},{dev}"
        if fallback is None:
            fallback = candidate
        if "hdmi" not in line.lower() and "hdmi" not in desc.lower():
            return candidate
    return fallback


def _detect_aplay_device(*, refresh: bool = False) -> Optional[str]:
    """Detect and cache ALSA playback device (`plughw:<card>,<dev>`) when `/etc/asound.conf` is absent."""
    global _aplay_device_cache
    with _aplay_cache_lock:
        if not refresh and _aplay_device_cache is not _APLAY_DEVICE_UNSET:
            return _aplay_device_cache
    if os.path.exists("/etc/asound.conf") or os.path.exists(os.path.expanduser("~/.asoundrc")):
        with _aplay_cache_lock:
            _aplay_device_cache = None
        return None
    if subprocess.run is _ORIG_SUBPROCESS_RUN:
        if subprocess.Popen is not _ORIG_SUBPROCESS_POPEN or not shutil.which("aplay"):
            return None
    try:
        proc = subprocess.run(
            ["aplay", "-l"],
            capture_output=True,
            text=True,
            timeout=2.0,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if proc.returncode != 0:
        return None
    detected = _parse_aplay_device(proc.stdout or "")
    with _aplay_cache_lock:
        _aplay_device_cache = detected
    return detected


def _resample_pcm16_python(
    pcm_bytes: bytes,
    src_rate: int,
    dst_rate: int,
    channels: int,
    src_frames: int,
    dst_frames: int,
) -> bytes:
    samples = array.array("h")
    samples.frombytes(pcm_bytes)
    if sys.byteorder != "little":
        samples.byteswap()
    out = array.array("h")
    if src_frames == 1:
        for _ in range(dst_frames):
            for c in range(channels):
                out.append(samples[c])
    else:
        ratio = float(src_rate) / float(dst_rate)
        max_idx = src_frames - 1
        for i in range(dst_frames):
            pos = i * ratio
            idx0 = int(pos)
            if idx0 >= max_idx:
                idx0 = max_idx
                idx1 = max_idx
                frac = 0.0
            else:
                idx1 = idx0 + 1
                frac = pos - idx0
            base0 = idx0 * channels
            base1 = idx1 * channels
            for c in range(channels):
                s0 = samples[base0 + c]
                s1 = samples[base1 + c]
                val = int(round(s0 + (s1 - s0) * frac))
                if val > 32767:
                    val = 32767
                elif val < -32768:
                    val = -32768
                out.append(val)
    if sys.byteorder != "little":
        out.byteswap()
    return out.tobytes()


def _resample_pcm16(pcm_bytes: bytes, src_rate: int, dst_rate: int, channels: int = 1) -> bytes:
    """Fast linear-interpolated PCM16 resampler using numpy when available."""
    if not pcm_bytes or src_rate <= 0 or dst_rate <= 0 or src_rate == dst_rate:
        return pcm_bytes
    ch = max(1, int(channels or 1))
    frame_bytes = 2 * ch
    usable = len(pcm_bytes) - (len(pcm_bytes) % frame_bytes)
    if usable <= 0:
        return b""
    src_frames = usable // frame_bytes
    dst_frames = max(1, int(round(src_frames * float(dst_rate) / float(src_rate))))
    trimmed = pcm_bytes[:usable]
    if np is None:
        return _resample_pcm16_python(trimmed, src_rate, dst_rate, ch, src_frames, dst_frames)
    arr = np.frombuffer(trimmed, dtype="<i2", count=src_frames * ch)
    if ch > 1:
        arr = arr.reshape(src_frames, ch)
    if src_frames == 1:
        out = np.repeat(arr.reshape(1, ch) if ch > 1 else arr, dst_frames, axis=0)
        return out.astype("<i2", copy=False).tobytes()
    x_old = np.arange(src_frames, dtype=np.float64)
    x_new = np.arange(dst_frames, dtype=np.float64) * (float(src_rate) / float(dst_rate))
    if ch == 1:
        resampled = np.interp(x_new, x_old, arr.astype(np.float64))
        return np.clip(np.rint(resampled), -32768, 32767).astype("<i2").tobytes()
    out = np.empty((dst_frames, ch), dtype="<i2")
    for c in range(ch):
        resampled = np.interp(x_new, x_old, arr[:, c].astype(np.float64))
        out[:, c] = np.clip(np.rint(resampled), -32768, 32767).astype("<i2")
    return out.tobytes()


def _compute_rms_python(pcm16_bytes: bytes) -> float:
    """Compute RMS amplitude of 16-bit signed little-endian PCM bytes in pure Python."""
    usable = len(pcm16_bytes) - (len(pcm16_bytes) % 2)
    if usable <= 0:
        return 0.0
    samples = array.array("h")
    samples.frombytes(pcm16_bytes[:usable])
    if sys.byteorder != "little":
        samples.byteswap()
    total = 0.0
    for s in samples:
        total += float(s * s)
    return math.sqrt(total / len(samples))


def compute_rms(pcm16_bytes: bytes) -> float:
    """Compute RMS amplitude of 16-bit signed little-endian PCM bytes."""
    usable = len(pcm16_bytes) - (len(pcm16_bytes) % 2)
    if usable <= 0:
        return 0.0
    if np is not None:
        arr = np.frombuffer(pcm16_bytes, dtype="<i2", count=usable // 2).astype(np.float64)
        return float(np.sqrt(np.mean(arr * arr)))
    return _compute_rms_python(pcm16_bytes)


def pcm_to_wav(pcm16_bytes: bytes, sample_rate: int = 16000, channels: int = 1) -> bytes:
    """Wrap raw PCM16 little-endian bytes in a standard RIFF WAV container."""
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wf:
        wf.setnchannels(channels)
        wf.setsampwidth(2)
        wf.setframerate(sample_rate)
        wf.writeframes(pcm16_bytes)
    return buf.getvalue()


def wav_info(wav_bytes: bytes) -> tuple[bytes, int, int]:
    """Extract raw PCM16 bytes, sample rate, and channel count from a WAV buffer."""
    with wave.open(io.BytesIO(wav_bytes), "rb") as wf:
        return wf.readframes(wf.getnframes()), wf.getframerate(), wf.getnchannels()


def wav_to_pcm(wav_bytes: bytes) -> tuple[bytes, int]:
    """Extract raw PCM16 bytes and sample rate from a WAV byte buffer."""
    pcm, rate, _channels = wav_info(wav_bytes)
    return pcm, rate


class EchoGate:
    """Half-duplex echo suppressor muting microphone capture during playback + tail."""

    def __init__(self, tail_ms: int = 250) -> None:
        self._lock = threading.Lock()
        self._tail_sec = max(0.0, float(tail_ms) / 1000.0)
        self._playing = False
        self._ended_at: float = 0.0

    def set_tail_ms(self, tail_ms: int) -> None:
        with self._lock:
            self._tail_sec = max(0.0, float(tail_ms) / 1000.0)

    def begin_playback(self) -> None:
        with self._lock:
            self._playing = True

    def end_playback(self, now: Optional[float] = None) -> None:
        with self._lock:
            self._playing = False
            self._ended_at = time.monotonic() if now is None else now

    def is_playing(self) -> bool:
        with self._lock:
            return self._playing

    def should_mute(self, now: Optional[float] = None) -> bool:
        t = time.monotonic() if now is None else now
        with self._lock:
            if self._playing:
                return True
            if self._ended_at <= 0.0:
                return False
            return (t - self._ended_at) < self._tail_sec


class VoiceActivityDetector:
    """Simple RMS threshold VAD with speech-start confirmation and hangover."""

    def __init__(
        self,
        threshold: float = 500.0,
        start_frames: int = 2,
        end_silence_frames: int = 8,
    ) -> None:
        self.threshold = float(threshold)
        self.start_frames = max(1, int(start_frames))
        self.end_silence_frames = max(1, int(end_silence_frames))
        self._lock = threading.Lock()
        self._in_speech = False
        self._active_count = 0
        self._silence_count = 0
        self._buffer = bytearray()

    def _reset_locked(self) -> None:
        self._in_speech = False
        self._active_count = 0
        self._silence_count = 0
        self._buffer.clear()

    def reset(self) -> None:
        with self._lock:
            self._reset_locked()

    def process_chunk(self, pcm_chunk: bytes) -> Optional[bytes]:
        """Feed a PCM16 chunk; returns a complete utterance buffer when speech ends."""
        if not pcm_chunk:
            return None
        rms = compute_rms(pcm_chunk)
        with self._lock:
            voiced = rms >= self.threshold

            if not self._in_speech:
                if voiced:
                    self._active_count += 1
                    self._buffer.extend(pcm_chunk)
                    if self._active_count >= self.start_frames:
                        self._in_speech = True
                        self._silence_count = 0
                else:
                    self._active_count = 0
                    self._buffer.clear()
                return None

            self._buffer.extend(pcm_chunk)
            if voiced:
                self._silence_count = 0
            else:
                self._silence_count += 1
                if self._silence_count >= self.end_silence_frames:
                    utterance = bytes(self._buffer)
                    self._reset_locked()
                    return utterance
            return None


class AudioIO(ABC):
    """Abstract half-duplex 16kHz mono audio capture and playback interface."""

    def __init__(self, sample_rate: int = 16000, echo_tail_ms: int = 250) -> None:
        self.sample_rate = sample_rate
        self.echo_gate = EchoGate(tail_ms=echo_tail_ms)

    @abstractmethod
    def is_available(self) -> bool: ...

    @abstractmethod
    def record_chunk(self, duration_ms: int = 100) -> bytes:
        """Capture one chunk of PCM16 audio; returns empty bytes while echo-gated."""

    @abstractmethod
    def play_wav(self, wav_bytes: bytes, stop_event: Optional[threading.Event] = None) -> None:
        """Play WAV audio synchronously, stopping early if stop_event is set."""

    @abstractmethod
    def stop_playback(self) -> None:
        """Immediately halt active audio playback."""

    def close(self) -> None:
        """Release audio hardware resources."""
        self.stop_playback()


class MaixAudioIO(AudioIO):
    """Half-duplex audio I/O via maix.audio with GIL-free aplay playback fallback."""

    def __init__(
        self,
        sample_rate: int = 16000,
        echo_tail_ms: int = 250,
        audio_module: Any = None,
        use_aplay: Optional[bool] = None,
        aplay_device: Optional[str] = None,
    ) -> None:
        super().__init__(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
        self._audio_module = audio_module
        self._use_aplay = use_aplay
        self._aplay_device = aplay_device
        self._recorder: Any = None
        self._player: Any = None
        self._player_rate: Optional[int] = None
        self._player_channels: Optional[int] = None
        self._play_proc: Optional[subprocess.Popen[bytes]] = None
        self._play_aborted = False
        self._lock = threading.Lock()

    def warmup(self) -> None:
        """Pre-open Recorder on real hardware when idle to avoid first-PTT stall."""
        if self._audio_module is not None or self.echo_gate.is_playing():
            return
        self._ensure_recorder()

    def _get_aplay_device(self) -> Optional[str]:
        if self._aplay_device is not None:
            return self._aplay_device or None
        return _detect_aplay_device()

    def _get_audio_module(self) -> Any:
        if self._audio_module is not None:
            return self._audio_module
        from maix import audio

        return audio

    def is_available(self) -> bool:
        if self._audio_module is not None:
            return True
        try:
            from maix import audio  # noqa: F401
        except ImportError:
            return False
        return True

    def _should_use_aplay(self) -> bool:
        if self._use_aplay is not None:
            return bool(self._use_aplay)
        return self._audio_module is None and bool(shutil.which("aplay"))

    @staticmethod
    def _close_device(dev: Any) -> None:
        if dev is None:
            return
        for method_name in ("stop", "close"):
            fn = getattr(dev, method_name, None)
            if callable(fn):
                try:
                    fn()
                except Exception:
                    pass

    @staticmethod
    def _terminate_proc(proc: Optional[subprocess.Popen[bytes]]) -> None:
        if proc is None or proc.poll() is not None:
            return
        try:
            proc.terminate()
        except Exception:
            pass
        try:
            proc.wait(timeout=0.015)
        except Exception:
            try:
                proc.kill()
            except Exception:
                pass

    def _release_recorder(self) -> None:
        with self._lock:
            rec = self._recorder
            self._recorder = None
        self._close_device(rec)

    def _release_player(self) -> None:
        with self._lock:
            old_player = self._player
            self._player = None
            self._player_rate = None
            self._player_channels = None
            proc = self._play_proc
            self._play_proc = None
        self._terminate_proc(proc)
        self._close_device(old_player)

    def _ensure_recorder(self) -> Any:
        with self._lock:
            if self._recorder is None:
                audio = self._get_audio_module()
                self._recorder = audio.Recorder(sample_rate=self.sample_rate, channel=1)
            return self._recorder

    def _ensure_player(self, sample_rate: Optional[int] = None, channels: int = 1) -> Any:
        rate = int(sample_rate or self.sample_rate)
        ch = max(1, int(channels or 1))
        old_player = None
        with self._lock:
            if self._player is not None and (self._player_rate != rate or self._player_channels != ch):
                old_player = self._player
                self._player = None
                self._player_rate = None
                self._player_channels = None
        # Release mismatched player outside self._lock before opening the new stream.
        if old_player is not None:
            self._close_device(old_player)
        with self._lock:
            if self._player is None:
                audio = self._get_audio_module()
                self._player = audio.Player(sample_rate=rate, channel=ch)
                self._player_rate = rate
                self._player_channels = ch
            return self._player

    def record_chunk(self, duration_ms: int = 100) -> bytes:
        if self.echo_gate.should_mute():
            time.sleep(duration_ms / 1000.0)
            return b""
        # Release playback handle so 16 kHz capture never collides with 44.1/48 kHz playback on AX630C I2S.
        self._release_player()
        rec = self._ensure_recorder()
        data = rec.record(duration_ms)
        return bytes(data) if data else b""

    @staticmethod
    def _log_aplay_stderr(proc: subprocess.Popen[bytes], cmd: list[str]) -> None:
        stderr_pipe = getattr(proc, "stderr", None)
        err_text = ""
        if stderr_pipe is not None:
            try:
                raw_err = stderr_pipe.read()
                if isinstance(raw_err, bytes):
                    err_text = raw_err.decode("utf-8", errors="replace").strip()
                elif raw_err:
                    err_text = str(raw_err).strip()
            except Exception:
                pass
        if err_text:
            logger.warning("aplay failed (rc=%s, cmd=%s): %s", proc.returncode, cmd, err_text)
        else:
            logger.warning("aplay failed (rc=%s, cmd=%s)", proc.returncode, cmd)

    def _run_aplay_once(
        self,
        cmd: list[str],
        payload: bytes,
        stop_event: Optional[threading.Event],
    ) -> tuple[bool, bool, bool]:
        """Run one aplay subprocess. Returns (ok, aborted, retryable)."""
        proc: Optional[subprocess.Popen[bytes]] = None
        try:
            proc = subprocess.Popen(
                cmd,
                stdin=subprocess.PIPE,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
            )
            with self._lock:
                if self._play_aborted or (stop_event is not None and stop_event.is_set()):
                    self._terminate_proc(proc)
                    return True, True, False
                self._play_proc = proc
            if proc.stdin is not None:
                try:
                    proc.stdin.write(payload)
                    proc.stdin.close()
                except OSError:
                    if self._play_aborted or (stop_event is not None and stop_event.is_set()):
                        self._terminate_proc(proc)
                        return True, True, False
                    try:
                        proc.wait(timeout=0.05)
                    except Exception:
                        self._terminate_proc(proc)
                    self._log_aplay_stderr(proc, cmd)
                    return False, False, True
            while proc.poll() is None:
                if self._play_aborted or (stop_event is not None and stop_event.is_set()):
                    self._terminate_proc(proc)
                    return True, True, False
                time.sleep(0.03)
            if self._play_aborted or (stop_event is not None and stop_event.is_set()):
                return True, True, False
            if proc.returncode == 0:
                return True, False, False
            self._log_aplay_stderr(proc, cmd)
            return False, False, True
        except OSError:
            self._terminate_proc(proc)
            return False, False, False
        finally:
            if proc is not None:
                stderr_pipe = getattr(proc, "stderr", None)
                if stderr_pipe is not None:
                    try:
                        stderr_pipe.close()
                    except Exception:
                        pass
            with self._lock:
                if self._play_proc is proc:
                    self._play_proc = None

    def _play_via_aplay(self, wav_bytes: bytes, stop_event: Optional[threading.Event]) -> bool:
        pcm = b""
        rate = 0
        channels = 1
        if wav_bytes[:4] == b"RIFF":
            try:
                pcm, rate, channels = wav_info(wav_bytes)
            except Exception:
                pcm = b""
        dev = self._get_aplay_device()
        cmd = ["aplay", "-D", dev, "-q", "-"] if dev else ["aplay", "-q", "-"]

        payload = wav_bytes
        current_rate = rate
        # MaixCAM2 23f2000.audio_codec rejects 44100 Hz; resample to 48000 Hz upfront.
        if pcm and rate == 44100:
            resampled = _resample_pcm16(pcm, 44100, 48000, channels=channels)
            payload = pcm_to_wav(resampled, sample_rate=48000, channels=channels)
            current_rate = 48000

        ok, aborted, retryable = self._run_aplay_once(cmd, payload, stop_event)
        if aborted or ok:
            return True

        if retryable and pcm and current_rate and current_rate != 48000:
            resampled = _resample_pcm16(pcm, current_rate, 48000, channels=channels)
            retry_payload = pcm_to_wav(resampled, sample_rate=48000, channels=channels)
            ok_retry, aborted_retry, _ = self._run_aplay_once(cmd, retry_payload, stop_event)
            if aborted_retry or ok_retry:
                return True
        return False

    def play_wav(self, wav_bytes: bytes, stop_event: Optional[threading.Event] = None) -> None:
        if not wav_bytes or (stop_event is not None and stop_event.is_set()):
            return
        pcm, rate, channels = wav_info(wav_bytes)
        if not pcm:
            return
        self._release_recorder()
        with self._lock:
            self._play_aborted = False
        self.echo_gate.begin_playback()
        try:
            if self._should_use_aplay() and self._play_via_aplay(wav_bytes, stop_event):
                return
            if self._play_aborted or (stop_event is not None and stop_event.is_set()):
                return
            play_rate = int(rate or self.sample_rate)
            play_channels = max(1, int(channels or 1))
            player = self._ensure_player(sample_rate=play_rate, channels=play_channels)
            frames_per_chunk = max(1024, ((int(play_rate * 0.40) + 1023) // 1024) * 1024)
            chunk_bytes = frames_per_chunk * play_channels * 2
            for offset in range(0, len(pcm), chunk_bytes):
                if self._play_aborted or (stop_event is not None and stop_event.is_set()):
                    break
                player.play(pcm[offset : offset + chunk_bytes])
        finally:
            self.echo_gate.end_playback()

    def stop_playback(self) -> None:
        with self._lock:
            self._play_aborted = True
            player = self._player
            proc = self._play_proc
            self._play_proc = None
        self._terminate_proc(proc)
        if player is not None and hasattr(player, "stop"):
            try:
                player.stop()
            except Exception:
                pass
        self.echo_gate.end_playback()

    def close(self) -> None:
        self.stop_playback()
        self._release_player()
        self._release_recorder()


class AlsaAudioIO(AudioIO):
    """Subprocess fallback using arecord and aplay on Linux systems."""

    def __init__(self, sample_rate: int = 16000, echo_tail_ms: int = 250) -> None:
        super().__init__(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
        self._lock = threading.Lock()
        self._play_proc: Optional[subprocess.Popen[bytes]] = None

    def is_available(self) -> bool:
        return bool(shutil.which("arecord") and shutil.which("aplay"))

    def record_chunk(self, duration_ms: int = 100) -> bytes:
        if self.echo_gate.should_mute():
            time.sleep(duration_ms / 1000.0)
            return b""
        sec = max(0.05, duration_ms / 1000.0)
        num_frames = max(1, int(round(self.sample_rate * sec)))
        expected_bytes = num_frames * 2
        base_cmd = [
            "arecord",
            "-q",
            "-t",
            "raw",
            "-f",
            "S16_LE",
            "-c",
            "1",
            "-r",
            str(self.sample_rate),
        ]
        if duration_ms >= 1000 and duration_ms % 1000 == 0:
            proc = subprocess.run(
                base_cmd + ["-d", str(duration_ms // 1000)],
                capture_output=True,
                timeout=max(2.0, sec + 1.0),
            )
            return proc.stdout if proc.returncode == 0 else b""

        proc = subprocess.run(
            base_cmd + ["-s", str(num_frames)],
            capture_output=True,
            timeout=max(2.0, sec + 1.5),
        )
        if proc.returncode == 0:
            return proc.stdout[:expected_bytes]

        # Fallback for arecord builds without -s/--samples: read exact frame byte count.
        stream_proc = subprocess.Popen(
            base_cmd + ["-d", str(max(1, math.ceil(sec)))],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        )
        try:
            assert stream_proc.stdout is not None
            data = stream_proc.stdout.read(expected_bytes)
            return data if data else b""
        finally:
            if stream_proc.poll() is None:
                stream_proc.terminate()
                try:
                    stream_proc.wait(timeout=1.0)
                except subprocess.TimeoutExpired:
                    stream_proc.kill()

    def play_wav(self, wav_bytes: bytes, stop_event: Optional[threading.Event] = None) -> None:
        if not wav_bytes:
            return
        rate = self.sample_rate
        channels = 1
        if wav_bytes[:4] == b"RIFF":
            try:
                _pcm, wav_rate, wav_channels = wav_info(wav_bytes)
                if wav_rate > 0:
                    rate = wav_rate
                if wav_channels > 0:
                    channels = wav_channels
            except Exception:
                pass
        self.echo_gate.begin_playback()
        try:
            proc = subprocess.Popen(
                ["aplay", "-q", "-r", str(rate), "-c", str(channels), "-"],
                stdin=subprocess.PIPE,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            with self._lock:
                self._play_proc = proc
            assert proc.stdin is not None
            proc.stdin.write(wav_bytes)
            proc.stdin.close()
            while proc.poll() is None:
                if stop_event is not None and stop_event.is_set():
                    proc.terminate()
                    break
                time.sleep(0.03)
        finally:
            with self._lock:
                self._play_proc = None
            self.echo_gate.end_playback()

    def stop_playback(self) -> None:
        with self._lock:
            if self._play_proc is not None and self._play_proc.poll() is None:
                try:
                    self._play_proc.terminate()
                except Exception:
                    pass
            self.echo_gate.end_playback()


class MockAudioIO(AudioIO):
    """In-memory audio I/O for headless testing and macOS mock mode."""

    def __init__(self, sample_rate: int = 16000, echo_tail_ms: int = 250) -> None:
        super().__init__(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
        self._lock = threading.Lock()
        self._input_chunks: list[bytes] = []
        self.played_wavs: list[bytes] = []
        self.stopped_count = 0

    def is_available(self) -> bool:
        return True

    def push_input_chunk(self, pcm_bytes: bytes) -> None:
        with self._lock:
            self._input_chunks.append(pcm_bytes)

    def record_chunk(self, duration_ms: int = 100) -> bytes:
        if self.echo_gate.should_mute():
            return b""
        with self._lock:
            if self._input_chunks:
                return self._input_chunks.pop(0)
        num_samples = max(1, int(self.sample_rate * duration_ms / 1000.0))
        return b"\x00\x00" * num_samples

    def play_wav(self, wav_bytes: bytes, stop_event: Optional[threading.Event] = None) -> None:
        if stop_event is not None and stop_event.is_set():
            return
        self.echo_gate.begin_playback()
        try:
            with self._lock:
                self.played_wavs.append(wav_bytes)
        finally:
            self.echo_gate.end_playback()

    def stop_playback(self) -> None:
        self.stopped_count += 1
        self.echo_gate.end_playback()


def create_audio_io(sample_rate: int = 16000, echo_tail_ms: int = 250, mock: bool = False) -> AudioIO:
    """Create the best available AudioIO implementation."""
    if mock:
        return MockAudioIO(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
    maix_io = MaixAudioIO(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
    if maix_io.is_available():
        return maix_io
    alsa_io = AlsaAudioIO(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
    if alsa_io.is_available():
        return alsa_io
    return MockAudioIO(sample_rate=sample_rate, echo_tail_ms=echo_tail_ms)
