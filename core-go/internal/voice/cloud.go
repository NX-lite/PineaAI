package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
)

type ASRProvider interface {
	Name() string
	Transcribe(ctx context.Context, pcm16 []byte, sampleRate int) (string, error)
	Close() error
}

type TTSProvider interface {
	Name() string
	Synthesize(ctx context.Context, text string) ([]byte, error)
	Close() error
}

type OpenAIASR struct {
	NameVal string
	BaseURL string
	APIKey  string
	Model   string
	Client  *http.Client
}

func NewOpenAIASR(name, baseURL, apiKey, model string) *OpenAIASR {
	if name == "" {
		name = "openai"
	}
	if model == "" {
		model = "whisper-1"
	}
	return &OpenAIASR{
		NameVal: name,
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (a *OpenAIASR) Name() string { return a.NameVal }
func (a *OpenAIASR) Close() error { return nil }

func isCloudOpenAIHost(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return strings.Contains(strings.ToLower(trimmed), "api.openai.com")
	}
	host := strings.ToLower(u.Hostname())
	return host == "api.openai.com" || strings.HasSuffix(host, ".openai.com")
}

func (a *OpenAIASR) Transcribe(ctx context.Context, pcm16 []byte, sampleRate int) (string, error) {
	if len(pcm16) == 0 {
		return "", nil
	}
	if strings.TrimSpace(a.APIKey) == "" && isCloudOpenAIHost(a.BaseURL) {
		return "", errors.New("OpenAI ASR 缺少 API Key，请先在配置中填写或切回 sensevoice_npu")
	}
	wav := PCMToWAV(pcm16, sampleRate, 1)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", a.Model)
	fw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wav); err != nil {
		return "", err
	}
	_ = mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.BaseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
		req.Header.Set("Content-Type", mw.FormDataContentType())
	if key := strings.TrimSpace(a.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := a.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("asr http %d: %s", resp.StatusCode, string(raw))
	}
	var res struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Text), nil
}

type OpenAITTS struct {
	BaseURL string
	APIKey  string
	Model   string
	Voice   string
	Client  *http.Client
}

func NewOpenAITTS(baseURL, apiKey, model, voice string) *OpenAITTS {
	if model == "" {
		model = "tts-1"
	}
	if voice == "" {
		voice = "alloy"
	}
	return &OpenAITTS{
		BaseURL: strings.TrimRight(baseURL, "/"),
		APIKey:  apiKey,
		Model:   model,
		Voice:   voice,
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (t *OpenAITTS) Name() string { return "openai" }
func (t *OpenAITTS) Close() error { return nil }

func (t *OpenAITTS) Synthesize(ctx context.Context, text string) ([]byte, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	payload, _ := json.Marshal(map[string]any{
		"model":           t.Model,
		"input":           text,
		"voice":           t.Voice,
		"response_format": "wav",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.BaseURL+"/audio/speech", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("tts http %d: %s", resp.StatusCode, string(raw))
	}
	return raw, nil
}

type OpenBMBVoxCPMTTS struct {
	BaseURL string
	APIKey  string
	Model   string
	Voice   string
	Client  *http.Client
}

var openAIDefaultVoices = map[string]bool{
	"": true, "alloy": true, "echo": true, "fable": true, "onyx": true,
	"nova": true, "shimmer": true, "ash": true, "coral": true, "sage": true,
}

func NewOpenBMBVoxCPMTTS(baseURL, apiKey, model, voice string) *OpenBMBVoxCPMTTS {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if b == "" {
		b = "https://api.modelbest.cn/v1"
	}
	if model == "" || model == "tts-1" {
		model = "VoxCPM2"
	}
	v := strings.TrimSpace(voice)
	if openAIDefaultVoices[strings.ToLower(v)] {
		v = "default"
	}
	return &OpenBMBVoxCPMTTS{
		BaseURL: b,
		APIKey:  apiKey,
		Model:   model,
		Voice:   v,
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (t *OpenBMBVoxCPMTTS) Name() string { return "openbmb_voxcpm" }
func (t *OpenBMBVoxCPMTTS) Close() error { return nil }

func normalizeSpeechURL(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "https://api.modelbest.cn/v1/audio/speech"
	}
	if strings.HasSuffix(base, "/audio/speech") {
		return base
	}
	if strings.HasSuffix(base, "/v1") {
		return base + "/audio/speech"
	}
	return base + "/v1/audio/speech"
}

func (t *OpenBMBVoxCPMTTS) Synthesize(ctx context.Context, text string) ([]byte, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	payload, _ := json.Marshal(map[string]any{
		"model":           t.Model,
		"input":           text,
		"voice":           t.Voice,
		"response_format": "wav",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, normalizeSpeechURL(t.BaseURL), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.APIKey)
	}
	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("voxcpm http %d: %s", resp.StatusCode, string(raw))
	}
	if len(raw) >= 4 && string(raw[:4]) == "RIFF" {
		return raw, nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	head := raw
	if len(head) > 512 {
		head = raw[:512]
	}
	if strings.Contains(ct, "text/event-stream") || bytes.Contains(head, []byte("data:")) {
		return ParseVoxCPMSSEAudio(string(raw))
	}
	return raw, nil
}

func ParseVoxCPMSSEAudio(rawText string) ([]byte, error) {
	var chunks [][]byte
	for _, line := range strings.Split(rawText, "\n") {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "data:") {
			continue
		}
		payloadStr := strings.TrimSpace(s[5:])
		if payloadStr == "" || payloadStr == "[DONE]" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(payloadStr), &ev); err != nil {
			continue
		}
		evType, _ := ev["type"].(string)
		if evType == "error" {
			return nil, fmt.Errorf("voxcpm sse error: %v", ev["error"])
		}
		if evType == "speech.audio.delta" || evType == "speech.audio.done" || evType == "" {
			b64, _ := ev["audio"].(string)
			if b64 == "" {
				b64, _ = ev["delta"].(string)
			}
			if strings.TrimSpace(b64) != "" {
				if dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64)); err == nil && len(dec) > 0 {
					chunks = append(chunks, dec)
				}
			}
			if evType == "speech.audio.done" {
				break
			}
		}
	}
	return StitchWAVChunks(chunks), nil
}

func StitchWAVChunks(chunks [][]byte) []byte {
	var nonEmpty [][]byte
	for _, c := range chunks {
		if len(c) > 0 {
			nonEmpty = append(nonEmpty, c)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	if len(nonEmpty) == 1 && len(nonEmpty[0]) >= 4 && string(nonEmpty[0][:4]) == "RIFF" {
		return nonEmpty[0]
	}
	var pcmParts bytes.Buffer
	sr, ch := 16000, 1
	paramsSet := false
	for _, chunk := range nonEmpty {
		if len(chunk) >= 44 && string(chunk[:4]) == "RIFF" {
			if pcm, r, c, err := WAVInfo(chunk); err == nil {
				if !paramsSet {
					sr, ch = r, c
					paramsSet = true
				}
				pcmParts.Write(pcm)
				continue
			}
		}
		pcmParts.Write(chunk)
	}
	if pcmParts.Len() == 0 && len(nonEmpty[0]) >= 4 && string(nonEmpty[0][:4]) == "RIFF" {
		return nonEmpty[0]
	}
	return PCMToWAV(pcmParts.Bytes(), sr, ch)
}

// SentenceSplitter splits Chinese/English streaming tokens with short-clause coalescing.
type SentenceSplitter struct {
	mu             sync.Mutex
	minClauseRunes int
	buf            string
}

func NewSentenceSplitter(minClause int) *SentenceSplitter {
	if minClause <= 0 {
		minClause = 12
	}
	return &SentenceSplitter{minClauseRunes: minClause}
}

func (s *SentenceSplitter) Feed(delta string) []string {
	if delta == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf += delta
	runes := []rune(s.buf)
	var out []string
	lastCut := 0
	for i, r := range runes {
		isStrong := r == '。' || r == '！' || r == '？' || r == '!' || r == '?'
		isClause := r == '，' || r == '、' || r == '；' || r == ',' || r == ';' || r == '\n'
		isDot := r == '.'
		if !isStrong && !isClause && !isDot {
			continue
		}
		seg := strings.TrimSpace(string(runes[lastCut : i+1]))
		if seg == "" {
			lastCut = i + 1
			continue
		}
		if isDot {
			if i > 0 && unicode.IsDigit(runes[i-1]) && i+1 < len(runes) && unicode.IsDigit(runes[i+1]) {
				continue
			}
			if i+1 < len(runes) && runes[i+1] == '.' {
				continue
			}
		}
		if isClause && len([]rune(seg)) < s.minClauseRunes {
			continue
		}
		out = append(out, seg)
		lastCut = i + 1
	}
	if lastCut > 0 {
		s.buf = string(runes[lastCut:])
	}
	return out
}

func (s *SentenceSplitter) Flush() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tail := strings.TrimSpace(s.buf)
	s.buf = ""
	if tail == "" {
		return nil
	}
	return []string{tail}
}

func (s *SentenceSplitter) Clear() {
	s.mu.Lock()
	s.buf = ""
	s.mu.Unlock()
}
