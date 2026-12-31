package hid

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/bthid"
)

const (
	MaxDragSteps            = 200
	MaxSequenceSteps        = 10
	MaxWaitMS               = 3000
	MaxSequenceWaitStepMS   = 10000
	MaxSequenceTotalWaitMS  = 25000
)

var (
	ErrEStopActive   = errors.New("estop_active")
	ErrInvalidAction = errors.New("invalid hid action")
)

// Viewport describes a normalized [0, 1] sub-viewport mapping.
type Viewport struct {
	X           float64 `json:"x"`
	Y           float64 `json:"y"`
	W           float64 `json:"w"`
	H           float64 `json:"h"`
	Active      bool    `json:"active"`
	MonitorName string  `json:"monitor_name"`
}

// Letterbox describes a normalized [0, 1] content crop inside a letterboxed frame.
type Letterbox struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	W      float64 `json:"w"`
	H      float64 `json:"h"`
	Active bool    `json:"active"`
}

type Backend interface {
	Name() string
	IsAvailable() bool
	Open() error
	Close() error
	MoveAbs(ctx context.Context, abortCh <-chan struct{}, x, y float64) error
	MoveRel(dx, dy int) error
	MouseButton(ctx context.Context, abortCh <-chan struct{}, button string, down bool, x, y *float64) error
	Click(ctx context.Context, abortCh <-chan struct{}, x, y *float64, button string) error
	Drag(ctx context.Context, abortCh <-chan struct{}, x1, y1, x2, y2 float64, button string, steps int) error
	Scroll(ctx context.Context, abortCh <-chan struct{}, dx, dy int, x, y *float64) error
	TypeText(ctx context.Context, abortCh <-chan struct{}, text string) error
	Hotkey(ctx context.Context, abortCh <-chan struct{}, keys []string) error
	ReleaseAll() error
}

type btBackendAdapter struct {
	mgr *bthid.Manager
}

func (b *btBackendAdapter) Name() string      { return "bt_hid" }
func (b *btBackendAdapter) IsAvailable() bool { return b.mgr != nil && b.mgr.Status().Available }
func (b *btBackendAdapter) Open() error       { return nil }
func (b *btBackendAdapter) Close() error      { return nil }

func (b *btBackendAdapter) MoveAbs(ctx context.Context, _ <-chan struct{}, x, y float64) error {
	return b.mgr.ExecuteAction(ctx, bthid.HIDAction{Action: "move_abs", X: x, Y: y})
}
func (b *btBackendAdapter) MoveRel(dx, dy int) error {
	return b.mgr.ExecuteAction(context.Background(), bthid.HIDAction{Action: "move_rel", DX: float64(dx), DY: float64(dy)})
}
func (b *btBackendAdapter) MouseButton(ctx context.Context, _ <-chan struct{}, button string, down bool, x, y *float64) error {
	act := bthid.HIDAction{Action: "mouse_button", Button: button, Down: down}
	if x != nil && y != nil {
		act.X, act.Y = *x, *y
	}
	return b.mgr.ExecuteAction(ctx, act)
}
func (b *btBackendAdapter) Click(ctx context.Context, _ <-chan struct{}, x, y *float64, button string) error {
	act := bthid.HIDAction{Action: "click", Button: button}
	if x != nil && y != nil {
		act.X, act.Y = *x, *y
	}
	return b.mgr.ExecuteAction(ctx, act)
}
func (b *btBackendAdapter) Drag(ctx context.Context, _ <-chan struct{}, x1, y1, x2, y2 float64, button string, steps int) error {
	return b.mgr.ExecuteAction(ctx, bthid.HIDAction{Action: "drag", X1: x1, Y1: y1, X2: x2, Y2: y2, Button: button, Steps: steps})
}
func (b *btBackendAdapter) Scroll(ctx context.Context, _ <-chan struct{}, dx, dy int, x, y *float64) error {
	act := bthid.HIDAction{Action: "scroll", DX: float64(dx), DY: float64(dy)}
	if x != nil && y != nil {
		act.X, act.Y = *x, *y
	}
	return b.mgr.ExecuteAction(ctx, act)
}
func (b *btBackendAdapter) TypeText(ctx context.Context, _ <-chan struct{}, text string) error {
	return b.mgr.ExecuteAction(ctx, bthid.HIDAction{Action: "type", Text: text})
}
func (b *btBackendAdapter) Hotkey(ctx context.Context, _ <-chan struct{}, keys []string) error {
	return b.mgr.ExecuteAction(ctx, bthid.HIDAction{Action: "hotkey", Keys: keys})
}
func (b *btBackendAdapter) ReleaseAll() error {
	return b.mgr.ExecuteAction(context.Background(), bthid.HIDAction{Action: "release_all"})
}

// Manager orchestrates USB Gadget HID and Bluetooth HOGP HID backends.
type Manager struct {
	mu           sync.Mutex
	ioMu         sync.Mutex
	backends     map[string]Backend
	activeName   string
	preferred    string
	watchdogMS   int
	watchdogGen  uint64
	watchdogTmr  *time.Timer
	heldButtons  map[string]bool
	estopActive  bool
	abortCh      chan struct{}
	ptrOverride  *string
	desiredTopo  string
	viewport     Viewport
	letterbox    Letterbox
	btMgr        *bthid.Manager
}

// Options configures a HID Manager.
type Options struct {
	PreferredBackend string
	WatchdogMS       int
	BTHIDManager     *bthid.Manager
	USBGadget        *USBGadgetBackend
	CustomBackends   map[string]Backend
}

func NewManager(opts Options) *Manager {
	if opts.WatchdogMS == 0 {
		opts.WatchdogMS = 1500
	}
	backends := make(map[string]Backend)
	if len(opts.CustomBackends) > 0 {
		for k, v := range opts.CustomBackends {
			backends[k] = v
		}
	} else {
		usb := opts.USBGadget
		if usb == nil {
			usb = NewUSBGadgetBackend()
		}
		backends["usb_gadget"] = usb
		if opts.BTHIDManager != nil {
			backends["bt_hid"] = &btBackendAdapter{mgr: opts.BTHIDManager}
		}
	}

	m := &Manager{
		backends:    backends,
		preferred:   strings.TrimSpace(opts.PreferredBackend),
		watchdogMS:  opts.WatchdogMS,
		heldButtons: make(map[string]bool),
		abortCh:     make(chan struct{}),
		desiredTopo: "clone",
		viewport:    Viewport{W: 1, H: 1},
		letterbox:   Letterbox{W: 1, H: 1},
		btMgr:       opts.BTHIDManager,
	}
	m.activeName = m.selectInitialBackend(m.preferred)
	return m
}

func (m *Manager) selectInitialBackend(preferred string) string {
	if preferred != "" && preferred != "auto" {
		if b, ok := m.backends[preferred]; ok && b.IsAvailable() {
			return preferred
		}
	}
	order := []string{"usb_gadget", "bt_hid"}
	for _, name := range order {
		if b, ok := m.backends[name]; ok && b.IsAvailable() {
			return name
		}
	}
	if _, ok := m.backends["usb_gadget"]; ok {
		return "usb_gadget"
	}
	for name := range m.backends {
		return name
	}
	return ""
}

func (m *Manager) CurrentBackend() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activeName
}

func (m *Manager) ListBackends() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	order := []string{"usb_gadget", "bt_hid"}
	var out []string
	seen := make(map[string]bool)
	for _, name := range order {
		if b, ok := m.backends[name]; ok && b.IsAvailable() {
			out = append(out, name)
			seen[name] = true
		}
	}
	for name, b := range m.backends {
		if !seen[name] && b.IsAvailable() {
			out = append(out, name)
		}
	}
	return out
}

func (m *Manager) SetBackend(name string) (string, error) {
	m.mu.Lock()
	if name == "auto" {
		name = m.selectInitialBackend("auto")
	}
	target, ok := m.backends[name]
	if !ok {
		m.mu.Unlock()
		return "", fmt.Errorf("unknown HID backend: %s", name)
	}
	if !target.IsAvailable() {
		m.mu.Unlock()
		return "", fmt.Errorf("HID backend %s is not available", name)
	}
	oldName := m.activeName
	oldBackend := m.backends[oldName]
	m.mu.Unlock()

	m.ioMu.Lock()
	if oldName != name && oldBackend != nil {
		_ = oldBackend.ReleaseAll()
		_ = oldBackend.Close()
	}
	m.mu.Lock()
	m.activeName = name
	m.mu.Unlock()
	m.ioMu.Unlock()

	if name == "usb_gadget" {
		m.syncUSBPointerMode()
	}
	return name, nil
}

func (m *Manager) SetWatchdogMS(ms int) error {
	if ms < 0 || ms > 30000 {
		return fmt.Errorf("watchdog_ms out of range [0, 30000]")
	}
	m.mu.Lock()
	m.watchdogMS = ms
	m.mu.Unlock()
	return nil
}

func (m *Manager) WatchdogMS() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.watchdogMS
}

func (m *Manager) SetEStop(active bool) {
	m.mu.Lock()
	was := m.estopActive
	m.estopActive = active
	if active && !was {
		close(m.abortCh)
	} else if !active && was {
		m.abortCh = make(chan struct{})
	}
	m.mu.Unlock()

	if m.btMgr != nil {
		m.btMgr.SetEStop(active)
	}
	if active {
		m.cancelWatchdog()
		go func() { _ = m.ReleaseAll() }()
	}
}

func (m *Manager) IsEStop() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.estopActive
}

func (m *Manager) estopSignal() (bool, <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.estopActive, m.abortCh
}

func (m *Manager) BTStatus() bthid.Status {
	if m.btMgr == nil {
		return bthid.Status{Available: false, Paired: false, Reason: "bt_hid_unconfigured"}
	}
	return m.btMgr.Status()
}

func (m *Manager) Close() {
	m.cancelWatchdog()
	m.mu.Lock()
	if !m.estopActive {
		m.estopActive = true
		close(m.abortCh)
	}
	backends := make([]Backend, 0, len(m.backends))
	for _, b := range m.backends {
		backends = append(backends, b)
	}
	m.mu.Unlock()

	m.ioMu.Lock()
	defer m.ioMu.Unlock()
	for _, b := range backends {
		_ = b.ReleaseAll()
		_ = b.Close()
	}
}

func (m *Manager) ReleaseAll() error {
	m.mu.Lock()
	clear(m.heldButtons)
	b := m.backends[m.activeName]
	m.mu.Unlock()
	m.cancelWatchdog()
	if b == nil {
		return nil
	}
	m.ioMu.Lock()
	defer m.ioMu.Unlock()
	return b.ReleaseAll()
}

func (m *Manager) cancelWatchdog() {
	m.mu.Lock()
	m.watchdogGen++
	if m.watchdogTmr != nil {
		m.watchdogTmr.Stop()
		m.watchdogTmr = nil
	}
	m.mu.Unlock()
}

func (m *Manager) armWatchdog() {
	m.mu.Lock()
	ms := m.watchdogMS
	if ms <= 0 {
		m.mu.Unlock()
		return
	}
	m.watchdogGen++
	gen := m.watchdogGen
	if m.watchdogTmr != nil {
		m.watchdogTmr.Stop()
	}
	m.watchdogTmr = time.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
		m.mu.Lock()
		expired := gen == m.watchdogGen
		m.mu.Unlock()
		if expired {
			_ = m.ReleaseAll()
		}
	})
	m.mu.Unlock()
}

// Viewport & Letterbox --------------------------------------------------------

func (m *Manager) SetViewport(x, y, w, h float64, monitorName string) (Viewport, error) {
	if !isFinite(x) || !isFinite(y) || !isFinite(w) || !isFinite(h) {
		return Viewport{}, fmt.Errorf("viewport coordinates must be finite")
	}
	if x < 0 || x >= 1 {
		return Viewport{}, fmt.Errorf("x out of range [0.0, 1.0): %v", x)
	}
	if y < 0 || y >= 1 {
		return Viewport{}, fmt.Errorf("y out of range [0.0, 1.0): %v", y)
	}
	if w < 0.01 || w > 1 {
		return Viewport{}, fmt.Errorf("w out of range [0.01, 1.0]: %v", w)
	}
	if h < 0.01 || h > 1 {
		return Viewport{}, fmt.Errorf("h out of range [0.01, 1.0]: %v", h)
	}
	if x+w > 1.001 {
		return Viewport{}, fmt.Errorf("x + w exceeds 1.0: %v", x+w)
	}
	if y+h > 1.001 {
		return Viewport{}, fmt.Errorf("y + h exceeds 1.0: %v", y+h)
	}
	w = math.Min(w, 1.0-x)
	h = math.Min(h, 1.0-y)

	m.mu.Lock()
	m.viewport = Viewport{X: x, Y: y, W: w, H: h, Active: true, MonitorName: monitorName}
	vp := m.viewport
	m.mu.Unlock()
	return vp, nil
}

func (m *Manager) ResetViewport() Viewport {
	m.mu.Lock()
	m.viewport = Viewport{W: 1, H: 1}
	vp := m.viewport
	m.mu.Unlock()
	return vp
}

func (m *Manager) GetViewport() Viewport {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.viewport
}

func (m *Manager) SetLetterbox(x, y, w, h float64) (Letterbox, error) {
	if !isFinite(x) || !isFinite(y) || !isFinite(w) || !isFinite(h) {
		return Letterbox{}, fmt.Errorf("letterbox coordinates must be finite")
	}
	if x < 0 || x >= 1 || y < 0 || y >= 1 || w < 0.01 || w > 1 || h < 0.01 || h > 1 || x+w > 1.001 || y+h > 1.001 {
		return Letterbox{}, fmt.Errorf("letterbox bounds out of range")
	}
	w = math.Min(w, 1.0-x)
	h = math.Min(h, 1.0-y)
	m.mu.Lock()
	m.letterbox = Letterbox{X: x, Y: y, W: w, H: h, Active: true}
	lb := m.letterbox
	m.mu.Unlock()
	return lb, nil
}

func (m *Manager) ResetLetterbox() Letterbox {
	m.mu.Lock()
	m.letterbox = Letterbox{W: 1, H: 1}
	lb := m.letterbox
	m.mu.Unlock()
	return lb
}

func (m *Manager) GetLetterbox() Letterbox {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.letterbox
}

func (m *Manager) remapCoords(xNorm, yNorm float64) (float64, float64) {
	m.mu.Lock()
	lb := m.letterbox
	vp := m.viewport
	m.mu.Unlock()

	cx, cy := xNorm, yNorm
	if lb.Active {
		cx = clampFloat((((cx / 1000.0) - lb.X) / lb.W) * 1000.0, 0, 1000)
		cy = clampFloat((((cy / 1000.0) - lb.Y) / lb.H) * 1000.0, 0, 1000)
	}
	if !vp.Active {
		return cx, cy
	}
	mx := clampFloat((vp.X+(cx/1000.0)*vp.W)*1000.0, 0, 1000)
	my := clampFloat((vp.Y+(cy/1000.0)*vp.H)*1000.0, 0, 1000)
	return mx, my
}

// Pointer Mode & Topology Sync ------------------------------------------------

func (m *Manager) syncUSBPointerMode() {
	m.mu.Lock()
	if m.activeName != "usb_gadget" || m.ptrOverride != nil {
		m.mu.Unlock()
		return
	}
	b, _ := m.backends["usb_gadget"].(*USBGadgetBackend)
	topo := m.desiredTopo
	m.mu.Unlock()
	if b == nil {
		return
	}
	target := "touchpad"
	if topo == "extend" {
		target = "hybrid_ext"
	}
	_, _ = b.SetAbsPointerMode(target, nil, nil, nil, nil, nil, nil, nil, nil)
}

func (m *Manager) ConfigurePointerMode(mode string, spanX, spanY, originX, originY, primaryW, primaryH, secW, secH *int) (PointerModeConfig, error) {
	norm := strings.ToLower(strings.TrimSpace(mode))
	if norm != "auto" && norm != "touchpad" && norm != "rel_homing" && norm != "hybrid_ext" {
		return PointerModeConfig{}, fmt.Errorf("unsupported pointer mode: %s", mode)
	}
	m.mu.Lock()
	var effective string
	if norm == "auto" {
		m.ptrOverride = nil
		if m.desiredTopo == "extend" {
			effective = "hybrid_ext"
		} else {
			effective = "touchpad"
		}
	} else {
		cp := norm
		m.ptrOverride = &cp
		effective = norm
	}
	b, _ := m.backends["usb_gadget"].(*USBGadgetBackend)
	ov := m.ptrOverride
	m.mu.Unlock()

	if b != nil {
		cfg, err := b.SetAbsPointerMode(effective, spanX, spanY, originX, originY, primaryW, primaryH, secW, secH)
		if err != nil {
			return PointerModeConfig{}, err
		}
		cfg.Override = ov
		return cfg, nil
	}
	return PointerModeConfig{Mode: effective, Override: ov}, nil
}

func (m *Manager) SyncTopology(topology string, secW, secH int) (PointerModeConfig, error) {
	norm := strings.ToLower(strings.TrimSpace(topology))
	m.mu.Lock()
	if norm != "" {
		m.desiredTopo = norm
	}
	m.mu.Unlock()

	if norm == "extend" {
		m.ResetViewport()
		if secW <= 0 {
			secW = 1280
		}
		if secH <= 0 {
			secH = 720
		}
		return m.ConfigurePointerMode("hybrid_ext", nil, nil, nil, nil, nil, nil, &secW, &secH)
	}
	if norm == "clone" || norm == "internal" {
		m.ResetViewport()
		return m.ConfigurePointerMode("touchpad", nil, nil, nil, nil, nil, nil, nil, nil)
	}
	return m.GetPointerMode(), nil
}

func (m *Manager) GetPointerMode() PointerModeConfig {
	m.mu.Lock()
	b, _ := m.backends["usb_gadget"].(*USBGadgetBackend)
	ov := m.ptrOverride
	m.mu.Unlock()
	if b != nil {
		cfg := b.PointerModeConfig()
		cfg.Override = ov
		return cfg
	}
	mode := "touchpad"
	if ov != nil {
		mode = *ov
	}
	return PointerModeConfig{Mode: mode, Override: ov}
}

// Validation & Execution ------------------------------------------------------

type validatedStep struct {
	action string
	x, y   *float64
	x1, y1 float64
	x2, y2 float64
	dx, dy int
	button string
	down   bool
	steps  int
	text   string
	keys   []string
	ms     int
	waitMS int
}

func (m *Manager) Execute(ctx context.Context, payload map[string]any) (map[string]any, error) {
	rawAction, _ := payload["action"].(string)
	action := strings.ToLower(strings.TrimSpace(rawAction))
	if action == "" {
		return nil, fmt.Errorf("%w: missing 'action'", ErrInvalidAction)
	}
	if action != "release_all" && m.IsEStop() {
		return nil, ErrEStopActive
	}

	var parsedSteps []validatedStep
	var topWaitMS int
	if action == "release_all" {
		parsedSteps = []validatedStep{{action: "release_all"}}
	} else if action == "sequence" {
		steps, err := validateSequencePayload(payload)
		if err != nil {
			return nil, err
		}
		parsedSteps = steps
	} else {
		st, err := validateSingleAction(action, payload)
		if err != nil {
			return nil, err
		}
		w, err := optIntInRange(payload["wait_ms"], "wait_ms", 0, MaxWaitMS, 0)
		if err != nil {
			return nil, err
		}
		topWaitMS = w
		parsedSteps = []validatedStep{st}
	}

	m.mu.Lock()
	bName := m.activeName
	backend := m.backends[bName]
	_, abortCh := m.estopSignalLocked()
	m.mu.Unlock()

	if backend == nil {
		return nil, fmt.Errorf("no active HID backend")
	}

	m.ioMu.Lock()
	defer m.ioMu.Unlock()

	for _, st := range parsedSteps {
		if st.action != "release_all" && isAborted(ctx, abortCh) {
			_ = backend.ReleaseAll()
			return nil, ErrEStopActive
		}
		if st.action == "wait" {
			if st.ms > 0 {
				if err := sleepOrAbort(ctx, abortCh, time.Duration(st.ms)*time.Millisecond); err != nil {
					_ = backend.ReleaseAll()
					return nil, ErrEStopActive
				}
			}
			continue
		}
		if err := m.executeStepLocked(ctx, abortCh, backend, st); err != nil {
			if errors.Is(err, ErrEStopActive) {
				_ = backend.ReleaseAll()
				return nil, ErrEStopActive
			}
			return nil, err
		}
		if st.waitMS > 0 {
			if err := sleepOrAbort(ctx, abortCh, time.Duration(st.waitMS)*time.Millisecond); err != nil {
				_ = backend.ReleaseAll()
				return nil, ErrEStopActive
			}
		}
	}

	if topWaitMS > 0 {
		if err := sleepOrAbort(ctx, abortCh, time.Duration(topWaitMS)*time.Millisecond); err != nil {
			_ = backend.ReleaseAll()
			return nil, ErrEStopActive
		}
	}

	res := map[string]any{
		"ok":      true,
		"action":  action,
		"backend": bName,
	}
	if action == "sequence" {
		res["steps"] = len(parsedSteps)
	}
	return res, nil
}

func (m *Manager) estopSignalLocked() (bool, <-chan struct{}) {
	return m.estopActive, m.abortCh
}

func (m *Manager) executeStepLocked(ctx context.Context, abortCh <-chan struct{}, backend Backend, st validatedStep) error {
	if st.action == "mouse_button" && st.down {
		m.mu.Lock()
		m.heldButtons[strings.ToLower(strings.TrimSpace(st.button))] = true
		m.mu.Unlock()
		m.armWatchdog()
	}

	switch st.action {
	case "release_all":
		m.mu.Lock()
		clear(m.heldButtons)
		m.mu.Unlock()
		m.cancelWatchdog()
		return backend.ReleaseAll()
	case "move_abs":
		rx, ry := m.remapCoords(*st.x, *st.y)
		return backend.MoveAbs(ctx, abortCh, rx, ry)
	case "move_rel":
		return backend.MoveRel(st.dx, st.dy)
	case "click":
		var rx, ry *float64
		if st.x != nil && st.y != nil {
			mx, my := m.remapCoords(*st.x, *st.y)
			rx, ry = &mx, &my
		}
		return backend.Click(ctx, abortCh, rx, ry, st.button)
	case "double_click":
		var rx, ry *float64
		if st.x != nil && st.y != nil {
			mx, my := m.remapCoords(*st.x, *st.y)
			rx, ry = &mx, &my
		}
		if err := backend.Click(ctx, abortCh, rx, ry, st.button); err != nil {
			return err
		}
		if err := sleepOrAbort(ctx, abortCh, 50*time.Millisecond); err != nil {
			return ErrEStopActive
		}
		return backend.Click(ctx, abortCh, rx, ry, st.button)
	case "drag":
		x1, y1 := m.remapCoords(st.x1, st.y1)
		x2, y2 := m.remapCoords(st.x2, st.y2)
		return backend.Drag(ctx, abortCh, x1, y1, x2, y2, st.button, st.steps)
	case "scroll":
		var rx, ry *float64
		if st.x != nil && st.y != nil {
			mx, my := m.remapCoords(*st.x, *st.y)
			rx, ry = &mx, &my
		}
		return backend.Scroll(ctx, abortCh, st.dx, st.dy, rx, ry)
	case "type":
		return backend.TypeText(ctx, abortCh, st.text)
	case "hotkey":
		return backend.Hotkey(ctx, abortCh, st.keys)
	case "mouse_button":
		var rx, ry *float64
		if st.x != nil && st.y != nil {
			mx, my := m.remapCoords(*st.x, *st.y)
			rx, ry = &mx, &my
		}
		err := backend.MouseButton(ctx, abortCh, st.button, st.down, rx, ry)
		if !st.down {
			m.mu.Lock()
			delete(m.heldButtons, strings.ToLower(strings.TrimSpace(st.button)))
			noHeld := len(m.heldButtons) == 0
			m.mu.Unlock()
			if noHeld {
				m.cancelWatchdog()
			}
		}
		return err
	default:
		return fmt.Errorf("%w: unsupported HID action: %s", ErrInvalidAction, st.action)
	}
}

func validateSequencePayload(payload map[string]any) ([]validatedStep, error) {
	rawList, ok := payload["actions"].([]any)
	if !ok || len(rawList) == 0 {
		return nil, fmt.Errorf("%w: sequence requires non-empty 'actions' list", ErrInvalidAction)
	}
	if len(rawList) > MaxSequenceSteps {
		return nil, fmt.Errorf("%w: sequence accepts at most %d steps", ErrInvalidAction, MaxSequenceSteps)
	}
	steps := make([]validatedStep, 0, len(rawList))
	totalWait := 0
	for idx, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: sequence step %d must be an object", ErrInvalidAction, idx)
		}
		rawAct, _ := m["action"].(string)
		subAct := strings.ToLower(strings.TrimSpace(rawAct))
		if subAct == "" {
			return nil, fmt.Errorf("%w: sequence step %d missing 'action'", ErrInvalidAction, idx)
		}
		if subAct == "sequence" {
			return nil, fmt.Errorf("%w: nested sequence action is not allowed", ErrInvalidAction)
		}
		if subAct == "release_all" {
			w, err := optIntInRange(m["wait_ms"], fmt.Sprintf("actions[%d].wait_ms", idx), 0, MaxWaitMS, 0)
			if err != nil {
				return nil, err
			}
			totalWait += w
			steps = append(steps, validatedStep{action: "release_all", waitMS: w})
			continue
		}
		if subAct == "wait" {
			rawMS := m["ms"]
			if rawMS == nil {
				rawMS = m["wait_ms"]
			}
			ms, err := optIntInRange(rawMS, fmt.Sprintf("actions[%d].ms", idx), 0, MaxSequenceWaitStepMS, 0)
			if err != nil {
				return nil, err
			}
			totalWait += ms
			steps = append(steps, validatedStep{action: "wait", ms: ms})
			continue
		}
		st, err := validateSingleAction(subAct, m)
		if err != nil {
			return nil, err
		}
		w, err := optIntInRange(m["wait_ms"], fmt.Sprintf("actions[%d].wait_ms", idx), 0, MaxWaitMS, 0)
		if err != nil {
			return nil, err
		}
		st.waitMS = w
		totalWait += w
		steps = append(steps, st)
	}
	if totalWait > MaxSequenceTotalWaitMS {
		return nil, fmt.Errorf("%w: sequence total wait (%dms) exceeds max %dms", ErrInvalidAction, totalWait, MaxSequenceTotalWaitMS)
	}
	return steps, nil
}

func validateSingleAction(action string, payload map[string]any) (validatedStep, error) {
	switch action {
	case "move_abs":
		x, err := reqCoord(payload["x"], "x")
		if err != nil {
			return validatedStep{}, err
		}
		y, err := reqCoord(payload["y"], "y")
		if err != nil {
			return validatedStep{}, err
		}
		return validatedStep{action: action, x: &x, y: &y}, nil

	case "move_rel":
		dx, err := reqIntInRange(payload["dx"], "dx", -32767, 32767)
		if err != nil {
			return validatedStep{}, err
		}
		dy, err := reqIntInRange(payload["dy"], "dy", -32767, 32767)
		if err != nil {
			return validatedStep{}, err
		}
		return validatedStep{action: action, dx: dx, dy: dy}, nil

	case "click", "double_click":
		x, y, err := optXY(action, payload)
		if err != nil {
			return validatedStep{}, err
		}
		btn := strOrDefault(payload["button"], "left")
		if _, err := ButtonToMask(btn); err != nil {
			return validatedStep{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
		}
		return validatedStep{action: action, x: x, y: y, button: btn}, nil

	case "drag":
		btn := strOrDefault(payload["button"], "left")
		if _, err := ButtonToMask(btn); err != nil {
			return validatedStep{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
		}
		x1, err := reqCoord(payload["x1"], "x1")
		if err != nil {
			return validatedStep{}, err
		}
		y1, err := reqCoord(payload["y1"], "y1")
		if err != nil {
			return validatedStep{}, err
		}
		x2, err := reqCoord(payload["x2"], "x2")
		if err != nil {
			return validatedStep{}, err
		}
		y2, err := reqCoord(payload["y2"], "y2")
		if err != nil {
			return validatedStep{}, err
		}
		steps, err := optIntInRange(payload["steps"], "steps", 1, MaxDragSteps, 12)
		if err != nil {
			return validatedStep{}, err
		}
		return validatedStep{action: action, x1: x1, y1: y1, x2: x2, y2: y2, button: btn, steps: steps}, nil

	case "scroll":
		x, y, err := optXY(action, payload)
		if err != nil {
			return validatedStep{}, err
		}
		dx, err := optIntInRange(payload["dx"], "dx", -127, 127, 0)
		if err != nil {
			return validatedStep{}, err
		}
		dy, err := optIntInRange(payload["dy"], "dy", -127, 127, 0)
		if err != nil {
			return validatedStep{}, err
		}
		return validatedStep{action: action, x: x, y: y, dx: dx, dy: dy}, nil

	case "type":
		txt, ok := payload["text"].(string)
		if !ok {
			if payload["text"] == nil {
				txt = ""
			} else {
				return validatedStep{}, fmt.Errorf("%w: type 'text' must be a string", ErrInvalidAction)
			}
		}
		if encoded, changed, err := encodeNonASCIIInURL(txt); err != nil {
			return validatedStep{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
		} else if changed {
			txt = encoded
		}
		for _, ch := range txt {
			if _, _, ok := CharToHID(ch); !ok {
				return validatedStep{}, fmt.Errorf("%w: HID type only supports ASCII printable characters (cannot type non-ASCII text); use http(s)://... URLs for auto-encoding or click the visible icon on screen", ErrInvalidAction)
			}
		}
		return validatedStep{action: action, text: txt}, nil

	case "hotkey":
		keys, err := parseStringSlice(payload["keys"])
		if err != nil || len(keys) == 0 {
			return validatedStep{}, fmt.Errorf("%w: hotkey requires non-empty 'keys' list", ErrInvalidAction)
		}
		if _, _, err := KeysToHID(keys); err != nil {
			return validatedStep{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
		}
		return validatedStep{action: action, keys: keys}, nil

	case "mouse_button":
		down, ok := payload["down"].(bool)
		if !ok {
			return validatedStep{}, fmt.Errorf("%w: mouse_button requires strict boolean 'down'", ErrInvalidAction)
		}
		x, y, err := optXY(action, payload)
		if err != nil {
			return validatedStep{}, err
		}
		btn := strOrDefault(payload["button"], "left")
		if _, err := ButtonToMask(btn); err != nil {
			return validatedStep{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
		}
		return validatedStep{action: action, x: x, y: y, button: btn, down: down}, nil

	default:
		return validatedStep{}, fmt.Errorf("%w: unsupported HID action: %s", ErrInvalidAction, action)
	}
}

// encodeNonASCIIInURL percent-encodes non-ASCII UTF-8 bytes and spaces inside http(s):// URLs
// while leaving existing ASCII URL syntax and valid %XX sequences intact.
func encodeNonASCIIInURL(txt string) (string, bool, error) {
	trimmed := strings.TrimSpace(txt)
	low := strings.ToLower(trimmed)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return txt, false, nil
	}
	needsEncode := false
	for _, r := range txt {
		if r < 0x20 || r == 0x7f {
			return "", false, fmt.Errorf("HID type URL contains unsupported control character")
		}
		if r > 0x7e || r == ' ' {
			needsEncode = true
		}
	}
	if !needsEncode {
		return txt, false, nil
	}
	var sb strings.Builder
	sb.Grow(len(txt) + 32)
	for _, r := range txt {
		if r == ' ' {
			sb.WriteString("%20")
			continue
		}
		if r >= 0x21 && r <= 0x7e {
			sb.WriteRune(r)
			continue
		}
		for _, b := range []byte(string(r)) {
			sb.WriteString(fmt.Sprintf("%%%02X", b))
		}
	}
	return sb.String(), true, nil
}

func optXY(action string, payload map[string]any) (*float64, *float64, error) {
	rx, hasX := payload["x"]
	ry, hasY := payload["y"]
	if hasX && rx == nil {
		hasX = false
	}
	if hasY && ry == nil {
		hasY = false
	}
	if hasX != hasY {
		return nil, nil, fmt.Errorf("%w: %s requires both 'x' and 'y' when specifying coordinates", ErrInvalidAction, action)
	}
	if !hasX {
		return nil, nil, nil
	}
	x, err := reqCoord(rx, "x")
	if err != nil {
		return nil, nil, err
	}
	y, err := reqCoord(ry, "y")
	if err != nil {
		return nil, nil, err
	}
	return &x, &y, nil
}

func reqCoord(v any, name string) (float64, error) {
	f, err := toFiniteFloat(v, name)
	if err != nil {
		return 0, err
	}
	if f < 0 || f > 1000 {
		return 0, fmt.Errorf("%w: %s out of range [0, 1000]: %v", ErrInvalidAction, name, f)
	}
	return f, nil
}

func toFiniteFloat(v any, name string) (float64, error) {
	switch t := v.(type) {
	case float64:
		if !isFinite(t) {
			return 0, fmt.Errorf("%w: %s must be finite", ErrInvalidAction, name)
		}
		return t, nil
	case float32:
		f := float64(t)
		if !isFinite(f) {
			return 0, fmt.Errorf("%w: %s must be finite", ErrInvalidAction, name)
		}
		return f, nil
	case int:
		return float64(t), nil
	case int64:
		return float64(t), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a number", ErrInvalidAction, name)
	}
}

func reqIntInRange(v any, name string, lo, hi int) (int, error) {
	if v == nil {
		return 0, fmt.Errorf("%w: %s is required", ErrInvalidAction, name)
	}
	return optIntInRange(v, name, lo, hi, 0)
}

func optIntInRange(v any, name string, lo, hi, defVal int) (int, error) {
	if v == nil {
		return defVal, nil
	}
	var iv int
	switch t := v.(type) {
	case int:
		iv = t
	case int64:
		iv = int(t)
	case float64:
		if !isFinite(t) {
			return 0, fmt.Errorf("%w: %s must be finite", ErrInvalidAction, name)
		}
		iv = int(t)
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", ErrInvalidAction, name)
	}
	if iv < lo || iv > hi {
		return 0, fmt.Errorf("%w: %s out of range [%d, %d]: %d", ErrInvalidAction, name, lo, hi, iv)
	}
	return iv, nil
}

func parseStringSlice(v any) ([]string, error) {
	switch t := v.(type) {
	case []string:
		return t, nil
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("keys must be strings")
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected string list")
	}
}

func strOrDefault(v any, def string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return s
	}
	return def
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func isAborted(ctx context.Context, abortCh <-chan struct{}) bool {
	select {
	case <-abortCh:
		return true
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func sleepOrAbort(ctx context.Context, abortCh <-chan struct{}, d time.Duration) error {
	if d <= 0 {
		if isAborted(ctx, abortCh) {
			return ErrEStopActive
		}
		return nil
	}
	if isAborted(ctx, abortCh) {
		return ErrEStopActive
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-abortCh:
		return ErrEStopActive
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
