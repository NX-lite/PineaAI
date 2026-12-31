package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// NormalizeVolume converts either percentage (0..100+) or multiplier (0..1.5) volume values into [0.0, 1.5].
func NormalizeVolume(v float64) float64 {
	if v > 2.0 {
		v = v / 100.0
	}
	if v < 0 {
		return 0
	}
	if v > 1.5 {
		return 1.5
	}
	return v
}

var aplayCardRe = regexp.MustCompile(`(?i)^\s*card\s+(\d+)\s*:[^,\n]*,\s*device\s+(\d+)\s*:\s*(.*)$`)

// ParseAlsaDevice parses `aplay -l` or `arecord -l` output and returns `plughw:<card>,<dev>`, preferring non-HDMI.
func ParseAlsaDevice(listOutput string) string {
	fallback := ""
	for _, line := range strings.Split(listOutput, "\n") {
		m := aplayCardRe.FindStringSubmatch(line)
		if len(m) != 4 {
			continue
		}
		cand := "plughw:" + m[1] + "," + m[2]
		if fallback == "" {
			fallback = cand
		}
		if !strings.Contains(strings.ToLower(line), "hdmi") {
			return cand
		}
	}
	return fallback
}

func ComputeRMS(pcm16 []byte) float64 {
	usable := len(pcm16) - (len(pcm16) % 2)
	if usable <= 0 {
		return 0
	}
	n := usable / 2
	var sum float64
	for i := 0; i < usable; i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(pcm16[i : i+2])))
		sum += s * s
	}
	return math.Sqrt(sum / float64(n))
}

func ResamplePCM16(pcm16 []byte, srcRate, dstRate, channels int) []byte {
	if len(pcm16) == 0 || srcRate <= 0 || dstRate <= 0 || srcRate == dstRate {
		return pcm16
	}
	if channels < 1 {
		channels = 1
	}
	frameBytes := 2 * channels
	usable := len(pcm16) - (len(pcm16) % frameBytes)
	if usable <= 0 {
		return nil
	}
	srcFrames := usable / frameBytes
	dstFrames := int(math.Round(float64(srcFrames) * float64(dstRate) / float64(srcRate)))
	if dstFrames < 1 {
		dstFrames = 1
	}
	out := make([]byte, dstFrames*frameBytes)
	if srcFrames == 1 {
		for i := 0; i < dstFrames; i++ {
			copy(out[i*frameBytes:(i+1)*frameBytes], pcm16[:frameBytes])
		}
		return out
	}
	ratio := float64(srcRate) / float64(dstRate)
	maxIdx := srcFrames - 1
	for i := 0; i < dstFrames; i++ {
		pos := float64(i) * ratio
		idx0 := int(pos)
		idx1 := idx0 + 1
		frac := pos - float64(idx0)
		if idx0 >= maxIdx {
			idx0 = maxIdx
			idx1 = maxIdx
			frac = 0
		}
		for c := 0; c < channels; c++ {
			o0 := (idx0*channels + c) * 2
			o1 := (idx1*channels + c) * 2
			s0 := float64(int16(binary.LittleEndian.Uint16(pcm16[o0 : o0+2])))
			s1 := float64(int16(binary.LittleEndian.Uint16(pcm16[o1 : o1+2])))
			val := int(math.Round(s0 + (s1-s0)*frac))
			if val > 32767 {
				val = 32767
			} else if val < -32768 {
				val = -32768
			}
			binary.LittleEndian.PutUint16(out[(i*channels+c)*2:], uint16(int16(val)))
		}
	}
	return out
}

func PCMToWAV(pcm16 []byte, sampleRate, channels int) []byte {
	if sampleRate <= 0 {
		sampleRate = 16000
	}
	if channels < 1 {
		channels = 1
	}
	dataLen := uint32(len(pcm16))
	byteRate := uint32(sampleRate * channels * 2)
	blockAlign := uint16(channels * 2)

	buf := make([]byte, 44+len(pcm16))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], 36+dataLen)
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], uint16(channels))
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], byteRate)
	binary.LittleEndian.PutUint16(buf[32:34], blockAlign)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], dataLen)
	copy(buf[44:], pcm16)
	return buf
}

func WAVInfo(wav []byte) (pcm []byte, sampleRate int, channels int, err error) {
	if len(wav) < 44 || string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, 0, 0, errors.New("invalid RIFF WAVE")
	}
	sampleRate = 16000
	channels = 1
	pos := 12
	for pos+8 <= len(wav) {
		id := string(wav[pos : pos+4])
		sz := int(binary.LittleEndian.Uint32(wav[pos+4 : pos+8]))
		pos += 8
		if sz < 0 || pos+sz > len(wav) {
			sz = len(wav) - pos
		}
		if id == "fmt " && sz >= 16 {
			channels = int(binary.LittleEndian.Uint16(wav[pos+2 : pos+4]))
			sampleRate = int(binary.LittleEndian.Uint32(wav[pos+4 : pos+8]))
		} else if id == "data" {
			return wav[pos : pos+sz], sampleRate, channels, nil
		}
		pos += sz
		if sz%2 == 1 && pos < len(wav) {
			pos++
		}
	}
	return nil, sampleRate, channels, errors.New("missing data chunk")
}

// AudioIO abstracts microphone capture and speaker WAV playback.
type AudioIO interface {
	CaptureStream(ctx context.Context, sampleRate int) (io.ReadCloser, error)
	PlayWAV(ctx context.Context, wavBytes []byte, volume float64) error
	StopPlayback()
	IsPlaying() bool
	InEchoTail(tailMs int) bool
	Close() error
}

// ALSAAudioIO captures via `arecord` and plays via `aplay`, tracking playback state and echo gate.
type ALSAAudioIO struct {
	mu          sync.Mutex
	capDev      string
	playDev     string
	playing     bool
	lastPlayEnd time.Time
	playCmd     *exec.Cmd
}

func NewALSAAudioIO() *ALSAAudioIO {
	a := &ALSAAudioIO{}
	if _, err := os.Stat("/etc/asound.conf"); err != nil {
		if out, err := exec.Command("arecord", "-l").Output(); err == nil {
			a.capDev = ParseAlsaDevice(string(out))
		}
		if out, err := exec.Command("aplay", "-l").Output(); err == nil {
			a.playDev = ParseAlsaDevice(string(out))
		}
	}
	if runtime.GOOS == "linux" {
		initALSAMixer()
	}
	return a
}

// initALSAMixer unmutes speaker/mic, enables hardware RX HPF, and sets optimal MaixCAM2 digital mic gain.
func initALSAMixer() {
	if _, err := exec.LookPath("amixer"); err != nil {
		return
	}
	cmds := [][]string{
		{"sset", "DAC MUTE", "off"},
		{"sset", "ADC MUTE", "off"},
		{"sset", "RX HPF BYPASS", "on"},
		{"sset", "RX LEFT DIG GAIN", "55%"},
	}
	for _, args := range cmds {
		if out, err := exec.Command("amixer", args...).CombinedOutput(); err != nil {
			log.Printf("voice amixer %v warning: %v (%s)", args, err, strings.TrimSpace(string(out)))
		}
	}
}

// leftChannelReader extracts the Left channel from interleaved stereo S16_LE frames
// ([L_lo, L_hi, R_lo, R_hi] -> [L_lo, L_hi]) so an unused Right mic channel cannot halve signal gain.
type leftChannelReader struct {
	rc     io.ReadCloser
	rem    [3]byte
	remLen int
	rawBuf []byte
}

func newLeftChannelReader(rc io.ReadCloser) *leftChannelReader {
	return &leftChannelReader{
		rc:     rc,
		rawBuf: make([]byte, 3200),
	}
}

func (l *leftChannelReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) < 2 {
		return 0, io.ErrShortBuffer
	}
	maxMonoBytes := len(p) - (len(p) % 2)
	needStereo := maxMonoBytes * 2
	for {
		toRead := needStereo - l.remLen
		if toRead <= 0 {
			toRead = 4 - l.remLen
		}
		if cap(l.rawBuf) < toRead+l.remLen {
			l.rawBuf = make([]byte, toRead+l.remLen)
		}
		buf := l.rawBuf[:toRead+l.remLen]
		if l.remLen > 0 {
			copy(buf[:l.remLen], l.rem[:l.remLen])
		}
		n, err := l.rc.Read(buf[l.remLen : l.remLen+toRead])
		total := l.remLen + n
		completeFrames := total / 4
		leftover := total % 4
		if completeFrames > 0 {
			for i := 0; i < completeFrames; i++ {
				srcIdx := i * 4
				dstIdx := i * 2
				p[dstIdx] = buf[srcIdx]
				p[dstIdx+1] = buf[srcIdx+1]
			}
			l.remLen = leftover
			if leftover > 0 {
				copy(l.rem[:leftover], buf[completeFrames*4:total])
			}
			return completeFrames * 2, err
		}
		l.remLen = total
		if total > 0 {
			copy(l.rem[:total], buf[:total])
		}
		if err != nil {
			l.remLen = 0
			return 0, err
		}
	}
}

func (l *leftChannelReader) Close() error {
	return l.rc.Close()
}

// leftChannelS32ToS16Reader extracts the upper 16 bits of the Left channel from interleaved stereo S32_LE frames
// ([L0, L1, L2, L3, R0, R1, R2, R3] -> [L2, L3]), avoiding MaixCAM2 Axera Audio S16_LE 2x DMA corruption.
type leftChannelS32ToS16Reader struct {
	rc     io.ReadCloser
	rem    [7]byte
	remLen int
	rawBuf []byte
}

func newLeftChannelS32ToS16Reader(rc io.ReadCloser) *leftChannelS32ToS16Reader {
	return &leftChannelS32ToS16Reader{
		rc:     rc,
		rawBuf: make([]byte, 6400),
	}
}

func (l *leftChannelS32ToS16Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) < 2 {
		return 0, io.ErrShortBuffer
	}
	maxMonoBytes := len(p) - (len(p) % 2)
	needStereo := maxMonoBytes * 4
	for {
		toRead := needStereo - l.remLen
		if toRead <= 0 {
			toRead = 8 - l.remLen
		}
		if cap(l.rawBuf) < toRead+l.remLen {
			l.rawBuf = make([]byte, toRead+l.remLen)
		}
		buf := l.rawBuf[:toRead+l.remLen]
		if l.remLen > 0 {
			copy(buf[:l.remLen], l.rem[:l.remLen])
		}
		n, err := l.rc.Read(buf[l.remLen : l.remLen+toRead])
		total := l.remLen + n
		completeFrames := total / 8
		leftover := total % 8
		if completeFrames > 0 {
			for i := 0; i < completeFrames; i++ {
				srcIdx := i * 8
				dstIdx := i * 2
				p[dstIdx] = buf[srcIdx+2]
				p[dstIdx+1] = buf[srcIdx+3]
			}
			l.remLen = leftover
			if leftover > 0 {
				copy(l.rem[:leftover], buf[completeFrames*8:total])
			}
			return completeFrames * 2, err
		}
		l.remLen = total
		if total > 0 {
			copy(l.rem[:total], buf[:total])
		}
		if err != nil {
			l.remLen = 0
			return 0, err
		}
	}
}

func (l *leftChannelS32ToS16Reader) Close() error {
	return l.rc.Close()
}

type cmdReadCloser struct {
	stdout io.ReadCloser
	cmd    *exec.Cmd
	once   sync.Once
}

func (c *cmdReadCloser) Read(p []byte) (int, error) { return c.stdout.Read(p) }
func (c *cmdReadCloser) Close() error {
	var err error
	c.once.Do(func() {
		err = c.stdout.Close()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		_ = c.cmd.Wait()
	})
	return err
}

func (a *ALSAAudioIO) CaptureStream(ctx context.Context, sampleRate int) (io.ReadCloser, error) {
	if sampleRate <= 0 {
		sampleRate = 16000
	}
	channels := 1
	sampleFmt := "S16_LE"
	if runtime.GOOS == "linux" {
		// MaixCAM2 Axera Audio hardware outputs 2 channels (mic on Left, empty Right) and corrupts S16_LE DMA
		// with zero-padding at 2x clock rate; capture S32_LE stereo and extract Left upper 16 bits.
		channels = 2
		sampleFmt = "S32_LE"
	}
	args := []string{}
	if a.capDev != "" {
		args = append(args, "-D", a.capDev)
	}
	args = append(args, "-f", sampleFmt, "-r", itoa(sampleRate), "-c", itoa(channels), "-t", "raw", "-q")
	cmd := exec.CommandContext(ctx, "arecord", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	rc := &cmdReadCloser{stdout: stdout, cmd: cmd}
	if runtime.GOOS == "linux" {
		return newLeftChannelS32ToS16Reader(rc), nil
	}
	return rc, nil
}

// ensureSupportedALSAPlayRate adapts WAV rates unsupported by MaixCAM2 codec (such as 44100 Hz from MeloTTS) to 48000 Hz.
func ensureSupportedALSAPlayRate(wav []byte) []byte {
	pcm, sr, ch, err := WAVInfo(wav)
	if err != nil || len(pcm) == 0 {
		return wav
	}
	switch sr {
	case 16000, 24000, 48000:
		return wav
	}
	if ch < 1 {
		ch = 1
	}
	rs := ResamplePCM16(pcm, sr, 48000, ch)
	if len(rs) == 0 {
		return wav
	}
	return PCMToWAV(rs, 48000, ch)
}

func (a *ALSAAudioIO) PlayWAV(ctx context.Context, wavBytes []byte, volume float64) error {
	if len(wavBytes) == 0 {
		return nil
	}
	volume = NormalizeVolume(volume)
	payload := scaleWAVVolume(ensureSupportedALSAPlayRate(wavBytes), volume)
	args := []string{}
	if a.playDev != "" {
		args = append(args, "-D", a.playDev)
	}
	args = append(args, "-q", "-")
	cmd := exec.CommandContext(ctx, "aplay", args...)
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	a.mu.Lock()
	a.playing = true
	a.playCmd = cmd
	a.mu.Unlock()

	err := cmd.Run()

	a.mu.Lock()
	a.playing = false
	a.playCmd = nil
	a.lastPlayEnd = time.Now()
	a.mu.Unlock()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func (a *ALSAAudioIO) StopPlayback() {
	a.mu.Lock()
	cmd := a.playCmd
	a.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (a *ALSAAudioIO) IsPlaying() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.playing
}

func (a *ALSAAudioIO) InEchoTail(tailMs int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.playing {
		return true
	}
	if tailMs <= 0 || a.lastPlayEnd.IsZero() {
		return false
	}
	return time.Since(a.lastPlayEnd) < time.Duration(tailMs)*time.Millisecond
}

func (a *ALSAAudioIO) Close() error {
	a.StopPlayback()
	return nil
}

func scaleWAVVolume(wav []byte, vol float64) []byte {
	if vol >= 0.98 && vol <= 1.02 {
		return wav
	}
	if vol < 0 {
		vol = 0
	} else if vol > 1.5 {
		vol = 1.5
	}
	pcm, sr, ch, err := WAVInfo(wav)
	if err != nil || len(pcm) == 0 {
		return wav
	}
	usable := len(pcm) - (len(pcm) % 2)
	scaled := make([]byte, usable)
	for i := 0; i < usable; i += 2 {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i:i+2]))) * vol
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(scaled[i:], uint16(int16(v)))
	}
	return PCMToWAV(scaled, sr, ch)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
