"""Performance, concurrency, half-duplex, and NPU exclusivity tests for pinea_hw.voice."""

from __future__ import annotations

import io
import math
import struct
import subprocess
import sys
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import VoiceConfig  # noqa: E402
from pinea_hw.voice import (  # noqa: E402
    ASRProvider,
    AudioIO,
    MaixAudioIO,
    MeloTTSNPU,
    MockASR,
    MockAudioIO,
    MockTTS,
    SenseVoiceNPUASR,
    SentenceSplitter,
    TTSProvider,
    VoicePipeline,
    compute_rms,
    pcm_to_wav,
    split_sentences,
    wav_to_pcm,
)
from pinea_hw.voice import audio_io as audio_io_mod  # noqa: E402
from pinea_hw.voice.audio_io import (  # noqa: E402
    _compute_rms_python,
    _detect_aplay_device,
    _resample_pcm16,
)


def make_tone_pcm(amplitude: int = 3000, samples: int = 1600, sample_rate: int = 16000) -> bytes:
    buf = bytearray()
    for i in range(samples):
        val = int(amplitude * math.sin(2.0 * math.pi * 440.0 * i / sample_rate))
        buf.extend(struct.pack("<h", val))
    return bytes(buf)


class TestVoicePerf(unittest.TestCase):
    def test_two_stage_tts_pipelining_overlaps_synth_and_playback(self) -> None:
        events: list[tuple[str, str, float]] = []
        t0 = time.monotonic()

        class TimedTTS(TTSProvider):
            name = "timed"

            def synthesize(self, text: str) -> bytes:
                events.append(("synth_start", text, time.monotonic() - t0))
                time.sleep(0.08)
                events.append(("synth_end", text, time.monotonic() - t0))
                return pcm_to_wav(make_tone_pcm(samples=160), sample_rate=16000)

        class TimedAudioIO(MockAudioIO):
            def play_wav(self, wav_bytes: bytes, stop_event=None) -> None:
                idx = str(len(self.played_wavs))
                events.append(("play_start", idx, time.monotonic() - t0))
                time.sleep(0.08)
                super().play_wav(wav_bytes, stop_event=stop_event)
                events.append(("play_end", idx, time.monotonic() - t0))

        audio = TimedAudioIO(echo_tail_ms=0)
        tts = TimedTTS()
        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="mock", tts_provider="mock"),
            audio_io=audio,
            asr=MockASR(),
            tts=tts,
        )
        try:
            start = time.monotonic()
            sentences = pipe.speak("第一句完成。第二句完成。第三句完成。", block=True)
            elapsed = time.monotonic() - start

            self.assertEqual(len(sentences), 3)
            self.assertEqual(len(audio.played_wavs), 3)
            # Sequential would take >= 3 * (0.08 + 0.08) = 0.48s; pipelined takes ~0.32s.
            self.assertLess(elapsed, 0.42)

            play1_end = next(ts for kind, label, ts in events if kind == "play_end" and label == "0")
            synth2_start = next(ts for kind, label, ts in events if kind == "synth_start" and label == "第二句完成。")
            self.assertLess(synth2_start, play1_end)
        finally:
            pipe.stop()

    def test_instant_interrupt_drops_queued_audio_under_50ms(self) -> None:
        play_started = threading.Event()
        play_released = threading.Event()

        class BlockingAudioIO(AudioIO):
            def __init__(self) -> None:
                super().__init__(sample_rate=16000, echo_tail_ms=0)
                self.played_count = 0
                self.stop_calls = 0

            def is_available(self) -> bool:
                return True

            def record_chunk(self, duration_ms: int = 100) -> bytes:
                return b""

            def play_wav(self, wav_bytes: bytes, stop_event=None) -> None:
                self.played_count += 1
                play_started.set()
                if stop_event is not None:
                    stop_event.wait(timeout=2.0)
                play_released.set()

            def stop_playback(self) -> None:
                self.stop_calls += 1

        audio = BlockingAudioIO()
        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="mock", tts_provider="mock"),
            audio_io=audio,
            asr=MockASR(),
            tts=MockTTS(),
        )
        try:
            pipe.speak("第一句。第二句。第三句。第四句。", block=False)
            self.assertTrue(play_started.wait(timeout=1.0))
            before_gen = pipe._tts_gen

            t0 = time.monotonic()
            pipe.interrupt()
            elapsed = time.monotonic() - t0

            self.assertLess(elapsed, 0.05)
            self.assertGreater(pipe._tts_gen, before_gen)
            self.assertTrue(play_released.wait(timeout=0.5))
            time.sleep(0.05)
            self.assertEqual(audio.played_count, 1)
            self.assertFalse(pipe.is_speaking)
            self.assertGreaterEqual(audio.stop_calls, 1)
        finally:
            pipe.stop()

    def test_exclusive_npu_lifecycle_and_thread_safe_loading(self) -> None:
        sv_inits = 0
        melo_inits = 0
        active_engines = {"count": 0, "max": 0}
        count_lock = threading.Lock()

        class FakeSensevoice:
            def __init__(self, model_path: str, stream: bool = False) -> None:
                nonlocal sv_inits
                sv_inits += 1
                with count_lock:
                    active_engines["count"] += 1
                    active_engines["max"] = max(active_engines["max"], active_engines["count"])
                time.sleep(0.02)

            def start(self) -> None:
                pass

            def is_ready(self, block: bool = False) -> bool:
                return True

            def refer(self, _wav_path: str) -> str:
                return "你好"

            def stop(self) -> None:
                with count_lock:
                    active_engines["count"] -= 1

        class FakeMeloTTS:
            def __init__(self, model_path: str, language: str = "zh") -> None:
                nonlocal melo_inits
                melo_inits += 1
                with count_lock:
                    active_engines["count"] += 1
                    active_engines["max"] = max(active_engines["max"], active_engines["count"])
                time.sleep(0.02)

            def samplerate(self) -> int:
                return 44100

            def infer(self, _text: str, output_pcm: bool = True) -> bytes:
                return make_tone_pcm(samples=441, sample_rate=44100)

            def close(self) -> None:
                with count_lock:
                    active_engines["count"] -= 1

        sv = SenseVoiceNPUASR(sensevoice_cls=FakeSensevoice)
        melo = MeloTTSNPU(melotts_cls=FakeMeloTTS)

        # Concurrent calls must never double-load either NPU model.
        pcm = make_tone_pcm(samples=320)
        threads = [threading.Thread(target=sv.transcribe, args=(pcm,)) for _ in range(4)]
        for t in threads:
            t.start()
        for t in threads:
            t.join(timeout=2.0)
        self.assertEqual(sv_inits, 1)
        self.assertTrue(sv.is_loaded)
        sv.close()
        self.assertFalse(sv.is_loaded)

        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="sensevoice_npu", tts_provider="melotts_npu"),
            audio_io=MockAudioIO(echo_tail_ms=0),
            asr=sv,
            tts=melo,
            exclusive_npu=True,
        )
        try:
            pipe.start_ptt()
            pipe.process_audio_chunk(pcm)
            self.assertEqual(pipe.stop_ptt(), "你好")
            self.assertTrue(sv.is_loaded)
            self.assertFalse(melo.is_loaded)

            pipe.speak("收到指令。", block=True)
            self.assertFalse(sv.is_loaded)
            self.assertTrue(melo.is_loaded)

            pipe.start_ptt()
            pipe.process_audio_chunk(pcm)
            self.assertEqual(pipe.stop_ptt(), "你好")
            self.assertTrue(sv.is_loaded)
            self.assertFalse(melo.is_loaded)
            self.assertEqual(active_engines["max"], 1)
            self.assertEqual(melo_inits, 1)
        finally:
            pipe.stop()
        self.assertFalse(sv.is_loaded)
        self.assertFalse(melo.is_loaded)

    def test_maix_half_duplex_chunking_and_aplay_fallback(self) -> None:
        events: list[str] = []
        played_chunks: list[bytes] = []

        class FakeRecorder:
            def __init__(self, sample_rate: int = 16000, channel: int = 1) -> None:
                events.append(f"rec_open:{sample_rate}:{channel}")

            def record(self, duration_ms: int) -> bytes:
                events.append(f"rec:{duration_ms}")
                return b"\x01\x00" * 160

            def close(self) -> None:
                events.append("rec_close")

        class FakePlayer:
            def __init__(self, sample_rate: int = 16000, channel: int = 1) -> None:
                events.append(f"play_open:{sample_rate}:{channel}")

            def play(self, chunk: bytes) -> None:
                played_chunks.append(chunk)

            def stop(self) -> None:
                events.append("play_stop")

            def close(self) -> None:
                events.append("play_close")

        fake_mod = SimpleNamespace(Recorder=FakeRecorder, Player=FakePlayer)
        io_dev = MaixAudioIO(sample_rate=16000, echo_tail_ms=0, audio_module=fake_mod, use_aplay=False)

        # Record -> Play -> Record releases the opposing codec handle first.
        io_dev.record_chunk(100)
        pcm_44k = make_tone_pcm(samples=44100, sample_rate=44100)
        wav_44k = pcm_to_wav(pcm_44k, sample_rate=44100)
        io_dev.play_wav(wav_44k)
        io_dev.record_chunk(100)

        self.assertIn("rec_close", events)
        self.assertIn("play_close", events)
        self.assertLess(events.index("rec_close"), events.index("play_open:44100:1"))
        self.assertLess(events.index("play_close"), events.index("rec_open:16000:1", events.index("play_open:44100:1")))

        # 400ms chunks aligned to 1024 frames: ((int(44100 * 0.40) + 1023) // 1024) * 1024 = 18432 frames = 36864 bytes.
        self.assertEqual(len(played_chunks[0]), 18432 * 2)
        self.assertEqual(b"".join(played_chunks), pcm_44k)
        io_dev.close()

        # Verify aplay path succeeds cleanly without touching Player, and falls back on OSError / non-zero exit.
        played_chunks.clear()
        aplay_io = MaixAudioIO(sample_rate=16000, echo_tail_ms=0, audio_module=fake_mod, use_aplay=True)

        class FakeProc:
            def __init__(self, rc: int) -> None:
                self.stdin = io.BytesIO()
                self.returncode = rc

            def poll(self):
                return self.returncode

            def terminate(self) -> None:
                pass

            def wait(self, timeout=None) -> int:
                return self.returncode

            def kill(self) -> None:
                pass

        with patch("pinea_hw.voice.audio_io.subprocess.Popen", return_value=FakeProc(0)):
            aplay_io.play_wav(wav_44k)
        self.assertEqual(played_chunks, [])

        with patch("pinea_hw.voice.audio_io.subprocess.Popen", return_value=FakeProc(1)):
            aplay_io.play_wav(wav_44k)
        self.assertEqual(b"".join(played_chunks), pcm_44k)

        played_chunks.clear()
        with patch("pinea_hw.voice.audio_io.subprocess.Popen", side_effect=OSError("no aplay")):
            aplay_io.play_wav(wav_44k)
        self.assertEqual(b"".join(played_chunks), pcm_44k)
        aplay_io.close()

    def test_compute_rms_numpy_matches_python(self) -> None:
        cases = [
            b"",
            b"\x01",
            b"\x00\x00" * 100,
            struct.pack("<4h", -32768, 32767, -12345, 23456) + b"\x7f",
            make_tone_pcm(amplitude=15000, samples=1600),
        ]
        for pcm in cases:
            expected = _compute_rms_python(pcm)
            actual = compute_rms(pcm)
            self.assertAlmostEqual(actual, expected, places=6)
            with patch("pinea_hw.voice.audio_io.np", None):
                self.assertAlmostEqual(compute_rms(pcm), expected, places=6)

    def test_clause_coalescing_and_stop_ptt_async_tail_capture(self) -> None:
        splitter = SentenceSplitter(min_clause_chars=12)
        self.assertEqual(splitter.feed("好的，明白了；"), [])
        self.assertEqual(splitter.feed("现在开始。"), ["好的，明白了；现在开始。"])
        self.assertEqual(splitter.feed("1.\n打开设置。"), ["1.\n打开设置。"])
        self.assertEqual(split_sentences("1.\n第一项。\n2.\n第二项。"), ["1.\n第一项。", "2.\n第二项。"])

        in_chunk = threading.Event()
        tail_pcm = make_tone_pcm(amplitude=2500, samples=320)

        class TailAudioIO(AudioIO):
            def __init__(self) -> None:
                super().__init__(sample_rate=16000, echo_tail_ms=0)
                self.calls = 0

            def is_available(self) -> bool:
                return True

            def record_chunk(self, duration_ms: int = 100) -> bytes:
                self.calls += 1
                if self.calls == 1:
                    in_chunk.set()
                    time.sleep(0.05)
                    return tail_pcm
                return b""

            def play_wav(self, wav_bytes: bytes, stop_event=None) -> None:
                pass

            def stop_playback(self) -> None:
                pass

        done = threading.Event()
        transcripts: list[str] = []
        asr = MockASR(responses=["尾音完整"])
        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="mock", tts_provider="mock", trigger="ptt"),
            audio_io=TailAudioIO(),
            asr=asr,
            tts=MockTTS(),
            on_transcript=lambda txt: (transcripts.append(txt), done.set()),
        )
        try:
            pipe.start()
            pipe.start_ptt()
            self.assertTrue(in_chunk.wait(timeout=1.0))
            t0 = time.monotonic()
            worker = pipe.stop_ptt_async()
            self.assertLess(time.monotonic() - t0, 0.05)
            self.assertIsNotNone(worker)
            self.assertTrue(done.wait(timeout=1.0))
            self.assertEqual(transcripts, ["尾音完整"])
            self.assertEqual(asr.calls, [tail_pcm])
        finally:
            pipe.stop()

    def test_detect_aplay_device_parses_and_caches_non_hdmi(self) -> None:
        maix_aplay_l = (
            "**** List of PLAYBACK Hardware Devices ****\n"
            "card 0: ax620e [ax620e], device 0: ax620e-hdmi [ax620e-hdmi]\n"
            "  Subdevices: 1/1\n"
            "card 0: ax620e [ax620e], device 1: 23f2000.audio_codec-audio [23f2000.audio_codec-audio]\n"
            "  Subdevices: 1/1\n"
        )
        run_calls = 0

        def fake_run(cmd, **_kwargs):
            nonlocal run_calls
            run_calls += 1
            return subprocess.CompletedProcess(cmd, 0, stdout=maix_aplay_l, stderr="")

        with audio_io_mod._aplay_cache_lock:
            audio_io_mod._aplay_device_cache = audio_io_mod._APLAY_DEVICE_UNSET
        try:
            with patch("pinea_hw.voice.audio_io.os.path.exists", return_value=False), patch(
                "pinea_hw.voice.audio_io.subprocess.run", side_effect=fake_run
            ):
                self.assertEqual(_detect_aplay_device(), "plughw:0,1")
                self.assertEqual(_detect_aplay_device(), "plughw:0,1")
                self.assertEqual(run_calls, 1)

            with patch("pinea_hw.voice.audio_io.os.path.exists", return_value=True):
                self.assertIsNone(_detect_aplay_device(refresh=True))
        finally:
            with audio_io_mod._aplay_cache_lock:
                audio_io_mod._aplay_device_cache = audio_io_mod._APLAY_DEVICE_UNSET

    def test_resample_pcm16_44100_to_48000_and_aplay_plughw(self) -> None:
        pcm_44k = make_tone_pcm(amplitude=4000, samples=4410, sample_rate=44100)
        resampled_np = _resample_pcm16(pcm_44k, 44100, 48000, channels=1)
        self.assertEqual(len(resampled_np), 4800 * 2)
        with patch("pinea_hw.voice.audio_io.np", None):
            resampled_py = _resample_pcm16(pcm_44k, 44100, 48000, channels=1)
        self.assertEqual(len(resampled_py), 4800 * 2)

        # Stereo interleaving sanity check
        stereo_src = struct.pack("<4h", 0, 1000, 1000, 3000)
        stereo_dst = _resample_pcm16(stereo_src, 16000, 32000, channels=2)
        self.assertEqual(len(stereo_dst), 4 * 2 * 2)

        wav_44k = pcm_to_wav(pcm_44k, sample_rate=44100, channels=1)
        popen_cmds: list[list[str]] = []
        piped_wavs: list[bytes] = []

        class CaptureProc:
            def __init__(self, rc: int, err: bytes = b"") -> None:
                self.stdin = io.BytesIO()
                self.stderr = io.BytesIO(err)
                self.returncode = rc

            def poll(self):
                return self.returncode

            def terminate(self) -> None:
                pass

            def wait(self, timeout=None) -> int:
                return self.returncode

            def kill(self) -> None:
                pass

        def fake_popen(cmd, **_kwargs):
            popen_cmds.append(list(cmd))
            proc = CaptureProc(0)
            orig_close = proc.stdin.close

            def capture_close() -> None:
                piped_wavs.append(proc.stdin.getvalue())
                orig_close()

            proc.stdin.close = capture_close  # type: ignore[method-assign]
            return proc

        io_dev = MaixAudioIO(sample_rate=16000, echo_tail_ms=0, use_aplay=True)
        with patch("pinea_hw.voice.audio_io._detect_aplay_device", return_value="plughw:0,1"), patch(
            "pinea_hw.voice.audio_io.subprocess.Popen", side_effect=fake_popen
        ):
            self.assertTrue(io_dev._play_via_aplay(wav_44k, None))

        self.assertEqual(popen_cmds, [["aplay", "-D", "plughw:0,1", "-q", "-"]])
        out_pcm, out_rate = wav_to_pcm(piped_wavs[0])
        self.assertEqual(out_rate, 48000)
        self.assertEqual(len(out_pcm), 4800 * 2)

        # Unknown sample rate (e.g. 22050 Hz) retries once resampled to 48000 Hz after rc=1.
        wav_22k = pcm_to_wav(make_tone_pcm(samples=2205, sample_rate=22050), sample_rate=22050)
        retry_rates: list[int] = []
        attempt_rcs = [1, 0]

        def fake_retry_popen(cmd, **_kwargs):
            rc = attempt_rcs.pop(0)
            proc = CaptureProc(rc, err=b"Unable to install hw params" if rc else b"")
            orig_close = proc.stdin.close

            def capture_close() -> None:
                _p, r = wav_to_pcm(proc.stdin.getvalue())
                retry_rates.append(r)
                orig_close()

            proc.stdin.close = capture_close  # type: ignore[method-assign]
            return proc

        with patch("pinea_hw.voice.audio_io._detect_aplay_device", return_value="plughw:0,1"), patch(
            "pinea_hw.voice.audio_io.subprocess.Popen", side_effect=fake_retry_popen
        ):
            self.assertTrue(io_dev._play_via_aplay(wav_22k, None))
        self.assertEqual(retry_rates, [22050, 48000])
        io_dev.close()

    def test_auto_npu_memory_threshold_and_start_prewarm(self) -> None:
        warmed = threading.Event()

        class FakeSensevoice:
            def __init__(self, model_path: str, stream: bool = False) -> None:
                pass

            def start(self) -> None:
                pass

            def is_ready(self, block: bool = False) -> bool:
                warmed.set()
                return True

            def refer(self, _wav_path: str) -> str:
                return "你好"

            def stop(self) -> None:
                pass

        class FakeMeloTTS:
            def __init__(self, model_path: str, language: str = "zh") -> None:
                pass

            def samplerate(self) -> int:
                return 44100

            def infer(self, _text: str, output_pcm: bool = True) -> bytes:
                return make_tone_pcm(samples=441, sample_rate=44100)

            def close(self) -> None:
                pass

        sv = SenseVoiceNPUASR(sensevoice_cls=FakeSensevoice)
        melo = MeloTTSNPU(melotts_cls=FakeMeloTTS)
        pcm = make_tone_pcm(samples=320)
        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="sensevoice_npu", tts_provider="melotts_npu"),
            audio_io=MockAudioIO(echo_tail_ms=0),
            asr=sv,
            tts=melo,
            exclusive_npu=None,
            low_mem_unload_mb=95.0,
        )
        try:
            pipe.start()
            self.assertTrue(warmed.wait(timeout=1.5))
            self.assertTrue(sv.is_loaded)

            with patch("pinea_hw.voice.pipeline._read_mem_available_mb", return_value=154.1):
                pipe.start_ptt()
                pipe.process_audio_chunk(pcm)
                self.assertEqual(pipe.stop_ptt(), "你好")
                pipe.speak("保持双模型加载。", block=True)
                self.assertTrue(sv.is_loaded)
                self.assertTrue(melo.is_loaded)

            with patch("pinea_hw.voice.pipeline._read_mem_available_mb", return_value=80.0):
                pipe.start_ptt()
                pipe.process_audio_chunk(pcm)
                self.assertEqual(pipe.stop_ptt(), "你好")
                self.assertTrue(sv.is_loaded)
                self.assertFalse(melo.is_loaded)

                pipe.speak("低内存自动卸载。", block=True)
                self.assertFalse(sv.is_loaded)
                self.assertTrue(melo.is_loaded)
        finally:
            pipe.stop()

    def test_set_trigger_fast_and_vad_error_backoff(self) -> None:
        class FailingASR(ASRProvider):
            name = "openai"

            def __init__(self) -> None:
                self.calls = 0

            def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
                self.calls += 1
                raise ConnectionResetError(104, "Connection reset by peer")

        audio = MockAudioIO(echo_tail_ms=0)
        asr = FailingASR()
        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="openai", tts_provider="mock", trigger="ptt", vad_rms_threshold=200.0),
            audio_io=audio,
            asr=asr,
            tts=MockTTS(),
        )
        try:
            pipe.start()
            t0 = time.monotonic()
            pipe.set_trigger("vad")
            self.assertLess(time.monotonic() - t0, 0.05)
            self.assertEqual(pipe.trigger_mode, "vad")

            speech = make_tone_pcm(amplitude=3000, samples=1600)
            silence = b"\x00\x00" * 1600
            for _ in range(3):
                for _ in range(3):
                    audio.push_input_chunk(speech)
                for _ in range(9):
                    audio.push_input_chunk(silence)

            # Wait ~1.1s: with 0.8s error backoff, repeated failures stay throttled instead of 200ms spamming.
            deadline = time.monotonic() + 1.1
            while time.monotonic() < deadline and asr.calls < 2:
                time.sleep(0.05)
            self.assertGreaterEqual(asr.calls, 1)
            self.assertLessEqual(asr.calls, 2)

            t1 = time.monotonic()
            pipe.set_trigger("ptt")
            self.assertLess(time.monotonic() - t1, 0.05)
            self.assertEqual(pipe.trigger_mode, "ptt")
        finally:
            pipe.stop()


if __name__ == "__main__":
    unittest.main()
