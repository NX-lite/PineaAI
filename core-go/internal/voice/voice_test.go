package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubAudioIO struct {
	mu      sync.Mutex
	played  [][]byte
	pcmFeed []byte
}

func (s *stubAudioIO) CaptureStream(ctx context.Context, _ int) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		if len(s.pcmFeed) > 0 {
			_, _ = pw.Write(s.pcmFeed)
		}
		<-ctx.Done()
	}()
	return pr, nil
}

func (s *stubAudioIO) PlayWAV(_ context.Context, wavBytes []byte, _ float64) error {
	s.mu.Lock()
	s.played = append(s.played, append([]byte(nil), wavBytes...))
	s.mu.Unlock()
	return nil
}

func (s *stubAudioIO) StopPlayback()         {}
func (s *stubAudioIO) IsPlaying() bool       { return false }
func (s *stubAudioIO) InEchoTail(_ int) bool { return false }
func (s *stubAudioIO) Close() error          { return nil }

type stubASR struct {
	name string
	text string
	err  error
}

func (s *stubASR) Name() string { return s.name }
func (s *stubASR) Close() error { return nil }
func (s *stubASR) Transcribe(_ context.Context, _ []byte, _ int) (string, error) {
	return s.text, s.err
}

type stubTTS struct {
	name string
}

func (s *stubTTS) Name() string { return s.name }
func (s *stubTTS) Close() error { return nil }
func (s *stubTTS) Synthesize(_ context.Context, text string) ([]byte, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	return PCMToWAV(make([]byte, 320), 16000, 1), nil
}

func TestAudioHelpersAndParseAlsa(t *testing.T) {
	out := "card 0: Audio [Axera Audio], device 1: i2s-hdmi [HDMI]\ncard 0: Audio [Axera Audio], device 0: codec [Analog]\n"
	if got := ParseAlsaDevice(out); got != "plughw:0,0" {
		t.Fatalf("expected non-HDMI plughw:0,0, got %s", got)
	}

	if v := NormalizeVolume(80); v < 0.79 || v > 0.81 {
		t.Fatalf("expected NormalizeVolume(80)=0.8, got %v", v)
	}
	if v := NormalizeVolume(1.8); v != 1.5 {
		t.Fatalf("expected NormalizeVolume(1.8)=1.5, got %v", v)
	}

	pcm := make([]byte, 320)
	for i := 0; i < 160; i++ {
		binary.LittleEndian.PutUint16(pcm[i*2:], 1000)
	}
	if rms := ComputeRMS(pcm); rms < 999 || rms > 1001 {
		t.Fatalf("expected rms=1000, got %v", rms)
	}

	wav := PCMToWAV(pcm, 16000, 1)
	decoded, sr, ch, err := WAVInfo(wav)
	if err != nil || sr != 16000 || ch != 1 || len(decoded) != len(pcm) {
		t.Fatalf("WAVInfo mismatch: sr=%d ch=%d len=%d err=%v", sr, ch, len(decoded), err)
	}

	rs := ResamplePCM16(pcm, 16000, 8000, 1)
	if len(rs) != len(pcm)/2 {
		t.Fatalf("expected half length resampled PCM, got %d vs %d", len(rs), len(pcm)/2)
	}

	wav44 := PCMToWAV(pcm, 44100, 1)
	wavCompat := ensureSupportedALSAPlayRate(wav44)
	_, srCompat, _, err := WAVInfo(wavCompat)
	if err != nil || srCompat != 48000 {
		t.Fatalf("expected 44100 Hz WAV resampled to 48000 Hz, got sr=%d err=%v", srCompat, err)
	}
	if _, srKeep, _, err := WAVInfo(ensureSupportedALSAPlayRate(wav)); err != nil || srKeep != 16000 {
		t.Fatalf("expected 16000 Hz WAV kept unchanged, got sr=%d err=%v", srKeep, err)
	}
}

func TestVoxCPMSSEStitchAndSplitter(t *testing.T) {
	pcm := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	wavChunk := PCMToWAV(pcm, 16000, 1)
	b64 := base64.StdEncoding.EncodeToString(wavChunk)
	sse := "data: {\"type\":\"speech.audio.delta\",\"audio\":\"" + b64 + "\"}\n\ndata: {\"type\":\"speech.audio.done\"}\n\n"
	stitched, err := ParseVoxCPMSSEAudio(sse)
	if err != nil || !bytes.HasPrefix(stitched, []byte("RIFF")) {
		t.Fatalf("unexpected stitched WAV: len=%d err=%v", len(stitched), err)
	}

	sp := NewSentenceSplitter(12)
	got := sp.Feed("版本是3.14，现在开始测试。下一句！")
	got = append(got, sp.Flush()...)
	if len(got) != 2 || got[0] != "版本是3.14，现在开始测试。" || got[1] != "下一句！" {
		t.Fatalf("unexpected sentence split: %#v", got)
	}
}

func TestPipelineSpeakAndHTTPHandler(t *testing.T) {
	audio := &stubAudioIO{pcmFeed: bytes.Repeat([]byte{0x10, 0x04}, 600)}
	cfg := DefaultConfig()
	gotTranscript := ""
	p := NewPipeline(cfg, audio, func(txt string) { gotTranscript = txt })
	p.SetProvidersForTest(&stubASR{name: "stub_asr", text: "打开记事本"}, &stubTTS{name: "stub_tts"})
	defer func() { _ = p.Close() }()

	if err := p.StartPTT(); err != nil {
		t.Fatalf("StartPTT failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	txt, err := p.StopPTT()
	if err != nil || txt != "打开记事本" || gotTranscript != "打开记事本" {
		t.Fatalf("unexpected StopPTT result: txt=%q cb=%q err=%v", txt, gotTranscript, err)
	}

	h := Handler(p)
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/v1/voice/test", "application/json", strings.NewReader(`{"target":"tts","text":"你好"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("voice test failed: %v status=%v", err, resp)
	}
	_ = resp.Body.Close()

	resp2, err := http.Post(srv.URL+"/api/v1/voice/speak", "application/json", strings.NewReader(`{"text":"你好，这是语音播报测试。"}`))
	if err != nil || resp2.StatusCode != 200 {
		t.Fatalf("voice speak failed: %v", err)
	}
	_ = resp2.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		audio.mu.Lock()
		n := len(audio.played)
		audio.mu.Unlock()
		if n >= 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected 2 played WAVs (test + speak)")
}

func TestOnDemandNPULifecycleAndStdoutBannerFiltering(t *testing.T) {
	mgr := NewOnDemandNPU("", "", 80*time.Millisecond, 10.0)
	defer func() { _ = mgr.Close() }()

	if mgr.IsActive() {
		t.Fatal("expected 0 resident worker before invocation")
	}

	prIn, pwIn := io.Pipe()
	prOut, pwOut := io.Pipe()
	mgr.customSpawn = func() (*exec.Cmd, io.WriteCloser, io.ReadCloser, error) {
		go func() {
			defer func() { _ = pwOut.Close() }()
			buf := make([]byte, 4096)
			for {
				n, err := prIn.Read(buf)
				if n > 0 {
					_, _ = pwOut.Write([]byte("-- [I] [Maix Comm Protocol] init noise\n"))
					_, _ = pwOut.Write([]byte("PINEA_NPU_JSON:{\"ok\":true,\"text\":\"测试识别\"}\n"))
				}
				if err != nil {
					return
				}
			}
		}()
		return &exec.Cmd{}, pwIn, prOut, nil
	}

	mgr.meminfoPath = filepath.Join(t.TempDir(), "missing_meminfo")
	txt, err := mgr.Transcribe(context.Background(), []byte{1, 2, 3, 4}, 16000)
	if err != nil || txt != "测试识别" {
		t.Fatalf("unexpected npu transcribe: %q err=%v", txt, err)
	}
	if !mgr.IsActive() {
		t.Fatal("expected active immediately after call")
	}
}

func TestOpenBMBASRFallbackAndOpenAIKeyValidation(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ASRProvider = "openbmb"
	p := NewPipeline(cfg, &stubAudioIO{}, nil)
	defer func() { _ = p.Close() }()

	if got := p.Status().ASRProvider; got != "sensevoice_npu" {
		t.Fatalf("expected openbmb ASR to fall back to sensevoice_npu, got %q", got)
	}

	p.ApplyConfig(map[string]any{"asr_provider": "openbmb"})
	if got := p.Status().ASRProvider; got != "sensevoice_npu" {
		t.Fatalf("expected ApplyConfig openbmb ASR fallback to sensevoice_npu, got %q", got)
	}

	cloudASR := NewOpenAIASR("openai", "https://api.openai.com/v1", "  ", "whisper-1")
	_, err := cloudASR.Transcribe(context.Background(), make([]byte, 640), 16000)
	if err == nil || !strings.Contains(err.Error(), "OpenAI ASR 缺少 API Key，请先在配置中填写或切回 sensevoice_npu") {
		t.Fatalf("expected missing OpenAI API key Chinese error, got %v", err)
	}

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"text":"本地识别"}`))
	}))
	defer localSrv.Close()
	localASR := NewOpenAIASR("openai", localSrv.URL, "", "whisper-1")
	txt, err := localASR.Transcribe(context.Background(), make([]byte, 640), 16000)
	if err != nil || txt != "本地识别" {
		t.Fatalf("expected local OpenAI-compatible ASR without key to succeed, got %q err=%v", txt, err)
	}
}

type chunkStreamAudioIO struct {
	chunks [][]byte
	delay  time.Duration
}

func (c *chunkStreamAudioIO) CaptureStream(ctx context.Context, _ int) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		defer func() { _ = pw.Close() }()
		for _, ch := range c.chunks {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if _, err := pw.Write(ch); err != nil {
				return
			}
			if c.delay > 0 {
				time.Sleep(c.delay)
			}
		}
		<-ctx.Done()
	}()
	return pr, nil
}
func (c *chunkStreamAudioIO) PlayWAV(_ context.Context, _ []byte, _ float64) error { return nil }
func (c *chunkStreamAudioIO) StopPlayback()                                        {}
func (c *chunkStreamAudioIO) IsPlaying() bool                                      { return false }
func (c *chunkStreamAudioIO) InEchoTail(_ int) bool                                { return false }
func (c *chunkStreamAudioIO) Close() error                                         { return nil }

func makeConstPCMChunk(amp int16, nBytes int) []byte {
	buf := make([]byte, nBytes)
	for i := 0; i+1 < nBytes; i += 2 {
		binary.LittleEndian.PutUint16(buf[i:], uint16(amp))
	}
	return buf
}

type countingASR struct {
	mu    sync.Mutex
	calls int
	text  string
}

func (a *countingASR) Name() string { return "counting_asr" }
func (a *countingASR) Close() error { return nil }
func (a *countingASR) Transcribe(_ context.Context, _ []byte, _ int) (string, error) {
	a.mu.Lock()
	a.calls++
	a.mu.Unlock()
	return a.text, nil
}
func (a *countingASR) Calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func TestVADDynamicNoiseFloorCalibration(t *testing.T) {
	if got := computeEffectiveVADThreshold(500, 0); got != 500 {
		t.Fatalf("expected 500, got %v", got)
	}
	if got := computeEffectiveVADThreshold(500, 500); got != 1100 {
		t.Fatalf("expected 1100, got %v", got)
	}
	if got := computeEffectiveVADThreshold(500, 2000); got != 3500 {
		t.Fatalf("expected clamped 3500, got %v", got)
	}
	if got := computeEffectiveVADThreshold(4000, 2000); got != 4000 {
		t.Fatalf("expected cfgThresh 4000 preserved, got %v", got)
	}

	var chunks [][]byte
	// 8 calibration chunks (~400ms) at RMS=600 -> effectiveThresh = 1320
	for i := 0; i < 8; i++ {
		chunks = append(chunks, makeConstPCMChunk(600, 1600))
	}
	// 4 moderate noise chunks at RMS=900 (< 1320, > 500) -> should NOT trigger speech
	for i := 0; i < 4; i++ {
		chunks = append(chunks, makeConstPCMChunk(900, 1600))
	}
	// 4 speech chunks at RMS=2000 (>= 1320)
	for i := 0; i < 4; i++ {
		chunks = append(chunks, makeConstPCMChunk(2000, 1600))
	}
	// 13 quiet hangover chunks at RMS=600 -> triggers transcription once
	for i := 0; i < 13; i++ {
		chunks = append(chunks, makeConstPCMChunk(600, 1600))
	}

	gotCh := make(chan string, 2)
	cfg := DefaultConfig()
	cfg.Trigger = "vad"
	cfg.VADRMSThreshold = 500
	asr := &countingASR{text: "动态阈值测试"}
	p := NewPipeline(cfg, &chunkStreamAudioIO{chunks: chunks, delay: 2 * time.Millisecond}, func(txt string) {
		gotCh <- txt
	})
	p.SetProvidersForTest(asr, &stubTTS{name: "stub"})
	defer func() { _ = p.Close() }()

	select {
	case txt := <-gotCh:
		if txt != "动态阈值测试" {
			t.Fatalf("unexpected VAD transcript %q", txt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for calibrated VAD transcript")
	}
	if asr.Calls() != 1 {
		t.Fatalf("expected exactly 1 ASR call after calibration, got %d", asr.Calls())
	}
}

func TestPTTRMSAutoStopAndSilenceGuard(t *testing.T) {
	// 1. Live RMS + auto-stop at max duration
	var chunks [][]byte
	for i := 0; i < 30; i++ {
		chunks = append(chunks, makeConstPCMChunk(800, 1600))
	}
	gotCh := make(chan string, 1)
	cfg := DefaultConfig()
	asr := &countingASR{text: "自动停止识别"}
	p := NewPipeline(cfg, &chunkStreamAudioIO{chunks: chunks, delay: 15 * time.Millisecond}, func(txt string) {
		gotCh <- txt
	})
	p.SetProvidersForTest(asr, &stubTTS{name: "stub"})
	p.mu.Lock()
	p.pttMaxDur = 120 * time.Millisecond
	p.mu.Unlock()
	defer func() { _ = p.Close() }()

	if err := p.StartPTT(); err != nil {
		t.Fatalf("StartPTT failed: %v", err)
	}
	time.Sleep(45 * time.Millisecond)
	st := p.Status()
	if !st.IsListening || st.CurrentRMS < 700 {
		t.Fatalf("expected listening with CurrentRMS~800, got %+v", st)
	}

	select {
	case txt := <-gotCh:
		if txt != "自动停止识别" {
			t.Fatalf("unexpected auto-stop transcript: %q", txt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PTT auto-stop transcription")
	}
	if p.Status().IsListening {
		t.Fatal("expected IsListening=false after PTT auto-stop")
	}

	// 2. Pure silence guard skips ASR
	silentAudio := &stubAudioIO{pcmFeed: make([]byte, 3200)}
	silentASR := &countingASR{text: "should_not_run"}
	p2 := NewPipeline(DefaultConfig(), silentAudio, nil)
	p2.SetProvidersForTest(silentASR, &stubTTS{name: "stub"})
	defer func() { _ = p2.Close() }()

	if err := p2.StartPTT(); err != nil {
		t.Fatalf("StartPTT silent failed: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	txt, err := p2.StopPTT()
	if err != nil || txt != "" {
		t.Fatalf("expected empty nil for pure silence, got txt=%q err=%v", txt, err)
	}
	if silentASR.Calls() != 0 {
		t.Fatalf("expected 0 ASR calls for pure silence, got %d", silentASR.Calls())
	}
}

func TestNPUWorkerPythonPreprocessAndChunking(t *testing.T) {
	pyBin := "python3"
	if _, err := exec.LookPath(pyBin); err != nil {
		t.Skip("python3 not found")
	}
	if err := exec.Command(pyBin, "-c", "import numpy").Run(); err != nil {
		t.Skip("numpy not installed")
	}

	workerPrefix := strings.Split(onDemandNPUWorkerPy, "for line in sys.stdin:")[0]
	testPy := workerPrefix + `
import numpy as np, tempfile

sr = 16000
# 1. DC offset removal on WAV
t = np.arange(sr, dtype=np.float32) / sr
sig = 0.2 * np.sin(2 * np.pi * 440 * t) + 0.35
pcm = np.clip(sig * 32767.0, -32768, 32767).astype(np.int16)
with tempfile.NamedTemporaryFile(suffix=".wav", delete=False) as tf:
    wav_path = tf.name
with wave.open(wav_path, "wb") as wf:
    wf.setnchannels(1); wf.setsampwidth(2); wf.setframerate(sr)
    wf.writeframes(pcm.tobytes())
try:
    loaded = _load_wav_float32_16k(wav_path)
    assert len(loaded) == sr
    assert abs(float(np.mean(loaded))) < 1e-4, f"DC mean too large: {np.mean(loaded)}"
finally:
    os.remove(wav_path)

# 2. Pure silence returns []
assert _trim_silence_and_chunk(np.zeros(sr * 2, dtype=np.float32), sr=sr) == []

# 3. Leading/trailing silence trimming preserves ~350ms padding
silence_2s = np.zeros(sr * 2, dtype=np.float32)
tone_1s = 0.1 * np.sin(2 * np.pi * 440 * np.arange(sr, dtype=np.float32) / sr)
padded = np.concatenate([silence_2s, tone_1s, silence_2s])
chunks_trim = _trim_silence_and_chunk(padded, sr=sr)
assert len(chunks_trim) == 1
assert int(1.55 * sr) <= len(chunks_trim[0]) <= int(1.85 * sr), f"unexpected trimmed len: {len(chunks_trim[0])}"

# 4. >12s audio with pause at 10.5s splits near pause (9s..12s)
seg1 = 0.1 * np.sin(2 * np.pi * 440 * np.arange(int(10.3 * sr), dtype=np.float32) / sr)
pause = np.zeros(int(0.4 * sr), dtype=np.float32)
seg2 = 0.1 * np.sin(2 * np.pi * 440 * np.arange(int(10.0 * sr), dtype=np.float32) / sr)
long_with_pause = np.concatenate([seg1, pause, seg2])
chunks_pause = _trim_silence_and_chunk(long_with_pause, sr=sr, max_sec=12.0)
assert len(chunks_pause) == 2, f"expected 2 chunks, got {len(chunks_pause)}"
assert all(len(c) <= 12 * sr for c in chunks_pause)
assert int(10.0 * sr) <= len(chunks_pause[0]) <= int(10.9 * sr), f"expected split near pause, got {len(chunks_pause[0])/sr:.2f}s"

# 5. Continuous uniform 26s tone falls back cleanly to <=12s chunks
uniform_26s = 0.1 * np.sin(2 * np.pi * 440 * np.arange(26 * sr, dtype=np.float32) / sr)
chunks_uniform = _trim_silence_and_chunk(uniform_26s, sr=sr, max_sec=12.0)
assert len(chunks_uniform) >= 3
assert all(0 < len(c) <= 12 * sr for c in chunks_uniform)
assert sum(len(c) for c in chunks_uniform) == len(uniform_26s)

# 6. Click thump at start/end must NOT clip out normal speech; Soft AGC lifts quiet speech cleanly
click = np.zeros(int(0.02 * sr), dtype=np.float32)
click[:40] = 0.95
quiet_speech = 0.015 * np.sin(2 * np.pi * 440 * np.arange(int(1.2 * sr), dtype=np.float32) / sr)
with_click = np.concatenate([click, silence_2s, quiet_speech, silence_2s, click])
chunks_click = _trim_silence_and_chunk(with_click, sr=sr)
assert len(chunks_click) == 1
assert len(chunks_click[0]) >= int(1.1 * sr), f"speech clipped by click thump: {len(chunks_click[0])}"
speech_slice = chunks_click[0][int(2.1 * sr):int(3.1 * sr)] if len(chunks_click[0]) >= int(3.2 * sr) else chunks_click[0]
speech_rms = float(np.sqrt(np.mean(speech_slice ** 2)))
assert 0.05 <= speech_rms <= 0.15 and float(np.max(np.abs(chunks_click[0]))) <= 0.925, f"unexpected Soft AGC speech_rms={speech_rms}"

# 7. Language default zh + smart joining
assert _join_asr_parts(["打开微信", "并打开浏览器"]) == "打开微信并打开浏览器"
assert _join_asr_parts(["hello", "world"]) == "hello world"
print("OK")
`
	cmd := exec.Command(pyBin, "-c", testPy)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("python preprocess/chunking test failed: err=%v out=%s", err, string(out))
	}
}

func TestLeftChannelReaderAndWarmupASR(t *testing.T) {
	// Interleaved stereo: Left = 0x1234, 0x5678, 0x2211; Right = 0x0001, 0x0002, 0x0003
	stereo := []byte{
		0x34, 0x12, 0x01, 0x00,
		0x78, 0x56, 0x02, 0x00,
		0x11, 0x22, 0x03, 0x00,
	}
	// Simulate fragmented odd-sized underlying reads (3, 2, 7 bytes)
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		_, _ = pw.Write(stereo[:3])
		_, _ = pw.Write(stereo[3:5])
		_, _ = pw.Write(stereo[5:])
	}()
	lr := newLeftChannelReader(pr)
	defer lr.Close()

	mono, err := io.ReadAll(lr)
	if err != nil {
		t.Fatalf("leftChannelReader ReadAll: %v", err)
	}
	want := []byte{0x34, 0x12, 0x78, 0x56, 0x11, 0x22}
	if !bytes.Equal(mono, want) {
		t.Fatalf("leftChannelReader mismatch: got %x want %x", mono, want)
	}

	// Test WarmupASR runs once while already warmed, and re-warms after Unload
	mgr := NewOnDemandNPU("", "", 300*time.Second, 10.0)
	defer func() { _ = mgr.Close() }()
	var mu sync.Mutex
	var reqs []string
	mgr.customSpawn = func() (*exec.Cmd, io.WriteCloser, io.ReadCloser, error) {
		pInR, pInW := io.Pipe()
		pOutR, pOutW := io.Pipe()
		go func() {
			defer pOutW.Close()
			buf := make([]byte, 4096)
			for {
				n, err := pInR.Read(buf)
				if n > 0 {
					mu.Lock()
					reqs = append(reqs, string(buf[:n]))
					mu.Unlock()
					if strings.Contains(string(buf[:n]), `"warmup_asr"`) {
						_, _ = pOutW.Write([]byte("PINEA_NPU_JSON:{\"ok\":true,\"ready\":true}\n"))
					} else {
						_, _ = pOutW.Write([]byte("PINEA_NPU_JSON:{\"ok\":true,\"text\":\"你好\"}\n"))
					}
				}
				if err != nil {
					return
				}
			}
		}()
		return &exec.Cmd{}, pInW, pOutR, nil
	}

	if err := mgr.WarmupASR(context.Background()); err != nil {
		t.Fatalf("WarmupASR failed: %v", err)
	}
	if err := mgr.WarmupASR(context.Background()); err != nil {
		t.Fatalf("WarmupASR second call failed: %v", err)
	}
	txt, err := mgr.Transcribe(context.Background(), []byte{1, 2, 3, 4}, 16000)
	if err != nil || txt != "你好" {
		t.Fatalf("Transcribe after WarmupASR failed: %q err=%v", txt, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 || !strings.Contains(reqs[0], `"warmup_asr"`) || !strings.Contains(reqs[1], `"language":"zh"`) {
		t.Fatalf("unexpected NPU requests: %#v", reqs)
	}
}

func TestLeftChannelS32ToS16Reader(t *testing.T) {
	// Samples in Left S32_LE -> upper 16 bits (int32 >> 16):
	// 1) 0x12345678 -> 0x1234
	// 2) -5124096 (0xFFB1D000) -> -79 (0xFFB1)
	// 3) -2147483648 (0x80000000) -> -32768 (0x8000)
	// 4) 0x7FFFABCD -> 0x7FFF
	samplesL := []int32{0x12345678, -5124096, -2147483648, 0x7FFFABCD}
	samplesR := []int32{-1234567, 8901234, 42, -999999}
	stereo := make([]byte, len(samplesL)*8)
	want := make([]byte, len(samplesL)*2)
	for i := range samplesL {
		binary.LittleEndian.PutUint32(stereo[i*8:], uint32(samplesL[i]))
		binary.LittleEndian.PutUint32(stereo[i*8+4:], uint32(samplesR[i]))
		binary.LittleEndian.PutUint16(want[i*2:], uint16(int16(samplesL[i]>>16)))
	}

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		chunks := []int{1, 3, 5, 7, 2, 6, 8}
		pos := 0
		ci := 0
		for pos < len(stereo) {
			sz := chunks[ci%len(chunks)]
			if pos+sz > len(stereo) {
				sz = len(stereo) - pos
			}
			_, _ = pw.Write(stereo[pos : pos+sz])
			pos += sz
			ci++
		}
	}()

	lr := newLeftChannelS32ToS16Reader(pr)
	defer lr.Close()

	mono, err := io.ReadAll(lr)
	if err != nil {
		t.Fatalf("leftChannelS32ToS16Reader ReadAll: %v", err)
	}
	if !bytes.Equal(mono, want) {
		t.Fatalf("leftChannelS32ToS16Reader mismatch: got %x want %x", mono, want)
	}
}

type slowStartAudioIO struct {
	mu    sync.Mutex
	calls int
}

func (s *slowStartAudioIO) CaptureStream(ctx context.Context, _ int) (io.ReadCloser, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		_, _ = pw.Write(make([]byte, 1280))
		<-ctx.Done()
	}()
	return pr, nil
}
func (s *slowStartAudioIO) PlayWAV(_ context.Context, _ []byte, _ float64) error { return nil }
func (s *slowStartAudioIO) StopPlayback()                                         {}
func (s *slowStartAudioIO) IsPlaying() bool                                       { return false }
func (s *slowStartAudioIO) InEchoTail(_ int) bool                                 { return false }
func (s *slowStartAudioIO) Close() error                                          { return nil }

func TestStartPTTConcurrentGuard(t *testing.T) {
	audio := &slowStartAudioIO{}
	p := NewPipeline(Config{ASRProvider: "openai", ASRAPIKey: "k", Trigger: "ptt"}, audio, nil)
	defer func() { _ = p.Close() }()

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- p.StartPTT()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected StartPTT error: %v", err)
		}
	}
	audio.mu.Lock()
	calls := audio.calls
	audio.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected CaptureStream called once under concurrent StartPTT, got %d", calls)
	}
	time.Sleep(25 * time.Millisecond)
	if _, err := p.StopPTT(); err != nil {
		t.Fatalf("StopPTT failed: %v", err)
	}
}

func TestTestASRDurationEndpoint(t *testing.T) {
	speech := make([]byte, 3200)
	for i := 0; i < len(speech); i += 2 {
		binary.LittleEndian.PutUint16(speech[i:], uint16(int16(900)))
	}
	audio := &stubAudioIO{pcmFeed: speech}
	p := NewPipeline(Config{ASRProvider: "openai", ASRAPIKey: "k", Trigger: "ptt"}, audio, nil)
	p.SetProvidersForTest(&stubASR{name: "stub_asr", text: "测试通过"}, &stubTTS{name: "stub_tts"})
	defer func() { _ = p.Close() }()

	srv := httptest.NewServer(Handler(p))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/v1/voice/test", "application/json", strings.NewReader(`{"target":"asr","duration_ms":550}`))
	if err != nil {
		t.Fatalf("POST /api/v1/voice/test: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if ok, _ := out["ok"].(bool); !ok || out["transcript"] != "测试通过" {
		t.Fatalf("unexpected test response: %#v", out)
	}
	if _, hasDur := out["duration_sec"]; !hasDur {
		t.Fatalf("expected duration_sec field in response: %#v", out)
	}
}

func TestCleanASRTranscript(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"。", ""},
		{" ，？... ", ""},
		{"打开微信。", "打开微信。"},
		{"  OK! ", "OK!"},
	}
	for _, tc := range cases {
		if got := cleanASRTranscript(tc.in); got != tc.want {
			t.Fatalf("cleanASRTranscript(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
