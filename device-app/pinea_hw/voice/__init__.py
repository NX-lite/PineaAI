"""Voice capture, echo gating, VAD, ASR, TTS, and barge-in pipeline."""

from .asr import ASRProvider, MockASR, OpenAIASR, OpenBMBASR, SenseVoiceNPUASR, create_asr_provider
from .audio_io import (
    AlsaAudioIO,
    AudioIO,
    EchoGate,
    MaixAudioIO,
    MockAudioIO,
    VoiceActivityDetector,
    compute_rms,
    create_audio_io,
    pcm_to_wav,
    wav_to_pcm,
)
from .pipeline import VoicePipeline
from .tts import (
    MeloTTSNPU,
    MockTTS,
    OpenAITTS,
    OpenBMBVoxCPMTTS,
    SentenceSplitter,
    TTSProvider,
    create_tts_provider,
    split_sentences,
)

__all__ = [
    "ASRProvider",
    "AlsaAudioIO",
    "AudioIO",
    "EchoGate",
    "MaixAudioIO",
    "MeloTTSNPU",
    "MockASR",
    "MockAudioIO",
    "MockTTS",
    "OpenAIASR",
    "OpenAITTS",
    "OpenBMBASR",
    "OpenBMBVoxCPMTTS",
    "SenseVoiceNPUASR",
    "SentenceSplitter",
    "TTSProvider",
    "VoiceActivityDetector",
    "VoicePipeline",
    "compute_rms",
    "create_asr_provider",
    "create_audio_io",
    "create_tts_provider",
    "pcm_to_wav",
    "split_sentences",
    "wav_to_pcm",
]
