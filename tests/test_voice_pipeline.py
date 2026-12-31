"""Tests for audio echo gating, RMS VAD, sentence splitting, ASR/TTS, and VoicePipeline."""

from __future__ import annotations

import io
import json
import math
import os
import struct
import subprocess
import sys
import threading
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import httpx

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "device-app"))

from pinea_hw.config import VoiceConfig  # noqa: E402
from pinea_hw.safety import EStopController  # noqa: E402
from pinea_hw.voice import (  # noqa: E402
    AlsaAudioIO,
    EchoGate,
    MaixAudioIO,
    MeloTTSNPU,
    MockASR,
    MockAudioIO,
    MockTTS,
    OpenAIASR,
    OpenAITTS,
    SenseVoiceNPUASR,
    SentenceSplitter,
    VoiceActivityDetector,
    VoicePipeline,
    compute_rms,
    pcm_to_wav,
    split_sentences,
    wav_to_pcm,
)


def make_tone_pcm(amplitude: int = 3000, samples: int = 1600, sample_rate: int = 16000) -> bytes:
    buf = bytearray()
    for i in range(samples):
        val = int(amplitude * math.sin(2.0 * math.pi * 440.0 * i / sample_rate))
        buf.extend(struct.pack("<h", val))
    return bytes(buf)


class TestVoicePipeline(unittest.TestCase):
    def test_rms_and_wav_roundtrip(self) -> None:
        silence = b"\x00\x00" * 400
        self.assertEqual(compute_rms(silence), 0.0)
        tone = make_tone_pcm(amplitude=2000, samples=800)
        self.assertGreater(compute_rms(tone), 1000.0)

        wav = pcm_to_wav(tone, sample_rate=16000)
        pcm_out, rate = wav_to_pcm(wav)
        self.assertEqual(rate, 16000)
        self.assertEqual(pcm_out, tone)

    def test_echo_gate_tail_suppression(self) -> None:
        gate = EchoGate(tail_ms=250)
        self.assertFalse(gate.should_mute(now=10.0))
        gate.begin_playback()
        self.assertTrue(gate.should_mute(now=10.1))
        gate.end_playback(now=10.5)
        self.assertTrue(gate.should_mute(now=10.6))
        self.assertTrue(gate.should_mute(now=10.74))
        self.assertFalse(gate.should_mute(now=10.76))

    def test_vad_detects_utterance(self) -> None:
        vad = VoiceActivityDetector(threshold=500.0, start_frames=2, end_silence_frames=3)
        silence = b"\x00\x00" * 320
        speech = make_tone_pcm(amplitude=3000, samples=320)

        self.assertIsNone(vad.process_chunk(silence))
        self.assertIsNone(vad.process_chunk(speech))
        self.assertIsNone(vad.process_chunk(speech))
        self.assertIsNone(vad.process_chunk(silence))
        self.assertIsNone(vad.process_chunk(silence))
        utt = vad.process_chunk(silence)
        self.assertIsNotNone(utt)
        assert utt is not None
        self.assertEqual(len(utt), len(speech) * 2 + len(silence) * 3)

    def test_sentence_splitter_streaming(self) -> None:
        text = "你好，这是第一句。Second sentence!第三句？\nFourth;"
        self.assertEqual(
            split_sentences(text),
            ["你好，这是第一句。", "Second sentence!", "第三句？", "Fourth;"],
        )

        splitter = SentenceSplitter()
        self.assertEqual(splitter.feed("正在处理"), [])
        self.assertEqual(splitter.feed("请求。接下来"), ["正在处理请求。"])
        self.assertEqual(splitter.feed("查看屏幕"), [])
        self.assertEqual(splitter.flush(), ["接下来查看屏幕"])

    def test_openai_asr_and_tts_via_httpx(self) -> None:
        wav_reply = pcm_to_wav(make_tone_pcm(amplitude=1000, samples=160), sample_rate=16000)

        def handler(request: httpx.Request) -> httpx.Response:
            if request.url.path.endswith("/audio/transcriptions"):
                return httpx.Response(200, json={"text": "打开浏览器"})
            if request.url.path.endswith("/audio/speech"):
                body = json.loads(request.content.decode("utf-8"))
                self.assertEqual(body["input"], "已完成。")
                return httpx.Response(200, content=wav_reply, headers={"Content-Type": "audio/wav"})
            return httpx.Response(404)

        transport = httpx.MockTransport(handler)
        asr = OpenAIASR(base_url="https://api.example.com/v1", api_key="k", transport=transport)
        self.assertEqual(asr.transcribe(make_tone_pcm(samples=320)), "打开浏览器")

        tts = OpenAITTS(base_url="https://api.example.com/v1", api_key="k", transport=transport)
        self.assertEqual(tts.synthesize("已完成。"), wav_reply)

    def test_sensevoice_npu_wrapper_cleans_tempfile(self) -> None:
        observed_paths: list[str] = []
        lifecycle_events: list[str] = []

        class FakeSensevoice:
            def __init__(self, model_path: str, stream: bool = False) -> None:
                self.model_path = model_path
                self.stream = stream
                self.started = False
                self.ready_checked = False
                self.stopped = False
                lifecycle_events.append("init")

            def start(self) -> None:
                self.started = True
                lifecycle_events.append("start")

            def is_ready(self, block: bool = False) -> bool:
                if not self.started or not block:
                    raise AssertionError("is_ready(block=True) must be called after start()")
                self.ready_checked = True
                lifecycle_events.append("is_ready")
                return True

            def refer(self, wav_path: str) -> str:
                if not (self.started and self.ready_checked):
                    raise RuntimeError("Engine not started/ready")
                observed_paths.append(wav_path)
                self.existed = os.path.exists(wav_path)
                return "离线识别成功"

            def stop(self) -> None:
                self.stopped = True
                lifecycle_events.append("stop")

        asr = SenseVoiceNPUASR(model_path="/root/models/sensevoice-maixcam2/model.mud", sensevoice_cls=FakeSensevoice)
        result = asr.transcribe(make_tone_pcm(samples=320))
        self.assertEqual(result, "离线识别成功")
        self.assertEqual(lifecycle_events, ["init", "start", "is_ready"])
        self.assertEqual(len(observed_paths), 1)
        self.assertFalse(os.path.exists(observed_paths[0]))
        asr.close()
        self.assertEqual(lifecycle_events, ["init", "start", "is_ready", "stop"])
        self.assertIsNone(asr._engine)

    def test_melotts_npu_and_44100_playback(self) -> None:
        calls: list[tuple[str, object]] = []
        closed_engines: list[bool] = []

        class FakeMeloTTS:
            def __init__(self, model_path: str, language: str = "zh") -> None:
                calls.append(("init", (model_path, language)))

            def samplerate(self) -> int:
                return 44100

            def infer(self, text: str, output_pcm: bool = False) -> bytes:
                calls.append(("infer", (text, output_pcm)))
                self.assert_true = output_pcm
                return make_tone_pcm(amplitude=1000, samples=441, sample_rate=44100)

            def close(self) -> None:
                closed_engines.append(True)

        tts = MeloTTSNPU(model_path="/root/models/melotts", melotts_cls=FakeMeloTTS)
        wav_bytes = tts.synthesize("你好，松果测试")
        self.assertEqual(calls[0], ("init", ("/root/models/melotts/melotts-zh.mud", "zh")))
        self.assertEqual(calls[1], ("infer", ("你好，松果测试", True)))
        pcm, rate = wav_to_pcm(wav_bytes)
        self.assertEqual(rate, 44100)
        self.assertEqual(len(pcm), 441 * 2)

        # MaixAudioIO recreates Player at 44100 Hz when WAV rate changes from 16000 Hz
        created_players: list[tuple[int, int]] = []
        played_chunks: list[bytes] = []

        class FakePlayer:
            def __init__(self, sample_rate: int = 16000, channel: int = 1) -> None:
                created_players.append((sample_rate, channel))

            def play(self, chunk: bytes) -> None:
                played_chunks.append(chunk)

            def stop(self) -> None:
                pass

            def close(self) -> None:
                pass

        fake_audio_mod = SimpleNamespace(Player=FakePlayer, Recorder=lambda **kw: None)
        maix_io = MaixAudioIO(sample_rate=16000, echo_tail_ms=0, audio_module=fake_audio_mod)
        maix_io.play_wav(pcm_to_wav(make_tone_pcm(samples=160), sample_rate=16000))
        maix_io.play_wav(wav_bytes)
        self.assertEqual(created_players, [(16000, 1), (44100, 1)])
        self.assertEqual(b"".join(played_chunks[1:]), pcm)
        maix_io.close()
        tts.close()
        self.assertEqual(closed_engines, [True])

    def test_alsa_audio_io_rates_and_short_record(self) -> None:
        alsa = AlsaAudioIO(sample_rate=16000, echo_tail_ms=0)
        wav_44k = pcm_to_wav(make_tone_pcm(samples=441, sample_rate=44100), sample_rate=44100)

        popen_cmds: list[list[str]] = []

        class FakePlayProc:
            def __init__(self) -> None:
                self.stdin = io.BytesIO()
                self._polled = False

            def poll(self):
                return 0

            def terminate(self) -> None:
                pass

        def fake_popen(cmd, **_kwargs):
            popen_cmds.append(list(cmd))
            return FakePlayProc()

        with patch("pinea_hw.voice.audio_io.subprocess.Popen", side_effect=fake_popen):
            alsa.play_wav(wav_44k)
        self.assertEqual(popen_cmds[0][:6], ["aplay", "-q", "-r", "44100", "-c", "1"])

        run_cmds: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            run_cmds.append(list(cmd))
            return subprocess.CompletedProcess(cmd, 0, stdout=b"\x01\x00" * 1600, stderr=b"")

        with patch("pinea_hw.voice.audio_io.subprocess.run", side_effect=fake_run):
            chunk = alsa.record_chunk(duration_ms=100)
        self.assertEqual(len(chunk), 3200)
        self.assertNotIn("-d", run_cmds[0])
        self.assertIn("-s", run_cmds[0])
        idx = run_cmds[0].index("-s")
        self.assertEqual(run_cmds[0][idx + 1], "1600")

    def test_pipeline_stop_ptt_async_and_provider_close(self) -> None:
        closed_asr: list[bool] = []
        closed_tts: list[bool] = []

        class SlowASR(MockASR):
            def transcribe(self, pcm16_bytes: bytes, sample_rate: int = 16000) -> str:
                time.sleep(0.08)
                return super().transcribe(pcm16_bytes, sample_rate=sample_rate)

            def close(self) -> None:
                closed_asr.append(True)

        class TrackingTTS(MockTTS):
            def close(self) -> None:
                closed_tts.append(True)

        transcripts: list[str] = []
        done = threading.Event()
        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="mock", tts_provider="mock", trigger="ptt"),
            audio_io=MockAudioIO(),
            asr=SlowASR(responses=["异步识别"]),
            tts=TrackingTTS(),
            on_transcript=lambda txt: (transcripts.append(txt), done.set()),
        )
        pipe.start_ptt()
        pipe.process_audio_chunk(make_tone_pcm(samples=400))
        t0 = time.monotonic()
        thread = pipe.stop_ptt_async()
        elapsed = time.monotonic() - t0
        self.assertIsNotNone(thread)
        self.assertLess(elapsed, 0.05)
        self.assertTrue(done.wait(timeout=1.5))
        self.assertEqual(transcripts, ["异步识别"])
        pipe.set_providers(asr_provider="mock", tts_provider="mock")
        self.assertEqual(closed_asr, [True])
        self.assertEqual(closed_tts, [True])
        pipe.stop()

    def test_pipeline_ptt_streaming_tts_and_barge_in(self) -> None:
        estop = EStopController()
        audio_io = MockAudioIO(echo_tail_ms=250)
        asr = MockASR(responses=["帮我截图"])
        tts = MockTTS()
        transcripts: list[str] = []

        pipe = VoicePipeline(
            config=VoiceConfig(asr_provider="mock", tts_provider="mock", trigger="ptt"),
            estop=estop,
            audio_io=audio_io,
            asr=asr,
            tts=tts,
            on_transcript=transcripts.append,
        )

        # PTT capture & transcribe
        pipe.start_ptt()
        pipe.process_audio_chunk(make_tone_pcm(samples=400))
        text = pipe.stop_ptt()
        self.assertEqual(text, "帮我截图")
        self.assertEqual(transcripts, ["帮我截图"])

        # Streaming TTS delta splitting
        pipe.feed_stream_delta("第一句完成。")
        pipe.feed_stream_delta("第二句")
        pipe.finish_stream(block=True)
        self.assertEqual(tts.synthesized_texts, ["第一句完成。", "第二句"])
        self.assertEqual(len(audio_io.played_wavs), 2)

        # Barge-in interrupt resets queue & calls stop_playback
        before_stops = audio_io.stopped_count
        pipe.interrupt()
        self.assertGreater(audio_io.stopped_count, before_stops)
        pipe.stop()


if __name__ == "__main__":
    unittest.main()
