package voice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
)

// cleanASRTranscript removes surrounding whitespace and drops bare punctuation hallucinations (such as "。").
func cleanASRTranscript(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return s
		}
	}
	return ""
}

// Config configures voice capture, cloud/on-demand ASR & TTS, and playback.
type Config struct {
	ASRProvider     string  `json:"asr_provider"`
	ASRBaseURL      string  `json:"asr_base_url"`
	ASRAPIKey       string  `json:"asr_api_key"`
	ASRModel        string  `json:"asr_model"`
	ASRLanguage     string  `json:"asr_language,omitempty"`
	TTSProvider     string  `json:"tts_provider"`
	TTSBaseURL      string  `json:"tts_base_url"`
	TTSAPIKey       string  `json:"tts_api_key"`
	TTSModel        string  `json:"tts_model"`
	TTSVoice        string  `json:"tts_voice"`
	Trigger         string  `json:"trigger"` // ptt | vad
	AutoTTSReply    bool    `json:"auto_tts_reply"`
	EchoTailMs      int     `json:"echo_tail_ms"`
	VADRMSThreshold float64 `json:"vad_rms_threshold"`
	Volume          float64 `json:"volume"`
	SampleRate      int     `json:"sample_rate"`
	SenseVoiceModel string  `json:"sensevoice_model"`
	MeloTTSModel    string  `json:"melotts_model"`
}

func DefaultConfig() Config {
	return Config{
		ASRProvider:     "sensevoice_npu",
		ASRBaseURL:      "https://api.openai.com/v1",
		ASRModel:        "whisper-1",
		ASRLanguage:     "zh",
		TTSProvider:     "melotts_npu",
		TTSBaseURL:      "https://api.openai.com/v1",
		TTSModel:        "tts-1",
		TTSVoice:        "alloy",
		Trigger:         "ptt",
		AutoTTSReply:    true,
		EchoTailMs:      250,
		VADRMSThreshold: 500,
		Volume:          1.0,
		SampleRate:      16000,
		SenseVoiceModel: "/root/models/sensevoice-maixcam2/model.mud",
		MeloTTSModel:    "/root/models/melotts/melotts-zh.mud",
	}
}

type Status struct {
	ASRProvider    string  `json:"asr_provider"`
	TTSProvider    string  `json:"tts_provider"`
	Trigger        string  `json:"trigger"`
	AutoTTSReply   bool    `json:"auto_tts_reply"`
	Muted          bool    `json:"muted"`
	IsListening    bool    `json:"is_listening"`
	IsSpeaking     bool    `json:"is_speaking"`
	Transcribing   bool    `json:"transcribing"`
	LastTranscript string  `json:"last_transcript"`
	LastError      string  `json:"last_error,omitempty"`
	StateText      string  `json:"state_text"`
	RecordingSec   float64 `json:"recording_sec,omitempty"`
	CurrentRMS     float64 `json:"current_rms,omitempty"`
	Volume         float64 `json:"volume"`
	NPUActive      bool    `json:"npu_active"`
}

type ttsJob struct {
	gen  int64
	text string
}

type audioJob struct {
	gen int64
	wav []byte
}

// Pipeline coordinates PTT/VAD capture, half-duplex echo gate, ASR, 2-stage pipelined TTS, and barge-in.
type Pipeline struct {
	mu             sync.Mutex
	cfg            Config
	audio          AudioIO
	asr            ASRProvider
	tts            TTSProvider
	npu            *OnDemandNPU
	onTranscript   func(text string)
	onError        func(err error)
	muted          bool
	pttStarting    bool
	pttAbortStart  bool
	pttActive      bool
	pttStart       time.Time
	pttRMS         float64
	pttMaxDur      time.Duration
	pttCancel      context.CancelFunc
	pttDone        chan struct{}
	pttBuf         bytes.Buffer
	vadCancel      context.CancelFunc
	isSpeaking     bool
	transcribing   bool
	lastTranscript string
	lastError      string
	lastVADErrAt   time.Time
	ttsGen         int64
	ttsCh          chan ttsJob
	audioCh        chan audioJob
	stopCh         chan struct{}
	wg             sync.WaitGroup
}

func NewPipeline(cfg Config, audio AudioIO, onTranscript func(string)) *Pipeline {
	if cfg.SampleRate <= 0 {
		cfg.SampleRate = 16000
	}
	if cfg.Volume <= 0 {
		cfg.Volume = 1.0
	} else {
		cfg.Volume = NormalizeVolume(cfg.Volume)
	}
	if audio == nil {
		audio = NewALSAAudioIO()
	}
	npu := NewOnDemandNPU(cfg.SenseVoiceModel, cfg.MeloTTSModel, 300*time.Second, 100.0)
	if strings.TrimSpace(cfg.ASRLanguage) != "" {
		npu.SetASRLanguage(cfg.ASRLanguage)
	}
	p := &Pipeline{
		cfg:          cfg,
		audio:        audio,
		npu:          npu,
		onTranscript: onTranscript,
		ttsCh:        make(chan ttsJob, 32),
		audioCh:      make(chan audioJob, 4),
		stopCh:       make(chan struct{}),
	}
	p.rebuildProvidersLocked()
	p.wg.Add(2)
	go p.synthWorker()
	go p.playWorker()
	if strings.EqualFold(cfg.Trigger, "vad") {
		p.startVADLocked()
	}
	return p
}

func (p *Pipeline) SetErrorCallback(cb func(error)) {
	p.mu.Lock()
	p.onError = cb
	p.mu.Unlock()
}

func (p *Pipeline) recordError(err error, notify bool) {
	if err == nil {
		return
	}
	log.Printf("voice pipeline error: %v", err)
	p.mu.Lock()
	p.lastError = err.Error()
	cb := p.onError
	shouldNotify := notify && cb != nil && time.Since(p.lastVADErrAt) > 4*time.Second
	if shouldNotify {
		p.lastVADErrAt = time.Now()
	}
	p.mu.Unlock()
	if shouldNotify {
		cb(err)
	}
}

func (p *Pipeline) SetProvidersForTest(asr ASRProvider, tts TTSProvider) {
	p.mu.Lock()
	p.asr = asr
	p.tts = tts
	p.mu.Unlock()
}

func (p *Pipeline) rebuildProvidersLocked() {
	switch strings.ToLower(strings.TrimSpace(p.cfg.ASRProvider)) {
	case "openai":
		p.asr = NewOpenAIASR("openai", p.cfg.ASRBaseURL, p.cfg.ASRAPIKey, p.cfg.ASRModel)
	case "openbmb":
		log.Printf("voice pipeline: ASR provider %q is unsupported, falling back to sensevoice_npu", p.cfg.ASRProvider)
		p.cfg.ASRProvider = "sensevoice_npu"
		p.asr = NewSenseVoiceNPUASR(p.npu)
	default:
		p.cfg.ASRProvider = "sensevoice_npu"
		p.asr = NewSenseVoiceNPUASR(p.npu)
	}

	switch strings.ToLower(strings.TrimSpace(p.cfg.TTSProvider)) {
	case "openai":
		p.tts = NewOpenAITTS(p.cfg.TTSBaseURL, p.cfg.TTSAPIKey, p.cfg.TTSModel, p.cfg.TTSVoice)
	case "openbmb_voxcpm":
		p.tts = NewOpenBMBVoxCPMTTS(p.cfg.TTSBaseURL, p.cfg.TTSAPIKey, p.cfg.TTSModel, p.cfg.TTSVoice)
	default:
		p.cfg.TTSProvider = "melotts_npu"
		p.tts = NewMeloTTSNPU(p.npu)
	}
}

func (p *Pipeline) ApplyConfig(patch map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := patch["asr_provider"].(string); ok && s != "" {
		p.cfg.ASRProvider = s
	}
	if s, ok := patch["asr_base_url"].(string); ok {
		p.cfg.ASRBaseURL = s
	}
	if s, ok := patch["asr_api_key"].(string); ok {
		p.cfg.ASRAPIKey = s
	}
	if s, ok := patch["asr_model"].(string); ok && s != "" {
		p.cfg.ASRModel = s
	}
	if s, ok := patch["asr_language"].(string); ok && strings.TrimSpace(s) != "" {
		p.cfg.ASRLanguage = strings.TrimSpace(s)
		if p.npu != nil {
			p.npu.SetASRLanguage(p.cfg.ASRLanguage)
		}
	}
	if s, ok := patch["tts_provider"].(string); ok && s != "" {
		p.cfg.TTSProvider = s
	}
	if s, ok := patch["tts_base_url"].(string); ok {
		p.cfg.TTSBaseURL = s
	}
	if s, ok := patch["tts_api_key"].(string); ok {
		p.cfg.TTSAPIKey = s
	}
	if s, ok := patch["tts_model"].(string); ok && s != "" {
		p.cfg.TTSModel = s
	}
	if s, ok := patch["tts_voice"].(string); ok && s != "" {
		p.cfg.TTSVoice = s
	}
	if s, ok := patch["trigger"].(string); ok && s != "" {
		p.cfg.Trigger = s
	}
	if b, ok := patch["auto_tts_reply"].(bool); ok {
		p.cfg.AutoTTSReply = b
	}
	if v, ok := patch["vad_rms_threshold"].(float64); ok && v > 0 {
		p.cfg.VADRMSThreshold = v
	}
	if v, ok := patch["volume"].(float64); ok && v >= 0 {
		p.cfg.Volume = NormalizeVolume(v)
	}
	p.lastError = ""
	p.rebuildProvidersLocked()
	if strings.EqualFold(p.cfg.Trigger, "vad") {
		p.startVADLocked()
	} else {
		p.stopVADLocked()
	}
}

func (p *Pipeline) SetMuted(m bool) {
	p.mu.Lock()
	p.muted = m
	if m {
		p.interruptLocked()
	}
	p.mu.Unlock()
}

func (p *Pipeline) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	asrName, ttsName := "", ""
	if p.asr != nil {
		asrName = p.asr.Name()
	}
	if p.tts != nil {
		ttsName = p.tts.Name()
	}
	stateText := "空闲"
	recSec := 0.0
	curRMS := 0.0
	if p.pttActive {
		stateText = "录音中"
		if !p.pttStart.IsZero() {
			recSec = time.Since(p.pttStart).Seconds()
		}
		curRMS = p.pttRMS
	} else if p.transcribing {
		stateText = "识别中"
	} else if p.isSpeaking {
		stateText = "播报中"
	} else if strings.EqualFold(p.cfg.Trigger, "vad") {
		stateText = "VAD待命"
	}
	return Status{
		ASRProvider:    asrName,
		TTSProvider:    ttsName,
		Trigger:        p.cfg.Trigger,
		AutoTTSReply:   p.cfg.AutoTTSReply,
		Muted:          p.muted,
		IsListening:    p.pttActive || strings.EqualFold(p.cfg.Trigger, "vad"),
		IsSpeaking:     p.isSpeaking,
		Transcribing:   p.transcribing,
		LastTranscript: p.lastTranscript,
		LastError:      p.lastError,
		StateText:      stateText,
		RecordingSec:   recSec,
		CurrentRMS:     curRMS,
		Volume:         p.cfg.Volume,
		NPUActive:      p.npu.IsActive(),
	}
}

const defaultMaxPTTDuration = 30 * time.Second

func (p *Pipeline) maxPTTDuration() time.Duration {
	p.mu.Lock()
	d := p.pttMaxDur
	p.mu.Unlock()
	if d <= 0 {
		return defaultMaxPTTDuration
	}
	return d
}

func (p *Pipeline) StartPTT() error {
	p.mu.Lock()
	if p.pttActive || p.pttStarting {
		p.mu.Unlock()
		return nil
	}
	p.pttStarting = true
	p.pttAbortStart = false
	p.interruptLocked()
	p.lastError = ""
	sr := p.cfg.SampleRate
	audio := p.audio
	asrProv := p.cfg.ASRProvider
	npuMgr := p.npu
	maxDur := p.pttMaxDur
	if maxDur <= 0 {
		maxDur = defaultMaxPTTDuration
	}
	p.mu.Unlock()

	if strings.EqualFold(asrProv, "sensevoice_npu") && npuMgr != nil {
		// Pre-load SenseVoiceAx in parallel while the user speaks so stop->text is ~1s.
		go func() {
			wctx, wcancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer wcancel()
			_ = npuMgr.WarmupASR(wctx)
		}()
	}

	ctx, cancel := context.WithTimeout(context.Background(), maxDur)
	rc, err := audio.CaptureStream(ctx, sr)
	if err != nil {
		p.mu.Lock()
		p.pttStarting = false
		p.pttAbortStart = false
		p.mu.Unlock()
		cancel()
		err = fmt.Errorf("打开麦克风失败: %w", err)
		p.recordError(err, false)
		return err
	}

	done := make(chan struct{})
	start := time.Now()
	p.mu.Lock()
	p.pttStarting = false
	if p.pttAbortStart {
		p.pttAbortStart = false
		p.mu.Unlock()
		cancel()
		_ = rc.Close()
		return nil
	}
	p.pttActive = true
	p.pttStart = start
	p.pttRMS = 0
	p.pttCancel = cancel
	p.pttDone = done
	p.pttBuf.Reset()
	p.mu.Unlock()

	go func() {
		autoTimedOut := false
		defer func() {
			if autoTimedOut {
				select {
				case <-p.stopCh:
					return
				default:
				}
				go func() {
					if _, err := p.StopPTT(); err != nil {
						log.Printf("voice ptt auto-stop error: %v", err)
					}
				}()
			}
		}()
		defer close(done)
		defer func() { _ = rc.Close() }()
		buf := make([]byte, 1600)
		for {
			n, rErr := rc.Read(buf)
			if n > 0 {
				chunkRMS := ComputeRMS(buf[:n])
				p.mu.Lock()
				if p.pttActive {
					p.pttBuf.Write(buf[:n])
					if p.pttRMS == 0 {
						p.pttRMS = chunkRMS
					} else {
						p.pttRMS = p.pttRMS*0.4 + chunkRMS*0.6
					}
				}
				p.mu.Unlock()
			}
			if time.Since(start) >= maxDur {
				p.mu.Lock()
				if p.pttActive {
					autoTimedOut = true
				}
				p.mu.Unlock()
				return
			}
			if rErr != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					p.mu.Lock()
					if p.pttActive {
						autoTimedOut = true
					}
					p.mu.Unlock()
				}
				return
			}
		}
	}()
	return nil
}

func (p *Pipeline) StopPTT() (string, error) {
	p.mu.Lock()
	if !p.pttActive {
		if p.pttStarting {
			p.pttAbortStart = true
		}
		p.mu.Unlock()
		return "", nil
	}
	cancel := p.pttCancel
	done := p.pttDone
	p.pttCancel = nil
	p.pttDone = nil
	p.pttActive = false
	p.pttStart = time.Time{}
	p.pttRMS = 0
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(450 * time.Millisecond):
		}
	}

	p.mu.Lock()
	pcm := append([]byte(nil), p.pttBuf.Bytes()...)
	p.pttBuf.Reset()
	asr := p.asr
	sr := p.cfg.SampleRate
	cb := p.onTranscript
	rms := ComputeRMS(pcm)
	shouldTranscribe := len(pcm) >= 640 && asr != nil && rms >= 10.0
	if shouldTranscribe {
		p.transcribing = true
	}
	p.mu.Unlock()

	if len(pcm) < 640 {
		err := fmt.Errorf("采集音频过短 (%dB)，请按住说话至少1秒", len(pcm))
		p.recordError(err, false)
		return "", err
	}
	if asr == nil {
		err := errors.New("未配置 ASR 语音识别引擎")
		p.recordError(err, false)
		return "", err
	}
	if rms < 10.0 {
		log.Printf("voice ptt captured silence %d bytes (rms=%.1f), skipping ASR", len(pcm), rms)
		return "", nil
	}
	defer func() {
		p.mu.Lock()
		p.transcribing = false
		p.mu.Unlock()
	}()

	log.Printf("voice ptt captured %d bytes (%.2fs, rms=%.1f), transcribing with %s",
		len(pcm), float64(len(pcm))/float64(max1(sr)*2), rms, asr.Name())

	ctx, tCancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer tCancel()
	txt, err := asr.Transcribe(ctx, pcm, sr)
	if err != nil {
		p.recordError(fmt.Errorf("%s 识别失败: %w", asr.Name(), err), false)
		return "", err
	}
	txt = cleanASRTranscript(txt)
	if txt != "" {
		p.mu.Lock()
		p.lastTranscript = txt
		p.lastError = ""
		p.mu.Unlock()
		if cb != nil {
			cb(txt)
		}
	}
	return txt, nil
}

func (p *Pipeline) startVADLocked() {
	if p.vadCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.vadCancel = cancel
	go p.vadLoop(ctx)
}

func (p *Pipeline) stopVADLocked() {
	if p.vadCancel != nil {
		p.vadCancel()
		p.vadCancel = nil
	}
}

func (p *Pipeline) isPTTActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pttActive
}

func computeEffectiveVADThreshold(cfgThresh, noiseFloor float64) float64 {
	if cfgThresh <= 0 {
		cfgThresh = 500
	}
	if noiseFloor <= 0 {
		return cfgThresh
	}
	boost := math.Min(noiseFloor*2.2, 3500)
	if boost > cfgThresh {
		return boost
	}
	return cfgThresh
}

func (p *Pipeline) vadLoop(ctx context.Context) {
	const calibTarget = 8
	for ctx.Err() == nil {
		p.mu.Lock()
		sr := p.cfg.SampleRate
		thresh := p.cfg.VADRMSThreshold
		tailMs := p.cfg.EchoTailMs
		asr := p.asr
		cb := p.onTranscript
		p.mu.Unlock()

		rc, err := p.audio.CaptureStream(ctx, sr)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(1 * time.Second):
				continue
			}
		}
		chunk := make([]byte, 1600) // ~50ms at 16kHz S16_LE
		var speech bytes.Buffer
		inSpeech := false
		silentChunks := 0
		calibCount := 0
		noiseSum := 0.0
		effectiveThresh := computeEffectiveVADThreshold(thresh, 0)

		for ctx.Err() == nil {
			n, rErr := io.ReadFull(rc, chunk)
			if n > 0 {
				if p.audio.InEchoTail(tailMs) || p.isPTTActive() {
					speech.Reset()
					inSpeech = false
					silentChunks = 0
					continue
				}
				rms := ComputeRMS(chunk[:n])
				if calibCount < calibTarget {
					noiseSum += rms
					calibCount++
					if calibCount == calibTarget {
						noiseFloor := noiseSum / float64(calibCount)
						effectiveThresh = computeEffectiveVADThreshold(thresh, noiseFloor)
						log.Printf("voice vad calibrated: noise_floor=%.1f cfg_thresh=%.1f effective_thresh=%.1f",
							noiseFloor, thresh, effectiveThresh)
					}
					continue
				}
				if rms >= effectiveThresh {
					inSpeech = true
					silentChunks = 0
					speech.Write(chunk[:n])
				} else if inSpeech {
					silentChunks++
					speech.Write(chunk[:n])
					if silentChunks >= 12 { // ~600ms hangover
						pcm := append([]byte(nil), speech.Bytes()...)
						speech.Reset()
						inSpeech = false
						silentChunks = 0
						if asr != nil && len(pcm) >= 3200 {
							p.mu.Lock()
							p.transcribing = true
							p.mu.Unlock()
							tctx, cancel := context.WithTimeout(ctx, 65*time.Second)
							txt, tErr := asr.Transcribe(tctx, pcm, sr)
							cancel()
							p.mu.Lock()
							p.transcribing = false
							p.mu.Unlock()
							if tErr != nil {
								p.recordError(fmt.Errorf("VAD %s 识别失败: %w", asr.Name(), tErr), true)
							} else if cleanTxt := cleanASRTranscript(txt); cleanTxt != "" {
								p.mu.Lock()
								p.lastTranscript = cleanTxt
								p.lastError = ""
								p.mu.Unlock()
								if cb != nil {
									cb(cleanTxt)
								}
							}
						}
					}
				}
			}
			if rErr != nil {
				break
			}
		}
		_ = rc.Close()
	}
}

func (s Status) PTTActiveFallback() bool { return false }

func (p *Pipeline) Speak(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	p.mu.Lock()
	if p.muted || !p.cfg.AutoTTSReply {
		p.mu.Unlock()
		return
	}
	gen := p.ttsGen
	p.mu.Unlock()

	sp := NewSentenceSplitter(12)
	parts := append(sp.Feed(text), sp.Flush()...)
	for _, seg := range parts {
		if strings.TrimSpace(seg) == "" {
			continue
		}
		select {
		case p.ttsCh <- ttsJob{gen: gen, text: seg}:
		case <-p.stopCh:
			return
		}
	}
}

func (p *Pipeline) Interrupt() {
	p.mu.Lock()
	p.interruptLocked()
	p.mu.Unlock()
}

func (p *Pipeline) interruptLocked() {
	p.ttsGen++
	p.isSpeaking = false
	p.audio.StopPlayback()
drainTTS:
	for {
		select {
		case <-p.ttsCh:
		default:
			break drainTTS
		}
	}
drainAudio:
	for {
		select {
		case <-p.audioCh:
		default:
			break drainAudio
		}
	}
}

func (p *Pipeline) synthWorker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.stopCh:
			return
		case job := <-p.ttsCh:
			p.mu.Lock()
			curGen := p.ttsGen
			tts := p.tts
			p.mu.Unlock()
			if job.gen != curGen || tts == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			wav, err := tts.Synthesize(ctx, job.text)
			cancel()
			if err != nil {
				p.recordError(fmt.Errorf("%s 合成失败: %w", tts.Name(), err), true)
				continue
			}
			if len(wav) == 0 {
				continue
			}
			p.mu.Lock()
			valid := job.gen == p.ttsGen
			p.mu.Unlock()
			if !valid {
				continue
			}
			select {
			case p.audioCh <- audioJob{gen: job.gen, wav: wav}:
			case <-p.stopCh:
				return
			}
		}
	}
}

func (p *Pipeline) playWorker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.stopCh:
			return
		case job := <-p.audioCh:
			p.mu.Lock()
			if job.gen != p.ttsGen {
				p.mu.Unlock()
				continue
			}
			p.isSpeaking = true
			vol := p.cfg.Volume
			p.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			_ = p.audio.PlayWAV(ctx, job.wav, vol)
			cancel()

			p.mu.Lock()
			if len(p.audioCh) == 0 && len(p.ttsCh) == 0 {
				p.isSpeaking = false
			}
			p.mu.Unlock()
		}
	}
}

// TestASR captures ~1.2s of live microphone audio and verifies RMS and ASR engine health.
func (p *Pipeline) TestASR(ctx context.Context) (map[string]any, error) {
	return p.TestASRWithDuration(ctx, 1200*time.Millisecond)
}

// TestASRWithDuration captures live microphone audio for dur (clamped to [500ms, 6000ms]) and verifies RMS and ASR health.
func (p *Pipeline) TestASRWithDuration(ctx context.Context, dur time.Duration) (map[string]any, error) {
	if dur <= 0 {
		dur = 1200 * time.Millisecond
	} else if dur < 500*time.Millisecond {
		dur = 500 * time.Millisecond
	} else if dur > 6000*time.Millisecond {
		dur = 6000 * time.Millisecond
	}
	p.mu.Lock()
	asr := p.asr
	sr := p.cfg.SampleRate
	p.mu.Unlock()
	if sr <= 0 {
		sr = 16000
	}
	capCtx, cancel := context.WithTimeout(ctx, dur)
	rc, err := p.audio.CaptureStream(capCtx, sr)
	if err != nil {
		cancel()
		err = fmt.Errorf("麦克风采集失败: %w", err)
		p.recordError(err, false)
		return nil, err
	}
	pcm, _ := io.ReadAll(rc)
	_ = rc.Close()
	cancel()

	rms := ComputeRMS(pcm)
	if len(pcm) < 640 {
		err := fmt.Errorf("麦克风未收到足够音频 (%dB)", len(pcm))
		p.recordError(err, false)
		return nil, err
	}
	if asr == nil {
		err := errors.New("未配置 ASR 识别引擎")
		p.recordError(err, false)
		return nil, err
	}
	tctx, tCancel := context.WithTimeout(ctx, 65*time.Second)
	defer tCancel()
	txt, err := asr.Transcribe(tctx, pcm, sr)
	if err != nil {
		err = fmt.Errorf("%s 识别引擎自检失败: %w", asr.Name(), err)
		p.recordError(err, false)
		return nil, err
	}
	txt = cleanASRTranscript(txt)
	p.mu.Lock()
	p.lastError = ""
	p.mu.Unlock()
	durSec := float64(len(pcm)) / float64(max1(sr)*2)
	msg := fmt.Sprintf("麦克风采样 %dB (RMS %.0f), %s 引擎正常", len(pcm), rms, asr.Name())
	if txt != "" {
		msg += fmt.Sprintf(": %q", txt)
	}
	return map[string]any{
		"ok":           true,
		"asr_provider": asr.Name(),
		"bytes":        len(pcm),
		"duration_sec": durSec,
		"rms":          rms,
		"transcript":   txt,
		"message":      msg,
	}, nil
}

// TestTTS synthesizes and plays a short spoken verification phrase via the active TTS engine.
func (p *Pipeline) TestTTS(ctx context.Context, text string) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		text = "松果语音播报自检正常"
	}
	p.mu.Lock()
	tts := p.tts
	vol := p.cfg.Volume
	p.mu.Unlock()
	if tts == nil {
		err := errors.New("未配置 TTS 语音合成引擎")
		p.recordError(err, false)
		return nil, err
	}
	sctx, sCancel := context.WithTimeout(ctx, 35*time.Second)
	wav, err := tts.Synthesize(sctx, text)
	sCancel()
	if err != nil {
		err = fmt.Errorf("%s 合成失败: %w", tts.Name(), err)
		p.recordError(err, false)
		return nil, err
	}
	if len(wav) == 0 {
		err := fmt.Errorf("%s 返回空音频", tts.Name())
		p.recordError(err, false)
		return nil, err
	}
	pctx, pCancel := context.WithTimeout(ctx, 20*time.Second)
	err = p.audio.PlayWAV(pctx, wav, vol)
	pCancel()
	if err != nil {
		err = fmt.Errorf("扬声器播报失败: %w", err)
		p.recordError(err, false)
		return nil, err
	}
	p.mu.Lock()
	p.lastError = ""
	p.mu.Unlock()
	return map[string]any{
		"ok":           true,
		"tts_provider": tts.Name(),
		"wav_bytes":    len(wav),
		"message":      fmt.Sprintf("%s 合成与播报正常 (%dB)", tts.Name(), len(wav)),
	}, nil
}

func max1(v int) int {
	if v < 1 {
		return 1
	}
	return v
}

// TestBeep plays a short 440Hz tone via configured ALSA output without needing external TTS.
func (p *Pipeline) TestBeep() error {
	p.mu.Lock()
	sr := p.cfg.SampleRate
	vol := p.cfg.Volume
	p.mu.Unlock()
	if sr <= 0 {
		sr = 16000
	}
	n := sr / 4 // 250ms beep
	pcm := make([]byte, n*2)
	for i := 0; i < n; i++ {
		val := int16(2400 * math.Sin(2*math.Pi*523.25*float64(i)/float64(sr)))
		pcm[i*2] = byte(val)
		pcm[i*2+1] = byte(val >> 8)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.audio.PlayWAV(ctx, PCMToWAV(pcm, sr, 1), vol)
}

func (p *Pipeline) Close() error {
	p.mu.Lock()
	p.stopVADLocked()
	if p.pttCancel != nil {
		p.pttCancel()
	}
	p.interruptLocked()
	p.mu.Unlock()

	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	p.wg.Wait()
	_ = p.audio.Close()
	_ = p.npu.Close()
	return nil
}
