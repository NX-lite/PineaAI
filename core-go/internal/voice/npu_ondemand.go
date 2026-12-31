package voice

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const npuProtoPrefix = "PINEA_NPU_JSON:"

const onDemandNPUWorkerPy = `
import configparser, gc, json, os, sys, wave

_proto_fd = os.dup(1)
os.dup2(2, 1)
_proto_out = os.fdopen(_proto_fd, "w", buffering=1, encoding="utf-8")

def emit(obj):
    _proto_out.write("PINEA_NPU_JSON:" + json.dumps(obj, ensure_ascii=False) + "\n")
    _proto_out.flush()

sv_eng = None
tts_eng = None

def _unload_sv():
    global sv_eng
    if sv_eng is not None:
        try:
            del sv_eng
        except Exception:
            pass
        sv_eng = None
        gc.collect()

def _unload_tts():
    global tts_eng
    if tts_eng is not None:
        for m in ("stop", "close"):
            fn = getattr(tts_eng, m, None)
            if callable(fn):
                try:
                    fn()
                except Exception:
                    pass
                break
        try:
            del tts_eng
        except Exception:
            pass
        tts_eng = None
        gc.collect()

def _read_mud_sv_params(model_path):
    model_dir = model_path if os.path.isdir(model_path) else os.path.dirname(os.path.realpath(model_path))
    ax_path = os.path.join(model_dir, "sensevoice.axmodel")
    beam_size = 3
    use_itn = True
    lang = "auto"
    mud_file = model_path if os.path.isfile(model_path) else os.path.join(model_dir, "model.mud")
    if os.path.isfile(mud_file):
        cp = configparser.ConfigParser()
        cp.read(mud_file, encoding="utf-8")
        if cp.has_section("basic"):
            rel = cp.get("basic", "model_npu", fallback="").strip()
            if rel:
                ax_path = os.path.join(model_dir, rel)
        if cp.has_section("extra"):
            b = cp.get("extra", "beam_size", fallback="").strip()
            if b.isdigit():
                beam_size = int(b)
            use_itn = cp.get("extra", "use_itn", fallback="True").strip().lower() not in ("false", "0", "no")
            l = cp.get("extra", "language", fallback="auto").strip()
            if l and l.lower() != "none":
                lang = l
    return model_dir, ax_path, beam_size, use_itn, lang

def get_sv(model_path):
    global sv_eng
    _unload_tts()
    if sv_eng is None:
        model_dir, ax_path, beam_size, use_itn, lang = _read_mud_sv_params(model_path)
        if not os.path.exists(ax_path):
            raise FileNotFoundError(f"SenseVoice model not found: {ax_path}")
        if model_dir not in sys.path:
            sys.path.insert(0, model_dir)
        from SenseVoiceAx import SenseVoiceAx
        sv_eng = SenseVoiceAx(
            ax_path,
            max_len=256,
            beam_size=beam_size,
            language=lang,
            hot_words=None,
            use_itn=use_itn,
            streaming=False,
        )
    return sv_eng

def get_tts(model_path):
    global tts_eng
    _unload_sv()
    if tts_eng is None:
        from maix import nn
        if not os.path.exists(model_path):
            cand = "/root/models/melotts/melotts-zh.mud"
            if os.path.exists(cand):
                model_path = cand
        tts_eng = nn.MeloTTS(model_path, language="zh")
    return tts_eng

def _load_wav_float32_16k(wav_p):
    import numpy as np
    with wave.open(wav_p, "rb") as wf:
        sr = wf.getframerate()
        ch = wf.getnchannels()
        sw = wf.getsampwidth()
        frames = wf.readframes(wf.getnframes())
    if not frames:
        return np.zeros(0, dtype=np.float32)
    if sw == 2:
        arr = np.frombuffer(frames, dtype=np.int16).astype(np.float32) / 32768.0
    elif sw == 4:
        arr = np.frombuffer(frames, dtype=np.int32).astype(np.float32) / 2147483648.0
    else:
        arr = np.frombuffer(frames, dtype=np.uint8).astype(np.float32) / 128.0 - 1.0
    if ch > 1:
        arr = arr.reshape(-1, ch).mean(axis=1)
    if sr != 16000 and len(arr) > 0:
        import soxr
        arr = soxr.resample(arr, sr, 16000).astype(np.float32)
    if len(arr) > 0:
        arr = (arr - np.mean(arr)).astype(np.float32)
        win = 160  # 10ms at 16kHz -> removes DC drift and <50Hz handling rumble
        if len(arr) > win * 2:
            pad_l = win // 2
            pad_r = win - 1 - pad_l
            padded = np.pad(arr, (pad_l, pad_r), mode="edge")
            kernel = np.ones(win, dtype=np.float32) / float(win)
            ma = np.convolve(padded, kernel, mode="valid").astype(np.float32)
            arr = (arr - ma).astype(np.float32)
    return arr

def _normalize_speech_level(seg, sr=16000, target_rms=0.08, max_gain=8.0, peak_limit=0.92):
    import numpy as np
    if seg is None or len(seg) == 0:
        return seg
    frame_len = max(1, int(0.02 * sr))
    n_frames = max(1, (len(seg) + frame_len - 1) // frame_len)
    rms_list = []
    for idx in range(n_frames):
        s = seg[idx * frame_len:(idx + 1) * frame_len]
        if len(s) > 0:
            rms_list.append(float(np.sqrt(np.mean(s * s))))
    if not rms_list:
        return seg
    rms_arr = np.array(rms_list, dtype=np.float32)
    p95_seg = float(np.percentile(rms_arr, 95))
    voiced = rms_arr[rms_arr >= max(0.0012, p95_seg * 0.08)]
    if len(voiced) == 0:
        voiced = rms_arr[rms_arr > 0.0005]
    if len(voiced) == 0:
        return seg
    # Median of voiced frames resists both long silence tails and brief tap spikes.
    active_rms = float(np.percentile(voiced, 60))
    if active_rms <= 0.001:
        return seg
    gain = 1.0
    if active_rms < target_rms:
        gain = min(max_gain, target_rms / active_rms)
    scaled = (seg * gain).astype(np.float32)
    p995 = float(np.percentile(np.abs(scaled), 99.5))
    if p995 > peak_limit and p995 > 0:
        scaled = (scaled * (peak_limit / p995)).astype(np.float32)
    scaled = np.clip(scaled, -peak_limit, peak_limit).astype(np.float32)
    return scaled

def _trim_silence_and_chunk(arr, sr=16000, max_sec=13.0):
    import numpy as np
    if arr is None or len(arr) == 0:
        return []
    frame_len = max(1, int(0.02 * sr))
    n_frames = max(1, (len(arr) + frame_len - 1) // frame_len)
    frame_rms = np.empty(n_frames, dtype=np.float32)
    for idx in range(n_frames):
        seg = arr[idx * frame_len:(idx + 1) * frame_len]
        frame_rms[idx] = float(np.sqrt(np.mean(seg * seg))) if len(seg) > 0 else 0.0
    peak_rms = float(np.max(frame_rms))
    if peak_rms < 0.0012:
        return []
    p95_rms = float(np.percentile(frame_rms, 95))
    p15_rms = float(np.percentile(frame_rms, 15))
    if p95_rms < 0.0025:
        return []
    if len(arr) >= int(0.8 * sr) and p95_rms < 0.045 and (p95_rms / max(p15_rms, 1e-4)) < 1.6:
        return []
    # Use p95_rms (resistant to brief touchscreen tap spikes) as speech reference.
    ref_rms = max(p95_rms, 0.0012)
    thresh = max(0.0012, min(ref_rms * 0.18, max(p15_rms * 1.8, ref_rms * 0.06)))
    active_idx = np.where(frame_rms >= thresh)[0]
    if len(active_idx) == 0:
        return []
    pad_samples = int(0.35 * sr)
    start_sample = max(0, int(active_idx[0]) * frame_len - pad_samples)
    end_sample = min(len(arr), (int(active_idx[-1]) + 1) * frame_len + pad_samples)
    trimmed = arr[start_sample:end_sample]
    if len(arr) <= int(4.0 * sr) and p95_rms >= 0.0015 and len(trimmed) < int(0.1 * len(arr)):
        trimmed = arr
    if len(trimmed) == 0:
        return []
    max_samples = max(1, int(round(max_sec * sr)))
    if len(trimmed) <= max_samples:
        return [_normalize_speech_level(trimmed, sr=sr)]
    min_split = int(round(min(10.0, max_sec * 0.77) * sr))
    if min_split >= max_samples:
        min_split = max(1, max_samples // 2)
    win = max(1, int(0.05 * sr))
    step = max(1, win // 2)
    chunks = []
    pos = 0
    total = len(trimmed)
    while pos < total:
        if total - pos <= max_samples:
            chunks.append(_normalize_speech_level(trimmed[pos:], sr=sr))
            break
        lo = pos + min_split
        hi = pos + max_samples
        best_cut = hi
        best_rms = None
        for cur in range(lo, hi - win + 1, step):
            w = trimmed[cur:cur + win]
            r = float(np.sqrt(np.mean(w * w)))
            if best_rms is None or r < best_rms:
                best_rms = r
                best_cut = cur + win // 2
        if best_cut <= pos or best_cut > hi:
            best_cut = hi
        chunks.append(_normalize_speech_level(trimmed[pos:best_cut], sr=sr))
        pos = best_cut
    return chunks

def _join_asr_parts(parts):
    out = ""
    for p in parts:
        s = (p or "").strip()
        if not s:
            continue
        if not out:
            out = s
        elif ord(out[-1]) < 128 and ord(s[0]) < 128 and out[-1].isalnum() and s[0].isalnum():
            out += " " + s
        else:
            out += s
    out = out.strip()
    if not any(ch.isalnum() for ch in out):
        return ""
    return out

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    try:
        req = json.loads(line)
        op = req.get("op")
        if op == "warmup_asr":
            get_sv(req.get("model", "/root/models/sensevoice-maixcam2/model.mud"))
            emit({"ok": True, "ready": True})
        elif op == "asr":
            eng = get_sv(req.get("model", "/root/models/sensevoice-maixcam2/model.mud"))
            lang = str(req.get("language") or "zh").strip() or "zh"
            wav_arr = _load_wav_float32_16k(req["wav"])
            chunks = _trim_silence_and_chunk(wav_arr)
            if not chunks:
                emit({"ok": True, "text": ""})
            else:
                parts = []
                for seg in chunks:
                    res = str(eng.infer(seg, language=lang) or "").strip()
                    if res:
                        parts.append(res)
                emit({"ok": True, "text": _join_asr_parts(parts)})
        elif op == "tts":
            eng = get_tts(req.get("model", "/root/models/melotts/melotts-zh.mud"))
            data = eng.infer(req["text"], output_pcm=True) if hasattr(eng, "infer") else eng.synthesize(req["text"])
            raw = bytes(data) if not isinstance(data, bytes) else data
            out_p = req["out"]
            if raw[:4] != b"RIFF":
                sr = getattr(eng, "samplerate", 44100)
                if callable(sr): sr = sr()
                with wave.open(out_p, "wb") as wf:
                    wf.setnchannels(1); wf.setsampwidth(2); wf.setframerate(int(sr or 44100))
                    wf.writeframes(raw)
            else:
                with open(out_p, "wb") as wf:
                    wf.write(raw)
            emit({"ok": True, "wav": out_p})
        elif op == "ping":
            emit({"ok": True, "ready": True})
        elif op == "quit":
            _unload_sv()
            _unload_tts()
            break
    except Exception as exc:
        emit({"ok": False, "error": str(exc)})
`

// OnDemandNPU manages an ephemeral Python NPU worker that spawns only when ASR/TTS is requested
// and auto-terminates after idleTimeout or when MemAvailable drops below lowMemMB.
// Resident Python memory stays 0 MiB when NPU voice is idle or unused.
type OnDemandNPU struct {
	mu           sync.Mutex
	pythonBin    string
	senseModel   string
	meloModel    string
	asrLanguage  string
	asrWarmed    bool
	idleTimeout  time.Duration
	lowMemMB     float64
	meminfoPath  string
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	stdout       *bufio.Reader
	lastActivity time.Time
	reaperStop   chan struct{}
	closed       bool
	customSpawn  func() (*exec.Cmd, io.WriteCloser, io.ReadCloser, error)
}

func resolveMeloModel(raw string) string {
	candidates := []string{
		strings.TrimSpace(raw),
		"/root/models/melotts/melotts-zh.mud",
		"/root/models/melotts/model.mud",
	}
	for _, c := range candidates {
		if c != "" {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c
			}
		}
	}
	if strings.TrimSpace(raw) != "" && raw != "/root/models/melotts/model.mud" {
		return raw
	}
	return "/root/models/melotts/melotts-zh.mud"
}

func NewOnDemandNPU(senseModel, meloModel string, idleTimeout time.Duration, lowMemMB float64) *OnDemandNPU {
	if senseModel == "" {
		senseModel = "/root/models/sensevoice-maixcam2/model.mud"
	}
	meloModel = resolveMeloModel(meloModel)
	if idleTimeout <= 0 {
		idleTimeout = 300 * time.Second
	}
	if lowMemMB <= 0 {
		lowMemMB = 100.0
	}
	py := "/usr/local/bin/python3"
	if _, err := os.Stat(py); err != nil {
		py = "python3"
	}
	n := &OnDemandNPU{
		pythonBin:   py,
		senseModel:  senseModel,
		meloModel:   meloModel,
		asrLanguage: "zh",
		idleTimeout: idleTimeout,
		lowMemMB:    lowMemMB,
		meminfoPath: "/proc/meminfo",
		reaperStop:  make(chan struct{}),
	}
	go n.reaperLoop()
	return n
}

func (n *OnDemandNPU) SetASRLanguage(lang string) {
	l := strings.TrimSpace(lang)
	if l == "" {
		l = "zh"
	}
	n.mu.Lock()
	n.asrLanguage = l
	n.mu.Unlock()
}

func (n *OnDemandNPU) WarmupASR(ctx context.Context) error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return errors.New("npu manager closed")
	}
	if n.cmd != nil && n.asrWarmed {
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()

	_, err := n.call(ctx, map[string]any{
		"op":    "warmup_asr",
		"model": n.senseModel,
	})
	if err == nil {
		n.mu.Lock()
		n.asrWarmed = true
		n.mu.Unlock()
	}
	return err
}

func (n *OnDemandNPU) IsActive() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cmd != nil
}

func (n *OnDemandNPU) ensureStartedLocked() error {
	if n.closed {
		return errors.New("npu manager closed")
	}
	if n.cmd != nil {
		return nil
	}
	var cmd *exec.Cmd
	var in io.WriteCloser
	var out io.ReadCloser
	var err error
	if n.customSpawn != nil {
		cmd, in, out, err = n.customSpawn()
	} else {
		cmd = exec.Command(n.pythonBin, "-u", "-c", onDemandNPUWorkerPy)
		in, err = cmd.StdinPipe()
		if err != nil {
			return err
		}
		out, err = cmd.StdoutPipe()
		if err != nil {
			return err
		}
		cmd.Stderr = os.Stderr
		err = cmd.Start()
	}
	if err != nil {
		return fmt.Errorf("spawn ephemeral npu worker: %w", err)
	}
	n.cmd = cmd
	n.stdin = in
	n.stdout = bufio.NewReader(out)
	n.lastActivity = time.Now()
	return nil
}

func (n *OnDemandNPU) stopWorkerLocked() {
	n.asrWarmed = false
	if n.stdin != nil {
		_, _ = n.stdin.Write([]byte("{\"op\":\"quit\"}\n"))
		_ = n.stdin.Close()
		n.stdin = nil
	}
	if n.cmd != nil {
		cmd := n.cmd
		n.cmd = nil
		n.stdout = nil
		if cmd.Process != nil {
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(800 * time.Millisecond):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	}
}

func (n *OnDemandNPU) reaperLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-n.reaperStop:
			return
		case <-ticker.C:
			n.mu.Lock()
			active := n.cmd != nil
			idleExpired := active && time.Since(n.lastActivity) >= n.idleTimeout
			n.mu.Unlock()
			if idleExpired || (active && n.lowMemAvailable()) {
				n.mu.Lock()
				n.stopWorkerLocked()
				n.mu.Unlock()
			}
		}
	}
}

func (n *OnDemandNPU) lowMemAvailable() bool {
	mb, ok := ReadMemAvailableMB(n.meminfoPath)
	return ok && mb < n.lowMemMB
}

func (n *OnDemandNPU) call(ctx context.Context, req map[string]any) (map[string]any, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.ensureStartedLocked(); err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(req)
	raw = append(raw, '\n')
	if _, err := n.stdin.Write(raw); err != nil {
		n.stopWorkerLocked()
		return nil, err
	}
	type readRes struct {
		line string
		err  error
	}
	ch := make(chan readRes, 1)
	rd := n.stdout
	go func() {
		for {
			l, e := rd.ReadString('\n')
			if e != nil {
				ch <- readRes{l, e}
				return
			}
			trimmed := strings.TrimSpace(l)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, npuProtoPrefix) {
				ch <- readRes{strings.TrimPrefix(trimmed, npuProtoPrefix), nil}
				return
			}
			// Backward/test compatibility for bare JSON lines starting with '{',
			// while skipping libmaixcam_lib stdout banners like "-- [I] ...".
			if strings.HasPrefix(trimmed, "{") {
				ch <- readRes{trimmed, nil}
				return
			}
			log.Printf("npu worker skipped non-json stdout: %s", trimmed)
		}
	}()
	select {
	case <-ctx.Done():
		n.stopWorkerLocked()
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			n.stopWorkerLocked()
			return nil, r.err
		}
		n.lastActivity = time.Now()
		var out map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(r.line)), &out); err != nil {
			return nil, err
		}
		if ok, _ := out["ok"].(bool); !ok {
			msg, _ := out["error"].(string)
			if msg == "" {
				msg = "npu worker error"
			}
			return nil, errors.New(msg)
		}
		return out, nil
	}
}

func (n *OnDemandNPU) Transcribe(ctx context.Context, pcm16 []byte, sampleRate int) (string, error) {
	if len(pcm16) == 0 {
		return "", nil
	}
	tmp, err := os.CreateTemp("", "pinea_sv_*.wav")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	_, _ = tmp.Write(PCMToWAV(pcm16, sampleRate, 1))
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	n.mu.Lock()
	lang := n.asrLanguage
	n.mu.Unlock()
	if lang == "" {
		lang = "zh"
	}
	out, err := n.call(ctx, map[string]any{
		"op":       "asr",
		"wav":      tmpPath,
		"model":    n.senseModel,
		"language": lang,
	})
	if err != nil {
		return "", err
	}
	n.mu.Lock()
	n.asrWarmed = true
	n.mu.Unlock()
	txt, _ := out["text"].(string)
	if n.lowMemAvailable() {
		n.Unload()
	}
	return strings.TrimSpace(txt), nil
}

func (n *OnDemandNPU) Synthesize(ctx context.Context, text string) ([]byte, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	outPath := filepath.Join(os.TempDir(), fmt.Sprintf("pinea_melo_%d.wav", time.Now().UnixNano()))
	defer func() { _ = os.Remove(outPath) }()
	n.mu.Lock()
	n.asrWarmed = false
	n.mu.Unlock()
	_, err := n.call(ctx, map[string]any{
		"op":    "tts",
		"text":  text,
		"out":   outPath,
		"model": n.meloModel,
	})
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(outPath)
	if n.lowMemAvailable() {
		n.Unload()
	}
	return b, err
}

func (n *OnDemandNPU) Unload() {
	n.mu.Lock()
	n.stopWorkerLocked()
	n.mu.Unlock()
}

func (n *OnDemandNPU) Close() error {
	select {
	case <-n.reaperStop:
	default:
		close(n.reaperStop)
	}
	n.mu.Lock()
	n.closed = true
	n.stopWorkerLocked()
	n.mu.Unlock()
	return nil
}

func ReadMemAvailableMB(path string) (float64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, err := strconv.ParseFloat(fields[1], 64)
				if err == nil {
					return kb / 1024.0, true
				}
			}
		}
	}
	return 0, false
}

// SenseVoiceNPUASR wraps OnDemandNPU as an ASRProvider.
type SenseVoiceNPUASR struct{ mgr *OnDemandNPU }

func NewSenseVoiceNPUASR(mgr *OnDemandNPU) *SenseVoiceNPUASR { return &SenseVoiceNPUASR{mgr: mgr} }
func (s *SenseVoiceNPUASR) Name() string                   { return "sensevoice_npu" }
func (s *SenseVoiceNPUASR) Close() error                   { return nil }
func (s *SenseVoiceNPUASR) Transcribe(ctx context.Context, pcm16 []byte, sr int) (string, error) {
	return s.mgr.Transcribe(ctx, pcm16, sr)
}

// MeloTTSNPU wraps OnDemandNPU as a TTSProvider.
type MeloTTSNPU struct{ mgr *OnDemandNPU }

func NewMeloTTSNPU(mgr *OnDemandNPU) *MeloTTSNPU { return &MeloTTSNPU{mgr: mgr} }
func (m *MeloTTSNPU) Name() string               { return "melotts_npu" }
func (m *MeloTTSNPU) Close() error               { return nil }
func (m *MeloTTSNPU) Synthesize(ctx context.Context, text string) ([]byte, error) {
	return m.mgr.Synthesize(ctx, text)
}
