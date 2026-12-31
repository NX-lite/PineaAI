package windisplay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestEncodePNVDHeaderAndFrame(t *testing.T) {
	hdr, err := EncodePNVDHeader(PNVDCodecJPEG, PNVDFlagVirtual, 1920, 1080, 42, 12345)
	if err != nil {
		t.Fatalf("EncodePNVDHeader failed: %v", err)
	}
	if string(hdr[0:4]) != "PNVD" {
		t.Fatalf("magic = %q, want PNVD", string(hdr[0:4]))
	}
	if hdr[4] != 1 {
		t.Fatalf("version = %d, want 1", hdr[4])
	}
	if hdr[5] != 1 {
		t.Fatalf("codec = %d, want 1", hdr[5])
	}
	if got := binary.BigEndian.Uint16(hdr[6:8]); got != PNVDFlagVirtual {
		t.Fatalf("flags = 0x%04x, want 0x0001", got)
	}
	if got := binary.BigEndian.Uint16(hdr[8:10]); got != 1920 {
		t.Fatalf("width = %d, want 1920", got)
	}
	if got := binary.BigEndian.Uint16(hdr[10:12]); got != 1080 {
		t.Fatalf("height = %d, want 1080", got)
	}
	if got := binary.BigEndian.Uint32(hdr[12:16]); got != 42 {
		t.Fatalf("seq = %d, want 42", got)
	}
	if got := binary.BigEndian.Uint32(hdr[16:20]); got != 12345 {
		t.Fatalf("payload_len = %d, want 12345", got)
	}

	payload := []byte{0xFF, 0xD8, 0xFF, 0xD9}
	frame, err := EncodePNVDFrame(payload, 1280, 720, 7, false)
	if err != nil {
		t.Fatalf("EncodePNVDFrame failed: %v", err)
	}
	if len(frame) != PNVDHeaderSize+len(payload) {
		t.Fatalf("frame len = %d, want %d", len(frame), PNVDHeaderSize+len(payload))
	}
	if got := binary.BigEndian.Uint16(frame[6:8]); got != 0 {
		t.Fatalf("non-virtual flags = 0x%04x, want 0", got)
	}
	if !bytes.Equal(frame[PNVDHeaderSize:], payload) {
		t.Fatalf("payload mismatch")
	}

	// Error validation cases.
	if _, err := EncodePNVDHeader(0, 0, 1280, 720, 0, 10); err == nil {
		t.Fatalf("expected error for codec=0")
	}
	if _, err := EncodePNVDHeader(1, 0, 0, 720, 0, 10); err == nil {
		t.Fatalf("expected error for width=0")
	}
	if _, err := EncodePNVDHeader(1, 0, 4097, 720, 0, 10); err == nil {
		t.Fatalf("expected error for width>4096")
	}
	if _, err := EncodePNVDHeader(1, 0, 1280, 720, 0, 0); err == nil {
		t.Fatalf("expected error for payloadLen=0")
	}
	if _, err := EncodePNVDHeader(1, 0, 1280, 720, 0, PNVDMaxPayload+1); err == nil {
		t.Fatalf("expected error for payloadLen>PNVDMaxPayload")
	}
	if _, err := EncodePNVDFrame(nil, 1280, 720, 0, false); err == nil {
		t.Fatalf("expected error for empty frame payload")
	}
}

func TestViewportPayloadJSON(t *testing.T) {
	setPayload := NewViewportSetPayload(0.0, 0.0, 0.5, 1.0, `\\.\DISPLAY2`)
	rawSet, err := EncodeViewportJSON(setPayload)
	if err != nil {
		t.Fatalf("EncodeViewportJSON(set) failed: %v", err)
	}
	var decodedSet map[string]any
	if err := json.Unmarshal(rawSet, &decodedSet); err != nil {
		t.Fatalf("unmarshal set json: %v", err)
	}
	for _, key := range []string{"x", "y", "w", "h", "monitor_name"} {
		if _, ok := decodedSet[key]; !ok {
			t.Fatalf("set payload missing required key %q in %s", key, string(rawSet))
		}
	}
	if _, hasReset := decodedSet["reset"]; hasReset {
		t.Fatalf("set payload unexpectedly included reset: %s", string(rawSet))
	}

	resetPayload := NewViewportResetPayload()
	rawReset, err := EncodeViewportJSON(resetPayload)
	if err != nil {
		t.Fatalf("EncodeViewportJSON(reset) failed: %v", err)
	}
	var decodedReset map[string]any
	if err := json.Unmarshal(rawReset, &decodedReset); err != nil {
		t.Fatalf("unmarshal reset json: %v", err)
	}
	if len(decodedReset) != 1 || decodedReset["reset"] != true {
		t.Fatalf("unexpected reset payload: %s", string(rawReset))
	}
}

func TestDetectVirtualAdapter(t *testing.T) {
	positives := []string{
		"Virtual Display Driver",
		"IddSampleDriver",
		"MTT Virtual Display",
		"Indirect Display Driver",
		"SudoVDA Virtual Display Adapter",
		"Parsec Virtual Display Adapter",
		"Silicon Motion InstantView",
		"InstantView USB Display",
		"SMI USB Display",
		"SM768 Display Adapter",
		"SM770 USB-C Video",
		"DisplayLink USB Graphics",
	}
	for _, name := range positives {
		if !DetectVirtualAdapter(name) {
			t.Errorf("DetectVirtualAdapter(%q) = false, want true", name)
		}
	}

	negatives := []string{
		"",
		"NVIDIA GeForce RTX 4080",
		"AMD Radeon RX 7900 XTX",
		"Intel(R) UHD Graphics 770",
		"Generic PnP Monitor",
	}
	for _, name := range negatives {
		if DetectVirtualAdapter(name) {
			t.Errorf("DetectVirtualAdapter(%q) = true, want false", name)
		}
	}
}

func TestSelectMonitor(t *testing.T) {
	primary := MonitorInfo{Index: 0, Name: `\\.\DISPLAY1`, AdapterName: "NVIDIA GeForce", IsPrimary: true}
	secondary := MonitorInfo{Index: 1, Name: `\\.\DISPLAY2`, AdapterName: "Intel UHD", IsPrimary: false}
	virtual := MonitorInfo{Index: 2, Name: `\\.\DISPLAY3`, AdapterName: "IddSampleDriver", IsPrimary: false, IsVirtual: true}

	// Virtual wins over secondary and primary.
	got, err := SelectMonitor([]MonitorInfo{primary, secondary, virtual}, "auto-virtual")
	if err != nil || got.Name != virtual.Name {
		t.Fatalf("auto-virtual with virtual = (%+v, %v), want %q", got, err, virtual.Name)
	}

	// Secondary wins when no virtual display is present.
	got, err = SelectMonitor([]MonitorInfo{primary, secondary}, "auto-virtual")
	if err != nil || got.Name != secondary.Name {
		t.Fatalf("auto-virtual secondary fallback = (%+v, %v), want %q", got, err, secondary.Name)
	}

	// Primary fallback when only primary exists.
	got, err = SelectMonitor([]MonitorInfo{primary}, "auto-virtual")
	if err != nil || got.Name != primary.Name {
		t.Fatalf("auto-virtual primary fallback = (%+v, %v), want %q", got, err, primary.Name)
	}

	// Numeric selection.
	got, err = SelectMonitor([]MonitorInfo{primary, secondary, virtual}, "1")
	if err != nil || got.Name != secondary.Name {
		t.Fatalf("numeric index 1 = (%+v, %v), want %q", got, err, secondary.Name)
	}

	// Error cases.
	if _, err := SelectMonitor(nil, "auto-virtual"); err == nil {
		t.Fatalf("expected error for empty monitor list")
	}
	if _, err := SelectMonitor([]MonitorInfo{primary}, "5"); err == nil {
		t.Fatalf("expected error for out-of-range monitor index")
	}
	if _, err := SelectMonitor([]MonitorInfo{primary}, "bad"); err == nil {
		t.Fatalf("expected error for invalid monitor selector")
	}
}

func TestComputeViewport(t *testing.T) {
	// Full desktop single monitor -> active=false.
	x, y, w, h, active := ComputeViewport(
		MonitorInfo{X: 0, Y: 0, Width: 1920, Height: 1080},
		VirtualDesktopBounds{X: 0, Y: 0, Width: 1920, Height: 1080},
	)
	if active || x != 0 || y != 0 || w != 1 || h != 1 {
		t.Fatalf("single monitor = (%v,%v,%v,%v,active=%v), want (0,0,1,1,false)", x, y, w, h, active)
	}

	// Negative-X left secondary monitor + primary monitor.
	desktop := VirtualDesktopBounds{X: -1920, Y: 0, Width: 3840, Height: 1080}
	leftMon := MonitorInfo{X: -1920, Y: 0, Width: 1920, Height: 1080}
	x, y, w, h, active = ComputeViewport(leftMon, desktop)
	if !active || x != 0 || y != 0 || w != 0.5 || h != 1 {
		t.Fatalf("left monitor = (%v,%v,%v,%v,active=%v), want (0,0,0.5,1,true)", x, y, w, h, active)
	}

	rightMon := MonitorInfo{X: 0, Y: 0, Width: 1920, Height: 1080}
	x, y, w, h, active = ComputeViewport(rightMon, desktop)
	if !active || x != 0.5 || y != 0 || w != 0.5 || h != 1 {
		t.Fatalf("right monitor = (%v,%v,%v,%v,active=%v), want (0.5,0,0.5,1,true)", x, y, w, h, active)
	}

	// Vertical offset monitor.
	tallDesktop := VirtualDesktopBounds{X: 0, Y: 0, Width: 2560, Height: 2160}
	bottomMon := MonitorInfo{X: 320, Y: 1440, Width: 1280, Height: 720}
	x, y, w, h, active = ComputeViewport(bottomMon, tallDesktop)
	if !active || x != 0.125 || y != 1440.0/2160.0 || w != 0.5 || h != 720.0/2160.0 {
		t.Fatalf("vertical offset monitor = (%v,%v,%v,%v,active=%v)", x, y, w, h, active)
	}
}

func TestFitDimensionsAndDownscaleRGBA(t *testing.T) {
	w, h := FitDimensions(3840, 2160, 1920, 1080)
	if w != 1920 || h != 1080 {
		t.Fatalf("FitDimensions(3840,2160,1920,1080) = (%d,%d), want (1920,1080)", w, h)
	}

	w, h = FitDimensions(6000, 3000, 5000, 5000)
	if w != 4096 || h != 2048 {
		t.Fatalf("FitDimensions(6000,3000,5000,5000) = (%d,%d), want (4096,2048)", w, h)
	}

	w, h = FitDimensions(5120, 1440, 0, 0)
	if w != 4096 || h != 1152 {
		t.Fatalf("FitDimensions(5120,1440,0,0) = (%d,%d), want (4096,1152)", w, h)
	}

	// Build a 320x180 gradient RGBA image and downscale to 160x90 via EncodeAndFitJPEG.
	src := image.NewRGBA(image.Rect(0, 0, 320, 180))
	for y := 0; y < 180; y++ {
		for x := 0; x < 320; x++ {
			src.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / 319),
				G: uint8((y * 255) / 179),
				B: 128,
				A: 255,
			})
		}
	}

	jpg, outW, outH, err := EncodeAndFitJPEG(src, 80, 160, 90)
	if err != nil {
		t.Fatalf("EncodeAndFitJPEG failed: %v", err)
	}
	if outW != 160 || outH != 90 {
		t.Fatalf("out dims = (%d,%d), want (160,90)", outW, outH)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
	if err != nil {
		t.Fatalf("jpeg.DecodeConfig failed: %v", err)
	}
	if cfg.Width != 160 || cfg.Height != 90 {
		t.Fatalf("decoded jpeg dims = (%d,%d), want (160,90)", cfg.Width, cfg.Height)
	}
}

func TestDeduplicator(t *testing.T) {
	dedup := NewDeduplicator(2 * time.Second)
	t0 := time.Unix(1000, 0)
	h1 := sha256.Sum256([]byte("frame-1"))
	h2 := sha256.Sum256([]byte("frame-2"))

	if !dedup.ShouldSend(h1, t0) {
		t.Fatalf("first frame should send")
	}
	dedup.MarkSent(h1, t0)

	if dedup.ShouldSend(h1, t0.Add(500*time.Millisecond)) {
		t.Fatalf("identical frame within keepalive should skip")
	}
	if !dedup.ShouldSend(h2, t0.Add(500*time.Millisecond)) {
		t.Fatalf("changed frame should send immediately")
	}
	if !dedup.ShouldSend(h1, t0.Add(2*time.Second)) {
		t.Fatalf("identical frame at keepalive boundary should send")
	}

	dedup.Reset()
	if !dedup.ShouldSend(h1, t0.Add(100*time.Millisecond)) {
		t.Fatalf("frame after Reset should send immediately")
	}
}

type fakeCapturer struct {
	mu       sync.Mutex
	monitors []MonitorInfo
	desktop  VirtualDesktopBounds
	frames   []CapturedFrame
	callIdx  int
}

func (f *fakeCapturer) EnumMonitors() ([]MonitorInfo, VirtualDesktopBounds, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]MonitorInfo, len(f.monitors))
	copy(out, f.monitors)
	return out, f.desktop, nil
}

func (f *fakeCapturer) CaptureMonitor(_ MonitorInfo, _, _, _ int) (CapturedFrame, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := f.callIdx
	if idx >= len(f.frames) {
		idx = len(f.frames) - 1
	}
	f.callIdx++
	return f.frames[idx], nil
}

func (f *fakeCapturer) Close() error { return nil }

type capturedPNVDFrame struct {
	flags   uint16
	width   uint16
	height  uint16
	seq     uint32
	payload []byte
}

func readOnePNVDFrame(r io.Reader) (capturedPNVDFrame, error) {
	var hdr [PNVDHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return capturedPNVDFrame{}, err
	}
	if string(hdr[0:4]) != PNVDMagic {
		return capturedPNVDFrame{}, io.ErrUnexpectedEOF
	}
	payloadLen := binary.BigEndian.Uint32(hdr[16:20])
	payload := make([]byte, payloadLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return capturedPNVDFrame{}, err
	}
	return capturedPNVDFrame{
		flags:   binary.BigEndian.Uint16(hdr[6:8]),
		width:   binary.BigEndian.Uint16(hdr[8:10]),
		height:  binary.BigEndian.Uint16(hdr[10:12]),
		seq:     binary.BigEndian.Uint32(hdr[12:16]),
		payload: payload,
	}, nil
}

func TestSenderWatchConnectUnplugReconnectLifecycle(t *testing.T) {
	var (
		httpMu       sync.Mutex
		viewportReqs []map[string]any
		modeReqs     []map[string]any
	)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)

		httpMu.Lock()
		switch r.URL.Path {
		case "/api/v1/hid/viewport":
			viewportReqs = append(viewportReqs, parsed)
		case "/api/v1/mode":
			modeReqs = append(modeReqs, parsed)
		}
		httpMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer httpSrv.Close()

	parsedURL, err := url.Parse(httpSrv.URL)
	if err != nil {
		t.Fatalf("parse httptest URL: %v", err)
	}
	httpHost, httpPortStr, err := net.SplitHostPort(parsedURL.Host)
	if err != nil {
		t.Fatalf("split httptest host/port: %v", err)
	}
	httpPort, _ := strconv.Atoi(httpPortStr)

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	defer tcpLn.Close()
	tcpPort := tcpLn.Addr().(*net.TCPAddr).Port

	jpgA := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x01, 0xFF, 0xD9}
	jpgB := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x02, 0xFF, 0xD9}
	capMock := &fakeCapturer{
		monitors: []MonitorInfo{
			{Index: 0, Name: `\\.\DISPLAY1`, AdapterName: "NVIDIA", X: 0, Y: 0, Width: 1920, Height: 1080, IsPrimary: true},
			{Index: 1, Name: `\\.\DISPLAY2`, AdapterName: "Silicon Motion InstantView", X: 1920, Y: 0, Width: 1920, Height: 1080, IsVirtual: true},
		},
		desktop: VirtualDesktopBounds{X: 0, Y: 0, Width: 3840, Height: 1080},
		frames: []CapturedFrame{
			{JPEG: jpgA, Width: 1920, Height: 1080, SHA256: sha256.Sum256(jpgA)},
			{JPEG: jpgA, Width: 1920, Height: 1080, SHA256: sha256.Sum256(jpgA)}, // deduplicated
			{JPEG: jpgB, Width: 1920, Height: 1080, SHA256: sha256.Sum256(jpgB)},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := SenderConfig{
		Hosts:             []string{httpHost},
		TCPPort:           tcpPort,
		HTTPPort:          httpPort,
		MonitorMode:       "auto-virtual",
		FPS:               50,
		Watch:             true,
		Once:              false,
		PollInterval:      40 * time.Millisecond,
		DialTimeout:       300 * time.Millisecond,
		KeepaliveInterval: 2 * time.Second,
		Logger:            log.New(io.Discard, "", 0),
	}
	sender := NewSender(cfg, capMock)

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- sender.Run(ctx)
	}()

	// Session 1: accept connection, read 2 distinct frames (jpgA, then jpgB; duplicate jpgA is skipped).
	conn1, err := tcpLn.Accept()
	if err != nil {
		t.Fatalf("accept session 1: %v", err)
	}
	f1, err := readOnePNVDFrame(conn1)
	if err != nil {
		t.Fatalf("read frame 1: %v", err)
	}
	if f1.seq != 0 || f1.flags != PNVDFlagVirtual || !bytes.Equal(f1.payload, jpgA) {
		t.Fatalf("session 1 frame 1 mismatch: seq=%d flags=0x%04x len=%d", f1.seq, f1.flags, len(f1.payload))
	}
	f2, err := readOnePNVDFrame(conn1)
	if err != nil {
		t.Fatalf("read frame 2: %v", err)
	}
	if f2.seq != 1 || !bytes.Equal(f2.payload, jpgB) {
		t.Fatalf("session 1 frame 2 mismatch: seq=%d len=%d", f2.seq, len(f2.payload))
	}

	// Simulate unplug by closing session 1 TCP socket.
	_ = conn1.Close()

	// Session 2: Sender must return to watch polling, reset state, and reconnect with seq=0.
	conn2, err := tcpLn.Accept()
	if err != nil {
		t.Fatalf("accept session 2: %v", err)
	}
	f3, err := readOnePNVDFrame(conn2)
	if err != nil {
		t.Fatalf("read session 2 frame: %v", err)
	}
	if f3.seq != 0 {
		t.Fatalf("session 2 seq = %d, want 0 after state reset", f3.seq)
	}
	_ = conn2.Close()

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("sender.Run returned error: %v", err)
	}

	httpMu.Lock()
	defer httpMu.Unlock()

	if len(modeReqs) < 2 {
		t.Fatalf("expected >= 2 mode switch requests across reconnect, got %d", len(modeReqs))
	}
	for i, req := range modeReqs {
		if req["video_source"] != "usb_display" {
			t.Fatalf("mode request %d = %+v, want video_source=usb_display", i, req)
		}
	}

	if len(viewportReqs) < 3 {
		t.Fatalf("expected >= 3 viewport requests (set, reset on unplug, set on reconnect), got %d: %+v", len(viewportReqs), viewportReqs)
	}
	if viewportReqs[0]["x"] != 0.5 || viewportReqs[0]["w"] != 0.5 || viewportReqs[0]["monitor_name"] != `\\.\DISPLAY2` {
		t.Fatalf("first viewport set mismatch: %+v", viewportReqs[0])
	}
	foundReset := false
	for _, r := range viewportReqs {
		if r["reset"] == true {
			foundReset = true
			break
		}
	}
	if !foundReset {
		t.Fatalf("expected viewport reset request on disconnect, got %+v", viewportReqs)
	}
}

func TestSenderOnceExitsOnDisconnect(t *testing.T) {
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	defer tcpLn.Close()
	tcpPort := tcpLn.Addr().(*net.TCPAddr).Port

	jpg := []byte{0xFF, 0xD8, 0xFF, 0xD9}
	capMock := &fakeCapturer{
		monitors: []MonitorInfo{
			{Index: 0, Name: `\\.\DISPLAY1`, X: 0, Y: 0, Width: 1920, Height: 1080, IsPrimary: true},
		},
		desktop: VirtualDesktopBounds{X: 0, Y: 0, Width: 1920, Height: 1080},
		frames:  []CapturedFrame{{JPEG: jpg, Width: 1920, Height: 1080, SHA256: sha256.Sum256(jpg)}},
	}

	sender := NewSender(SenderConfig{
		Hosts:        []string{"127.0.0.1"},
		TCPPort:      tcpPort,
		MonitorMode:  "auto-virtual",
		FPS:          30,
		Watch:        true,
		Once:         true,
		NoViewport:   true,
		NoAutoSwitch: true,
		PollInterval: 20 * time.Millisecond,
		Logger:       log.New(io.Discard, "", 0),
	}, capMock)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- sender.Run(ctx)
	}()

	conn, err := tcpLn.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, err := readOnePNVDFrame(conn); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	_ = conn.Close()

	if err := <-doneCh; err != nil {
		t.Fatalf("sender.Run(--once) returned error: %v", err)
	}
}
