package windisplay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultTCPPort           = 8081
	DefaultHTTPPort          = 8080
	DefaultFPS               = 12.0
	DefaultQuality           = 75
	DefaultMaxWidth          = 1920
	DefaultMaxHeight         = 1080
	DefaultPollInterval      = 1500 * time.Millisecond
	DefaultDialTimeout       = 1000 * time.Millisecond
	DefaultWriteTimeout      = 5000 * time.Millisecond
	DefaultHTTPTimeout       = 2000 * time.Millisecond
	DefaultKeepaliveInterval = 2000 * time.Millisecond
)

var defaultWatchHosts = []string{"10.139.37.1", "10.139.38.1"}

// CandidateHosts returns the ordered, deduplicated list of PineaCAM hosts to probe.
func CandidateHosts(explicitHost string) []string {
	seen := make(map[string]struct{}, 3)
	out := make([]string, 0, 3)

	add := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}

	add(explicitHost)
	for _, h := range defaultWatchHosts {
		add(h)
	}
	return out
}

// Deduplicator suppresses identical consecutive frames until KeepaliveInterval elapses.
type Deduplicator struct {
	KeepaliveInterval time.Duration
	hasLast           bool
	lastHash          [32]byte
	lastSentAt        time.Time
}

// NewDeduplicator constructs a Deduplicator with the given keepalive interval.
func NewDeduplicator(keepalive time.Duration) *Deduplicator {
	if keepalive <= 0 {
		keepalive = DefaultKeepaliveInterval
	}
	return &Deduplicator{KeepaliveInterval: keepalive}
}

// ShouldSend reports whether a frame with hash should be transmitted at now.
func (d *Deduplicator) ShouldSend(hash [32]byte, now time.Time) bool {
	if !d.hasLast {
		return true
	}
	if hash != d.lastHash {
		return true
	}
	return now.Sub(d.lastSentAt) >= d.KeepaliveInterval
}

// MarkSent records a successfully transmitted frame hash and timestamp.
func (d *Deduplicator) MarkSent(hash [32]byte, now time.Time) {
	d.hasLast = true
	d.lastHash = hash
	d.lastSentAt = now
}

// Reset clears deduplication state after a disconnect.
func (d *Deduplicator) Reset() {
	d.hasLast = false
	d.lastHash = [32]byte{}
	d.lastSentAt = time.Time{}
}

// SenderConfig configures watch polling, capture, viewport updates, and PNVD streaming.
type SenderConfig struct {
	Hosts             []string
	TCPPort           int
	HTTPPort          int
	MonitorMode       string
	FPS               float64
	Quality           int
	MaxWidth          int
	MaxHeight         int
	Watch             bool
	Once              bool
	NoViewport        bool
	NoAutoSwitch      bool
	PollInterval      time.Duration
	DialTimeout       time.Duration
	WriteTimeout      time.Duration
	HTTPTimeout       time.Duration
	KeepaliveInterval time.Duration
	Logger            *log.Logger
	Clock             func() time.Time
}

func (c SenderConfig) withDefaults() SenderConfig {
	if len(c.Hosts) == 0 {
		c.Hosts = CandidateHosts("")
	}
	if c.TCPPort <= 0 {
		c.TCPPort = DefaultTCPPort
	}
	if c.HTTPPort <= 0 {
		c.HTTPPort = DefaultHTTPPort
	}
	if strings.TrimSpace(c.MonitorMode) == "" {
		c.MonitorMode = "auto-virtual"
	}
	if c.FPS <= 0 {
		c.FPS = DefaultFPS
	}
	if c.Quality <= 0 {
		c.Quality = DefaultQuality
	} else if c.Quality > 100 {
		c.Quality = 100
	}
	if c.MaxWidth <= 0 {
		c.MaxWidth = DefaultMaxWidth
	} else if c.MaxWidth > PNVDMaxDimension {
		c.MaxWidth = PNVDMaxDimension
	}
	if c.MaxHeight <= 0 {
		c.MaxHeight = DefaultMaxHeight
	} else if c.MaxHeight > PNVDMaxDimension {
		c.MaxHeight = PNVDMaxDimension
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = DefaultDialTimeout
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = DefaultWriteTimeout
	}
	if c.HTTPTimeout <= 0 {
		c.HTTPTimeout = DefaultHTTPTimeout
	}
	if c.KeepaliveInterval <= 0 {
		c.KeepaliveInterval = DefaultKeepaliveInterval
	}
	if c.Logger == nil {
		c.Logger = log.Default()
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	return c
}

// Sender discovers PineaCAM over TCP, configures viewport and mode, and streams PNVD frames.
type Sender struct {
	cfg        SenderConfig
	capturer   Capturer
	httpClient *http.Client
	dedup      *Deduplicator
}

// NewSender creates a Sender with the provided config and Capturer.
func NewSender(cfg SenderConfig, capturer Capturer) *Sender {
	norm := cfg.withDefaults()
	return &Sender{
		cfg:      norm,
		capturer: capturer,
		httpClient: &http.Client{
			Timeout: norm.HTTPTimeout,
		},
		dedup: NewDeduplicator(norm.KeepaliveInterval),
	}
}

// Run polls for PineaCAM, streams PNVD frames while connected, and loops on disconnect unless Once or Watch=false.
func (s *Sender) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}

		host, conn, err := s.dialAny(ctx)
		if err != nil {
			if !s.cfg.Watch {
				return err
			}
			if !sleepContext(ctx, s.cfg.PollInterval) {
				return nil
			}
			continue
		}

		s.cfg.Logger.Printf("pinea-win-display: connected to %s:%d", host, s.cfg.TCPPort)
		sessErr := s.streamSession(ctx, host, conn)
		s.dedup.Reset()
		if sessErr != nil && ctx.Err() == nil {
			s.cfg.Logger.Printf("pinea-win-display: disconnected from %s:%d: %v", host, s.cfg.TCPPort, sessErr)
		}

		if s.cfg.Once || !s.cfg.Watch || ctx.Err() != nil {
			return nil
		}
		if !sleepContext(ctx, s.cfg.PollInterval) {
			return nil
		}
	}
}

func (s *Sender) dialAny(ctx context.Context) (string, net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, s.cfg.DialTimeout)
	defer cancel()

	type dialResult struct {
		host string
		conn net.Conn
		err  error
	}

	ch := make(chan dialResult, len(s.cfg.Hosts))
	var dialer net.Dialer

	for _, host := range s.cfg.Hosts {
		h := host
		go func() {
			addr := net.JoinHostPort(h, strconv.Itoa(s.cfg.TCPPort))
			conn, err := dialer.DialContext(dialCtx, "tcp", addr)
			ch <- dialResult{host: h, conn: conn, err: err}
		}()
	}

	var firstErr error
	for i := 0; i < len(s.cfg.Hosts); i++ {
		res := <-ch
		if res.err == nil && res.conn != nil {
			cancel()
			remaining := len(s.cfg.Hosts) - i - 1
			if remaining > 0 {
				go func(n int) {
					for j := 0; j < n; j++ {
						extra := <-ch
						if extra.conn != nil {
							_ = extra.conn.Close()
						}
					}
				}(remaining)
			}
			return res.host, res.conn, nil
		}
		if firstErr == nil {
			firstErr = res.err
		}
	}

	if firstErr == nil {
		firstErr = errors.New("no hosts configured")
	}
	return "", nil, firstErr
}

func (s *Sender) streamSession(ctx context.Context, host string, conn net.Conn) error {
	sessCtx, sessCancel := context.WithCancel(ctx)
	defer sessCancel()

	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		var buf [64]byte
		for {
			if _, err := conn.Read(buf[:]); err != nil {
				sessCancel()
				return
			}
		}
	}()
	defer func() {
		_ = conn.Close()
		readerWG.Wait()
	}()

	monitors, desktop, err := s.capturer.EnumMonitors()
	if err != nil {
		return fmt.Errorf("enumerate monitors: %w", err)
	}
	mon, err := SelectMonitor(monitors, s.cfg.MonitorMode)
	if err != nil {
		return fmt.Errorf("select monitor: %w", err)
	}

	vx, vy, vw, vh, viewportActive := ComputeViewport(mon, desktop)
	s.cfg.Logger.Printf(
		"pinea-win-display: selected monitor [%d] %q (%s) %dx%d+%d+%d virtual=%v viewportActive=%v",
		mon.Index, mon.Name, mon.AdapterName, mon.Width, mon.Height, mon.X, mon.Y, mon.IsVirtual, viewportActive,
	)

	if !s.cfg.NoViewport {
		var payload ViewportPayload
		if viewportActive {
			payload = NewViewportSetPayload(vx, vy, vw, vh, mon.Name)
		} else {
			payload = NewViewportResetPayload()
		}
		if err := s.postJSON(sessCtx, host, "/api/v1/hid/viewport", payload); err != nil {
			s.cfg.Logger.Printf("pinea-win-display: viewport update warning: %v", err)
		}
		if viewportActive {
			defer func() {
				if ctx.Err() != nil {
					return
				}
				resetCtx, resetCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
				defer resetCancel()
				_ = s.postJSON(resetCtx, host, "/api/v1/hid/viewport", NewViewportResetPayload())
			}()
		}
	}

	if !s.cfg.NoAutoSwitch {
		if err := s.postJSON(sessCtx, host, "/api/v1/mode", ModePayload{VideoSource: "usb_display"}); err != nil {
			s.cfg.Logger.Printf("pinea-win-display: mode switch warning: %v", err)
		}
	}

	s.dedup.Reset()
	var seq uint32
	interval := time.Duration(float64(time.Second) / s.cfg.FPS)
	if interval < time.Millisecond {
		interval = time.Millisecond
	}

	// Send the first frame immediately without waiting for the first ticker period.
	if err := s.captureAndSend(sessCtx, host, conn, &mon, &desktop, &viewportActive, &seq); err != nil {
		return err
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-sessCtx.Done():
			return sessCtx.Err()
		case <-ticker.C:
			if err := s.captureAndSend(sessCtx, host, conn, &mon, &desktop, &viewportActive, &seq); err != nil {
				return err
			}
		}
	}
}

func (s *Sender) captureAndSend(
	ctx context.Context,
	host string,
	conn net.Conn,
	mon *MonitorInfo,
	desktop *VirtualDesktopBounds,
	viewportActive *bool,
	seq *uint32,
) error {
	frame, err := s.capturer.CaptureMonitor(*mon, s.cfg.Quality, s.cfg.MaxWidth, s.cfg.MaxHeight)
	if err != nil {
		// Re-enumerate once in case display topology or resolution changed.
		monitors, nextDesktop, enumErr := s.capturer.EnumMonitors()
		if enumErr != nil {
			return fmt.Errorf("capture frame: %w", err)
		}
		nextMon, selErr := SelectMonitor(monitors, s.cfg.MonitorMode)
		if selErr != nil {
			return fmt.Errorf("capture frame: %w", err)
		}
		if nextMon != *mon || nextDesktop != *desktop {
			*mon = nextMon
			*desktop = nextDesktop
			vx, vy, vw, vh, active := ComputeViewport(*mon, *desktop)
			*viewportActive = active
			if !s.cfg.NoViewport {
				var payload ViewportPayload
				if active {
					payload = NewViewportSetPayload(vx, vy, vw, vh, mon.Name)
				} else {
					payload = NewViewportResetPayload()
				}
				_ = s.postJSON(ctx, host, "/api/v1/hid/viewport", payload)
			}
		}
		frame, err = s.capturer.CaptureMonitor(*mon, s.cfg.Quality, s.cfg.MaxWidth, s.cfg.MaxHeight)
		if err != nil {
			return fmt.Errorf("capture frame: %w", err)
		}
	}

	now := s.cfg.Clock()
	if !s.dedup.ShouldSend(frame.SHA256, now) {
		return nil
	}

	pkt, err := EncodePNVDFrame(frame.JPEG, uint16(frame.Width), uint16(frame.Height), *seq, mon.IsVirtual)
	if err != nil {
		return err
	}

	if err := conn.SetWriteDeadline(time.Now().Add(s.cfg.WriteTimeout)); err != nil {
		return err
	}
	if err := writeFull(conn, pkt); err != nil {
		return err
	}

	s.dedup.MarkSent(frame.SHA256, now)
	*seq++
	return nil
}

func (s *Sender) postJSON(ctx context.Context, host, path string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s%s", net.JoinHostPort(host, strconv.Itoa(s.cfg.HTTPPort)), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %s %s returned %d", http.MethodPost, url, resp.StatusCode)
	}
	return nil
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
