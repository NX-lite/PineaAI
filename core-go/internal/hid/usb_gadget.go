package hid

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GadgetNodes maps logical USB gadget HID roles to Linux /dev/hidg* device paths.
type GadgetNodes struct {
	Keyboard        string
	Mouse           string
	Touchpad        string
	KbdReportLength int
}

// ProbeUSBGadgetNodes inspects Linux configfs (/sys/kernel/config/usb_gadget/*/functions/hid.*)
// and falls back to /dev/hidg{0,1,2} when configfs is unavailable.
func ProbeUSBGadgetNodes(configfsGlob string) GadgetNodes {
	if configfsGlob == "" {
		configfsGlob = "/sys/kernel/config/usb_gadget/*/functions/hid.*"
	}
	nodes := GadgetNodes{KbdReportLength: 8}
	dirs := iterActiveHIDFuncDirs(configfsGlob)
	touchpadProto := -1

	for idx, funcDir := range dirs {
		devNode := ""
		if rawDev, err := os.ReadFile(filepath.Join(funcDir, "dev")); err == nil {
			s := strings.TrimSpace(string(rawDev))
			if _, minorStr, ok := strings.Cut(s, ":"); ok {
				if minor, err := strconv.Atoi(strings.TrimSpace(minorStr)); err == nil {
					devNode = fmt.Sprintf("/dev/hidg%d", minor)
				}
			}
		}
		if devNode == "" {
			devNode = fmt.Sprintf("/dev/hidg%d", idx)
		}

		proto, okP := readIntFile(filepath.Join(funcDir, "protocol"))
		repLen, okR := readIntFile(filepath.Join(funcDir, "report_length"))
		if !okP || !okR {
			continue
		}

		if proto == 1 {
			if nodes.Keyboard == "" {
				nodes.Keyboard = devNode
				if repLen == 6 || repLen == 8 {
					nodes.KbdReportLength = repLen
				}
			}
		} else if proto == 2 && repLen == 4 {
			if nodes.Mouse == "" {
				nodes.Mouse = devNode
			}
		} else if repLen == 6 && (proto == 0 || proto == 2) {
			if nodes.Touchpad == "" || (proto == 0 && touchpadProto != 0) {
				nodes.Touchpad = devNode
				touchpadProto = proto
			}
		}
	}

	// Direct /dev/hidg* fallback matching MaixCAM2 gadget layout:
	// /dev/hidg0 keyboard, /dev/hidg1 abs mouse (touchpad), /dev/hidg2 rel mouse.
	if nodes.Keyboard == "" && pathExists("/dev/hidg0") {
		nodes.Keyboard = "/dev/hidg0"
	}
	if nodes.Touchpad == "" && pathExists("/dev/hidg1") {
		nodes.Touchpad = "/dev/hidg1"
	}
	if nodes.Mouse == "" && pathExists("/dev/hidg2") {
		nodes.Mouse = "/dev/hidg2"
	}
	return nodes
}

func iterActiveHIDFuncDirs(pattern string) []string {
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	var allDirs []string
	activeGadgets := make(map[string]bool)
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || !info.IsDir() {
			continue
		}
		allDirs = append(allDirs, m)
		gadgetDir := filepath.Dir(filepath.Dir(m))
		if udcRaw, err := os.ReadFile(filepath.Join(gadgetDir, "UDC")); err == nil {
			if strings.TrimSpace(string(udcRaw)) != "" {
				activeGadgets[gadgetDir] = true
			}
		}
	}
	if len(activeGadgets) > 0 {
		var active []string
		for _, d := range allDirs {
			if activeGadgets[filepath.Dir(filepath.Dir(d))] {
				active = append(active, d)
			}
		}
		return active
	}
	return allDirs
}

func readIntFile(path string) (int, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, false
	}
	return v, true
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type hidWriter interface {
	Write(report []byte) error
	Close() error
}

// PointerModeConfig describes the active USB gadget absolute pointer mode.
type PointerModeConfig struct {
	Mode       string  `json:"mode"`
	Override   *string `json:"override"`
	SpanX      int     `json:"span_x"`
	SpanY      int     `json:"span_y"`
	OriginX    int     `json:"origin_x"`
	OriginY    int     `json:"origin_y"`
	HomeSteps  int     `json:"home_steps"`
	StepDelayS float64 `json:"step_delay_s"`
	PrimaryW   int     `json:"primary_w"`
	PrimaryH   int     `json:"primary_h"`
	SecW       int     `json:"sec_w"`
	SecH       int     `json:"sec_h"`
}

// USBGadgetBackend drives Linux USB OTG Gadget HID (/dev/hidg*).
type USBGadgetBackend struct {
	mu sync.Mutex

	configfsGlob    string
	kbdWriter       hidWriter
	touchpadWriter  hidWriter
	mouseWriter     hidWriter
	kbdReportLen    int
	opened          bool
	lastX           float64
	lastY           float64
	lastMoveMode    string
	buttons         byte
	keyHold         time.Duration
	interKey        time.Duration
	hotkeyHold      time.Duration
	absPointerMode  string
	relSpanX        int
	relSpanY        int
	relOriginX      int
	relOriginY      int
	relHomeSteps    int
	relStepDelay    time.Duration
	extPrimaryW     int
	extPrimaryH     int
	extSecW         int
	extSecH         int
	extRelScaleX    float64
	extRelScaleY    float64
	extStepChunk    int
	openWriterFn    func(path string) (hidWriter, error)
}

// NewUSBGadgetBackend constructs a USBGadgetBackend with production MaixCAM2 defaults.
func NewUSBGadgetBackend() *USBGadgetBackend {
	return &USBGadgetBackend{
		kbdReportLen:   8,
		lastX:          500,
		lastY:          500,
		lastMoveMode:   "abs",
		keyHold:        20 * time.Millisecond,
		interKey:       15 * time.Millisecond,
		hotkeyHold:     40 * time.Millisecond,
		absPointerMode: "touchpad",
		relSpanX:       1230,
		relSpanY:       770,
		relHomeSteps:   28,
		relStepDelay:   2 * time.Millisecond,
		extPrimaryW:    1920,
		extPrimaryH:    1080,
		extSecW:        1280,
		extSecH:        720,
		extRelScaleX:   1.0,
		extRelScaleY:   1.0,
		extStepChunk:   16,
		openWriterFn:   openRawHIDDevice,
	}
}

func (b *USBGadgetBackend) Name() string { return "usb_gadget" }

func (b *USBGadgetBackend) IsAvailable() bool {
	if pathExists("/dev/hidg0") || pathExists("/dev/hidg1") || pathExists("/dev/hidg2") {
		return true
	}
	nodes := ProbeUSBGadgetNodes(b.configfsGlob)
	return nodes.Keyboard != "" || nodes.Touchpad != "" || nodes.Mouse != ""
}

func (b *USBGadgetBackend) Open() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.opened {
		return nil
	}
	nodes := ProbeUSBGadgetNodes(b.configfsGlob)
	if nodes.KbdReportLength == 6 || nodes.KbdReportLength == 8 {
		b.kbdReportLen = nodes.KbdReportLength
	}
	openFn := b.openWriterFn
	if openFn == nil {
		openFn = openRawHIDDevice
	}
	if nodes.Keyboard != "" {
		if w, err := openFn(nodes.Keyboard); err == nil {
			b.kbdWriter = w
		}
	}
	if nodes.Touchpad != "" {
		if w, err := openFn(nodes.Touchpad); err == nil {
			b.touchpadWriter = w
		}
	}
	if nodes.Mouse != "" {
		if w, err := openFn(nodes.Mouse); err == nil {
			b.mouseWriter = w
		}
	}
	if b.kbdWriter == nil && b.touchpadWriter == nil && b.mouseWriter == nil {
		return fmt.Errorf("no /dev/hidg* USB gadget HID devices available")
	}
	b.opened = true
	return nil
}

func (b *USBGadgetBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range []hidWriter{b.kbdWriter, b.touchpadWriter, b.mouseWriter} {
		if w != nil {
			_ = w.Close()
		}
	}
	b.kbdWriter = nil
	b.touchpadWriter = nil
	b.mouseWriter = nil
	b.opened = false
	return nil
}

func (b *USBGadgetBackend) SetAbsPointerMode(mode string, spanX, spanY, originX, originY, primaryW, primaryH, secW, secH *int) (PointerModeConfig, error) {
	norm := strings.ToLower(strings.TrimSpace(mode))
	if norm != "touchpad" && norm != "rel_homing" && norm != "hybrid_ext" {
		return PointerModeConfig{}, fmt.Errorf("unsupported abs_pointer_mode: %s", mode)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.absPointerMode = norm
	if spanX != nil && *spanX > 0 {
		b.relSpanX = *spanX
	}
	if spanY != nil && *spanY > 0 {
		b.relSpanY = *spanY
	}
	if originX != nil {
		b.relOriginX = *originX
	}
	if originY != nil {
		b.relOriginY = *originY
	}
	if primaryW != nil && *primaryW > 0 {
		b.extPrimaryW = *primaryW
	}
	if primaryH != nil && *primaryH > 0 {
		b.extPrimaryH = *primaryH
	}
	if secW != nil && *secW > 0 {
		b.extSecW = *secW
	}
	if secH != nil && *secH > 0 {
		b.extSecH = *secH
	}
	return b.pointerModeConfigLocked(), nil
}

func (b *USBGadgetBackend) PointerModeConfig() PointerModeConfig {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pointerModeConfigLocked()
}

func (b *USBGadgetBackend) pointerModeConfigLocked() PointerModeConfig {
	return PointerModeConfig{
		Mode:       b.absPointerMode,
		SpanX:      b.relSpanX,
		SpanY:      b.relSpanY,
		OriginX:    b.relOriginX,
		OriginY:    b.relOriginY,
		HomeSteps:  b.relHomeSteps,
		StepDelayS: b.relStepDelay.Seconds(),
		PrimaryW:   b.extPrimaryW,
		PrimaryH:   b.extPrimaryH,
		SecW:       b.extSecW,
		SecH:       b.extSecH,
	}
}

func (b *USBGadgetBackend) ensureOpenLocked() error {
	if b.opened {
		return nil
	}
	b.mu.Unlock()
	err := b.Open()
	b.mu.Lock()
	return err
}

func (b *USBGadgetBackend) writeTouchpadLocked(report []byte) error {
	if b.touchpadWriter != nil {
		return b.touchpadWriter.Write(report)
	}
	if b.kbdWriter != nil {
		return b.kbdWriter.Write(report)
	}
	return fmt.Errorf("USB gadget touchpad device not open")
}

func (b *USBGadgetBackend) writeMouseLocked(report []byte) error {
	if b.mouseWriter != nil {
		return b.mouseWriter.Write(report)
	}
	if b.kbdWriter != nil {
		return b.kbdWriter.Write(report)
	}
	return fmt.Errorf("USB gadget mouse device not open")
}

func (b *USBGadgetBackend) writeKeyboardLocked(mod byte, usages []byte) error {
	if b.kbdWriter == nil {
		return fmt.Errorf("USB gadget keyboard device not open")
	}
	rep := BuildKeyboardReport(mod, usages, b.kbdReportLen)
	if err := b.kbdWriter.Write(rep); err != nil {
		altLen := 8
		if len(rep) == 8 {
			altLen = 6
		}
		if altErr := b.kbdWriter.Write(BuildKeyboardReport(mod, usages, altLen)); altErr == nil {
			b.kbdReportLen = altLen
			return nil
		}
		return fmt.Errorf("USB gadget keyboard write failed (report_length=%d): %w", b.kbdReportLen, err)
	}
	return nil
}

func (b *USBGadgetBackend) stepMouseRelLocked(ctx context.Context, abortCh <-chan struct{}, dx, dy int, maxChunk int) error {
	remX, remY := dx, dy
	limit := clampInt(maxChunk, 1, 127)
	for remX != 0 || remY != 0 {
		if isAborted(ctx, abortCh) {
			return ErrEStopActive
		}
		cx := clampInt(remX, -limit, limit)
		cy := clampInt(remY, -limit, limit)
		if err := b.writeMouseLocked(BuildMouseReport(cx, cy, b.buttons, 0)); err != nil {
			return err
		}
		remX -= cx
		remY -= cy
		if (remX != 0 || remY != 0) && b.relStepDelay > 0 {
			b.mu.Unlock()
			err := sleepOrAbort(ctx, abortCh, b.relStepDelay)
			b.mu.Lock()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *USBGadgetBackend) moveAbsLocked(ctx context.Context, abortCh <-chan struct{}, x, y float64) error {
	b.lastX = clampFloat(x, 0, 1000)
	b.lastY = clampFloat(y, 0, 1000)
	if b.absPointerMode == "hybrid_ext" && b.mouseWriter != nil {
		b.lastMoveMode = "hybrid_ext"
		secY := (b.lastY / 1000.0) * float64(maxInt(1, b.extSecH-1))
		primaryYNorm := clampFloat((secY/float64(maxInt(1, b.extPrimaryH-1)))*1000.0, 0, 1000)
		if b.touchpadWriter != nil {
			if err := b.writeTouchpadLocked(BuildTouchpadReport(1000, primaryYNorm, b.buttons, 0)); err != nil {
				return err
			}
			if b.relStepDelay > 0 {
				b.mu.Unlock()
				err := sleepOrAbort(ctx, abortCh, b.relStepDelay)
				b.mu.Lock()
				if err != nil {
					return err
				}
			}
		}
		secX := (b.lastX / 1000.0) * float64(maxInt(1, b.extSecW-1))
		relDX := maxInt(1, int(math.Round((1.0+secX)/b.extRelScaleX)))
		return b.stepMouseRelLocked(ctx, abortCh, relDX, 0, b.extStepChunk)
	}
	if b.absPointerMode == "rel_homing" && b.mouseWriter != nil {
		b.lastMoveMode = "rel"
		for i := 0; i < b.relHomeSteps; i++ {
			if err := b.writeMouseLocked(BuildMouseReport(-127, -127, b.buttons, 0)); err != nil {
				return err
			}
			if b.relStepDelay > 0 {
				b.mu.Unlock()
				err := sleepOrAbort(ctx, abortCh, b.relStepDelay)
				b.mu.Lock()
				if err != nil {
					return err
				}
			}
		}
		targetDX := b.relOriginX + int(math.Round((b.lastX/1000.0)*float64(b.relSpanX)))
		targetDY := b.relOriginY + int(math.Round((b.lastY/1000.0)*float64(b.relSpanY)))
		return b.stepMouseRelLocked(ctx, abortCh, targetDX, targetDY, 25)
	}
	b.lastMoveMode = "abs"
	return b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, b.buttons, 0))
}

func (b *USBGadgetBackend) MoveAbs(ctx context.Context, abortCh <-chan struct{}, x, y float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}
	return b.moveAbsLocked(ctx, abortCh, x, y)
}

func (b *USBGadgetBackend) MoveRel(dx, dy int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}
	b.lastMoveMode = "rel"
	return b.writeMouseLocked(BuildMouseReport(dx, dy, b.buttons, 0))
}

func (b *USBGadgetBackend) MouseButton(ctx context.Context, abortCh <-chan struct{}, button string, down bool, x, y *float64) error {
	mask, err := ButtonToMask(button)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}
	if x == nil || y == nil {
		if down {
			b.buttons |= mask
		} else {
			b.buttons &^= mask
		}
		if b.mouseWriter != nil {
			return b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, 0))
		}
		return b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, b.buttons, 0))
	}

	tx := clampFloat(*x, 0, 1000)
	ty := clampFloat(*y, 0, 1000)
	if (b.absPointerMode == "rel_homing" || b.absPointerMode == "hybrid_ext") && b.mouseWriter != nil {
		expectedMode := "rel"
		if b.absPointerMode == "hybrid_ext" {
			expectedMode = "hybrid_ext"
		}
		if down || math.Abs(tx-b.lastX) > 1e-6 || math.Abs(ty-b.lastY) > 1e-6 || b.lastMoveMode != expectedMode {
			if err := b.moveAbsLocked(ctx, abortCh, tx, ty); err != nil {
				return err
			}
		}
		if down {
			b.buttons |= mask
		} else {
			b.buttons &^= mask
		}
		return b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, 0))
	}

	b.lastX = tx
	b.lastY = ty
	b.lastMoveMode = "abs"
	if down {
		b.buttons |= mask
	} else {
		b.buttons &^= mask
	}
	return b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, b.buttons, 0))
}

func (b *USBGadgetBackend) Click(ctx context.Context, abortCh <-chan struct{}, x, y *float64, button string) error {
	if err := b.MouseButton(ctx, abortCh, button, true, x, y); err != nil {
		return err
	}
	return b.MouseButton(ctx, abortCh, button, false, x, y)
}

func (b *USBGadgetBackend) Drag(ctx context.Context, abortCh <-chan struct{}, x1, y1, x2, y2 float64, button string, steps int) error {
	if isAborted(ctx, abortCh) {
		return ErrEStopActive
	}
	mask, err := ButtonToMask(button)
	if err != nil {
		return err
	}
	if steps < 1 {
		steps = 12
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}

	if (b.absPointerMode == "rel_homing" || b.absPointerMode == "hybrid_ext") && b.mouseWriter != nil {
		sx, sy := clampFloat(x1, 0, 1000), clampFloat(y1, 0, 1000)
		ex, ey := clampFloat(x2, 0, 1000), clampFloat(y2, 0, 1000)
		if err := b.moveAbsLocked(ctx, abortCh, sx, sy); err != nil {
			return err
		}
		b.buttons |= mask
		if err := b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, 0)); err != nil {
			return err
		}
		var totalDX, totalDY int
		if b.absPointerMode == "hybrid_ext" {
			totalDX = int(math.Round(((ex - sx) / 1000.0) * float64(maxInt(1, b.extSecW-1)) / b.extRelScaleX))
			totalDY = int(math.Round(((ey - sy) / 1000.0) * float64(maxInt(1, b.extSecH-1)) / b.extRelScaleY))
		} else {
			totalDX = int(math.Round(((ex - sx) / 1000.0) * float64(b.relSpanX)))
			totalDY = int(math.Round(((ey - sy) / 1000.0) * float64(b.relSpanY)))
		}
		sentDX, sentDY := 0, 0
		for i := 1; i <= steps; i++ {
			if isAborted(ctx, abortCh) {
				return ErrEStopActive
			}
			t := float64(i) / float64(steps)
			tdx := int(math.Round(float64(totalDX) * t))
			tdy := int(math.Round(float64(totalDY) * t))
			if err := b.stepMouseRelLocked(ctx, abortCh, tdx-sentDX, tdy-sentDY, 25); err != nil {
				return err
			}
			sentDX, sentDY = tdx, tdy
			b.mu.Unlock()
			err := sleepOrAbort(ctx, abortCh, 5*time.Millisecond)
			b.mu.Lock()
			if err != nil {
				return err
			}
		}
		b.lastX, b.lastY = ex, ey
		b.buttons &^= mask
		return b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, 0))
	}

	if err := b.moveAbsLocked(ctx, abortCh, x1, y1); err != nil {
		return err
	}
	b.buttons |= mask
	if err := b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, b.buttons, 0)); err != nil {
		return err
	}
	for i := 1; i <= steps; i++ {
		if isAborted(ctx, abortCh) {
			return ErrEStopActive
		}
		t := float64(i) / float64(steps)
		if err := b.moveAbsLocked(ctx, abortCh, x1+(x2-x1)*t, y1+(y2-y1)*t); err != nil {
			return err
		}
		b.mu.Unlock()
		err := sleepOrAbort(ctx, abortCh, 5*time.Millisecond)
		b.mu.Lock()
		if err != nil {
			return err
		}
	}
	b.buttons &^= mask
	return b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, b.buttons, 0))
}

func (b *USBGadgetBackend) Scroll(ctx context.Context, abortCh <-chan struct{}, dx, dy int, x, y *float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}
	if x == nil && y == nil && b.mouseWriter != nil {
		return b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, dy))
	}
	if x != nil && y != nil && (b.absPointerMode == "rel_homing" || b.absPointerMode == "hybrid_ext") && b.mouseWriter != nil {
		if err := b.moveAbsLocked(ctx, abortCh, *x, *y); err != nil {
			return err
		}
		return b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, dy))
	}
	if x != nil && y != nil {
		b.lastX = clampFloat(*x, 0, 1000)
		b.lastY = clampFloat(*y, 0, 1000)
		b.lastMoveMode = "abs"
	}
	if b.touchpadWriter != nil {
		return b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, b.buttons, dy))
	}
	return b.writeMouseLocked(BuildMouseReport(0, 0, b.buttons, dy))
}

func (b *USBGadgetBackend) TypeText(ctx context.Context, abortCh <-chan struct{}, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}
	for _, ch := range text {
		if isAborted(ctx, abortCh) {
			return ErrEStopActive
		}
		mod, usage, ok := CharToHID(ch)
		if !ok {
			continue
		}
		if err := b.writeKeyboardLocked(mod, []byte{usage}); err != nil {
			return err
		}
		b.mu.Unlock()
		err := sleepOrAbort(ctx, abortCh, b.keyHold)
		b.mu.Lock()
		if err != nil {
			_ = b.writeKeyboardLocked(0, nil)
			return err
		}
		if err := b.writeKeyboardLocked(0, nil); err != nil {
			return err
		}
		b.mu.Unlock()
		err = sleepOrAbort(ctx, abortCh, b.interKey)
		b.mu.Lock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *USBGadgetBackend) Hotkey(ctx context.Context, abortCh <-chan struct{}, keys []string) error {
	if isAborted(ctx, abortCh) {
		return ErrEStopActive
	}
	mod, usages, err := KeysToHID(keys)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureOpenLocked(); err != nil {
		return err
	}
	if err := b.writeKeyboardLocked(mod, usages); err != nil {
		return err
	}
	b.mu.Unlock()
	err = sleepOrAbort(ctx, abortCh, b.hotkeyHold)
	b.mu.Lock()
	_ = b.writeKeyboardLocked(0, nil)
	if err != nil {
		return err
	}
	b.mu.Unlock()
	err = sleepOrAbort(ctx, abortCh, minDuration(b.interKey, 20*time.Millisecond))
	b.mu.Lock()
	return err
}

func (b *USBGadgetBackend) ReleaseAll() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buttons = 0
	if !b.opened {
		return nil
	}
	skipTouchpad := (b.lastMoveMode == "rel" || b.lastMoveMode == "hybrid_ext") && b.mouseWriter != nil
	if !skipTouchpad && b.touchpadWriter != nil {
		_ = b.writeTouchpadLocked(BuildTouchpadReport(b.lastX, b.lastY, 0, 0))
	}
	if b.mouseWriter != nil {
		_ = b.writeMouseLocked(BuildMouseReport(0, 0, 0, 0))
	}
	if b.kbdWriter != nil {
		_ = b.writeKeyboardLocked(0, nil)
	}
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
