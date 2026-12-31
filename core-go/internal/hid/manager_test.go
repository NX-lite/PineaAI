package hid

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type recordingWriter struct {
	mu      sync.Mutex
	reports [][]byte
}

func (w *recordingWriter) Write(report []byte) error {
	cp := make([]byte, len(report))
	copy(cp, report)
	w.mu.Lock()
	w.reports = append(w.reports, cp)
	w.mu.Unlock()
	return nil
}

func (w *recordingWriter) Close() error { return nil }

func (w *recordingWriter) len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.reports)
}

func (w *recordingWriter) last() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.reports) == 0 {
		return nil
	}
	return w.reports[len(w.reports)-1]
}

func TestProbeUSBGadgetNodesConfigfs(t *testing.T) {
	tmp := t.TempDir()
	gadgetDir := filepath.Join(tmp, "g1")
	_ = os.MkdirAll(gadgetDir, 0o755)
	_ = os.WriteFile(filepath.Join(gadgetDir, "UDC"), []byte("1234.dwc3\n"), 0o644)

	mkFunc := func(name, dev, proto, rlen string) {
		d := filepath.Join(gadgetDir, "functions", name)
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "dev"), []byte(dev+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "protocol"), []byte(proto+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "report_length"), []byte(rlen+"\n"), 0o644)
	}
	mkFunc("hid.GS0", "240:0", "1", "8")
	mkFunc("hid.GS1", "240:1", "0", "6")
	mkFunc("hid.GS2", "240:2", "2", "4")

	nodes := ProbeUSBGadgetNodes(filepath.Join(tmp, "*", "functions", "hid.*"))
	if nodes.Keyboard != "/dev/hidg0" || nodes.Touchpad != "/dev/hidg1" || nodes.Mouse != "/dev/hidg2" || nodes.KbdReportLength != 8 {
		t.Fatalf("unexpected probed nodes: %+v", nodes)
	}
}

func TestUSBGadgetReportsAndHybridExt(t *testing.T) {
	kbd := &recordingWriter{}
	tp := &recordingWriter{}
	ms := &recordingWriter{}

	usb := NewUSBGadgetBackend()
	usb.kbdWriter = kbd
	usb.touchpadWriter = tp
	usb.mouseWriter = ms
	usb.opened = true
	usb.keyHold = time.Millisecond
	usb.interKey = time.Millisecond
	usb.hotkeyHold = time.Millisecond
	usb.relStepDelay = 0

	mgr := NewManager(Options{
		PreferredBackend: "usb_gadget",
		USBGadget:        usb,
		CustomBackends:   map[string]Backend{"usb_gadget": usb},
	})
	defer mgr.Close()

	// Viewport crop: map [0..1000] into [0.5, 0.0, 0.5, 0.5] => (500, 500) -> (750, 250).
	if _, err := mgr.SetViewport(0.5, 0.0, 0.5, 0.5, "EXT"); err != nil {
		t.Fatalf("SetViewport: %v", err)
	}
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "click",
		"x":      500.0,
		"y":      500.0,
	}); err != nil {
		t.Fatalf("click: %v", err)
	}
	wantDown := BuildTouchpadReport(750, 250, 0x01, 0)
	wantUp := BuildTouchpadReport(750, 250, 0x00, 0)
	if tp.len() < 2 || !bytes.Equal(tp.reports[0], wantDown) || !bytes.Equal(tp.reports[1], wantUp) {
		t.Fatalf("unexpected touchpad click reports: %v", tp.reports)
	}

	// Topology extend switches to hybrid_ext and resets viewport.
	ptrCfg, err := mgr.SyncTopology("extend", 1280, 720)
	if err != nil {
		t.Fatalf("SyncTopology(extend): %v", err)
	}
	if ptrCfg.Mode != "hybrid_ext" || mgr.GetViewport().Active {
		t.Fatalf("expected hybrid_ext with reset viewport, got %+v vp=%+v", ptrCfg, mgr.GetViewport())
	}
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "move_abs",
		"x":      500.0,
		"y":      500.0,
	}); err != nil {
		t.Fatalf("hybrid_ext move_abs: %v", err)
	}
	if ms.len() == 0 {
		t.Fatal("expected relative mouse writes during hybrid_ext move_abs")
	}

	// Sequence up to 10 steps, wait <= 10000ms, total <= 25000ms.
	res, err := mgr.Execute(context.Background(), map[string]any{
		"action": "sequence",
		"actions": []any{
			map[string]any{"action": "hotkey", "keys": []any{"win"}},
			map[string]any{"action": "wait", "ms": 5},
			map[string]any{"action": "type", "text": "Hi"},
		},
	})
	if err != nil || res["steps"] != 3 {
		t.Fatalf("sequence failed: res=%+v err=%v", res, err)
	}
	if kbd.len() == 0 {
		t.Fatal("expected keyboard HID reports from sequence")
	}
}

type stubHIDBackend struct {
	mu      sync.Mutex
	actions []map[string]any
	lastX   float64
	lastY   float64
	buttons byte
}

func (m *stubHIDBackend) Name() string      { return "stub" }
func (m *stubHIDBackend) IsAvailable() bool { return true }
func (m *stubHIDBackend) Open() error       { return nil }
func (m *stubHIDBackend) Close() error      { return nil }
func (m *stubHIDBackend) record(act map[string]any) {
	m.mu.Lock()
	m.actions = append(m.actions, act)
	m.mu.Unlock()
}
func (m *stubHIDBackend) MoveAbs(_ context.Context, _ <-chan struct{}, x, y float64) error {
	m.mu.Lock()
	m.lastX, m.lastY = x, y
	m.mu.Unlock()
	m.record(map[string]any{"action": "move_abs", "x": x, "y": y})
	return nil
}
func (m *stubHIDBackend) MoveRel(dx, dy int) error {
	m.record(map[string]any{"action": "move_rel", "dx": dx, "dy": dy})
	return nil
}
func (m *stubHIDBackend) MouseButton(_ context.Context, _ <-chan struct{}, button string, down bool, x, y *float64) error {
	mask, err := ButtonToMask(button)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if x != nil && y != nil {
		m.lastX, m.lastY = *x, *y
	}
	if down {
		m.buttons |= mask
	} else {
		m.buttons &^= mask
	}
	m.mu.Unlock()
	m.record(map[string]any{"action": "mouse_button", "button": button, "down": down})
	return nil
}
func (m *stubHIDBackend) Click(_ context.Context, _ <-chan struct{}, x, y *float64, button string) error {
	if _, err := ButtonToMask(button); err != nil {
		return err
	}
	m.mu.Lock()
	if x != nil && y != nil {
		m.lastX, m.lastY = *x, *y
	}
	m.mu.Unlock()
	m.record(map[string]any{"action": "click", "button": button, "x": x, "y": y})
	return nil
}
func (m *stubHIDBackend) Drag(_ context.Context, _ <-chan struct{}, x1, y1, x2, y2 float64, button string, _ int) error {
	if _, err := ButtonToMask(button); err != nil {
		return err
	}
	m.mu.Lock()
	m.lastX, m.lastY = x2, y2
	m.mu.Unlock()
	m.record(map[string]any{"action": "drag", "x1": x1, "y1": y1, "x2": x2, "y2": y2})
	return nil
}
func (m *stubHIDBackend) Scroll(_ context.Context, _ <-chan struct{}, dx, dy int, _ *float64, _ *float64) error {
	m.record(map[string]any{"action": "scroll", "dx": dx, "dy": dy})
	return nil
}
func (m *stubHIDBackend) TypeText(_ context.Context, _ <-chan struct{}, text string) error {
	m.record(map[string]any{"action": "type", "text": text})
	return nil
}
func (m *stubHIDBackend) Hotkey(_ context.Context, _ <-chan struct{}, keys []string) error {
	if _, _, err := KeysToHID(keys); err != nil {
		return err
	}
	m.record(map[string]any{"action": "hotkey", "keys": keys})
	return nil
}
func (m *stubHIDBackend) ReleaseAll() error {
	m.mu.Lock()
	m.buttons = 0
	m.mu.Unlock()
	m.record(map[string]any{"action": "release_all"})
	return nil
}

func TestHIDValidationAndEStopAbort(t *testing.T) {
	stub := &stubHIDBackend{lastX: 500, lastY: 500}
	mgr := NewManager(Options{
		PreferredBackend: "stub",
		CustomBackends:   map[string]Backend{"stub": stub},
	})
	defer mgr.Close()

	// Strict bool check on mouse_button.
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "mouse_button",
		"down":   1,
	}); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction for non-bool down, got %v", err)
	}

	// Non-ASCII plain text (not a URL) is still rejected.
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "type",
		"text":   "微信",
	}); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction for non-ASCII text, got %v", err)
	}

	// Non-ASCII inside http(s):// URL is automatically percent-encoded to ASCII HID keystrokes.
	stub.mu.Lock()
	stub.actions = nil
	stub.mu.Unlock()
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "type",
		"text":   "https://cn.bing.com/search?q=老年人的生活方式",
	}); err != nil {
		t.Fatalf("expected Chinese search URL to succeed via auto percent-encoding, got %v", err)
	}
	// Already percent-encoded URL must not be double-encoded.
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "type",
		"text":   "https://cn.bing.com/search?q=%E8%80%81%E5%B9%B4%E4%BA%BA",
	}); err != nil {
		t.Fatalf("expected pre-encoded URL to succeed, got %v", err)
	}
	stub.mu.Lock()
	var gotTyped []string
	for _, a := range stub.actions {
		if a["action"] == "type" {
			gotTyped = append(gotTyped, a["text"].(string))
		}
	}
	stub.mu.Unlock()
	if len(gotTyped) != 2 ||
		gotTyped[0] != "https://cn.bing.com/search?q=%E8%80%81%E5%B9%B4%E4%BA%BA%E7%9A%84%E7%94%9F%E6%B4%BB%E6%96%B9%E5%BC%8F" ||
		gotTyped[1] != "https://cn.bing.com/search?q=%E8%80%81%E5%B9%B4%E4%BA%BA" {
		t.Fatalf("unexpected encoded HID typed URLs: %#v", gotTyped)
	}

	// Sequence limits: > 10 steps, wait > 10000, total > 25000.
	tooMany := make([]any, 11)
	for i := range tooMany {
		tooMany[i] = map[string]any{"action": "wait", "ms": 1}
	}
	if _, err := mgr.Execute(context.Background(), map[string]any{"action": "sequence", "actions": tooMany}); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction for >10 steps, got %v", err)
	}
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action":  "sequence",
		"actions": []any{map[string]any{"action": "wait", "ms": 10001}},
	}); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction for wait >10000ms, got %v", err)
	}
	if _, err := mgr.Execute(context.Background(), map[string]any{
		"action": "sequence",
		"actions": []any{
			map[string]any{"action": "wait", "ms": 9000},
			map[string]any{"action": "wait", "ms": 9000},
			map[string]any{"action": "wait", "ms": 8000},
		},
	}); !errors.Is(err, ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction for total wait >25000ms, got %v", err)
	}

	// E-Stop aborts active wait immediately and blocks subsequent HID actions.
	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.Execute(context.Background(), map[string]any{
			"action":  "sequence",
			"actions": []any{map[string]any{"action": "wait", "ms": 5000}},
		})
		errCh <- err
	}()
	time.Sleep(25 * time.Millisecond)
	mgr.SetEStop(true)
	if err := <-errCh; !errors.Is(err, ErrEStopActive) {
		t.Fatalf("expected ErrEStopActive on E-Stop abort, got %v", err)
	}
	if _, err := mgr.Execute(context.Background(), map[string]any{"action": "click", "x": 10.0, "y": 10.0}); !errors.Is(err, ErrEStopActive) {
		t.Fatalf("expected ErrEStopActive while E-Stop active, got %v", err)
	}
}
